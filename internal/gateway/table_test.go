package gateway

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func privateCacheDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestDurableRoutes(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)
	path := privateCacheDir(t) + "/routes"
	const suffix = "apps.example.com"
	const app = "aaaaaaaa-1111-2222-3333-444444444444"
	const candidate = "cccccccc-1111-2222-3333-444444444444"
	now := time.Now().UTC()
	old := Binding{Route: Route{IP: "10.0.0.2", Digest: "sha256:" + strings.Repeat("0", 64), App: app, Release: app, Operation: app}, Until: now.Add(Freshness)}
	trial := old
	trial.App = ""
	trial.Release = candidate
	trial.Until = now.Add(time.Second)
	domain := old
	domain.Until = now.Add(2 * time.Second)
	table := Table{Suffix: suffix, Revision: 1, Issued: now, Routes: map[string][]Binding{app: {trial, old}, "shop.example.org": {domain}}}
	data, _ := table.Signed(key)
	open := func() *Cache {
		c, e := OpenCache(suffix, path, pub)
		if e != nil {
			t.Fatal(e)
		}
		return c
	}
	c := open()
	if err := c.Install(data, now); err != nil {
		t.Fatal(err)
	}
	c = open()
	for _, tc := range []struct {
		name    string
		elapsed time.Duration
		want    string
	}{
		{app, 0, candidate}, {app, time.Second, app}, {app, Freshness, ""}, {"shop.example.org", 0, app}, {"shop.example.org", 2 * time.Second, ""},
	} {
		r, e := c.at(tc.name, now.Add(tc.elapsed))
		if r.Release != tc.want || (e == nil) != (tc.want != "") {
			t.Fatal(tc, e)
		}
	}
	lookup := c.Lookup(func(_ context.Context, _ string, _ string) (Route, error) {
		t.Fatal("normal request hit API")
		return Route{}, errors.New("offline")
	})
	if _, err := lookup(t.Context(), app, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := lookup(t.Context(), "missing", ""); err == nil {
		t.Fatal("unknown site")
	}
	table.Revision++
	table.Routes = map[string][]Binding{}
	empty, _ := table.Signed(key)
	if e := c.Install(empty, now); e != nil {
		t.Fatal(e)
	}
	c = open()
	if e := c.Install(data, now); e == nil {
		t.Fatal("replayed after withdrawal")
	}
	if _, err := c.at(app, now); err == nil {
		t.Fatal("revoked app returned")
	}
	table.Revision++
	old.IP = "8.8.8.8"
	table.Routes[app] = []Binding{old}
	invalid, _ := table.Signed(key)
	if c.Install(invalid, now) == nil {
		t.Fatal("external target")
	}
	delete(table.Routes, app)
	_, foreign, _ := ed25519.GenerateKey(nil)
	bad, _ := table.Signed(foreign)
	if c.Install(bad, now) == nil {
		t.Fatal("wrong authority")
	}
	if e := os.WriteFile(path, []byte("truncated"), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e := OpenCache(suffix, path, pub); e == nil {
		t.Fatal("lost revision")
	}
}

func TestUpstreamFailureNeverReplacesCache(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)
	c, err := OpenCache("apps.example.com", privateCacheDir(t)+"/routes", pub)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	data, _ := (Table{Suffix: "apps.example.com", Revision: 5, Issued: now, Routes: map[string][]Binding{}}).Signed(key)
	if err = c.Install(data, now); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer srv.Close()
	if err = c.pull(t.Context(), &http.Client{Transport: localServer{srv}}); err == nil || c.current.Load().Revision != 5 {
		t.Fatal("failed refresh applied")
	}
}

type localServer struct{ srv *httptest.Server }

func (s localServer) RoundTrip(r *http.Request) (*http.Response, error) {
	return s.srv.Client().Get(s.srv.URL + r.URL.Path)
}
