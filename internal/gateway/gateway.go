// Package gateway forwards traffic only to targets selected by the control plane.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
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

type Route struct{ IP, Release, Digest string }
type Lookup func(context.Context, string, string) (Route, error)

func Socket(path string) Lookup {
	c := http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}}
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
	return id, domain == suffix && appID.MatchString(id)
}

func Handler(suffix string, lookup Lookup) http.Handler {
	transport := &http.Transport{DialContext: (&net.Dialer{Timeout: 2 * time.Second}).DialContext, ResponseHeaderTimeout: 30 * time.Second, IdleConnTimeout: 20 * time.Second}
	return proxyHandler(suffix, lookup, transport)
}

func proxyHandler(suffix string, lookup Lookup, transport http.RoundTripper) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := AppID(strings.ToLower(r.Host), suffix)
		if !ok || r.Method == "CONNECT" || r.URL.IsAbs() {
			http.NotFound(w, r)
			return
		}
		key := r.Header.Get(Probe)
		r.Header.Del(Probe)
		dest, err := lookup(r.Context(), id, key)
		ip, e := netip.ParseAddr(dest.IP)
		if err != nil || e != nil || !ip.IsPrivate() || !ip.Is4() {
			http.NotFound(w, r)
			return
		}
		target := &url.URL{Scheme: "http", Host: net.JoinHostPort(dest.IP, "8080")}
		proxy := httputil.ReverseProxy{Transport: transport, Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			pr.Out.Header.Del(Version)
			pr.Out.Header.Del(Image)
		}, ModifyResponse: func(res *http.Response) error {
			res.Header.Set(Version, dest.Release)
			res.Header.Set(Image, dest.Digest)
			return nil
		}}
		proxy.ServeHTTP(w, r)
	})
}
