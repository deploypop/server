//go:build integration

package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/httpapi"
)

type testInbox struct {
	code string
	fail bool
}

func (m *testInbox) Send(_ context.Context, _, code string) error {
	m.code = code
	if m.fail {
		return errors.New("synthetic transport failure")
	}
	return nil
}

func loginTests(t *testing.T, db *Store) {
	ctx := t.Context()
	box := &testInbox{}
	var key [32]byte
	rand.Read(key[:])
	service := auth.New(db, key, box)
	server := httptest.NewServer(httpapi.Handler(db, service, nil))
	defer server.Close()
	request := func(method, path, token string, in any, want int, out any) {
		t.Helper()
		data, _ := json.Marshal(in)
		req, err := http.NewRequest(method, server.URL+"/v1/"+path, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != want || res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s got %d, want %d", method, path, res.StatusCode, want)
		}
		if token != "" && bytes.Contains(body, []byte(token)) {
			t.Fatal("bearer leaked")
		}
		if out != nil {
			if err := json.Unmarshal(body, out); err != nil {
				t.Fatal(err)
			}
		}
	}
	exec := func(q string, arg ...any) {
		t.Helper()
		if _, err := db.pool.Exec(ctx, q, arg...); err != nil {
			t.Fatal(err)
		}
	}
	start := func(email string) auth.Verify {
		t.Helper()
		secret := make([]byte, 32)
		rand.Read(secret)
		sum := sha256.Sum256(secret)
		var c auth.Challenge
		request("POST", "auth/challenges", "", auth.Start{Email: email, RequestHash: hex.EncodeToString(sum[:])}, 202, &c)
		if c.ID == "" || len(box.code) != 8 || !c.ResendAt.Before(c.Expires) {
			t.Fatal("bad challenge")
		}
		return auth.Verify{ID: c.ID, Proof: hex.EncodeToString(secret), Code: box.code, Device: "device"}
	}
	login := func(v auth.Verify) auth.Login {
		t.Helper()
		var out auth.Login
		request("POST", "auth/sessions", "", v, 201, &out)
		return out
	}
	t.Run("concurrent_first_login_and_replay", func(t *testing.T) {
		first := start("  Example+one@EXAMPLE.TEST ")
		second := start("Example+one@example.test")
		type result struct {
			login auth.Login
			err   error
		}
		ch := make(chan result, 3)
		for _, v := range []auth.Verify{first, second, first} {
			go func() { out, err := service.Login(ctx, v, "concurrency"); ch <- result{out, err} }()
		}
		var logins []auth.Login
		for range 3 {
			r := <-ch
			if errors.Is(r.err, auth.ErrDenied) {
				continue
			}
			if r.err != nil {
				t.Fatal(r.err)
			}
			logins = append(logins, r.login)
		}
		if len(logins) != 2 || logins[0].WorkspaceID != logins[1].WorkspaceID || logins[0].UserID != logins[1].UserID ||
			logins[0].Token == logins[1].Token || logins[0].Email != "Example+one@example.test" {
			t.Fatal("first login or replay invariant broken")
		}
		request("POST", "auth/sessions", "", first, 401, nil)
	})
	t.Run("wrong_and_expired_codes", func(t *testing.T) {
		v := start("expired@example.test")
		exec("UPDATE login_challenges SET sent_at=now()-interval '6 minutes',expires_at=now()-interval '1 minute' WHERE id=$1", v.ID)
		request("POST", "auth/sessions", "", v, 401, nil)
		v = start("wrong@example.test")
		wrong := v
		wrong.Code = "00000000"
		if v.Code == wrong.Code {
			wrong.Code = "00000001"
		}
		for range 5 {
			request("POST", "auth/sessions", "", wrong, 401, nil)
		}
		request("POST", "auth/sessions", "", v, 401, nil)
	})
	t.Run("proof_and_resend", func(t *testing.T) {
		a := start("retry@example.test")
		b := start("retry@example.test")
		forged := a
		forged.Proof = b.Proof
		request("POST", "auth/sessions", "", forged, 401, nil)
		path := "auth/challenges/" + a.ID + "/resend"
		request("POST", path, "", map[string]string{"proof": b.Proof}, 401, nil)
		request("POST", path, "", map[string]string{"proof": a.Proof}, 429, nil)
		exec("UPDATE login_challenges SET sent_at=now()-interval '61 seconds' WHERE id=$1", a.ID)
		request("POST", path, "", map[string]string{"proof": a.Proof}, 202, nil)
		if a.Code != box.code {
			request("POST", "auth/sessions", "", a, 401, nil)
		}
		a.Code = box.code
		if login(a).WorkspaceID != login(b).WorkspaceID {
			t.Fatal("resend affected other device")
		}
	})
	t.Run("devices", func(t *testing.T) {
		a := login(start("owner@example.test"))
		b := login(start("owner@example.test"))
		stranger := login(start("other@example.test"))
		request("GET", "me", "", nil, 401, nil)
		request("GET", "me", a.SessionID+"."+strings.Repeat("0", 64), nil, 401, nil)
		request("GET", "me", a.Token, nil, 200, nil)
		var devices []auth.Device
		request("GET", "auth/sessions", a.Token, nil, 200, &devices)
		if len(devices) != 2 || devices[0].Current == devices[1].Current {
			t.Fatal("wrong devices")
		}
		request("DELETE", "auth/sessions/"+b.SessionID, stranger.Token, nil, 404, nil)
		request("DELETE", "auth/sessions/current", a.Token, nil, 204, nil)
		request("GET", "me", a.Token, nil, 401, nil)
		request("GET", "me", b.Token, nil, 200, nil)
		c := login(start("owner@example.test"))
		exec("UPDATE cli_sessions SET created_at=now()-interval '6 minutes' WHERE id=$1", b.SessionID)
		request("DELETE", "auth/sessions/"+c.SessionID, b.Token, nil, 403, nil)
		request("DELETE", "auth/sessions/"+b.SessionID, c.Token, nil, 204, nil)
		request("GET", "me", b.Token, nil, 401, nil)
		exec("UPDATE cli_sessions SET created_at=now()-interval '8 days',last_used_at=now()-interval '8 days' WHERE id=$1", c.SessionID)
		request("GET", "me", c.Token, nil, 401, nil)
		exec("UPDATE cli_sessions SET created_at=now()-interval '31 days',expires_at=now()-interval '1 day' WHERE id=$1", stranger.SessionID)
		request("GET", "me", stranger.Token, nil, 401, nil)
	})
	t.Run("first_login_is_atomic", func(t *testing.T) {
		v := start("rollback@example.test")
		exec("ALTER TABLE cli_sessions ADD CONSTRAINT test_failure CHECK (device_name <> 'blocked-device')")
		v.Device = "blocked-device"
		request("POST", "auth/sessions", "", v, 503, nil)
		exec("ALTER TABLE cli_sessions DROP CONSTRAINT test_failure")
		var empty bool
		if err := db.pool.QueryRow(ctx, `SELECT NOT EXISTS (SELECT FROM users WHERE email_key='rollback@example.test')
  AND EXISTS (SELECT FROM login_challenges WHERE id=$1 AND consumed_at IS NULL)`, v.ID).Scan(&empty); err != nil || !empty {
			t.Fatal("partial first login committed", err)
		}
		v.Device = "retry"
		login(v)
	})
	t.Run("disabled_member", func(t *testing.T) {
		a := login(start("suspended@example.test"))
		exec("UPDATE workspace_members SET status='disabled' WHERE user_id=$1", a.UserID)
		request("GET", "me", a.Token, nil, 401, nil)
		request("POST", "auth/sessions", "", start("suspended@example.test"), 401, nil)
	})
	t.Run("blocked_owner", func(t *testing.T) {
		a := login(start("blocked@example.test"))
		exec("UPDATE users SET status='disabled' WHERE id=$1", a.UserID)
		request("GET", "me", a.Token, nil, 401, nil)
		request("POST", "auth/sessions", "", start("blocked@example.test"), 401, nil)
	})
	t.Run("budgets_and_delivery", func(t *testing.T) {
		for range 6 {
			start("budget@example.test")
		}
		in := auth.Start{Email: "budget@example.test", RequestHash: strings.Repeat("a", 64)}
		request("POST", "auth/challenges", "", in, 429, nil)
		in.Email = "Bad\r\nBcc: alias@example.test"
		request("POST", "auth/challenges", "", in, 400, nil)
		box.fail = true
		in.Email = "failure@example.test"
		request("POST", "auth/challenges", "", in, 503, nil)
		var count int
		if err := db.pool.QueryRow(ctx, "SELECT count(*) FROM users WHERE email IN ('failure@example.test','wrong@example.test','expired@example.test')").Scan(&count); err != nil || count != 0 {
			t.Fatal("failed sign-in created user", err)
		}
	})
}
