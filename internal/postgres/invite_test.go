//go:build integration

package postgres

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/deploypop/server/internal/auth"
)

func invitationTests(t *testing.T, db *Store) {
	ctx := t.Context()
	box, local := &testInbox{}, &testInbox{}
	const email = "Beta+test@EXAMPLE.test"
	const operator = "operator@example.invalid"
	s, err := auth.NewInvited(db, [32]byte{1}, box, 3, operator, local)
	if err != nil {
		t.Fatal(err)
	}
	proof := make([]byte, 32)
	hash := sha256.Sum256(proof)
	start := func(to string, want error) auth.Challenge {
		t.Helper()
		c, err := s.Start(ctx, auth.Start{Email: to, RequestHash: hex.EncodeToString(hash[:])}, "invites")
		if !errors.Is(err, want) {
			t.Fatalf("start: %v want %v", err, want)
		}
		return c
	}
	admin := func(action, want string) {
		t.Helper()
		got, err := auth.Invite(ctx, db, action, " Beta+test@example.test ")
		if err != nil || got != want {
			t.Fatalf("%s: %q %v", action, got, err)
		}
	}
	used := func(want int) {
		t.Helper()
		var n int
		if err := db.pool.QueryRow(ctx, "SELECT reserved FROM login_mail_usage").Scan(&n); err != nil || n != want {
			t.Fatal("reserved", n, err)
		}
	}
	admin("status", "absent")
	start(email, auth.ErrDenied)
	start(operator, nil)
	if box.code != "" || local.code == "" {
		t.Fatal("delivery isolation")
	}
	admin("grant", "invited")
	start(strings.ToLower(email), auth.ErrDenied)
	used(0)
	c := start(email, nil)
	admin("grant", "invited")
	v := auth.Verify{ID: c.ID, Code: box.code, Proof: hex.EncodeToString(proof), Device: "device"}
	l, err := s.Login(ctx, v, "invites")
	if err != nil || l.Token == "" {
		t.Fatal(err)
	}
	admin("status", "accepted")
	if _, err = s.Login(ctx, v, "invites"); !errors.Is(err, auth.ErrDenied) {
		t.Fatal("replayed")
	}
	if _, err = s.Me(ctx, l.Token); err != nil {
		t.Fatal(err)
	}
	c = start(email, nil)
	v.ID, v.Code = c.ID, box.code
	admin("revoke", "revoked")
	if _, err = s.Me(ctx, l.Token); !errors.Is(err, auth.ErrDenied) {
		t.Fatal("session after revoke")
	}
	start(email, auth.ErrDenied)
	if _, err = s.Login(ctx, v, "invites"); !errors.Is(err, auth.ErrDenied) {
		t.Fatal("challenge after revoke")
	}
	admin("grant", "invited")
	if _, err = s.Me(ctx, l.Token); !errors.Is(err, auth.ErrDenied) {
		t.Fatal("revived session")
	}
	if _, err = s.Login(ctx, v, "invites"); !errors.Is(err, auth.ErrDenied) {
		t.Fatal("revived challenge")
	}
	if _, err = db.pool.Exec(ctx, "UPDATE login_challenges SET sent_at=now()-interval '61 seconds' WHERE id=$1", v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Resend(ctx, v.ID, v.Proof, "invites"); !errors.Is(err, auth.ErrDenied) {
		t.Fatal("revived resend", err)
	}
	used(2)
	box.fail = true
	start(email, auth.ErrUnavailable)
	used(3)
	box.fail = false
	start(email, auth.ErrLimited)
	used(3)
}
