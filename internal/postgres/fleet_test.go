//go:build integration

package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/deploypop/server/internal/platform"
	"github.com/jackc/pgx/v5"
)

// The same database code is used by the publisher. No Docker emulation here:
// the logical fleet tests exercise reservations, not container throughput.
func TestFleet(t *testing.T) {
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
	_, err = admin.pool.Exec(ctx, "CREATE DATABASE fleet_test")
	must(err)
	db, err := Open(ctx, strings.Replace(testDSN(t), "/postgres?", "/fleet_test?", 1))
	must(err)
	defer db.Close()
	_, err = db.apply(ctx, migrations[:14])
	must(err)
	var w, u string
	must(db.pool.QueryRow(ctx, `WITH u AS (INSERT INTO users(email,email_key,verified_at) VALUES('test@example.test','test@example.test',now()) RETURNING id),
 w AS (INSERT INTO workspaces(personal_owner_id) SELECT id FROM u RETURNING id,personal_owner_id)
 INSERT INTO workspace_members(workspace_id,user_id) SELECT id,personal_owner_id FROM w RETURNING workspace_id::text,user_id::text`).Scan(&w, &u))
	n, err := db.Migrate(ctx)
	must(err)
	if n != len(migrations)-14 {
		t.Fatal("unexpected migration count")
	}
	exec := func(q string, args ...any) { t.Helper(); _, err := db.pool.Exec(ctx, q, args...); must(err) }
	val := func(q string) int { t.Helper(); var x int; must(db.pool.QueryRow(ctx, q).Scan(&x)); return x }
	cluster := strings.Repeat("c", 25)
	var keys []platform.Credential
	add := func(i int) {
		name := fmt.Sprintf("machine-%03d", i)
		member := platform.Member{Name: name, Roles: []string{"manage", "run", "build"}, Cluster: cluster, Swarm: fmt.Sprintf("%025d", i), Capacity: 4}
		ticket, err := platform.Invite(ctx, db, member, i == 0)
		must(err)
		if _, err := platform.Join(ctx, db, name, "wrong"); err == nil {
			t.Fatal("bad join")
		}
		key, err := platform.Join(ctx, db, name, ticket)
		must(err)
		if _, err := platform.Join(ctx, db, name, ticket); err == nil {
			t.Fatal("reused ticket")
		}
		must(key.Heartbeat(ctx, db, 1, 4))
		if key.Heartbeat(ctx, db, 1, 4) == nil {
			t.Fatal("replayed heartbeat")
		}
		keys = append(keys, key)
	}
	for _, count := range []int{1, 2, 3, 5, 30, 64} {
		for len(keys) < count {
			add(len(keys))
		}
		if val("select count(*) from fleet_nodes where state='active'") != count {
			t.Fatal("wrong count")
		}
		var services []string
		for i := 0; i < count; i++ {
			var sid string
			must(db.pool.QueryRow(ctx, `WITH a AS (INSERT INTO apps(workspace_id,created_by,name,create_key,request_hash)
 VALUES($1,$2,'Demo',gen_random_uuid()::text,sha256('test')) RETURNING id,workspace_id)
 INSERT INTO services(workspace_id,app_id,hostname) SELECT workspace_id,id,id::text FROM a RETURNING id::text`, w, u).Scan(&sid))
			services = append(services, sid)
		}
		var wg sync.WaitGroup
		for _, sid := range services {
			for range 2 {
				wg.Go(func() {
					err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error { _, err := platform.Place(ctx, tx, sid, cluster, 1); return err })
					if err != nil {
						t.Error(err)
					}
				})
			}
		}
		wg.Wait()
		if val("select count(distinct node) from fleet_placements") != count || val("select count(*) from fleet_placements") != count {
			t.Fatal("unbalanced or duplicate placement")
		}
		exec("DELETE FROM fleet_placements")
		t.Logf("%d logical nodes: %d concurrent requests, %d unique reservations", count, 2*count, count)
	}
	leader := platform.Leader{Credential: keys[0]}
	other := platform.Leader{Credential: keys[1]}
	must(leader.Elect(ctx, db))
	if other.Elect(ctx, db) == nil {
		t.Fatal("double leader")
	}
	must(leader.Elect(ctx, db))
	scope := platform.FencedDB{DB: db, Leader: leader, Node: keys[2].Name, Cluster: cluster}
	guard := func(ctx context.Context) error {
		tx, err := scope.Begin(ctx)
		if err != nil {
			return err
		}
		return tx.Rollback(ctx)
	}
	must(guard(ctx))
	exec("UPDATE fleet_control SET valid_until=now()-interval '1 second'")
	must(other.Elect(ctx, db))
	if other.Term <= leader.Term || leader.Elect(ctx, db) == nil || guard(ctx) == nil {
		t.Fatal("old term survived")
	}
	must(platform.Change(ctx, db, keys[1].Name, "revoke"))
	if keys[1].Heartbeat(ctx, db, 2, 4) == nil || other.Elect(ctx, db) == nil {
		t.Fatal("revoked node returned")
	}
	for _, k := range keys[2:12] {
		must(platform.Change(ctx, db, k.Name, "drain"))
		must(platform.Change(ctx, db, k.Name, "leave"))
	}
	exec("UPDATE fleet_nodes SET seen=now()-interval '30 seconds' WHERE name<'machine-020'")
	for _, k := range keys[20:30] {
		must(k.Heartbeat(ctx, db, 2, 0))
	}
	pick := func(cost int) (string, error) {
		var node string
		err := db.pool.QueryRow(ctx, "select fleet_pick($1,$2) where fleet_pick($1,$2) is not null", cluster, cost).Scan(&node)
		return node, err
	}
	if node, err := pick(1); err != nil || node != "machine-030" {
		t.Fatal("unhealthy target", node, err)
	}
	if _, err := pick(5); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("overcommit")
	}
	must(keys[0].Heartbeat(ctx, db, 2, 4))
	if node, err := pick(1); err != nil || node != keys[0].Name {
		t.Fatal("rejoin")
	}
	t.Log("64 nodes: 10 left, 1 revoked, 9 expired, 10 overloaded, 34 eligible; fresh heartbeat readmitted")

	// SIGSTOP can strand an idle transaction after the last successful guard.
	// Leave it open deliberately. The database itself must break the lock.
	t.Run("paused_controller_lock", func(t *testing.T) {
		fresh := platform.Leader{Credential: keys[0]}
		next := platform.Leader{Credential: keys[30]}
		if err := fresh.Elect(ctx, db); err != nil {
			t.Fatal(err)
		}
		scope.Leader = fresh
		scope.Node = keys[0].Name
		orphan, err := scope.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer orphan.Rollback(ctx)
		deadline, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		for {
			if err = next.Heartbeat(deadline, db, time.Now().UnixNano(), 4); err != nil {
				t.Fatal(err)
			}
			err = next.Elect(deadline, db)
			if err == nil {
				break
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				t.Fatal(err)
			}
			time.Sleep(250 * time.Millisecond)
		}
		if next.Term <= fresh.Term || orphan.Commit(ctx) == nil || guard(ctx) == nil {
			t.Fatal("stale controller could commit")
		}
	})
}
