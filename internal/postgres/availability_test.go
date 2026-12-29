//go:build integration

package postgres

import (
	"bytes"
	"encoding/json"
	"errors"
	"github.com/deploypop/server/internal/httpapi"
	"github.com/deploypop/server/internal/publish"
	"github.com/deploypop/server/internal/publisher"
	"net/http/httptest"
	"testing"
)

func testAvailability(t *testing.T, db *Store, s *publish.Service, token, app string) {
	t.Helper()
	ctx := t.Context()
	q := publisher.Queue{DB: db}
	old := s.PublisherEnabled
	s.PublisherEnabled = true
	defer func() { s.PublisherEnabled = old }()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	get := func() publish.App { a, err := s.Get(ctx, token, app); must(err); return a }
	original := get()
	initial, err := s.Analytics(ctx, token, app)
	must(err)
	staleSample, err := q.Watches(ctx, "cluster")
	must(err)
	check := func(available string, public bool, key string) {
		t.Helper()
		a := get()
		if a.Verified != original.Verified || a.Latest != original.Latest || a.Availability != available || a.Subdomain != original.Subdomain {
			t.Fatalf("unexpected app state %+v", a)
		}
		for _, name := range []string{app, a.Subdomain, customHost} {
			r := httptest.NewRequest("GET", "/"+name, nil)
			if key != "" {
				r.Header.Set("X-Deploypop-Probe", key)
			}
			w := httptest.NewRecorder()
			s.Routes().ServeHTTP(w, r)
			if (w.Code == 200) != (public && (name != customHost || key == "")) {
				t.Fatalf("unexpected route %d in %s", w.Code, available)
			}
		}
	}
	call := func(action string, gen int64, auth string, want int) {
		t.Helper()
		body, _ := json.Marshal(publish.AvailabilityChange{Action: action, Verified: original.Verified, Generation: gen})
		r := httptest.NewRequest("POST", "/v1/apps/"+app+"/availability", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if auth != "" {
			r.Header.Set("Authorization", "Bearer "+auth)
		}
		w := httptest.NewRecorder()
		httpapi.Handler(db, nil, s).ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s got %d want %d", action, w.Code, want)
		}
	}
	check("online", true, "")
	call("pause", original.Generation, "", 401)
	call("pause", original.Generation, token, 200)
	call("pause", original.Generation, token, 200)
	check("pausing", false, "")
	call("resume", get().Generation, token, 409)
	if _, err := s.Delete(ctx, token, app, publish.DeleteRequest{Confirm: app, Latest: original.Latest, Verified: original.Verified, Label: original.Subdomain}); !errors.Is(err, publish.ErrConflict) {
		t.Fatal("deleted during transition", err)
	}
	if err := q.Record(ctx, staleSample[0], publisher.Sample{Healthy: true}); err == nil {
		t.Fatal("stale monitor overwrote pause")
	}
	claim := func(wake bool) publisher.AvailabilityJob {
		t.Helper()
		j, err := q.ClaimAvailability(ctx, "cluster")
		must(err)
		if j.ID == "" || j.Wake != wake || j.Release != original.Verified {
			t.Fatal("wrong job")
		}
		j.Target.Version++
		j.Target.Task = "replacement"
		return j
	}
	pause := claim(false)
	if j, err := q.ClaimAvailability(ctx, "cluster"); err != nil || j.ID != "" {
		t.Fatal("duplicate work")
	}
	must(q.FinishAvailability(ctx, pause, true))
	check("offline", false, "")
	if v, err := s.Runtime(ctx, token, app, false); err != nil || v.State != "sleeping" {
		t.Fatal("wrong paused state")
	}
	if rows, err := q.Watches(ctx, "cluster"); err != nil || len(rows) > 0 {
		t.Fatal("paused app monitored")
	}
	if _, err := q.WarmTarget(ctx, app); err == nil {
		t.Fatal("paused app warmed")
	}
	if _, err := s.Register(ctx, token, app, "new-registration-after-pause", publish.Register{Runtime: "static", Bytes: 1, SHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}); !errors.Is(err, publish.ErrConflict) {
		t.Fatal("publish while paused", err)
	}
	if _, err := s.Restore(ctx, token, app, "restore-after-pause", publish.Rollback{Current: original.Verified, Ordinal: 1}); !errors.Is(err, publish.ErrConflict) {
		t.Fatal("rollback while paused", err)
	}
	call("resume", get().Generation, token, 200)
	wake := claim(true)
	check("resuming", false, "")
	check("resuming", true, wake.Lease)
	_, err = db.pool.Exec(ctx, "UPDATE jobs SET lease_until=now()-interval '1 second' WHERE id=$1", wake.ID)
	must(err)
	check("resuming", false, wake.Lease)
	retry := claim(true)
	if q.FinishAvailability(ctx, wake, true) == nil {
		t.Fatal("expired worker enabled routing")
	}
	must(q.FinishAvailability(ctx, retry, false))
	check("resume_failed", false, "")
	call("resume", get().Generation, token, 200)
	final := claim(true)
	must(q.FinishAvailability(ctx, final, true))
	check("online", true, "")
	check("online", false, final.Lease)
	call("pause", original.Generation, token, 409)
	end, err := s.Analytics(ctx, token, app)
	must(err)
	if end.Total != initial.Total {
		t.Fatal("traffic changed")
	}
	rows, err := q.Watches(ctx, "cluster")
	must(err)
	if len(rows) != 1 || rows[0].Target.Version != final.Target.Version {
		t.Fatal("monitor not resumed")
	}
	t.Log("pause/resume, both routes, stale workers, failed probe, status and traffic OK")
}
