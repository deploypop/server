//go:build integration

package postgres

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/deploypop/server/internal/runtimecfg"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/build"
	"github.com/deploypop/server/internal/gateway"
	"github.com/deploypop/server/internal/publish"
	"github.com/deploypop/server/internal/publisher"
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
		req.Header.Set("X-Deploypop-Plugins", strings.Join(build.Revisions(), ","))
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
	unknown := httptest.NewRequest("POST", "/claim", nil)
	unknown.Header.Set("Authorization", "Bearer "+cfg.Token)
	unknown.Header.Set("X-Deploypop-Plugins", strings.Repeat("0", 64))
	skipped := httptest.NewRecorder()
	h.ServeHTTP(skipped, unknown)
	if skipped.Code != 204 {
		t.Fatal("wrong worker took a pinned job", skipped.Code)
	}
	unknown.Header.Del("X-Deploypop-Plugins")
	skipped = httptest.NewRecorder()
	h.ServeHTTP(skipped, unknown)
	if skipped.Code != 204 {
		t.Fatal("legacy worker took pinned job")
	}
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

	t.Run("runtime_config", func(t *testing.T) {
		must := func(e error) {
			t.Helper()
			if e != nil {
				t.Fatal(e)
			}
		}
		path := t.TempDir() + "/key"
		must(os.WriteFile(path, []byte(strings.Repeat("ab", 32)), 0600))
		s.ConfigKey, err = runtimecfg.Load(path)
		must(err)
		s.PublisherEnabled = true
		defer func() { s.ConfigKey = nil; s.PublisherEnabled = false }()
		a, err = s.Create(ctx, token, "settings-app-0001", publish.Create{Name: "settings"})
		must(err)
		var buf bytes.Buffer
		z := zip.NewWriter(&buf)
		f, e := z.Create("package.json")
		must(e)
		_, e = f.Write([]byte(`{"scripts":{"start":"node app.js"}}`))
		must(e)
		must(z.Close())
		data = buf.Bytes()
		in = publish.Register{Runtime: "node", SHA: fmt.Sprintf("%x", sha256.Sum256(data)), Bytes: int64(len(data))}
		q := publisher.Queue{DB: db}
		verify := func(id string) {
			job, e := q.Claim(ctx)
			must(e)
			if job.Release != id {
				t.Fatal("unexpected job")
			}
			job.ConfigID = strings.Repeat("x", 25)
			_, e = db.pool.Exec(ctx, "UPDATE releases SET runtime_secret_id=$1 WHERE id=$2", job.ConfigID, id)
			must(e)
			v := publisher.Target{ID: "test-" + job.Operation, Cluster: "cluster", Network: "network", IP: "10.0.0.15", Task: "task", Version: 1}
			must(q.Accepted(ctx, job, v))
			must(q.Preview(ctx, job, v))
			must(q.Trial(ctx, job))
			must(q.Verified(ctx, job, v, "https://example.invalid", "example.invalid"))
		}
		check := func(id, want string) {
			var service string
			var ciphertext []byte
			must(db.pool.QueryRow(ctx, "SELECT service_id::text,runtime_cipher FROM releases WHERE id=$1", id).Scan(&service, &ciphertext))
			if bytes.Contains(ciphertext, []byte(want)) {
				t.Fatal("plaintext stored")
			}
			values, e := s.ConfigKey.Open(service, id, ciphertext)
			must(e)
			if values["YES_TOKEN"] != want {
				t.Fatal("wrong value")
			}
			if _, e = s.ConfigKey.Open(a.ID, id, ciphertext); e == nil {
				t.Fatal("cross binding")
			}
		}
		stage := func(suffix string) publish.Release {
			r := submit("runtime-request-" + suffix)
			if !r.Configured {
				t.Fatal("missing receipt")
			}
			tag.Store(r.ID + "-1")
			task := claim()
			payload, _ := json.Marshal(task)
			if bytes.Contains(payload, []byte("fixture-")) || bytes.Contains(payload, []byte("YES_TOKEN")) {
				t.Fatal("build disclosure")
			}
			call("finish", build.Result{Lease: task.Lease}, 204)
			return r
		}
		in.Config = &publish.RuntimeConfig{Keep: []string{}, Set: runtimecfg.Values{"NODE_OPTIONS": "invalid"}}
		if _, e = s.Register(ctx, token, a.ID, key, in); !errors.Is(e, auth.ErrInvalid) {
			t.Fatal("accepted reserved key", e)
		}
		in.Config.Set = runtimecfg.Values{"YES_TOKEN": "fixture-one", "LOGIN_PASSWORD": "fixture-login"}
		first := stage("one")
		check(first.ID, "fixture-one")
		verify(first.ID)
		app, e := s.Get(ctx, token, a.ID)
		must(e)
		if len(app.RuntimeNames) != 2 {
			t.Fatal("missing metadata")
		}
		in.Config.Set["YES_TOKEN"] = "fixture-two"
		if _, e = s.Register(ctx, token, a.ID, "runtime-request-one", in); !errors.Is(e, publish.ErrConflict) {
			t.Fatal("changed replay", e)
		}
		if _, e = s.Register(ctx, token, a.ID, "runtime-request-two", in); !errors.Is(e, publish.ErrConflict) {
			t.Fatal("stale base", e)
		}
		in.Config = &publish.RuntimeConfig{Base: first.ID, Keep: []string{"LOGIN_PASSWORD"}, Set: runtimecfg.Values{"YES_TOKEN": "fixture-two"}}
		second := stage("two")
		check(second.ID, "fixture-two")
		verify(second.ID)
		in.Config = &publish.RuntimeConfig{Base: second.ID, Keep: []string{"YES_TOKEN"}, Set: runtimecfg.Values{}}
		failed := stage("three")
		check(failed.ID, "fixture-two")
		j, e := q.Claim(ctx)
		must(e)
		must(q.Failed(j, "START_FAILED"))
		must(q.Retire(ctx, publisher.Swarm{Cluster: "empty-cluster"}))
		app, e = s.Get(ctx, token, a.ID)
		must(e)
		if app.Verified != second.ID || len(app.RuntimeNames) != 2 {
			t.Fatal("failed update changed active settings")
		}
		restored, e := s.Restore(ctx, token, a.ID, "runtime-rollback-1", publish.Rollback{Ordinal: first.Ordinal, Current: second.ID})
		must(e)
		check(restored.ID, "fixture-two")
		verify(restored.ID)
		in.Config = &publish.RuntimeConfig{Base: restored.ID, Keep: []string{}, Set: runtimecfg.Values{}}
		deleted := stage("four")
		j, e = q.Claim(ctx)
		must(e)
		v := publisher.Target{ID: "test-" + j.Operation, Cluster: "cluster", Network: "network", IP: "10.0.0.15", Task: "task", Version: 1}
		must(q.Accepted(ctx, j, v))
		must(q.Preview(ctx, j, v))
		must(q.Trial(ctx, j))
		must(q.Verified(ctx, j, v, "https://example.invalid", "example.invalid"))
		app, e = s.Get(ctx, token, a.ID)
		must(e)
		if app.Verified != deleted.ID || len(app.RuntimeNames) != 0 {
			t.Fatal("settings not removed")
		}
	})
	t.Run("storage", func(t *testing.T) {
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		f, err := zw.Create("package.json")
		must(err)
		_, err = f.Write([]byte(`{"scripts":{"start":"node app.js"}}`))
		must(err)
		must(zw.Close())
		data = buf.Bytes()
		in = publish.Register{Runtime: "node", SHA: fmt.Sprintf("%x", sha256.Sum256(data)), Bytes: int64(len(data)), SQLite: "app.db"}
		q := publisher.Queue{DB: db}
		var prior string
		for i := 0; i < 2; i++ {
			a, err = s.Create(ctx, token, fmt.Sprintf("persistent-app-%03d", i), publish.Create{Name: "duplicate"})
			must(err)
			for _, name := range []string{"../app.db", "abc/other.db", "file.sqlite,ro", "/absolute.db", "file.txt"} {
				bad := in
				bad.SQLite = name
				if _, err := s.Register(ctx, token, a.ID, key, bad); !errors.Is(err, auth.ErrInvalid) {
					t.Fatal("unsafe filename", err)
				}
			}
			rel := submit(key)
			if rel.SQLite != in.SQLite {
				t.Fatal("missing upload receipt")
			}
			tag.Store(rel.ID + "-1")
			call("finish", build.Result{Lease: claim().Lease}, 204)
			job, err := q.Claim(ctx)
			must(err)
			if job.App != a.ID || job.SQLite != in.SQLite {
				t.Fatal("wrong storage request")
			}
			init, err := q.Reserve(ctx, &job, "cluster", "worker")
			must(err)
			if init || job.Volume == "" || job.Volume == prior {
				t.Fatal("reused another service's volume")
			}
			prior = job.Volume
			if _, err := db.pool.Exec(ctx, "DELETE FROM service_storage WHERE service_id=$1", job.Service); err == nil {
				t.Fatal("lost reserved storage identity")
			}
			if _, err := db.pool.Exec(ctx, "UPDATE service_storage SET id=gen_random_uuid() WHERE service_id=$1", job.Service); err == nil {
				t.Fatal("replaced reserved storage identity")
			}
			must(q.Initialized(ctx, job))
			again := job
			init, err = q.Reserve(ctx, &again, "cluster", "worker")
			must(err)
			if !init || again.Volume != prior {
				t.Fatal("lost binding on retry")
			}
			for _, target := range [][2]string{{"cluster", "other"}, {"other", "worker"}} {
				if _, err = q.Reserve(ctx, &again, target[0], target[1]); err == nil {
					t.Fatal("relocated binding")
				}
			}
			forged := job
			forged.SQLite = "other.db"
			if _, err = q.Reserve(ctx, &forged, "cluster", "worker"); err == nil {
				t.Fatal("changed leased filename")
			}
			if i == 1 {
				protect := func(op string) error {
					_, err := db.pool.Exec(ctx, "INSERT INTO protected_volumes(service_id,operation_id,fs_uuid) VALUES($1,$2,gen_random_uuid())", job.Service, op)
					return err
				}
				if protect(job.Operation) == nil {
					t.Fatal("protected an unverified writer")
				}
				v := publisher.Target{ID: "test-" + job.Operation, Cluster: "cluster", Network: "network", IP: "10.0.0.10", Task: "task", Version: 1}
				must(q.Accepted(ctx, job, v))
				must(q.Preview(ctx, job, v))
				must(q.Trial(ctx, job))
				must(q.Verified(ctx, job, v, "https://sqlite.invalid", "sqlite.invalid"))
				must(protect(job.Operation))
				var volume string
				var dest gateway.Route
				must(db.pool.QueryRow(ctx, "SELECT manifest->>'volume',manifest->'route' FROM protected_release WHERE service_id=$1", job.Service).Scan(&volume, &dest))
				if volume != job.Volume || dest.App != a.ID || dest.Operation != job.Operation || dest.Digest != job.Digest || dest.IP != v.IP || dest.Release != job.Release {
					t.Fatal("wrong protected route")
				}
				for _, statement := range []string{
					"UPDATE services SET generation=generation+1 WHERE id=$1",
					"UPDATE service_storage SET node_id='other' WHERE service_id=$1",
					"INSERT INTO jobs(service_id,kind,dedupe_key,state,expected_generation) VALUES ($1,'wake','blocked','queued',0)",
				} {
					if _, err := db.pool.Exec(ctx, statement, job.Service); err == nil || !strings.Contains(err.Error(), "storage supervisor") {
						t.Fatal("legacy mutation not fenced", err)
					}
				}
				watches, err := q.Watches(ctx, "cluster")
				must(err)
				for _, watch := range watches {
					if watch.Service == job.Service {
						t.Fatal("legacy monitor still owns service")
					}
				}
				table, err := s.RoutingTable(ctx, db, "apps.example.com")
				must(err)
				if entries := table.Routes[job.App]; len(entries) != 1 || entries[0].Operation != job.Operation || !entries[0].Durable {
					t.Fatal("lost verified route")
				}
				_, err = db.pool.Exec(ctx, "DELETE FROM protected_volumes WHERE service_id=$1", job.Service)
				must(err)
				continue
			}
			must(q.Failed(job, "START_FAILED"))
			if err = q.Initialized(ctx, job); err == nil {
				t.Fatal("stale writer accepted")
			}
			for _, name := range []string{"", "another.db"} {
				other := in
				other.SQLite = name
				if _, err = s.Register(ctx, token, a.ID, key+"new", other); !errors.Is(err, publish.ErrConflict) {
					t.Fatal("dropped or changed storage", err)
				}
			}
			replay := in
			replay.Migration = strings.Repeat("a", 64)
			s.PublisherEnabled = true
			if _, err = s.Register(ctx, token, a.ID, key+"replay", replay); !errors.Is(err, publish.ErrConflict) {
				t.Fatal("permitted import over reserved binding", err)
			}
			s.PublisherEnabled = false
			got, err := s.Get(ctx, token, a.ID)
			must(err)
			if got.SQLite != "app.db" {
				t.Fatal("binding not visible after failure")
			}
		}
		in.SQLite = ""
		for i, engine := range []string{"mysql", "postgresql"} {
			a, err = s.Create(ctx, token, fmt.Sprintf("managed-database-%03d", i), publish.Create{Name: "duplicate"})
			must(err)
			in.Engine = engine
			for _, bad := range []publish.Register{{Runtime: "node", Engine: "custom"}, {Runtime: "static", Engine: engine}, {Runtime: "node", Engine: engine, SQLite: "mixed.db"}} {
				bad.Bytes = in.Bytes
				bad.SHA = in.SHA
				if _, err = s.Register(ctx, token, a.ID, key, bad); !errors.Is(err, auth.ErrInvalid) {
					t.Fatal("invalid engine accepted", err)
				}
			}
			rel := submit(key)
			if rel.Engine != engine {
				t.Fatal("engine receipt")
			}
			tag.Store(rel.ID + "-1")
			call("finish", build.Result{Lease: claim().Lease}, 204)
			job, err := q.Claim(ctx)
			must(err)
			if job.Engine != engine || job.App != a.ID {
				t.Fatal("engine claim")
			}
			job.Network = "network"
			must(q.ReserveDB(ctx, &job, "cluster", "worker"))
			if job.Database == "" || job.Database == prior {
				t.Fatal("shared database")
			}
			prior = job.Database
			job.Instance = strings.Repeat(string(rune('a'+i)), 25)
			job.Secret = strings.Repeat("s", 25)
			job.DBHost = "10.0.0.4"
			must(q.ReadyDB(ctx, job))
			again := job
			again.Instance, again.Secret, again.Database = "", "", ""
			must(q.ReserveDB(ctx, &again, "cluster", "worker"))
			if again.Instance != job.Instance || again.Secret != job.Secret || again.Database != prior {
				t.Fatal("lost instance")
			}
			again.Instance = strings.Repeat("z", 25)
			if q.ReadyDB(ctx, again) == nil {
				t.Fatal("accepted replaced instance")
			}
			if q.ReserveDB(ctx, &again, "cluster", "new-node") == nil {
				t.Fatal("accepted moved instance")
			}
			again.Network = "new-network"
			if q.ReserveDB(ctx, &again, "cluster", "worker") == nil {
				t.Fatal("accepted new network")
			}
			if _, err = db.pool.Exec(ctx, "DELETE FROM service_databases WHERE id=$1", prior); err == nil {
				t.Fatal("deleted database binding")
			}
			must(q.Failed(job, "DATABASE_FAILED"))
			if q.ReadyDB(ctx, job) == nil {
				t.Fatal("accepted stale lease")
			}
			for _, next := range []string{"", "mysql", "postgresql"} {
				if next == engine {
					continue
				}
				other := in
				other.Engine = next
				if _, err = s.Register(ctx, token, a.ID, key+"new", other); !errors.Is(err, publish.ErrConflict) {
					t.Fatal("dropped or changed database", err)
				}
			}
			replay := in
			replay.Migration = strings.Repeat("a", 64)
			s.PublisherEnabled = true
			if _, err = s.Register(ctx, token, a.ID, key+"replay", replay); !errors.Is(err, publish.ErrConflict) {
				t.Fatal("permitted import over reserved binding", err)
			}
			s.PublisherEnabled = false
			got, err := s.Get(ctx, token, a.ID)
			must(err)
			if got.Engine != engine {
				t.Fatal("lost database after failure")
			}
		}
	})
}
