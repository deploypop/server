// Internal CONNECT endpoint. Run on a dedicated, unpublished container,
// without the Docker socket, credentials, tenant files or management routes.
package egress

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"time"
)

var special = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("168.63.129.16/32"),
}
var dnsName = regexp.MustCompile("(?i)^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?[.])+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$")
var denied = errors.New("destination unavailable")

type proxy struct {
	sources, blocked []netip.Prefix
	slots            chan struct{}
	resolve          func(context.Context, string, string) ([]netip.Addr, error)
	dial             func(context.Context, string, string) (net.Conn, error)
}

func contains(prefixes []netip.Prefix, ip netip.Addr) bool {
	for _, p := range prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}
func (p *proxy) target(ctx context.Context, authority string) (string, error) {
	host, port, err := net.SplitHostPort(authority)
	if err != nil || port != "443" || len(host) > 253 || !dnsName.MatchString(host) {
		return "", denied
	}
	host = strings.ToLower(host)
	for _, suffix := range []string{".localhost", ".internal", ".local", ".home.arpa", ".deploypop.com", ".deploypop.app"} {
		if strings.HasSuffix("."+host, suffix) {
			return "", denied
		}
	}
	// Absolute DNS name, no search domains. Check every answer before a
	// single dial to a pinned address. Clients negotiate TLS end-to-end.
	ips, e := p.resolve(ctx, "ip4", host+".")
	if e != nil || len(ips) == 0 {
		return "", denied
	}
	for _, ip := range ips {
		ip = ip.Unmap()
		if !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() || contains(special, ip) || contains(p.blocked, ip) {
			return "", denied
		}
	}
	return net.JoinHostPort(ips[0].Unmap().String(), "443"), nil
}
func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	remote, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || !contains(p.sources, remote.Addr().Unmap()) || r.Method != "CONNECT" || r.ProtoMajor != 1 || r.RequestURI != r.Host || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		w.WriteHeader(403)
		return
	}
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	default:
		w.WriteHeader(429)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	addr, err := p.target(ctx, r.Host)
	if err != nil {
		w.WriteHeader(403)
		return
	}
	upstream, err := p.dial(ctx, "tcp4", addr)
	if err != nil {
		w.WriteHeader(502)
		return
	}
	defer upstream.Close()
	client, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	deadline := time.Now().Add(2 * time.Minute)
	if client.SetDeadline(deadline) != nil || upstream.SetDeadline(deadline) != nil {
		return
	}
	if _, err = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	// Stop both directions when either side finishes or hits its byte cap.
	done := make(chan struct{}, 2)
	relay := func(dst io.Writer, src io.Reader) {
		_, _ = io.Copy(dst, io.LimitReader(src, 32<<20))
		done <- struct{}{}
	}
	go relay(upstream, buf.Reader)
	go relay(client, upstream)
	<-done
	client.Close()
	upstream.Close()
	<-done
}

func networks(key string, private bool) []netip.Prefix {
	var networks []netip.Prefix
	for _, item := range strings.Split(os.Getenv(key), ",") {
		n, e := netip.ParsePrefix(strings.TrimSpace(item))
		if e != nil || !n.Addr().Is4() || n.Masked() != n || private && (!n.Addr().IsPrivate() || n.Bits() < 8 || n.Addr().As4()[0] == 172 && n.Bits() < 12 || n.Addr().As4()[0] == 192 && n.Bits() < 16) {
			log.Fatal("invalid or missing network policy: ", key)
		}
		networks = append(networks, n)
	}
	return networks
}
func Run() {
	p := &proxy{sources: networks("DEPLOYPOP_APP_CIDRS", true), blocked: networks("DEPLOYPOP_DENY_CIDRS", false), slots: make(chan struct{}, 128),
		resolve: (&net.Resolver{PreferGo: true, StrictErrors: true}).LookupNetIP, dial: (&net.Dialer{}).DialContext}
	s := http.Server{Addr: ":3128", Handler: p, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
	log.Fatal(s.ListenAndServe())
}
