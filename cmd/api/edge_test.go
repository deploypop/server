package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/gateway"
)

func TestPrivateCertificatePermission(t *testing.T) {
	const api = "api.example.test"
	const suffix = "apps.example.test"
	const id = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const site = id + "." + suffix
	calls := 0
	lookup := func(_ context.Context, app, key string) (gateway.Route, error) {
		calls++
		if key != "" {
			t.Fatal("unexpected probe")
		}
		if app != id && app != "sunset-pace" && app != "shop.example.org" {
			return gateway.Route{}, errors.New("inactive")
		}
		return gateway.Route{Release: "live"}, nil
	}
	h, err := edgePolicy(http.NotFoundHandler(), api, suffix, lookup)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		domain string
		status int
	}{
		{api, 204}, {"shop.example.org", 204}, {"unknown.example.org", 403}, {site, 204}, {"sunset-pace." + suffix, 204}, {"not-claimed." + suffix, 403}, {"hello." + suffix, 403}, {"", 403}, {"*." + suffix, 403}, {site + ".other", 403}, {"extra." + site, 403},
		{strings.ReplaceAll(id, "a", "b") + "." + suffix, 403}, {api + "&domain=" + site, 403},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/internal/tls?domain="+tc.domain, nil))
		if w.Code != tc.status {
			t.Fatalf("%q: %d", tc.domain, w.Code)
		}
	}
	if calls != 6 {
		t.Fatal("unexpected route lookups", calls)
	}
	for _, host := range []string{"", suffix, "api." + suffix, "*.example.test", "bad/path"} {
		if _, err := edgePolicy(nil, host, suffix, lookup); err == nil {
			t.Fatalf("accepted %q", host)
		}
	}
}

func TestPilotIsolation(t *testing.T) {
	t.Setenv("DEPLOYPOP_DEV_MAIL_DIR", "")
	t.Setenv("DEPLOYPOP_SMTP_ADDR", "")
	t.Setenv("DEPLOYPOP_AUTH_KEY", strings.Repeat("ab", 32))
	t.Setenv("DEPLOYPOP_PILOT_EMAIL", "allowed@example.test")
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEPLOYPOP_PILOT_INBOX", dir)
	if _, err := authentication(nil, "0.0.0.0:80"); err == nil {
		t.Fatal("public pilot")
	}
	s, err := authentication(nil, "127.0.0.1:8080")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Start(context.Background(), auth.Start{Email: "other@example.test", RequestHash: strings.Repeat("00", 32)}, "pilot"); !errors.Is(err, auth.ErrDenied) {
		t.Fatal("unapproved email")
	}
	t.Setenv("DEPLOYPOP_DEV_MAIL_DIR", dir)
	if _, err = authentication(nil, "127.0.0.1:8080"); err == nil {
		t.Fatal("ambiguous delivery")
	}
}

func TestManagedMailFailsClosed(t *testing.T) {
	for _, name := range []string{"DEV_MAIL_DIR", "PILOT_INBOX", "PILOT_EMAIL", "SMTP_ADDR", "MAIL_LIMIT", "SES_KEY"} {
		t.Setenv("DEPLOYPOP_"+name, "")
	}
	t.Setenv("DEPLOYPOP_AUTH_KEY", strings.Repeat("ab", 32))
	t.Setenv("DEPLOYPOP_PUBLIC_API_HOST", "api.example.test")
	t.Setenv("DEPLOYPOP_SES_ID", "example")
	t.Setenv("DEPLOYPOP_MAIL_FROM", "login@example.test")
	t.Setenv("DEPLOYPOP_SES_TEMPLATE", "42")
	const addr = "127.0.0.1:8080"
	if _, err := authentication(nil, addr); err == nil {
		t.Fatal("missing key")
	}
	t.Setenv("DEPLOYPOP_SES_KEY", "synthetic")
	for _, v := range []string{"", "0", "-1", "not-a-number"} {
		t.Setenv("DEPLOYPOP_MAIL_LIMIT", v)
		if _, err := authentication(nil, addr); err == nil {
			t.Fatal("invalid limit")
		}
	}
	t.Setenv("DEPLOYPOP_MAIL_LIMIT", "5")
	if _, err := authentication(nil, addr); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEPLOYPOP_SMTP_ADDR", "smtp.example.test:465")
	if _, err := authentication(nil, addr); err == nil {
		t.Fatal("ambiguous transport")
	}
}

func TestSignupMode(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEPLOYPOP_DEV_MAIL_DIR", dir)
	for _, v := range []string{"open", "invite", "", "unknown"} {
		t.Setenv("DEPLOYPOP_SIGNUP", v)
		s, err := authentication(nil, "127.0.0.1:8080")
		if v == "unknown" {
			if err == nil {
				t.Fatal("unknown signup mode")
			}
			continue
		}
		if err != nil || s.HostedCreator("new@example.test") != (v == "open") {
			t.Fatal(v, err)
		}
	}
}
