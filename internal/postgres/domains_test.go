//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"github.com/deploypop/server/internal/httpapi"
	"github.com/deploypop/server/internal/publish"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

const customHost = "shop.example.org"

type fakeRecords struct {
	txt string
	ips []netip.Addr
	err error
}

func (f *fakeRecords) LookupTXT(_ context.Context, h string) ([]string, error) {
	if h != "_deploypop."+customHost+"." {
		panic(h)
	}
	return []string{f.txt}, f.err
}
func (f *fakeRecords) LookupNetIP(_ context.Context, network, h string) ([]netip.Addr, error) {
	if network != "ip" || h != customHost+"." {
		panic(h)
	}
	return f.ips, nil
}
func testDomains(t *testing.T, db *Store, s *publish.Service, token, app string) {
	ctx := t.Context()
	ip := netip.MustParseAddr("192.0.2.1")
	dns := &fakeRecords{}
	s.Domains = &publish.DomainConfig{IP: ip, Suffix: "apps.deploypop.com", API: "api.deploypop.com", DNS: dns}
	call := func(action, h, key, auth string, status int) publish.Domain {
		t.Helper()
		method := "POST"
		if action == "" {
			method = "GET"
		}
		b, _ := json.Marshal(publish.DomainChange{Action: action, Host: h, Challenge: key})
		r := httptest.NewRequest(method, "/v1/apps/"+app+"/domain", strings.NewReader(string(b)))
		r.Header.Set("Content-Type", "application/json")
		if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
		w := httptest.NewRecorder()
		httpapi.Handler(db, nil, s).ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: %d, want %d, body %s", action, w.Code, status, w.Body.String())
		}
		var d publish.Domain
		if w.Code == 200 && json.Unmarshal(w.Body.Bytes(), &d) != nil {
			t.Fatal("invalid body")
		}
		return d
	}
	route := func(want int) {
		t.Helper()
		w := httptest.NewRecorder()
		s.Routes().ServeHTTP(w, httptest.NewRequest("GET", "/"+customHost, nil))
		if w.Code != want || want == 200 && !strings.Contains(w.Body.String(), app) {
			t.Fatalf("custom route %d want %d", w.Code, want)
		}
	}
	call("add", customHost, "", "", 401)
	call("add", "hello.apps.deploypop.com", "", token, 400)
	d := call("add", "SHOP.example.org.", "", token, 200)
	if d.Host != customHost || d.Challenge == "" || d.Active || d.Address != ip.String() || d.Target != app+".apps.deploypop.com" {
		t.Fatal("challenge")
	}
	if d != call("add", customHost, "", token, 200) {
		t.Fatal("retry rotated challenge")
	}
	call("add", "other.example.org", "", token, 409)
	route(404)
	verify := func(want string) {
		t.Helper()
		res := call("verify", customHost, d.Challenge, token, 200)
		if res.Problem != want || res.Active != (want == "") {
			t.Fatalf("bad check %s active=%v", res.Problem, res.Active)
		}
	}
	verify("txt")
	dns.txt = d.Challenge
	dns.ips = []netip.Addr{ip, netip.MustParseAddr("::1")}
	verify("address")
	route(404)
	dns.ips = []netip.Addr{ip}
	// A live owner excludes even a second valid challenge until expiry.
	other, err := s.Create(ctx, token, "custom-domain-other-app", publish.Create{Name: "pending"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.pool.Exec(ctx, "INSERT INTO custom_domains(app_id,hostname,challenge,valid_until) VALUES($1,$2,'other',now()+interval '1 hour')", other.ID, customHost); err != nil {
		t.Fatal(err)
	}
	call("verify", customHost, d.Challenge, token, 409)
	if _, err := db.pool.Exec(ctx, "UPDATE custom_domains SET valid_until=now() WHERE app_id=$1", other.ID); err != nil {
		t.Fatal(err)
	}
	verify("")
	route(200)
	call("remove", customHost, "stale", token, 409)
	route(200)
	recheck := func() {
		if _, err := db.pool.Exec(ctx, "UPDATE custom_domains SET next_check=now() WHERE app_id=$1", app); err != nil {
			t.Fatal(err)
		}
		if found, err := s.RecheckDomain(ctx); err != nil || !found {
			t.Fatal("recheck", err)
		}
	}
	dns.err = context.DeadlineExceeded
	recheck()
	route(200)
	dns.err = nil
	dns.txt = "removed"
	recheck()
	route(404)
	dns.txt = d.Challenge
	verify("")
	if _, err := db.pool.Exec(ctx, "UPDATE custom_domains SET valid_until=now() WHERE app_id=$1", app); err != nil {
		t.Fatal(err)
	}
	route(404)
	verify("")
	call("remove", customHost, d.Challenge, token, 200)
	route(404)
	old := d.Challenge
	d = call("add", customHost, "", token, 200)
	call("verify", customHost, old, token, 409)
	verify("txt")
	dns.txt = d.Challenge
	verify("")
	t.Log("custom domain ownership, dual-stack mismatch, timeout, expiry, removal and stale checks OK")
}
