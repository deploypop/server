package gateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type volumeRoundTrip func(*http.Request) (*http.Response, error)

func (f volumeRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestVolumeRouteCannotFallBack(t *testing.T) {
	const app = "11111111-1111-1111-1111-111111111111"
	const op = "22222222-2222-2222-2222-222222222222"
	dest := Route{IP: "10.12.0.1", App: app, Operation: op, Release: app, Digest: "sha256:" + strings.Repeat("a", 64)}
	var legacy, protected atomic.Int32
	v := &volumeTransport{
		fallback: volumeRoundTrip(func(*http.Request) (*http.Response, error) { legacy.Add(1); return nil, badTable }),
		bindings: map[string]Route{app: dest},
		targets:  map[string]*http.Transport{op: {DialContext: func(context.Context, string, string) (net.Conn, error) { protected.Add(1); return nil, badTable }}},
	}
	for i := range 6 {
		route := dest
		switch i {
		case 1:
			route.Release = op
		case 2:
			route.IP = "10.12.0.2"
		case 3:
			route.Digest = "sha256:" + strings.Repeat("b", 64)
		case 4:
			route.Operation = app
		case 5:
			route.App = op
		}
		handler := proxyHandler("apps.invalid", func(context.Context, string, string) (Route, error) { return route, nil }, v, nil)
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/", nil)
		req.Host = app + ".apps.invalid"
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusBadGateway {
			t.Fatal(w.Code)
		}
	}
	if protected.Load() != 1 || legacy.Load() != 0 {
		t.Fatal("unexpected dial or request replay")
	}
}

func TestVolumeDialRacesOnlyAuthenticatedPeers(t *testing.T) {
	var requests atomic.Int32
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests.Add(1) }))
	defer backend.Close()
	roots := x509.NewCertPool()
	roots.AddCert(backend.Certificate())
	deadline, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	conf := &tls.Config{RootCAs: roots, ServerName: "example.com", MinVersion: tls.VersionTLS13}
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	c, err := connectVolume(deadline, []string{silent.Addr().String(), backend.Listener.Addr().String()}, conf)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	bad := conf.Clone()
	bad.ServerName = "unrelated.invalid"
	if c, err = connectVolume(deadline, []string{backend.Listener.Addr().String()}, bad); err == nil {
		c.Close()
		t.Fatal("wrong server accepted")
	}
	if requests.Load() != 0 {
		t.Fatal("HTTP sent during discovery")
	}
}

func TestInvalidVolumeInventoryRejected(t *testing.T) {
	file := filepath.Join(t.TempDir(), "inventory")
	for _, addresses := range [][]string{nil, {"127.0.0.1:9000"}, {"192.168.1.2:22"}, {"10.0.0.2:8000", "10.0.0.2:8000"}, {"10.0.0.2:9000"}} {
		const id = "11111111-1111-1111-1111-111111111111"
		raw, _ := json.Marshal([]volumeEndpoint{{Route: Route{IP: "10.12.0.1", App: id, Operation: id, Release: id, Digest: "sha256:" + strings.Repeat("a", 64)}, Addresses: addresses}})
		if err := os.WriteFile(file, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := VolumeHandler("apps.invalid", nil, nil, file); err == nil {
			t.Fatal("bad inventory or missing credentials accepted")
		}
	}
}
