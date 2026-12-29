package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProxyBindsEvidenceToRoute(t *testing.T) {
	const id = "00000000-0000-0000-0000-000000000001"
	const host = id + ".apps.invalid"
	lookups, hits := 0, 0
	address := "10.0.0.5"
	h := proxyHandler("apps.invalid", func(_ context.Context, app, key string) (Route, error) {
		lookups++
		if app != id || key != "probe" {
			t.Fatal("unexpected lookup")
		}
		return Route{IP: address, Release: "expected", Digest: "digest"}, nil
	}, roundTrip(func(r *http.Request) (*http.Response, error) {
		hits++
		if r.Host != host || r.URL.Host != address+":8080" || r.URL.RequestURI() != "/quote?n=12" {
			t.Fatal("wrong upstream")
		}
		for _, k := range []string{Probe, Version, Image} {
			if r.Header.Get(k) != "" {
				t.Fatal("forwarded reserved header", k)
			}
		}
		header := make(http.Header)
		header.Add(Version, "spoof")
		header.Add(Image, "spoof")
		return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader("quote"))}, nil
	}), nil)
	request := func(name string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/quote?n=12", nil)
		r.Host = name
		r.Header.Set(Probe, "probe")
		r.Header.Set(Version, "spoof")
		r.Header.Set(Image, "spoof")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if request(host+".invalid").Code != 404 || lookups != 0 {
		t.Fatal("accepted foreign hostname")
	}
	w := request(host)
	if w.Code != 200 || w.Header().Get(Version) != "expected" || w.Header().Get(Image) != "digest" || w.Body.String() != "quote" {
		t.Fatal("incorrect evidence")
	}
	address = "127.0.0.1"
	if request(host).Code != 404 || hits != 1 {
		t.Fatal("accepted loopback destination")
	}
}
