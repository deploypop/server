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

func TestSignupLifecycle(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	admin, err := Open(ctx, testDSN(t))
	must(err)
	defer admin.Close()
	_, err = admin.pool.Exec(ctx, "CREATE DATABASE signup_lifecycle")
	must(err)
	db, err := Open(ctx, strings.Replace(testDSN(t), "/postgres?", "/signup_lifecycle?", 1))
	must(err)
	defer db.Close()
	_, err = db.Migrate(ctx)
	must(err)
	box := &testInbox{}
	key := [32]byte{8}
	closed, err := auth.NewInvited(db, key, box, 10, "", nil)
	must(err)
	open, err := auth.NewSignup(db, key, box, 10, "", nil)
	must(err)
	hash := sha256.Sum256(make([]byte, 32))
	request := auth.Start{Email: "author@example.test", RequestHash: hex.EncodeToString(hash[:])}
	begin := func(service *auth.Service) auth.Verify {
		t.Helper()
		c, err := service.Start(ctx, request, "signup")
		must(err)
		return auth.Verify{ID: c.ID, Proof: strings.Repeat("0", 64), Code: box.code, Device: "browser"}
	}
	deny := func(err error) {
		t.Helper()
		if !errors.Is(err, auth.ErrDenied) {
			t.Fatal("access was not denied", err)
		}
	}
	_, err = closed.Start(ctx, request, "signup")
	deny(err)
	first := begin(open)
	second := begin(open)
	invalid := first
	invalid.Code = "12345678"
	if invalid.Code == first.Code {
		invalid.Code = "00000000"
	}
	_, err = open.Login(ctx, invalid, "signup")
	deny(err)
	var n int
	must(db.pool.QueryRow(ctx, "select (select count(*) from users)+(select count(*) from login_invitations)").Scan(&n))
	if n != 0 {
		t.Fatal("registered before verification")
	}
	ch := make(chan auth.Login, 2)
	for _, v := range []auth.Verify{first, second} {
		go func() {
			a, e := open.Login(ctx, v, "signup")
			if e != nil {
				t.Error(e)
			}
			ch <- a
		}()
	}
	a, b := <-ch, <-ch
	if a.Token == "" || a.Token == b.Token || a.WorkspaceID != b.WorkspaceID || a.UserID != b.UserID || a.AppQuota == nil {
		t.Fatal("invalid first login")
	}
	_, err = closed.Me(ctx, a.Token)
	must(err)
	old, err := closed.Login(ctx, begin(closed), "signup")
	must(err)
	if old.WorkspaceID != a.WorkspaceID {
		t.Fatal("registration switch changed workspace")
	}
	must(db.pool.QueryRow(ctx, "select reserved from login_mail_usage").Scan(&n))
	if n != 3 {
		t.Fatal("mail budget bypass", n)
	}
	_, err = db.pool.Exec(ctx, "update users set status='disabled' where id=$1", a.UserID)
	must(err)
	_, err = open.Me(ctx, a.Token)
	deny(err)
	_, err = open.Login(ctx, begin(open), "signup")
	deny(err)
	request.Email = "blocked@example.test"
	challenge := begin(open)
	_, err = auth.Invite(ctx, db, "revoke", request.Email)
	must(err)
	_, err = open.Login(ctx, challenge, "signup")
	deny(err)
	_, err = auth.Invite(ctx, db, "grant", request.Email)
	must(err)
	_, err = open.Login(ctx, challenge, "signup")
	deny(err)
	_, err = open.Login(ctx, begin(open), "signup")
	must(err)
}
