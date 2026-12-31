package egress

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testProxy() *proxy {
	return &proxy{sources: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}, blocked: []netip.Prefix{netip.MustParsePrefix("8.8.8.8/32")}, slots: make(chan struct{}, 4)}
}
func TestPolicy(t *testing.T) {
	p := testProxy()
	p.resolve = func(context.Context, string, string) ([]netip.Addr, error) {
		t.Fatal("unexpected lookup")
		return nil, denied
	}
	for _, a := range []string{"localhost:443", "10.0.0.1:443", "[::1]:443", "host.test:80", "meta.internal:443", "api.deploypop.com:443", "a.invalid.:443", "host.test:444"} {
		if _, e := p.target(t.Context(), a); e == nil {
			t.Fatal(a)
		}
	}
	for _, ip := range []string{"127.1.1.1", "10.1.2.3", "172.19.2.4", "192.168.2.3", "169.254.169.254", "100.100.100.200", "168.63.129.16", "8.8.8.8", "::ffff:127.0.0.1", "::1", "0.0.0.0", "224.0.0.1", "192.0.2.1", "198.18.0.1"} {
		p.resolve = func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr(ip)}, nil
		}
		if _, e := p.target(t.Context(), "api.example.org:443"); e == nil {
			t.Fatal(ip)
		}
	}
	for _, method := range []string{"GET", "CONNECT"} {
		r := httptest.NewRequest(method, "https://example.org/", nil)
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatal("unapproved source")
		}
	}
}
func TestHTTPS(t *testing.T) {
	// Use the standard library's test certificate for example.com.
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://private.example.com/", 302)
			return
		}
		if r.Header.Get("Authorization") != "Bearer dummy-value" {
			w.WriteHeader(401)
			return
		}
		io.WriteString(w, "42")
	}))
	defer api.Close()
	p := testProxy()
	p.resolve = func(_ context.Context, network, name string) ([]netip.Addr, error) {
		if network == "ip4" && name == "example.com." {
			return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("10.0.0.2")}, nil
	}
	p.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "1.1.1.1:443" {
			t.Error("address was not pinned")
			return nil, denied
		}
		return (&net.Dialer{}).DialContext(ctx, network, api.Listener.Addr().String())
	}
	relay := httptest.NewServer(p)
	defer relay.Close()
	u, _ := url.Parse(relay.URL)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(u), TLSClientConfig: &tls.Config{RootCAs: api.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}}}
	defer client.CloseIdleConnections()
	req, _ := http.NewRequest("GET", "https://example.com/", nil)
	req.Header.Set("Authorization", "Bearer dummy-value")
	res, e := client.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	data, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(data) != "42" {
		t.Fatal("data unavailable")
	}
	if _, e = client.Get("https://example.com/redirect"); e == nil {
		t.Fatal("unexpected private redirect")
	}
}

func TestLivePublicHTTPS(t *testing.T) {
	if os.Getenv("DEPLOYPOP_TEST_PUBLIC") != "1" {
		t.Skip("optional read-only public connectivity check")
	}
	p := testProxy()
	p.resolve = net.DefaultResolver.LookupNetIP
	var hits atomic.Int32
	p.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		hits.Add(1)
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	relay := httptest.NewServer(p)
	defer relay.Close()
	u, _ := url.Parse(relay.URL)
	client := &http.Client{Timeout: 12 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(u)}}
	defer client.CloseIdleConnections()
	res, e := client.Get("https://example.com/")
	if e != nil {
		t.Error(e)
	} else {
		res.Body.Close()
		if hits.Load() != 1 || res.StatusCode != 200 {
			t.Fatal("Go did not reach endpoint through proxy")
		}
		t.Log("Go", res.Status)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "-e", `fetch('https://example.com/').then(r=>console.log(r.status)).catch(()=>process.exit(1))`)
	cmd.Env = []string{"HTTPS_PROXY=" + relay.URL, "NODE_USE_ENV_PROXY=1"}
	out, e := cmd.CombinedOutput()
	if e != nil {
		t.Error(e)
	} else {
		if hits.Load() != 2 || !strings.HasSuffix(strings.TrimSpace(string(out)), "200") {
			t.Fatal("Node did not reach endpoint through proxy")
		}
		t.Log("Node", strings.TrimSpace(string(out)))
	}
}
