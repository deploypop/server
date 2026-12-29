package gateway

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"
)

type observationDNS string

func (d observationDNS) LookupTXT(context.Context, string) ([]string, error) {
	if d == "timeout" {
		return nil, errors.New("temporary")
	}
	return []string{string(d)}, nil
}
func (d observationDNS) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr("192.0.2.2")}, nil
}

func TestOfflineLifetime(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)
	op, signer, _ := ed25519.GenerateKey(nil)
	const suffix = "apps.example.com"
	const id = "aa111111-1111-2222-3333-444444444444"
	const head = "bb111111-1111-2222-3333-444444444444"
	const shop = "shop.example.org"
	now := time.Now().UTC()
	path := privateCacheDir(t) + "/table"
	input := path + ".input"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func(g int64, apps ...string) []byte {
		b, err := (Blocklist{suffix, g, append([]string{}, apps...)}).Signed(signer)
		must(err)
		must(os.WriteFile(input, b, 0600))
		return b
	}
	first := write(1)
	open := func() *Cache {
		cache, err := OpenCache(suffix, path, pub)
		must(err)
		must(cache.EnablePolicy(op, input))
		return cache
	}
	c := open()
	b := Binding{Route: Route{IP: "10.0.0.2", Digest: "sha256:" + strings.Repeat("a", 64), App: id, Release: id, Operation: id}, Durable: true}
	domain := b
	domain.Domain = &Ownership{"proof", "192.0.2.2", now.Add(24 * time.Hour)}
	trial := b
	trial.Durable = false
	trial.App = ""
	trial.Owner = id
	trial.Until = now.Add(10 * time.Second)
	trial.Release = head
	view := Table{Suffix: suffix, Revision: 1, Head: head, Issued: now, Routes: map[string][]Binding{id: {trial, b}, "store": {b}, shop: {domain}}}
	original, err := view.Signed(key)
	must(err)
	must(c.Install(original, now))
	must(c.refreshDomains(t.Context(), observationDNS("proof"), now))
	permitted := func(name string, want bool) {
		t.Helper()
		r := httptest.NewRequest("GET", "/internal/tls?domain="+name, nil)
		w := httptest.NewRecorder()
		c.CertificatePolicy("api.example.com").ServeHTTP(w, r)
		if (w.Code == 204) != want {
			t.Fatalf("%s got %d", name, w.Code)
		}
	}
	for _, days := range []int{30, 90, 365} {
		c = open()
		later := now.AddDate(0, 0, days)
		must(c.refreshDomains(t.Context(), observationDNS("timeout"), later))
		for _, name := range []string{id, "store", shop} {
			dest, err := c.at(name, later)
			must(err)
			if dest.Release != id {
				t.Fatal("trial survived")
			}
		}
		permitted("store."+suffix, true)
		permitted(shop, true)
		permitted("unknown."+suffix, false)
		t.Logf("day %d reboot, normal and custom names verified", days)
	}
	must(c.refreshDomains(t.Context(), observationDNS("changed"), now.AddDate(0, 0, 366)))
	c = open()
	permitted(shop, false)
	permitted("store."+suffix, true)
	must(c.refreshDomains(t.Context(), observationDNS("proof"), now.AddDate(0, 0, 367)))
	permitted(shop, true)
	deny := write(2, id)
	must(c.applyPolicy(deny, false))
	must(os.WriteFile(input, first, 0600))
	c = open()
	permitted(shop, false)
	permitted("store."+suffix, false)
	if _, e := c.at(id, now); e == nil {
		t.Fatal("banned trial served")
	}
	if c.applyPolicy(first, false) == nil {
		t.Fatal("ban cleared by old list")
	}
	foreign, _ := (Blocklist{suffix, 3, []string{}}).Signed(key)
	if c.applyPolicy(foreign, false) == nil {
		t.Fatal("publisher overrode ban")
	}
	must(c.applyPolicy(write(3), false))
	c = open()
	permitted(shop, true)
	view.Revision = 99999
	view.Head = id
	view.Routes = map[string][]Binding{}
	fork, _ := view.Signed(key)
	if c.Install(fork, now) == nil {
		t.Fatal("restored DB bypassed lineage")
	}
	permitted(shop, true)
	view.Base = head
	valid, _ := view.Signed(key)
	if c.Install(valid, now.Add(10*time.Minute)) == nil {
		t.Fatal("stale update")
	}
	must(c.Install(valid, now))
	c = open()
	if c.Install(original, now) == nil {
		t.Fatal("replayed before deletion")
	}
	permitted(shop, false)
	permitted("store."+suffix, false)
}
