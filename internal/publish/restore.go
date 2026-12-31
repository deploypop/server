package publish

import (
	"bytes"
	"context"
	"errors"

	"github.com/deploypop/server/internal/appquota"
	"github.com/deploypop/server/internal/auth"
	"github.com/jackc/pgx/v5"
)

type Rollback struct {
	Ordinal int64  `json:"ordinal"`
	Current string `json:"verified_release_id"`
}
type Revision struct {
	Ordinal  int64  `json:"ordinal"`
	Status   string `json:"status"`
	Current  bool   `json:"current"`
	Restored int64  `json:"restored_from,omitempty"`
}

func (s *Service) History(ctx context.Context, token, appID string) ([]Revision, error) {
	var out []Revision
	err := s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
		if _, err := app(ctx, tx, me, appID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT r.ordinal,r.status,coalesce(s.verified_release_id=r.id,false),coalesce(old.ordinal,0)
 FROM services s JOIN releases r ON r.service_id=s.id LEFT JOIN releases old ON old.id=r.restore_from
 WHERE s.app_id=$1 AND s.workspace_id=$2 ORDER BY r.ordinal DESC LIMIT 100`, appID, me.WorkspaceID)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Revision])
		return err
	})
	return out, err
}

// Rollback creates a new release, never mutates history or restores user data.
func (s *Service) Restore(ctx context.Context, token, appID, key string, in Rollback) (Release, error) {
	if !validID.MatchString(appID) {
		return Release{}, auth.ErrNotFound
	}
	if !validKey.MatchString(key) || in.Ordinal <= 0 || !validID.MatchString(in.Current) {
		return Release{}, auth.ErrInvalid
	}
	var out Release
	err := s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
		var service, current, id string
		var generation int64
		var paused bool
		err := tx.QueryRow(ctx, `SELECT s.id::text,coalesce(s.verified_release_id::text,''),s.generation,s.desired_state='sleeping' FROM services s JOIN apps a ON s.app_id=a.id
 WHERE a.id=$1 AND a.workspace_id=$2 AND a.status='active' FOR UPDATE OF s,a`, appID, me.WorkspaceID).Scan(&service, &current, &generation, &paused)
		if errors.Is(err, pgx.ErrNoRows) {
			return auth.ErrNotFound
		}
		if err != nil {
			return err
		}
		hash := fingerprint(in)
		var prev []byte
		err = tx.QueryRow(ctx, "SELECT id::text,request_hash FROM releases WHERE service_id=$1 AND actor_id=$2 AND request_key=$3", service, me.UserID, key).Scan(&id, &prev)
		if err == nil {
			if !bytes.Equal(hash, prev) {
				return ErrConflict
			}
			out, err = release(ctx, tx, me, id)
			return err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if paused || current != in.Current {
			return ErrConflict
		}
		if s.sessions.HostedCreator(me.Email) {
			var runtime string
			err = tx.QueryRow(ctx, `SELECT runtime FROM releases WHERE service_id=$1 AND ordinal=$2 AND status='verified' AND runtime IS NOT NULL`, service, in.Ordinal).Scan(&runtime)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrConflict
			}
			if err != nil {
				return err
			}
			if err = appquota.Check(ctx, tx, me.WorkspaceID, appID, runtime); err != nil {
				return err
			}
		}
		if err = replacePending(ctx, tx, service, ""); err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `INSERT INTO releases(workspace_id,service_id,actor_id,session_id,ordinal,request_key,request_hash,kind,restore_from,runtime,image_digest,config_version,policy_version,status,sqlite_file,database_engine,workload,plugin_revision)
  SELECT r.workspace_id,r.service_id,$2,$3,(SELECT max(ordinal)+1 FROM releases WHERE service_id=$1),$4,$5,'restore',r.id,r.runtime,r.image_digest,cur.config_version,cur.policy_version,'built',r.sqlite_file,r.database_engine,r.workload,r.plugin_revision
  FROM releases r JOIN releases cur ON cur.id=$6 AND cur.service_id=r.service_id
  WHERE r.service_id=$1 AND r.ordinal=$7 AND r.id<>cur.id AND r.status='verified' AND r.runtime IS NOT NULL AND r.policy_version=cur.policy_version AND r.sqlite_file IS NOT DISTINCT FROM cur.sqlite_file
 AND r.database_engine IS NOT DISTINCT FROM cur.database_engine
 AND NOT EXISTS (SELECT FROM service_databases WHERE service_id=$1 AND engine IS DISTINCT FROM r.database_engine)
 AND NOT EXISTS (SELECT FROM service_storage WHERE service_id=$1 AND sqlite_file IS DISTINCT FROM r.sqlite_file) RETURNING id::text`,
			service, me.UserID, me.SessionID, key, hash, current, in.Ordinal).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if err = s.configure(ctx, tx, service, id, nil, true); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO jobs(service_id,release_id,kind,dedupe_key,expected_generation) VALUES($1,$2,'deploy',$3,$4)`, service, id, "deploy:"+id, generation)
		if err != nil {
			return err
		}
		out, err = release(ctx, tx, me, id)
		return err
	})
	return out, err
}
