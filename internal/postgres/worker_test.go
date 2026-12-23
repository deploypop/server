//go:build integration

package postgres

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/deploypop/server/internal/build"
	"github.com/deploypop/server/internal/publish"
)

func workerTests(t *testing.T, db *Store, s *publish.Service, token string, in publish.Register, data []byte) {
	ctx := t.Context()
	in.Replace = ""
	const key = "worker-request-0001"
	a, err := s.Create(ctx, token, key, publish.Create{Name: "example"})
	if err != nil {
		t.Fatal(err)
	}
	submit := func(key string) publish.Release {
		r, err := s.Register(ctx, token, a.ID, key, in)
		if err != nil {
			t.Fatal(err)
		}
		r, err = s.Upload(ctx, token, r.ID, int64(len(data)), bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := submit(key)
	raw := []byte(`{"schemaVersion":2,"config":{"digest":"sha256:` + strings.Repeat("a", 64) + `"},"layers":[{}]}`)
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
	var tag atomic.Value
	tag.Store(r.ID + "-2")
	reg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v2/apps/"+a.ID+"/manifests/"+tag.Load().(string) {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
		_, _ = w.Write(raw)
	}))
	defer reg.Close()
	cfg := build.Config{Registry: strings.TrimPrefix(reg.URL, "http://"), Token: strings.Repeat("b", 64)}
	h := s.Worker(cfg)
	call := func(path string, body build.Result, want int) []byte {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", "/"+path, bytes.NewReader(b))
		if want != 401 {
			req.Header.Set("Authorization", "Bearer "+cfg.Token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s: got %d want %d", path, w.Code, want)
		}
		return w.Body.Bytes()
	}
	claim := func() build.Task {
		var task build.Task
		if err := json.Unmarshal(call("claim", build.Result{}, 200), &task); err != nil {
			t.Fatal(err)
		}
		return task
	}
	call("claim", build.Result{}, 401)
	first := claim()
	res := build.Result{Lease: first.Lease}
	call("claim", build.Result{}, 204)
	call("renew", res, 204)
	if !bytes.Equal(data, call("source", res, 200)) {
		t.Fatal("wrong source")
	}
	call("finish", res, 503) // registry does not contain attempt one
	if _, err = db.pool.Exec(ctx, "UPDATE jobs SET lease_until=now()-interval '1 second' WHERE id=$1", first.ID); err != nil {
		t.Fatal(err)
	}
	second := claim()
	if second.ID != first.ID || second.Attempt != 2 || second.Lease == first.Lease {
		t.Fatal("lease not fenced")
	}
	call("source", res, 409)
	call("finish", res, 409)
	res.Lease = second.Lease
	call("finish", res, 204)
	call("finish", res, 409)
	got, err := s.Status(ctx, token, r.ID)
	if err != nil || got.Status != "built" || got.Image != digest || got.Verified != "" {
		t.Fatal("invalid image handoff", err)
	}
	var count int
	if err = db.pool.QueryRow(ctx, "SELECT count(*) FROM jobs WHERE release_id=$1 AND kind='deploy' AND state='queued'", r.ID).Scan(&count); err != nil || count != 1 {
		t.Fatal(err, count)
	}
	in.Replace = r.ID
	next := submit(key + "-2")
	res.Lease = claim().Lease
	res.Error = "BUILD_FAILED"
	call("finish", res, 204)
	got, err = s.Status(ctx, token, next.ID)
	if err != nil || got.Status != "failed" || got.Image != "" || got.Error != "BUILD_FAILED" {
		t.Fatal("failure misreported", err)
	}
	if err = db.pool.QueryRow(ctx, "SELECT count(*) FROM jobs WHERE release_id=$1 AND kind='deploy'", next.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal(err, count)
	}

	in.Replace = ""
	t.Run("publisher", func(t *testing.T) {
		testPublisher(t, db, s, a.ID, token, func(n string) publish.Release {
			rel := submit(key + n)
			tag.Store(rel.ID + "-1")
			call("finish", build.Result{Lease: claim().Lease}, 204)
			return rel
		})
	})
}
