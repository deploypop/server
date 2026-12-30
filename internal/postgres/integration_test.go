//go:build integration

package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func testDSN(t *testing.T) string {
	t.Helper()
	socket := os.Getenv("DEPLOYPOP_TEST_SOCKET")
	if !regexp.MustCompile(`^/tmp/deploypop-test\.[a-zA-Z0-9]+$`).MatchString(socket) {
		t.Fatal("run make integration to create a disposable cluster")
	}
	return "postgres://deploypop_test@/postgres?sslmode=disable&host=" + socket
}

func TestPlatform(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	db, err := Open(ctx, testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if db.Ready(ctx) == nil {
		t.Fatal("empty database reported ready")
	}
	t.Run("migration", func(t *testing.T) {
		type result struct {
			n   int
			err error
		}
		done := make(chan result, 2)
		for range 2 {
			go func() { n, err := db.Migrate(ctx); done <- result{n, err} }()
		}
		a, b := <-done, <-done
		if a.err != nil || b.err != nil || a.n+b.n != len(migrations) {
			t.Fatalf("migration results: %d %v, %d %v", a.n, a.err, b.n, b.err)
		}
		if err := db.Ready(ctx); err != nil {
			t.Fatal(err)
		}
		bad := append([]migration(nil), migrations...)
		bad[0].checksum = "changed"
		if _, err := db.apply(ctx, bad); err == nil {
			t.Fatal("checksum mismatch accepted")
		}
		bad = append(migrations, migration{"migrations/999_bad.sql", "CREATE TABLE must_rollback(n int); SELECT 1/0", "bad"})
		if _, err := db.apply(ctx, bad); err == nil {
			t.Fatal("invalid migration accepted")
		}
		var rolledBack bool
		if err := db.pool.QueryRow(ctx, "SELECT to_regclass('deploypop.must_rollback') IS NULL").Scan(&rolledBack); err != nil || !rolledBack {
			t.Fatal("migration was not atomic", err)
		}
	})
	if t.Failed() {
		return
	}
	t.Run("isolate blocked writers", func(t *testing.T) {
		reads, err := Open(ctx, testDSN(t))
		if err != nil {
			t.Fatal(err)
		}
		defer reads.Close()
		for range db.pool.Config().MaxConns {
			conn, err := db.pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Release()
		}
		blocked, release := context.WithTimeout(ctx, 150*time.Millisecond)
		defer release()
		if db.Ready(blocked) == nil || !errors.Is(blocked.Err(), context.DeadlineExceeded) {
			t.Fatal("shared pool did not saturate")
		}
		start := time.Now()
		independent, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := reads.Ready(independent); err != nil {
			t.Fatal(err)
		}
		t.Log("all normal connections held, independent readiness", time.Since(start))
	})
	t.Run("constraints", func(t *testing.T) { constraints(t, ctx, db) })
	t.Run("auth", func(t *testing.T) { loginTests(t, db) })
	t.Run("invitations", func(t *testing.T) { invitationTests(t, db) })
	t.Run("publish", func(t *testing.T) { publishTests(t, db) })
	t.Run("social", func(t *testing.T) { socialTests(t, db) })
	if _, err := db.pool.Exec(ctx, "CREATE DATABASE deploypop_smoke"); err != nil {
		t.Fatal(err)
	}
}

func constraints(t *testing.T, ctx context.Context, db *Store) {
	t.Helper()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	reject := func(want, sql string, args ...any) {
		t.Helper()
		_, err := db.pool.Exec(ctx, sql, args...)
		var e *pgconn.PgError
		if !errors.As(err, &e) || e.Code != want {
			t.Fatalf("expected SQLSTATE %s, got %v", want, err)
		}
	}
	id := func(sql string, args ...any) string {
		t.Helper()
		var v string
		if err := db.pool.QueryRow(ctx, sql+" RETURNING id::text", args...).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	const digest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const appSQL = "INSERT INTO apps(workspace_id,created_by,name,create_key,request_hash) VALUES ($1,$2,'Board','first',sha256('demo'))"
	const serviceSQL = "INSERT INTO services(workspace_id,app_id,hostname) VALUES ($1,$2,$3)"
	const releaseSQL = `INSERT INTO releases(workspace_id,service_id,actor_id,ordinal,request_key,request_hash,policy_version,status,source_digest,image_digest)
 VALUES ($1,$2,$3,$4,$5,sha256('demo'),1,$6,$7,$7)`
	type fixture struct{ u, w, a, s, r string }
	seed := func(n int) fixture {
		email := fmt.Sprintf("owner%d@example.test", n)
		u := id("INSERT INTO users(email,email_key,verified_at) VALUES ($1,$1,now())", email)
		reject("23503", "INSERT INTO workspaces(personal_owner_id) VALUES ($1)", u)
		a := id(`WITH w AS (INSERT INTO workspaces(personal_owner_id) VALUES ($1) RETURNING id,personal_owner_id),
  m AS (INSERT INTO workspace_members(workspace_id,user_id) SELECT id,personal_owner_id FROM w)
  INSERT INTO apps(workspace_id,created_by,name,create_key,request_hash) SELECT id,personal_owner_id,'Board','first',sha256('demo') FROM w`, u)
		var w string
		if err := db.pool.QueryRow(ctx, "SELECT workspace_id::text FROM apps WHERE id=$1", a).Scan(&w); err != nil {
			t.Fatal(err)
		}
		s := id(serviceSQL, w, a, fmt.Sprintf("board%d.example.test", n))
		r := id(releaseSQL, w, s, u, 1, "one", "deploying", digest)
		return fixture{u, w, a, s, r}
	}
	a, b := seed(1), seed(2)
	reject("23505", appSQL, a.w, a.u)
	reject("23503", appSQL, b.w, a.u)
	reject("23503", "UPDATE services SET workspace_id=$1 WHERE id=$2", b.w, a.s)
	reject("23505", serviceSQL, a.w, a.a, "duplicate.example.test")
	reject("23505", releaseSQL, a.w, a.s, a.u, 2, "two", "queued", digest)
	reject("23503", "UPDATE services SET verified_release_id=$1 WHERE id=$2", a.r, a.s)
	reject("23503", "UPDATE releases SET status='verified' WHERE id=$1", a.r)
	const deploy = `INSERT INTO deployments(service_id,release_id,operation_id,cluster_id,swarm_service_id,spec_version,desired_digest,state,verified_at,evidence)
 VALUES ($1,$2,gen_random_uuid(),'test','svc',1,$3,'verified',now(),'{"version":"v1"}')`
	exec(deploy, a.s, a.r, digest)
	reject("23505", deploy, a.s, a.r, digest)
	exec("UPDATE releases SET status='verified' WHERE id=$1", a.r)
	exec("UPDATE services SET verified_release_id=$1 WHERE id=$2", a.r, a.s)
	reject("23503", "UPDATE services SET verified_release_id=$1 WHERE id=$2", a.r, b.s)
	reject("23505", releaseSQL, a.w, a.s, a.u, 2, "one", "failed", digest)
	r2 := id(releaseSQL, a.w, a.s, a.u, 2, "two", "failed", digest)
	status, err := db.StatusForUser(ctx, a.u, a.a)
	if err != nil || status.LatestOrdinal == nil || *status.LatestOrdinal != 2 || status.LatestStatus == nil || *status.LatestStatus != "failed" || status.VerifiedOrdinal == nil || *status.VerifiedOrdinal != 1 {
		t.Fatalf("failed update hid verified release: %+v %v", status, err)
	}
	if _, err := db.StatusForUser(ctx, b.u, a.a); !errors.Is(err, ErrAppNotFound) {
		t.Fatal("cross-workspace app visible", err)
	}
	exec("UPDATE workspace_members SET status='disabled' WHERE workspace_id=$1", b.w)
	if _, err := db.StatusForUser(ctx, b.u, b.a); !errors.Is(err, ErrAppNotFound) {
		t.Fatal("disabled membership still has access", err)
	}
	const restore = `INSERT INTO releases(workspace_id,service_id,actor_id,ordinal,request_key,request_hash,policy_version,status,kind,restore_from,image_digest)
 VALUES ($1,$2,$3,3,'restore',sha256('demo'),1,'queued','restore',$4,$5)`
	exec("UPDATE releases SET status='failed' WHERE id=$1", b.r)
	reject("23503", restore, b.w, b.s, b.u, a.r, digest)
	reject("23503", restore, a.w, a.s, a.u, r2, digest)
	exec(restore, a.w, a.s, a.u, a.r, digest)
	const job = "INSERT INTO jobs(service_id,release_id,kind,dedupe_key,expected_generation) VALUES ($1,$2,'build','build-2',0)"
	j := id(job, a.s, r2)
	reject("23505", job, a.s, r2)
	reject("23514", "UPDATE jobs SET state='leased' WHERE id=$1", j)
	reject("23503", "INSERT INTO events(app_id,service_id,job_id,type) VALUES ($1,$2,$3,'failed')", b.a, b.s, j)
	reject("23514", "INSERT INTO usage_buckets VALUES ('global','global','build',now(),1,2,2)")
}
