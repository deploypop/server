package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBrowserViews(t *testing.T) {
	const app = "00000000-0000-0000-0000-000000000001"
	c := NewCounter()
	content := "text/html; charset=utf-8"
	code := 200
	dest := Route{App: app, IP: "10.0.0.5", Release: "verified"}
	h := proxyHandler("apps.invalid", func(context.Context, string, string) (Route, error) { return dest, nil }, roundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{Header: http.Header{"Content-Type": {content}}, StatusCode: code, ContentLength: 4, Body: io.NopCloser(strings.NewReader("page"))}, nil
	}), c)
	visit := func(host string, extra ...string) {
		r := httptest.NewRequest("GET", "/a?q=private", nil)
		r.Host = host + ".apps.invalid"
		r.Header.Set("Sec-Fetch-Dest", "document")
		r.Header.Set("Sec-Fetch-Mode", "navigate")
		r.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh)")
		r.Header.Set("X-Forwarded-For", "192.0.2.7")
		if len(extra) > 0 {
			r.Header.Set(extra[0], extra[1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != code || w.Body.String() != "page" {
			t.Fatal("stats interfered with proxy")
		}
	}
	visit(app)
	visit("forest-radio")
	visit(app, "User-Agent", "Mozilla/5.0 (iPhone)")
	if len(c.queue) != 3 {
		t.Fatal("missing visits")
	}
	a, b, m := <-c.queue, <-c.queue, <-c.queue
	if a != b || a.Device != "desktop" || m.Device != "mobile" || a.App != app {
		t.Fatal("alias or device")
	}
	visit(app, Probe, "probe")
	visit(app, "Sec-Fetch-Dest", "image")
	visit(app, "Sec-Fetch-Mode", "cors")
	visit(app, "Sec-Purpose", "prefetch")
	visit(app, "User-Agent", "Googlebot")
	visit(app, "User-Agent", "HeadlessChrome")
	visit(app, "User-Agent", "node") // no navigation headers on actual fetch
	content = "text/css"
	visit(app)
	content = "text/html"
	code = 404
	visit(app)
	code = 200
	dest.App = ""
	visit(app)
	if len(c.queue) != 0 {
		t.Fatal("counted non-page traffic", len(c.queue))
	}
	dest.App = app
	c.queue = make(chan View, 1)
	visit(app)
	visit(app)
	if c.dropped.Load() != 1 {
		t.Fatal("unbounded queue")
	}
}
func TestChunkedHTMLViews(t *testing.T) {
	c := NewCounter()
	dest := Route{App: "app", Release: "release", IP: "10.0.0.5"}
	for _, body := range []string{"", "<p>content</p>"} {
		h := proxyHandler("apps.invalid", func(context.Context, string, string) (Route, error) { return dest, nil }, roundTrip(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/html"}}, ContentLength: -1, Body: io.NopCloser(strings.NewReader(body))}, nil
		}), c)
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = "forest-radio.apps.invalid"
		req.Header.Set("Sec-Fetch-Dest", "document")
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh)")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 200 || w.Body.String() != body || (len(c.queue) == 1) != (body != "") {
			t.Fatal("unexpected response or count", w.Code, len(c.queue))
		}
	}
}

func TestPrivateDelivery(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "dp-views-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	path := filepath.Join(root, "sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	received := make(chan []byte, 2)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/views" {
			t.Error("unexpected path")
		}
		body, _ := io.ReadAll(r.Body)
		received <- body
		w.WriteHeader(204)
	})}
	go server.Serve(ln)
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	c := NewCounter()
	req := httptest.NewRequest("GET", "/personal", nil)
	req.Header.Set("User-Agent", "Android/Example")
	req.Header.Set("X-Forwarded-For", "192.0.2.55")
	now := time.Date(2026, 12, 26, 15, 59, 59, 0, time.UTC)
	for _, tm := range []time.Time{now, now.Add(time.Second)} {
		c.record(req, Route{App: "example"}, tm)
	}
	for range MaxViews - 1 {
		c.record(req, Route{App: "example"}, now)
	}
	cancel()
	c.Run(ctx, path)
	select {
	case b := <-received:
		for _, s := range []string{"192.0.2", "Android", "personal"} {
			if bytes.Contains(b, []byte(s)) {
				t.Fatal("private data")
			}
		}
		var events []View
		if json.Unmarshal(b, &events) != nil || len(events) != MaxViews || events[0].Day != "2026-12-26" || events[1].Day != "2026-12-27" {
			t.Fatal("invalid daily batch")
		}
	default:
		t.Fatal("missing batch")
	}
	select {
	case b := <-received:
		var tail []View
		if json.Unmarshal(b, &tail) != nil || len(tail) != 1 {
			t.Fatal("invalid final batch")
		}
	default:
		t.Fatal("lost final batch")
	}
}
