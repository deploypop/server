package main

import (
	"context"
	"crypto/tls"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/deploypop/server/internal/gateway"
)

var resolver gateway.Resolver = &net.Resolver{PreferGo: true, StrictErrors: true}

func main() {
	suffix := os.Getenv("DEPLOYPOP_SITE_SUFFIX")
	socket := os.Getenv("DEPLOYPOP_ROUTE_SOCKET")
	if suffix == "" || socket == "" {
		log.Fatal("missing route settings")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	lookup := gateway.Socket(socket)
	policyAddr, operator, input := os.Getenv("DEPLOYPOP_TLS_POLICY_ADDR"), os.Getenv("DEPLOYPOP_OPERATOR_KEY"), os.Getenv("DEPLOYPOP_BLOCKLIST")
	signed := os.Getenv("DEPLOYPOP_ROUTE_PUBLIC_KEY") != ""
	if !signed && (operator != "" || input != "" || policyAddr != "") {
		log.Fatal("offline controls require a signed cache")
	}
	if pub, path := os.Getenv("DEPLOYPOP_ROUTE_PUBLIC_KEY"), os.Getenv("DEPLOYPOP_ROUTE_CACHE"); pub != "" || path != "" {
		key, e := os.ReadFile(pub)
		if e != nil {
			log.Fatal("route public key unavailable")
		}
		cache, e := gateway.OpenCache(suffix, path, key)
		if e != nil {
			log.Fatal("invalid persisted routes")
		}
		paths := []string{socket}
		if extra := os.Getenv("DEPLOYPOP_ROUTE_PEERS"); extra != "" {
			paths = append(paths, strings.Split(extra, ",")...)
		}
		for _, p := range paths {
			if !filepath.IsAbs(p) {
				log.Fatal("private socket required")
			}
		}
		if operator != "" || input != "" {
			operatorKey, err := os.ReadFile(operator)
			if err != nil || !filepath.IsAbs(input) || cache.EnablePolicy(operatorKey, input) != nil {
				log.Fatal("invalid operator policy")
			}
			go cache.WatchPolicy(ctx, input)
		}
		go func() {
			if err := cache.WatchDomains(ctx, resolver); err != nil && ctx.Err() == nil {
				log.Fatal("cannot persist domain ownership")
			}
		}()
		if policyAddr != "" {
			policy := &http.Server{Addr: policyAddr, Handler: cache.CertificatePolicy(os.Getenv("DEPLOYPOP_PUBLIC_API_HOST")), ReadHeaderTimeout: 3 * time.Second, IdleTimeout: 10 * time.Second}
			go func() {
				if err := policy.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
					log.Fatal(err)
				}
			}()
			defer policy.Close()
		}
		lookup = cache.Lookup(gateway.Probes(paths))
		go cache.Run(ctx, paths)
	}
	counter := gateway.NewCounter()
	worker, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); counter.Run(worker, socket) }()
	handler := gateway.Handler(suffix, lookup, counter)
	if file := os.Getenv("DEPLOYPOP_VOLUME_ROUTES"); file != "" {
		if !signed {
			log.Fatal("volume routes require signed cache")
		}
		var err error
		handler, err = gateway.VolumeHandler(suffix, lookup, counter, file)
		if err != nil {
			log.Fatal("invalid volume routes")
		}
	}
	srv := http.Server{Addr: ":8443", Handler: handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32768}
	stopped := make(chan struct{})
	go func() {
		<-ctx.Done()
		drain, release := context.WithTimeout(context.Background(), 5*time.Second)
		defer release()
		_ = srv.Shutdown(drain)
		close(stopped)
	}()
	certFile, keyFile := os.Getenv("DEPLOYPOP_TLS_CERT"), os.Getenv("DEPLOYPOP_TLS_KEY")
	var current atomic.Pointer[tls.Certificate]
	reload := func() bool {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil || cert.Leaf == nil || time.Now().Before(cert.Leaf.NotBefore) || !time.Now().Before(cert.Leaf.NotAfter) {
			return false
		}
		current.Store(&cert)
		return true
	}
	if !reload() {
		log.Fatal("invalid gateway TLS certificate")
	}
	srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return current.Load(), nil }}
	go func() {
		updates := make(chan os.Signal, 1)
		signal.Notify(updates, syscall.SIGHUP)
		defer signal.Stop(updates)
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-updates:
			case <-tick.C:
			}
			if !reload() {
				log.Print("certificate reload rejected, retaining previous certificate")
			}
		}
	}()
	err := srv.ListenAndServeTLS("", "")
	stop()
	<-stopped
	cancel()
	<-done
	if !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
