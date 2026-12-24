package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/deploypop/server/internal/build"
	"github.com/deploypop/server/internal/config"
	"github.com/deploypop/server/internal/gateway"
	"github.com/deploypop/server/internal/httpapi"
	"github.com/deploypop/server/internal/postgres"
	"github.com/deploypop/server/internal/publish"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	if err := run(); err != nil {
		slog.Error("api stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	addr, err := config.ListenAddr()
	if err != nil {
		return err
	}
	dsn, err := config.DatabaseURL()
	if err != nil {
		return err
	}
	db, err := postgres.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	apiHost := os.Getenv("DEPLOYPOP_PUBLIC_API_HOST")
	if apiHost != "" && (!build.Local(addr) || os.Getenv("DEPLOYPOP_AGENT_ADDR") == "" || os.Getenv("DEPLOYPOP_ROUTE_SOCKET") == "" || os.Getenv("DEPLOYPOP_DEV_MAIL_DIR") != "") {
		return errors.New("public edge requires loopback API, private worker, route socket and persistent authentication")
	}
	service, err := authentication(db, addr)
	if err != nil {
		return err
	}
	var uploads *publish.Service
	if dir := os.Getenv("DEPLOYPOP_SOURCE_DIR"); dir != "" {
		uploads, err = publish.New(db, service, dir)
		if err != nil {
			return err
		}
		go uploads.Maintain(ctx)
	} else {
		slog.Info("source upload disabled: no private source directory")
	}
	done := make(chan error, 3)
	if socket := os.Getenv("DEPLOYPOP_ROUTE_SOCKET"); socket != "" {
		dir, err := os.Lstat(filepath.Dir(socket))
		if uploads == nil || !filepath.IsAbs(socket) || err != nil || !dir.IsDir() || dir.Mode().Perm()&0077 != 0 {
			return errors.New("private routing directory required")
		}
		ln, err := net.Listen("unix", socket)
		if err != nil {
			return err
		}
		defer ln.Close()
		if err = os.Chmod(socket, 0600); err != nil {
			return err
		}
		uploads.PublisherEnabled = true
		router := &http.Server{Handler: uploads.Routes(), ReadTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second, IdleTimeout: 30 * time.Second}
		defer router.Close()
		go func() { done <- router.Serve(ln) }()
	}
	if worker := os.Getenv("DEPLOYPOP_AGENT_ADDR"); worker != "" {
		if uploads == nil || !build.Local(worker) {
			return errors.New("worker requires source storage and a loopback listener")
		}
		cfg, err := build.Load(os.Getenv("DEPLOYPOP_AGENT_CONFIG"))
		if err != nil {
			return err
		}
		listener, err := net.Listen("tcp", worker)
		if err != nil {
			return err
		}
		uploads.WorkerEnabled = true
		var handler http.Handler = uploads.Worker(cfg)
		if apiHost != "" {
			handler, err = edgePolicy(handler, apiHost, os.Getenv("DEPLOYPOP_SITE_SUFFIX"), gateway.Socket(os.Getenv("DEPLOYPOP_ROUTE_SOCKET")))
			if err != nil {
				return err
			}
		}
		internal := &http.Server{Handler: handler, ReadTimeout: 10 * time.Second, WriteTimeout: 100 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384}
		defer internal.Close()
		go func() { done <- internal.Serve(listener) }()
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: httpapi.Handler(db, service, uploads), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384}

	go func() { done <- srv.Serve(ln) }()
	slog.Info("api listening", "address", ln.Addr().String())
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		stop, release := context.WithTimeout(context.Background(), 10*time.Second)
		defer release()
		if err := srv.Shutdown(stop); err != nil {
			_ = srv.Close()
			return err
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}
