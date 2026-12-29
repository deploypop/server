//go:build integration

package postgres

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/deploypop/server/internal/appquota"
	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/httpapi"
	"github.com/deploypop/server/internal/publish"
	"github.com/deploypop/server/internal/publisher"
)

// Keep the quota fixtures out of the tests of the shared ten-job upload queue.
func TestInvitedAppLimits(t *testing.T) { testAppLimits(t, false) }
func TestSignupAppLimits(t *testing.T)  { testAppLimits(t, true) }

func testAppLimits(t *testing.T, signup bool) {
	name := "quota_test"
	if signup {
		name = "signup_test"
	}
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
	_, err = admin.pool.Exec(ctx, "CREATE DATABASE "+name)
	must(err)
	db, err := Open(ctx, strings.Replace(testDSN(t), "/postgres?", "/"+name+"?", 1))
	must(err)
	defer db.Close()
	_, err = db.Migrate(ctx)
	must(err)
	exec := func(sql string, args ...any) { t.Helper(); _, err := db.pool.Exec(ctx, sql, args...); must(err) }
	box := &testInbox{}
	newService := auth.NewInvited
	if signup {
		newService = auth.NewSignup
	}
	sessions, err := newService(db, [32]byte{1}, box, 20, "", nil)
	must(err)
	root := t.TempDir()
	must(os.Chmod(root, 0700))
	s, err := publish.New(db, sessions, root)
	must(err)
	s.PublisherEnabled = true
	handler := httpapi.Handler(db, sessions, s)
	login := func(email string) auth.Login {
		t.Helper()
		if !signup {
			_, err := auth.Invite(ctx, db, "grant", email)
			must(err)
		}
		proof := make([]byte, 32)
		hash := sha256.Sum256(proof)
		c, err := sessions.Start(ctx, auth.Start{Email: email, RequestHash: hex.EncodeToString(hash[:])}, "local")
		must(err)
		u, err := sessions.Login(ctx, auth.Verify{ID: c.ID, Proof: hex.EncodeToString(proof), Code: box.code, Device: "test"}, "local")
		must(err)
		if u.AppQuota == nil || u.AppQuota.StaticLimit != 10 || u.AppQuota.BackendLimit != 1 {
			t.Fatal("missing invite limits")
		}
		return u
	}
	a, second, b := login("a@example.test"), login("a@example.test"), login("b@example.test")
	if a.WorkspaceID != second.WorkspaceID || a.Token == second.Token {
		t.Fatal("expected two devices")
	}
	usage := func(u auth.Login, apps, static, backend int) {
		t.Helper()
		me, err := sessions.Me(ctx, u.Token)
		must(err)
		q := me.AppQuota
		if q == nil || q.Apps != apps || q.Static != static || q.Backend != backend {
			t.Fatalf("usage %+v, want %d %d %d", q, apps, static, backend)
		}
	}
	create := func(token string, i int) (publish.App, error) {
		return s.Create(ctx, token, fmt.Sprintf("quota-create-%06d", i), publish.Create{Name: "same"})
	}
	var apps []publish.App
	for i := range 10 {
		app, err := create(a.Token, i)
		must(err)
		apps = append(apps, app)
	}
	type result struct {
		app publish.App
		err error
	}
	ids := make(chan result, 2)
	for i, u := range []auth.Login{a, second} {
		go func() { app, err := create(u.Token, 10+i); ids <- result{app, err} }()
	}
	for range 2 {
		r := <-ids
		if r.err == nil {
			apps = append(apps, r.app)
		} else if !errors.Is(r.err, appquota.ErrApps) {
			t.Fatal(r.err)
		}
	}
	if len(apps) != 11 {
		t.Fatal("application cap raced")
	}
	same, err := create(second.Token, 0)
	must(err)
	if same.ID != apps[0].ID {
		t.Fatal("creation retry changed ID")
	}
	usage(a, 11, 0, 0)
	const key = "quota-release-00001"
	static := publish.Register{Runtime: "static", Bytes: 1, SHA: strings.Repeat("a", 64)}
	vite := static
	vite.Runtime = "vite"
	node := static
	node.Runtime = "node"
	register := func(i int, in publish.Register) publish.Release {
		t.Helper()
		r, err := s.Register(ctx, a.Token, apps[i].ID, key, in)
		must(err)
		return r
	}
	// Simulate publisher evidence to free the global upload queue and retain
	// real verified pointers. No worker, container or external service involved.
	verify := func(r publish.Release) {
		t.Helper()
		digest := "sha256:" + static.SHA
		exec(`INSERT INTO deployments(service_id,release_id,operation_id,cluster_id,swarm_service_id,spec_version,desired_digest,state,verified_at,evidence)
    SELECT service_id,id,gen_random_uuid(),'test','svc',1,$2,'verified',now(),'{"version":"test"}' FROM releases WHERE id=$1`, r.ID, digest)
		exec("UPDATE releases SET status='verified',image_digest=$2 WHERE id=$1", r.ID, digest)
		exec("UPDATE services SET verified_release_id=$1 WHERE id=(SELECT service_id FROM releases WHERE id=$1)", r.ID)
	}
	// Create a historical Node version, then switch to a static live version.
	old := register(0, node)
	verify(old)
	live, err := s.Register(ctx, a.Token, apps[0].ID, key+"-2", vite)
	must(err)
	usage(a, 11, 1, 1)
	verify(live)
	for i := 1; i < 9; i++ {
		verify(register(i, []publish.Register{static, vite}[i%2]))
	}
	usage(second, 11, 9, 0)
	type attempt struct {
		i   int
		err error
	}
	race := func(indices []int, plans []publish.Register, requestKey string, limit error) (win, lose int) {
		t.Helper()
		results := make(chan attempt, 2)
		start := make(chan struct{})
		for j, u := range []auth.Login{a, second} {
			go func() {
				<-start
				i := indices[j]
				_, err := s.Register(ctx, u.Token, apps[i].ID, requestKey, plans[j])
				results <- attempt{i, err}
			}()
		}
		close(start)
		win, lose = -1, -1
		for range 2 {
			got := <-results
			if got.err == nil {
				win = got.i
			} else if errors.Is(got.err, limit) {
				lose = got.i
			} else {
				t.Fatal(got.err)
			}
		}
		if win < 0 || lose < 0 {
			t.Fatal("last slot raced", win, lose)
		}
		return win, lose
	}
	win, lose := race([]int{9, 10}, []publish.Register{static, vite}, key, appquota.ErrStatic)
	denied := func(id string, in publish.Register, reason string) {
		t.Helper()
		data, err := json.Marshal(in)
		must(err)
		req := httptest.NewRequest("POST", "/v1/apps/"+id+"/releases", bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+a.Token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key+"-check")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), reason) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	denied(apps[lose].ID, static, "static_app_limit")
	r := register(win, []publish.Register{static, vite}[win-9])
	verify(r)
	usage(a, 11, 10, 0)
	if _, err = s.Register(ctx, b.Token, apps[lose].ID, key, node); !errors.Is(err, auth.ErrNotFound) {
		t.Fatal("foreign app", err)
	}
	// Two devices contend for a backend slot, including a class change.
	sqlite := node
	sqlite.SQLite = "app.db"
	mysql := node
	mysql.Engine = "mysql"
	pg := node
	pg.Engine = "postgresql"

	backend, other := race([]int{lose, 1}, []publish.Register{node, sqlite}, key+"-backend", appquota.ErrBackend)
	usage(a, 11, 10, 1)
	goWeb := node
	goWeb.Runtime = "go"
	for _, plan := range []publish.Register{sqlite, mysql, pg, node, goWeb} {
		denied(apps[other].ID, plan, "backend_app_limit")
	}
	if _, err = s.Restore(ctx, a.Token, apps[0].ID, key+"-restore", publish.Rollback{Current: live.ID, Ordinal: old.Ordinal}); !errors.Is(err, appquota.ErrBackend) {
		t.Fatal("rollback bypass", err)
	}
	// Failed attempts without a binding free the slot, including the old CLI's
	// name-only reservation. Failed database startups with a binding do not.
	exec(`UPDATE releases SET status='failed' WHERE status='uploading' AND service_id=(SELECT id FROM services WHERE app_id=$1)`, apps[backend].ID)
	usage(a, 11, 10, 0)
	gr, err := s.Register(ctx, a.Token, apps[lose].ID, key+"-go", goWeb)
	must(err)
	usage(a, 11, 10, 1)
	denied(apps[1].ID, node, "backend_app_limit")
	exec("UPDATE releases SET status='failed' WHERE id=$1", gr.ID)
	usage(a, 11, 10, 0)
	dbRelease, err := s.Register(ctx, a.Token, apps[lose].ID, key+"-db", mysql)
	must(err)
	exec(`INSERT INTO service_databases(service_id,engine,cluster_id,node_id,network_id)
    SELECT service_id,'mysql','test','node','nw' FROM releases WHERE id=$1`, dbRelease.ID)
	exec("UPDATE releases SET status='failed' WHERE id=$1", dbRelease.ID)
	usage(a, 11, 10, 1)
	denied(apps[1].ID, sqlite, "backend_app_limit")
	_, err = s.Register(ctx, second.Token, apps[lose].ID, key+"-retry", mysql)
	must(err)
	update, err := s.Register(ctx, second.Token, apps[0].ID, key+"-update", static)
	must(err)
	replacement := node
	replacement.Replace = update.ID
	_, err = s.Register(ctx, a.Token, apps[0].ID, key+"-replace", replacement)
	if !errors.Is(err, appquota.ErrBackend) {
		t.Fatal("invalid replacement", err)
	}
	existing, err := s.Status(ctx, a.Token, update.ID)
	must(err)
	if existing.Status != "waiting_upload" {
		t.Fatal("denial cancelled original release")
	}
	verify(update)
	back, err := s.Restore(ctx, a.Token, apps[0].ID, key+"-same-class", publish.Rollback{Current: update.ID, Ordinal: live.Ordinal})
	must(err)
	if back.Runtime != "vite" || back.Restored != live.Ordinal {
		t.Fatal("same-class rollback")
	}
	usage(second, 11, 10, 1)
	pg.Migration = strings.Repeat("b", 64)
	own, err := create(b.Token, 0)
	must(err)
	first, err := s.Register(ctx, b.Token, own.ID, key, pg)
	must(err)
	usage(b, 1, 0, 1)
	exec("UPDATE releases SET upload_expires_at=now()-interval '1 hour' WHERE id=$1", first.ID)
	must(s.Sweep(ctx))
	usage(b, 1, 0, 0)
	pending, err := s.Register(ctx, b.Token, own.ID, key+"-sqlite", sqlite)
	must(err)
	exec(`INSERT INTO service_storage(service_id,cluster_id,node_id,sqlite_file)
         SELECT service_id,'test','node','app.db' FROM releases WHERE id=$1`, pending.ID)
	exec("UPDATE releases SET status='failed' WHERE id=$1", pending.ID)
	usage(b, 1, 0, 1)
	_, err = s.Create(ctx, b.Token, "quota-typed-backend", publish.Create{Name: "second", Runtime: "node"})
	if !errors.Is(err, appquota.ErrBackend) {
		t.Fatal("typed create should reject before reserving an ID", err)
	}
	usage(b, 1, 0, 1)
	_, err = auth.Invite(ctx, db, "revoke", a.Email)
	must(err)
	_, err = sessions.Me(ctx, a.Token)
	if !errors.Is(err, auth.ErrDenied) {
		t.Fatal("revoked identity", err)
	}
	if signup {
		if _, err := sessions.Start(ctx, auth.Start{Email: a.Email, RequestHash: strings.Repeat("0", 64)}, "local"); !errors.Is(err, auth.ErrDenied) {
			t.Fatal("signup revived revoked access", err)
		}
		_, err = auth.Invite(ctx, db, "grant", a.Email)
		must(err)
	}
	again := login(a.Email)
	usage(again, 11, 10, 1)
	// The same verified pointer and backend bindings count while offline.
	exec("UPDATE services SET desired_state='sleeping',generation=generation+1 WHERE app_id IN ($1,$2)", apps[2].ID, apps[lose].ID)
	usage(again, 11, 10, 1)
	paused, err := s.Get(ctx, again.Token, apps[2].ID)
	must(err)
	if _, err = s.SetAvailability(ctx, b.Token, paused.ID, publish.AvailabilityChange{Action: "resume", Verified: paused.Verified, Generation: paused.Generation}); !errors.Is(err, auth.ErrNotFound) {
		t.Fatal("foreign resume", err)
	}
	exec("UPDATE services SET desired_state='running' WHERE app_id IN ($1,$2)", apps[2].ID, apps[lose].ID)

	t.Run("delete and reuse slots", func(t *testing.T) {
		ctx := t.Context()
		id := apps[1].ID
		snapshot, err := s.Get(ctx, again.Token, id)
		must(err)
		in := publish.DeleteRequest{Confirm: id, Latest: snapshot.Latest, Verified: snapshot.Verified}
		request := func(token string, in publish.DeleteRequest, code int) {
			data, _ := json.Marshal(in)
			req := httptest.NewRequest("POST", "/v1/apps/"+id+"/delete", bytes.NewReader(data))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != code {
				t.Fatalf("delete returned %d, want %d", w.Code, code)
			}
		}
		request("", in, 401)
		request(a.Token, in, 401)
		request(b.Token, in, 404)
		request(again.Token, publish.DeleteRequest{}, 400)
		request(again.Token, publish.DeleteRequest{Confirm: id}, 409)
		usage(again, 11, 10, 1)
		peer := login(a.Email)
		started := make(chan struct{})
		replies := make(chan error, 2)
		for _, tok := range []string{again.Token, peer.Token} {
			go func() { <-started; _, err := s.Delete(ctx, tok, id, in); replies <- err }()
		}
		close(started)
		must(<-replies)
		must(<-replies)
		request(again.Token, in, 200)
		request(b.Token, in, 404)
		usage(again, 10, 9, 1)
		if _, err = s.Get(ctx, again.Token, id); !errors.Is(err, auth.ErrNotFound) {
			t.Fatal("deleted app exposed", err)
		}
		if _, err = s.Register(ctx, again.Token, id, key+"-deleted", static); !errors.Is(err, auth.ErrNotFound) {
			t.Fatal("published to tombstone", err)
		}
		newApp, err := create(again.Token, 33)
		must(err)
		rel, err := s.Register(ctx, again.Token, newApp.ID, key+"-reuse", static)
		must(err)
		usage(again, 11, 10, 1)
		if _, err = s.Delete(ctx, again.Token, newApp.ID, publish.DeleteRequest{Confirm: newApp.ID, Latest: rel.ID}); !errors.Is(err, publish.ErrConflict) {
			t.Fatal("pending upload deleted", err)
		}
		data := publish.DeleteRequest{Confirm: own.ID, Latest: pending.ID}
		if _, err = s.Delete(ctx, b.Token, own.ID, data); !errors.Is(err, publish.ErrConflict) {
			t.Fatal("deleted data without approval", err)
		}
		data.Data = true
		result, err := s.Delete(ctx, b.Token, own.ID, data)
		must(err)
		if result.Quota == nil || result.Quota.Backend != 0 {
			t.Fatal("missing updated quota")
		}
		usage(b, 0, 0, 0)
		newDB, err := s.Create(ctx, b.Token, "create-after-delete", publish.Create{Name: "new-db", Runtime: "node"})
		must(err)
		_, err = s.Register(ctx, b.Token, newDB.ID, key+"-new-db", sqlite)
		must(err)
		usage(b, 1, 0, 1)
		// No real container host. A broken worker must leave both cleanups retryable.
		dir := t.TempDir()
		t.Setenv("PATH", dir)
		q := publisher.Queue{DB: db}
		swarm := publisher.Swarm{Cluster: "test", Node: "node"}
		if q.CleanupDeleted(ctx, swarm) == nil {
			t.Fatal("cleanup accepted missing engine")
		}
		exec("UPDATE jobs SET not_before=now() WHERE kind='cleanup'")
		must(os.WriteFile(dir+"/docker", []byte("#!/bin/sh\ncase \"$1:$2\" in info:--format) echo node;; *:ls) exit 0;; *) exit 2;; esac\n"), 0700))
		for range 2 {
			must(q.CleanupDeleted(ctx, swarm))
		}
		var n int
		must(db.pool.QueryRow(ctx, "SELECT count(*) FROM apps WHERE status='deleted'").Scan(&n))
		if n != 2 {
			t.Fatal("cleanup count", n)
		}
		request(again.Token, in, 200)
		usage(again, 11, 10, 1)
	})
}
