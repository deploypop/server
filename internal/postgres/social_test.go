//go:build integration

package postgres

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/deploypop/server/internal/auth"
)

type providerFixture struct{ profile string }

func (p *providerFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	b := p.profile
	if r.URL.Host == "api.github.com" && r.URL.Path == "/user" {
		b = `{"id":42}`
	}
	if r.Method == "POST" {
		b = `{"access_token":"test"}`
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(b))}, nil
}

func socialTests(t *testing.T, db *Store) {
	ctx := t.Context()
	box := &testInbox{}
	service, err := auth.NewSignup(db, [32]byte{}, box, 100000, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"DEPLOYPOP_OAUTH_ORIGIN": "https://site.invalid", "DEPLOYPOP_GOOGLE_CLIENT_ID": "client", "DEPLOYPOP_GOOGLE_CLIENT_SECRET": "test", "DEPLOYPOP_WECHAT_CLIENT_ID": "client", "DEPLOYPOP_WECHAT_CLIENT_SECRET": "test"}
	env["DEPLOYPOP_GITHUB_CLIENT_ID"] = "client"
	env["DEPLOYPOP_GITHUB_CLIENT_SECRET"] = "test"
	if err = service.ConfigureOAuth(func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
	p := &providerFixture{}
	orig := http.DefaultTransport
	http.DefaultTransport = p
	defer func() { http.DefaultTransport = orig }()
	ex := func(provider string) (auth.SocialResult, error) {
		return service.Exchange(ctx, auth.Exchange{Provider: provider, Code: "test", Verifier: strings.Repeat("z", 64)}, "local")
	}
	p.profile = `{"sub":"alice","email":"social@gmail.com","email_verified":true}`
	a, err := ex("google")
	if err != nil || a.Session == nil || a.Session.AppQuota == nil {
		t.Fatal("first login", err)
	}
	p.profile = `{"sub":"other","email":"social@gmail.com","email_verified":true}`
	other, err := ex("google")
	if err != nil || other.Ticket == "" || other.Session != nil {
		t.Fatal("auto-linked duplicate email")
	}
	p.profile = `{"access_token":"wx","openid":"x"}`
	wx, err := ex("wechat")
	if err != nil || wx.Ticket == "" || wx.Session != nil {
		t.Fatal("missing binding prompt", err)
	}
	verify := func(link, email string) (auth.Login, error) {
		proof := make([]byte, 32)
		h := sha256.Sum256(proof)
		c, err := service.Start(ctx, auth.Start{Email: email, RequestHash: hex.EncodeToString(h[:])}, "local")
		if err != nil {
			t.Fatal(err)
		}
		return service.Login(ctx, auth.Verify{ID: c.ID, Code: box.code, Proof: hex.EncodeToString(proof), Device: "test", LinkTicket: link}, "local")
	}
	// Start with an email-only account. No second mail, workspace or quota.
	for _, tc := range []struct{ email, profile string }{
		{"returning@gmail.com", `{"sub":"gmail","email":"returning@gmail.com","email_verified":true}`},
		{"staff@example.test", `{"sub":"workspace","email":"staff@example.test","email_verified":true,"hd":"example.test"}`},
	} {
		original, err := verify("", tc.email)
		if err != nil {
			t.Fatal(err)
		}
		p.profile = tc.profile
		box.code = ""
		for range 2 {
			result, err := ex("google")
			if err != nil || result.Ticket != "" || result.Session == nil || result.Session.Token == "" || box.code != "" ||
				result.Session.UserID != original.UserID || result.Session.WorkspaceID != original.WorkspaceID ||
				result.Session.AppQuota == nil || *result.Session.AppQuota != *original.AppQuota {
				t.Fatal("Google sign-in did not reuse the email account", err)
			}
		}
		if _, err = auth.Invite(ctx, db, "revoke", tc.email); err != nil {
			t.Fatal(err)
		}
		if _, err = ex("google"); !errors.Is(err, auth.ErrDenied) {
			t.Fatal("revoked Google user", err)
		}
	}
	prior, err := verify("", "protected@gmail.com")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		provider, profile string
		link              bool
	}{
		{"google", `{"sub":"unverified","email":"protected@gmail.com","email_verified":false}`, false},
		{"google", `{"sub":"external","email":"outside@example.test","email_verified":true}`, false},
		{"google", `{"sub":"manual","email":"protected@gmail.com","email_verified":true}`, true},
		{"github", `[{"email":"protected@gmail.com","verified":true,"primary":true}]`, false},
	} {
		p.profile = tc.profile
		result, err := service.Exchange(ctx, auth.Exchange{Provider: tc.provider, Code: "test", Verifier: strings.Repeat("z", 64), Link: tc.link}, "local")
		if err != nil || result.Session != nil || result.Ticket == "" {
			t.Fatal("verification required", tc.provider, err)
		}
	}
	if _, err = db.pool.Exec(ctx, "UPDATE workspace_members SET status='disabled' WHERE user_id=$1", prior.UserID); err != nil {
		t.Fatal(err)
	}
	p.profile = `{"sub":"blocked","email":"protected@gmail.com","email_verified":true}`
	if _, err = ex("google"); !errors.Is(err, auth.ErrDenied) {
		t.Fatal("disabled member linked", err)
	}
	var bindings int
	if err = db.pool.QueryRow(ctx, "SELECT count(*) FROM login_identities WHERE user_id=$1", prior.UserID).Scan(&bindings); err != nil || bindings != 0 {
		t.Fatal("unexpected binding", err)
	}
	linked, err := verify(wx.Ticket, a.Session.Email)
	if err != nil || linked.WorkspaceID != a.Session.WorkspaceID {
		t.Fatal("lost workspace", err)
	}
	if _, err = verify(wx.Ticket, "else@example.test"); !errors.Is(err, auth.ErrDenied) {
		t.Fatal("ticket replay")
	}
	if _, err = verify(other.Ticket, a.Session.Email); !errors.Is(err, auth.ErrDenied) {
		t.Fatal("replaced another identity")
	}
	p.profile = `{"access_token":"wx","openid":"expired"}`
	expired, err := ex("wechat")
	if err != nil || expired.Ticket == "" {
		t.Fatal("missing temporary ticket")
	}
	if _, err = db.pool.Exec(ctx, "UPDATE login_links SET expires_at=now() WHERE subject='expired'"); err != nil {
		t.Fatal(err)
	}
	if _, err = verify(expired.Ticket, "late@example.test"); !errors.Is(err, auth.ErrDenied) {
		t.Fatal("expired binding")
	}
	var count int
	if err = db.pool.QueryRow(ctx, "SELECT count(*) FROM users WHERE email_key IN ('late@example.test','else@example.test')").Scan(&count); err != nil || count != 0 {
		t.Fatal("binding failure did not roll back account")
	}
	p.profile = `{"access_token":"wx","openid":"x"}`
	again, err := ex("wechat")
	if err != nil || again.Session == nil || again.Session.UserID != a.Session.UserID {
		t.Fatal("repeat login", err)
	}
	p.profile = `{"sub":"alice","email":"changed@gmail.com","email_verified":true}`
	renamed, err := ex("google")
	if err != nil || renamed.Session == nil || renamed.Session.UserID != a.Session.UserID || renamed.Session.Email != a.Session.Email {
		t.Fatal("provider email change moved user")
	}
	p.profile = `{"access_token":"wx","openid":"x"}`
	if _, err = auth.Invite(ctx, db, "revoke", a.Session.Email); err != nil {
		t.Fatal(err)
	}
	if _, err = ex("wechat"); !errors.Is(err, auth.ErrDenied) {
		t.Fatal("revoked user")
	}
}
