package publish

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"

	"github.com/deploypop/server/internal/build"
	"github.com/jackc/pgx/v5"
)

// The lease is a random per-attempt capability, independent of the agent key.
const eligible = `r.source_expires_at>clock_timestamp() AND r.source_ref IS NOT NULL
 AND j.expected_generation=s.generation AND a.status='active' AND w.status='active'
 AND u.status='active' AND m.status='active' AND m.role='owner'
 AND c.revoked_at IS NULL AND c.expires_at>clock_timestamp()
 AND c.last_used_at>clock_timestamp()-interval '7 days'`

const joins = ` FROM jobs j JOIN releases r ON r.id=j.release_id JOIN services s ON s.id=r.service_id
 JOIN apps a ON a.id=s.app_id JOIN workspaces w ON w.id=a.workspace_id
 JOIN users u ON u.id=r.actor_id JOIN workspace_members m ON m.workspace_id=w.id AND m.user_id=u.id
 JOIN cli_sessions c ON c.id=r.session_id AND c.user_id=u.id `

func (s *Service) next(ctx context.Context) (build.Task, error) {
	var t build.Task
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(74,1)"); err != nil {
			return err
		}
		// One build slot. Recover interrupted attempts, fencing the old owner.
		var busy bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM jobs WHERE kind='build' AND state='leased' AND lease_until>clock_timestamp())").Scan(&busy); err != nil {
			return err
		}
		if busy {
			return nil
		}
		var allowed bool
		err := tx.QueryRow(ctx, `SELECT j.id::text,r.id::text,a.id::text,r.runtime,substr(r.source_digest,8),j.attempt,(`+eligible+`)`+joins+`
  WHERE j.kind='build' AND r.runtime IS NOT NULL AND ((j.state='queued' AND r.status='queued' AND j.not_before<=now())
   OR (j.state='leased' AND r.status='building' AND j.lease_until<=clock_timestamp()))
  ORDER BY j.created_at,j.id LIMIT 1 FOR UPDATE OF j,r SKIP LOCKED`).Scan(&t.ID, &t.Release, &t.App, &t.Runtime, &t.SHA, &t.Attempt, &allowed)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !allowed || t.Attempt >= 3 {
			reason := "BUILD_AUTH_EXPIRED"
			if t.Attempt >= 3 {
				reason = "BUILD_LEASE_EXPIRED"
			}
			err = finish(ctx, tx, t, build.Result{Error: reason}, "")
			t = build.Task{}
			return err
		}
		t.Attempt++
		t.Lease = rand.Text() + rand.Text()
		_, err = tx.Exec(ctx, `WITH picked AS (UPDATE jobs SET state='leased',attempt=$2,lease_owner=$3,lease_until=clock_timestamp()+interval '60 seconds' WHERE id=$1 RETURNING release_id)
   UPDATE releases SET status='building' WHERE id IN (SELECT release_id FROM picked)`, t.ID, t.Attempt, t.Lease)
		return err
	})
	return t, err
}

func lockedTask(ctx context.Context, tx pgx.Tx, lease string) (build.Task, string, error) {
	var t build.Task
	var file string
	err := tx.QueryRow(ctx, `SELECT j.id::text,r.id::text,a.id::text,r.runtime,substr(r.source_digest,8),j.attempt,r.source_ref`+joins+`
  WHERE j.kind='build' AND j.state='leased' AND j.lease_owner=$1 AND j.lease_until>clock_timestamp()
  AND r.status='building' AND `+eligible+` FOR UPDATE OF j,r FOR SHARE OF a,s,w,u,m,c`, lease).Scan(&t.ID, &t.Release, &t.App, &t.Runtime, &t.SHA, &t.Attempt, &file)
	return t, file, err
}

func finish(ctx context.Context, tx pgx.Tx, t build.Task, res build.Result, digest string) error {
	state, phase := "succeeded", "built"
	if res.Error != "" {
		state, phase = "failed", "failed"
	}
	_, err := tx.Exec(ctx, `UPDATE jobs SET state=$2,lease_owner=NULL,lease_until=NULL WHERE id=$1`, t.ID, state)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE releases SET status=$2,error_code=nullif($3,''),image_digest=nullif($4,''),source_expires_at=now(),
  cache_hits=$5,downloads=$6,build_ms=$7 WHERE id=$1`, t.Release, phase, res.Error, digest, res.Hits, res.Downloads, res.Millis)
	if err != nil {
		return err
	}
	if state == "succeeded" {
		_, err = tx.Exec(ctx, `INSERT INTO jobs(service_id,release_id,kind,dedupe_key,expected_generation)
   SELECT service_id,release_id,'deploy',$2,expected_generation FROM jobs WHERE id=$1`, t.ID, "deploy:"+t.Release)
		if err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO events(app_id,service_id,release_id,job_id,actor_id,type)
  SELECT $1,r.service_id,r.id,$2,r.actor_id,$3 FROM releases r WHERE r.id=$4`, t.App, t.ID, "build."+state, t.Release)
	return err
}

func (s *Service) Worker(cfg build.Config) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != "POST" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+cfg.Token)) != 1 {
			w.WriteHeader(401)
			return
		}
		ctx := r.Context()
		if r.URL.Path == "/claim" {
			t, err := s.next(ctx)
			if err != nil {
				w.WriteHeader(503)
				return
			}
			if t.ID == "" {
				w.WriteHeader(204)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(t)
			return
		}
		var res build.Result
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&res) != nil || len(res.Lease) != 52 || res.Hits < 0 || res.Downloads < 0 || res.Millis < 0 {
			w.WriteHeader(400)
			return
		}
		var t build.Task
		var ref string
		err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
			var err error
			t, ref, err = lockedTask(ctx, tx, res.Lease)
			if err == nil && r.URL.Path == "/renew" {
				_, err = tx.Exec(ctx, `UPDATE jobs SET lease_until=clock_timestamp()+interval '60 seconds' WHERE id=$1`, t.ID)
			}
			return err
		})
		if err != nil {
			w.WriteHeader(409)
			return
		}
		switch r.URL.Path {
		case "/renew":
			w.WriteHeader(204)
		case "/source":
			if !objectName.MatchString(ref) {
				w.WriteHeader(409)
				return
			}
			f, err := os.Open(filepath.Join(s.root, ref))
			if err != nil {
				w.WriteHeader(503)
				return
			}
			defer f.Close()
			w.Header().Set("Content-Type", "application/zip")
			_, _ = io.Copy(w, io.LimitReader(f, MaxZIP))
		case "/finish":
			var digest string
			switch res.Error {
			case "":
				digest, err = cfg.Digest(ctx, t)
				if err != nil {
					w.WriteHeader(503)
					return
				}
			case "SOURCE_INVALID", "DEPENDENCY_FAILED", "BUILD_FAILED", "OUTPUT_INVALID", "PUSH_FAILED", "BUILD_TIMEOUT":
			default:
				w.WriteHeader(400)
				return
			}
			err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
				task, _, err := lockedTask(ctx, tx, res.Lease)
				if err != nil {
					return err
				}
				return finish(ctx, tx, task, res, digest)
			})
			if err != nil {
				w.WriteHeader(409)
				return
			}
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
		}
	})
}
