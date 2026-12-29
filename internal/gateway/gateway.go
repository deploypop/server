// Package gateway forwards traffic only to targets selected by the control plane.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const Probe = "X-Deploypop-Probe"
const Version = "X-Deploypop-Release"
const Image = "X-Deploypop-Image"

var appID = regexp.MustCompile("^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$")

type Route struct{ IP, Release, Digest, App, Operation string }
type Lookup func(context.Context, string, string) (Route, error)

func socketClient(path string) *http.Client {
	return &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}}
}
func Socket(path string) Lookup {
	c := socketClient(path)
	return func(ctx context.Context, id, key string) (Route, error) {
		var dest Route
		req, err := http.NewRequestWithContext(ctx, "GET", "http://router/"+id, nil)
		if err != nil {
			return dest, err
		}
		req.Header.Set(Probe, key)
		res, err := c.Do(req)
		if err != nil {
			return dest, err
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return dest, errors.New("no route")
		}
		err = json.NewDecoder(res.Body).Decode(&dest)
		return dest, err
	}
}

// AppID accepts a single application label under the configured suffix.
func AppID(host, suffix string) (string, bool) {
	id, domain, _ := strings.Cut(host, ".")
	return id, domain == suffix && (appID.MatchString(id) || ValidLabel(id))
}

// Binding the pool key to the operation prevents a reused VIP inheriting
// another tenant's open connection. Resolve only on new connections.
func dialBound(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if operation, ip, ok := strings.Cut(host, ".vip-"); ok {
		if !strings.HasPrefix(operation, "dp-web-") || !appID.MatchString(strings.TrimPrefix(operation, "dp-web-")) {
			return nil, badTable
		}
		ips, e := net.DefaultResolver.LookupNetIP(ctx, "ip4", operation+".")
		if e != nil || len(ips) != 1 || ips[0].String() != ip {
			return nil, badTable
		}
		addr = net.JoinHostPort(ip, port)
	}
	return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, addr)
}

func Handler(suffix string, lookup Lookup, counter *Counter) http.Handler {
	return proxyHandler(suffix, lookup, directTransport(), counter)
}
func directTransport() *http.Transport {
	return &http.Transport{DialContext: dialBound, ResponseHeaderTimeout: 30 * time.Second, IdleConnTimeout: 20 * time.Second}
}

// Streams may have no Content-Length. Observe the copy without reading ahead,
// buffering responses, or wrapping non-HTML traffic.
type viewBody struct {
	io.ReadCloser
	nonempty bool
}

func (b *viewBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.nonempty = true
	}
	return n, err
}

func proxyHandler(suffix string, lookup Lookup, transport http.RoundTripper, counter *Counter) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := RouteKey(strings.ToLower(r.Host), suffix)
		if !ok || r.Method == "CONNECT" || r.URL.IsAbs() {
			http.NotFound(w, r)
			return
		}
		key := r.Header.Get(Probe)
		if key != "" && strings.Contains(id, ".") {
			http.NotFound(w, r)
			return
		}
		r.Header.Del(Probe)
		dest, err := lookup(r.Context(), id, key)
		ip, e := netip.ParseAddr(dest.IP)
		if err != nil || e != nil || !ip.IsPrivate() || !ip.Is4() {
			http.NotFound(w, r)
			return
		}
		host := dest.IP
		if dest.Operation != "" {
			host = "dp-web-" + dest.Operation + ".vip-" + host
		}
		target := &url.URL{Scheme: "http", Host: net.JoinHostPort(host, "8080")}
		var page *viewBody
		proxy := httputil.ReverseProxy{Transport: transport, Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			if _, ok := transport.(*volumeTransport); ok {
				pr.Out = pr.Out.WithContext(context.WithValue(pr.Out.Context(), volumeRouteKey{}, dest))
			}
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			pr.Out.Header.Del(Version)
			pr.Out.Header.Del(Image)
		}, ModifyResponse: func(res *http.Response) error {
			if counter != nil && key == "" && dest.App != "" && navigation(r, res) {
				page = &viewBody{ReadCloser: res.Body}
				res.Body = page
			}
			res.Header.Set(Version, dest.Release)
			res.Header.Set(Image, dest.Digest)
			return nil
		}}
		proxy.ServeHTTP(w, r)
		if page != nil && page.nonempty && r.Context().Err() == nil {
			counter.record(r, dest, time.Now())
		}
	})
}
