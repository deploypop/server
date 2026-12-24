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
	must(q.PlanAssets(ctx, &retry))
	if retry.AssetVersions != retry.Release {
		t.Fatal("unexpected initial asset history", retry.AssetVersions)
	}
	verify(retry)
	targetWarm, err := q.WarmTarget(ctx, app)
	must(err)
	if targetWarm.Release != first.ID || targetWarm.Ordinal != first.Ordinal || targetWarm.App != app {
		t.Fatal("wrong prewarm target")
	}
	watch := func() publisher.Watch {
		t.Helper()
		rows, err := q.Watches(ctx, "cluster")
		must(err)
		if len(rows) != 1 || rows[0].App != app {
			t.Fatal("missing verified runtime")
		}
		return rows[0]
	}
	runtime := func(logs bool) publish.Runtime {
		t.Helper()
		v, err := s.Runtime(ctx, token, app, logs)
		must(err)
		return v
	}
	if runtime(false).State != "unknown" {
		t.Fatal("verification used as fresh observation")
	}
	sample := watch()
	must(q.Record(ctx, sample, publisher.Sample{Reason: "PROCESS_EXIT_42", Lines: []string{"stopped"}}))
	if q.Record(ctx, sample, publisher.Sample{Healthy: true}) == nil {
		t.Fatal("out of order observation")
	}
	if v := runtime(false); v.State != "unhealthy" || v.Reason != "PROCESS_EXIT_42" || v.Lines != nil || v.LogsAt != nil || v.Incident == nil {
		t.Fatal("wrong status")
	}
	must(q.Record(ctx, watch(), publisher.Sample{Healthy: true, Task: "replacement"}))
	if v := runtime(true); v.State != "running" || v.Recovered == nil || v.LogsAt == nil || len(v.Lines) != 1 || v.Lines[0] != "stopped" {
		t.Fatal("missing recovery")
	}
	_, err = db.pool.Exec(ctx, "UPDATE services SET observed_at=now()-interval '31 seconds' WHERE id=$1", sample.Service)
	must(err)
	if runtime(false).State != "unknown" {
		t.Fatal("stale observation still shown live")
	}
	_, err = db.pool.Exec(ctx, "UPDATE runtime_snapshots SET logs_at=now()-interval '25 hours' WHERE service_id=$1", sample.Service)
	must(err)
	if runtime(true).Lines != nil {
		t.Fatal("expired logs visible")
	}
	must(s.Sweep(ctx))
	var cleared bool
	must(db.pool.QueryRow(ctx, "SELECT lines IS NULL AND logs_at IS NULL FROM runtime_snapshots WHERE service_id=$1", sample.Service).Scan(&cleared))
	if !cleared {
		t.Fatal("expired logs retained")
	}
	must(q.Record(ctx, watch(), publisher.Sample{Healthy: true, Lines: []string{"old"}}))
	sample = watch()
	second := submit("-4")
	newer := claim()
	must(q.PlanAssets(ctx, &newer))
	if newer.AssetVersions != second.ID+","+first.ID {
		t.Fatal("missing verified assets")
	}
	verify(newer)
	if watch().AssetVersions != newer.AssetVersions {
		t.Fatal("lost asset binding")
	}
	if q.Record(ctx, sample, publisher.Sample{Reason: "FAILED"}) == nil || runtime(true).Lines != nil {
		t.Fatal("previous version affected new one")
	}
	sample = watch()
	bad := submit("-5")
	j := claim()
	v := target(j)
	must(q.Accepted(ctx, j, v))
	must(q.Preview(ctx, j, v))
	route("", second.ID)
	route(j.Probe, bad.ID)
	must(q.Trial(ctx, j))
	route("", bad.ID)
	if _, e := q.WarmTarget(ctx, app); e == nil {
		t.Fatal("prewarming during trial")
	}
	if q.Record(ctx, sample, publisher.Sample{Healthy: true}) == nil {
		t.Fatal("recorded trial as stable")
	}
	if rows, e := q.Watches(ctx, "cluster"); e != nil || len(rows) != 0 {
		t.Fatal("watched trial")
	}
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
	rollback := claim()
	must(q.PlanAssets(ctx, &rollback))
	if rollback.AssetVersions != restored.ID+","+second.ID+","+first.ID {
		t.Fatal("incorrect history after failed release", rollback.AssetVersions)
	}
	verify(rollback)
	targetWarm, err = q.WarmTarget(ctx, app)
	must(err)
	if targetWarm.Release != restored.ID || targetWarm.Digest != retry.Digest {
		t.Fatal("wrong prewarm rollback")
	}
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
