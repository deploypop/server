//go:build integration

package postgres

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/deploypop/server/internal/gateway"
	"github.com/deploypop/server/internal/publish"
	"github.com/deploypop/server/internal/publisher"
)

func testPublisher(t *testing.T, db *Store, s *publish.Service, app, token string, submit func(string) publish.Release) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	q := publisher.Queue{DB: db}
	claim := func() publisher.Job {
		t.Helper()
		j, err := q.Claim(ctx)
		must(err)
		if j.App != app {
			t.Fatal("wrong target")
		}
		return j
	}
	route := func(probe, want string) {
		t.Helper()
		r := httptest.NewRequest("GET", "/"+app, nil)
		r.Header.Set(gateway.Probe, probe)
		w := httptest.NewRecorder()
		s.Routes().ServeHTTP(w, r)
		if want == "" && w.Code == 404 {
			return
		}
		var got gateway.Route
		must(json.Unmarshal(w.Body.Bytes(), &got))
		if w.Code != 200 || got.Release != want {
			t.Fatalf("wrong route %d %s", w.Code, got.Release)
		}
	}
	target := func(j publisher.Job) publisher.Target {
		return publisher.Target{ID: "test-" + j.Operation, Cluster: "cluster", Network: "network", IP: "10.0.0.10", Task: "task", Version: 1}
	}
	verify := func(j publisher.Job) {
		t.Helper()
		v := target(j)
		must(q.Accepted(ctx, j, v))
		must(q.Preview(ctx, j, v))
		route(j.Probe, j.Release)
		must(q.Trial(ctx, j))
		route("", j.Release)
		must(q.Verified(ctx, j, v, "https://site.invalid", "site.invalid"))
		route("", j.Release)
		if q.Verified(ctx, j, v, "https://site.invalid", "site.invalid") == nil {
			t.Fatal("stale result accepted")
		}
	}
	first := submit("-3")
	original := claim()
	route("", "")
	other, err := q.Claim(ctx)
	must(err)
	if other.ID != "" {
		t.Fatal("duplicate claim")
	}
	_, err = db.pool.Exec(ctx, "UPDATE jobs SET lease_until=now()-interval '1 second' WHERE id=$1", original.ID)
	must(err)
	if q.Failed(original, "START_FAILED") == nil {
		t.Fatal("expired lease marked deployment failed")
	}
	retry := claim()
	if retry.Operation != original.Operation || retry.Lease == original.Lease || q.Accepted(ctx, original, target(original)) == nil {
		t.Fatal("stale lease")
	}
	verify(retry)
	second := submit("-4")
	verify(claim())
	bad := submit("-5")
	j := claim()
	v := target(j)
	must(q.Accepted(ctx, j, v))
	must(q.Preview(ctx, j, v))
	route("", second.ID)
	route(j.Probe, bad.ID)
	must(q.Trial(ctx, j))
	route("", bad.ID)
	_, err = db.pool.Exec(ctx, "UPDATE deployments SET trial_until=now()-interval '1 second' WHERE release_id=$1", bad.ID)
	must(err)
	route("", second.ID)
	if q.Verified(ctx, j, v, "https://site.invalid", "site.invalid") == nil {
		t.Fatal("trial expired")
	}
	must(q.Failed(j, "VERIFY_FAILED"))
	route("", second.ID)
	const k = "restore-key-00000001"
	in := publish.Rollback{Ordinal: bad.Ordinal, Current: second.ID}
	if _, err = s.Restore(ctx, token, app, k, in); !errors.Is(err, publish.ErrConflict) {
		t.Fatal("restored failed release", err)
	}
	in.Ordinal = first.Ordinal
	in.Current = first.ID
	if _, err = s.Restore(ctx, token, app, k, in); !errors.Is(err, publish.ErrConflict) {
		t.Fatal("stale pointer accepted", err)
	}
	in.Current = second.ID
	restored, err := s.Restore(ctx, token, app, k, in)
	must(err)
	if restored.ID == first.ID || restored.Ordinal != bad.Ordinal+1 || restored.Restored != first.Ordinal || restored.SHA != "" {
		t.Fatal("restore did not create a new image-only release")
	}
	verify(claim())
	again, err := s.Restore(ctx, token, app, k, in)
	must(err)
	if again.ID != restored.ID || again.Status != "verified" || again.URL != "https://site.invalid" {
		t.Fatal("wrong restore receipt")
	}
	rows, err := s.History(ctx, token, app)
	must(err)
	if !rows[0].Current || rows[0].Restored != first.Ordinal || rows[1].Status != "failed" {
		t.Fatal("wrong history")
	}
	var builds int
	must(db.pool.QueryRow(ctx, "SELECT count(*) FROM jobs WHERE release_id=$1 AND kind='build'", again.ID).Scan(&builds))
	if builds != 0 {
		t.Fatal("unexpected rebuild")
	}
}
