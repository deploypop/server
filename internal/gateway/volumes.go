package gateway

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"time"
)

// Operator-owned inventory. A signed route must still authorize the exact
// application, release, operation, image and original VIP on every request.
type volumeEndpoint struct {
	Route
	Addresses            []string
	CA, Certificate, Key string
}
type volumeRouteKey struct{}
type volumeTransport struct {
	fallback http.RoundTripper
	bindings map[string]Route
	targets  map[string]*http.Transport
}

func (v *volumeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	dest, ok := r.Context().Value(volumeRouteKey{}).(Route)
	if !ok {
		return nil, badTable
	}
	target, protected := v.targets[dest.Operation]
	binding, bound := v.bindings[dest.App]
	if !protected && !bound {
		return v.fallback.RoundTrip(r)
	}
	if !protected || !bound || binding != dest {
		return nil, badTable
	}
	return target.RoundTrip(r)
}

// Race authenticated connections only. No HTTP bytes are sent to a loser,
// and a request with an unknown commit outcome is never replayed here.
func connectVolume(ctx context.Context, addresses []string, config *tls.Config) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	replies := make(chan net.Conn)
	for _, addr := range addresses {
		go func() {
			c, err := (&tls.Dialer{Config: config}).DialContext(ctx, "tcp", addr)
			if err != nil {
				c = nil
			}
			select {
			case replies <- c:
			case <-ctx.Done():
				if c != nil {
					c.Close()
				}
			}
		}()
	}
	for range addresses {
		select {
		case c := <-replies:
			if c != nil {
				return c, nil
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, errors.New("volume offline")
}

func VolumeHandler(suffix string, lookup Lookup, counter *Counter, file string) (http.Handler, error) {
	st, err := os.Lstat(file)
	if err != nil || !filepath.IsAbs(file) || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > maxTable {
		return nil, badTable
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, badTable
	}
	var entries []volumeEndpoint
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&entries) != nil || dec.Decode(new(any)) != io.EOF || len(entries) == 0 {
		return nil, badTable
	}
	v := &volumeTransport{fallback: directTransport(), bindings: map[string]Route{}, targets: map[string]*http.Transport{}}
	for _, e := range entries {
		ip, err := netip.ParseAddr(e.IP)
		if err != nil || !ip.Is4() || !ip.IsPrivate() || !appID.MatchString(e.Operation) || !appID.MatchString(e.App) || !appID.MatchString(e.Release) || !digestPattern.MatchString(e.Digest) || len(e.Addresses) == 0 || v.targets[e.Operation] != nil || v.bindings[e.App].App != "" {
			return nil, badTable
		}
		seen := map[string]bool{}
		for _, a := range e.Addresses {
			addr, err := netip.ParseAddrPort(a)
			if err != nil || !addr.Addr().Is4() || !addr.Addr().IsPrivate() || addr.Port() < 1024 || seen[a] {
				return nil, badTable
			}
			seen[a] = true
		}
		roots := x509.NewCertPool()
		pair, err := tls.X509KeyPair([]byte(e.Certificate), []byte(e.Key))
		if err != nil || !roots.AppendCertsFromPEM([]byte(e.CA)) {
			return nil, badTable
		}
		conf := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: "dp-web-" + e.Operation + ".internal", RootCAs: roots, Certificates: []tls.Certificate{pair}}
		v.bindings[e.App] = e.Route
		v.targets[e.Operation] = &http.Transport{DisableKeepAlives: true, ResponseHeaderTimeout: 30 * time.Second, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return connectVolume(ctx, e.Addresses, conf) }}
	}
	return proxyHandler(suffix, lookup, v, counter), nil
}
