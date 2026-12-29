package publish

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/deploypop/server/internal/build"
	"github.com/deploypop/server/internal/platform"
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

// The old shared key works only before fleet initialization. A draining
// builder may finish its current attempt but cannot claim another one.
func builder(ctx context.Context, tx pgx.Tx, key, legacy string) (string, int, error) {
	var enabled bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM fleet_control)").Scan(&enabled); err != nil {
		return "", 0, err
	}
	if !enabled {
		if key == "" || subtle.ConstantTimeCompare([]byte(key), []byte(legacy)) != 1 {
			return "", 0, platform.ErrFenced
		}
		return "", 1, nil
	}
	var name string
	var slots int
	err := tx.QueryRow(ctx, `SELECT name,CASE WHEN state='active' THEN least(capacity,free_units) ELSE 0 END
 FROM fleet_nodes WHERE identity_hash=$1 AND 'build'=ANY(roles) AND state IN ('active','draining')
 AND seen>clock_timestamp()-interval '20 seconds' FOR SHARE`, platform.Hash(key)).Scan(&name, &slots)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, platform.ErrFenced
	}
	return name, slots, err
}

func (s *Service) next(ctx context.Context, revisions []string, key, legacy string) (build.Task, error) {
	var t build.Task
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(74,1)"); err != nil {
			return err
		}
		name, slots, err := builder(ctx, tx, key, legacy)
		if err != nil {
			return err
		}
		var busy bool
		if err = tx.QueryRow(ctx, `SELECT count(*) >= $2 FROM jobs WHERE kind='build' AND state='leased'
 AND fleet_worker IS NOT DISTINCT FROM nullif($1,'') AND lease_until>clock_timestamp()`, name, slots).Scan(&busy); err != nil || busy {
			return err
		}
		var allowed bool
		err = tx.QueryRow(ctx, `SELECT j.id::text,r.id::text,a.id::text,r.runtime,substr(r.source_digest,8),j.attempt,(`+eligible+`)`+joins+`
  WHERE j.kind='build' AND r.runtime IS NOT NULL
  AND (r.plugin_revision=ANY($1::text[]) OR (r.runtime IN ('static','vite','node') AND
   r.plugin_revision IS NULL))
  AND ((j.state='queued' AND r.status='queued' AND j.not_before<=now())
   OR (j.state='leased' AND r.status='building' AND j.lease_until<=clock_timestamp()))
  ORDER BY j.created_at,j.id LIMIT 1 FOR UPDATE OF j,r SKIP LOCKED`, revisions).Scan(&t.ID, &t.Release, &t.App, &t.Runtime, &t.SHA, &t.Attempt, &allowed)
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
		_, err = tx.Exec(ctx, `WITH picked AS (UPDATE jobs SET state='leased',attempt=$2,fleet_worker=nullif($4,''),lease_owner=$3,lease_until=clock_timestamp()+interval '60 seconds' WHERE id=$1 RETURNING release_id)
   UPDATE releases SET status='building' WHERE id IN (SELECT release_id FROM picked)`, t.ID, t.Attempt, t.Lease, name)
		return err
	})
	return t, err
}

func lockedTask(ctx context.Context, tx pgx.Tx, lease, key, legacy string) (build.Task, string, error) {
	var t build.Task
	var file string
	name, _, err := builder(ctx, tx, key, legacy)
	if err != nil {
		return t, "", err
	}
	err = tx.QueryRow(ctx, `SELECT j.id::text,r.id::text,a.id::text,r.runtime,substr(r.source_digest,8),j.attempt,r.source_ref`+joins+`
  WHERE j.kind='build' AND j.state='leased' AND j.lease_owner=$1 AND j.fleet_worker IS NOT DISTINCT FROM nullif($2,'') AND j.lease_until>clock_timestamp()
  AND r.status='building' AND `+eligible+` FOR UPDATE OF j,r FOR SHARE OF a,s,w,u,m,c`, lease, name).Scan(&t.ID, &t.Release, &t.App, &t.Runtime, &t.SHA, &t.Attempt, &file)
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
		key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if r.Method != "POST" || !ok || len(key) != 64 {
			w.WriteHeader(401)
			return
		}
		ctx := r.Context()
		if r.URL.Path == "/claim" {
			revisions := []string{}
			if header := r.Header.Get("X-Deploypop-Plugins"); header != "" {
				revisions = strings.Split(header, ",")
				if len(revisions) > 64 {
					w.WriteHeader(400)
					return
				}
				for _, rev := range revisions {
					if !validDigest.MatchString(rev) {
						w.WriteHeader(400)
						return
					}
				}
			}
			t, err := s.next(ctx, revisions, key, cfg.Token)
			if errors.Is(err, platform.ErrFenced) {
				w.WriteHeader(401)
				return
			}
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
			t, ref, err = lockedTask(ctx, tx, res.Lease, key, cfg.Token)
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
			data, err := s.source(ref, t.SHA)
			if err != nil {
				w.WriteHeader(503)
				return
			}

			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(data)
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
				task, _, err := lockedTask(ctx, tx, res.Lease, key, cfg.Token)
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
