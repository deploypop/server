package publish

import (
	"context"
	"errors"

	"github.com/deploypop/server/internal/appquota"
	"github.com/deploypop/server/internal/auth"
	"github.com/jackc/pgx/v5"
)

// Only opaque control-plane identities and the last reviewed state cross the API.
// A failed first release can already own a volume, even without a live URL.
type DeleteRequest struct {
	Confirm  string `json:"confirm_app_id"`
	Latest   string `json:"latest_release_id"`
	Verified string `json:"verified_release_id"`
	Label    string `json:"subdomain"`
	Data     bool   `json:"delete_data"`
}
type Deleted struct {
	ID    string          `json:"app_id"`
	Quota *appquota.Usage `json:"app_quota,omitempty"`
}

func (s *Service) Delete(ctx context.Context, token, id string, in DeleteRequest) (Deleted, error) {
	var out Deleted
	err := s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
		if !validID.MatchString(id) {
			return auth.ErrNotFound
		}
		if in.Confirm != id {
			return auth.ErrInvalid
		}
		var service, status string
		err := tx.QueryRow(ctx, `SELECT s.id::text,a.status FROM services s JOIN apps a ON a.id=s.app_id
   WHERE a.id=$1 AND a.workspace_id=$2 AND a.status IN ('active','deleting','deleted') FOR UPDATE OF s,a`, id, me.WorkspaceID).Scan(&service, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return auth.ErrNotFound
		}
		if err != nil {
			return err
		}
		if err = appquota.Lock(ctx, tx, me.WorkspaceID); err != nil {
			return err
		}
		if status == "active" {
			a, err := app(ctx, tx, me, id)
			if err != nil {
				return err
			}
			if a.changing() || a.Active != "" || a.Latest != in.Latest || a.Verified != in.Verified || a.Subdomain != in.Label {
				return ErrConflict
			}
			if a.Persistent && !in.Data {
				return ErrConflict
			}
			if _, err = tx.Exec(ctx, "DELETE FROM custom_domains WHERE app_id=$1", id); err != nil {
				return err
			}
			// 'deleting'  is terminal for client operations. Stop routing and charging
			// together. The publisher retains immutable bindings for cleanup retries.
			if _, err = tx.Exec(ctx, "UPDATE apps SET status='deleting' WHERE id=$1", id); err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `UPDATE services SET desired_state='stopped',generation=generation+1 WHERE id=$1`, service); err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `WITH queued AS (
     INSERT INTO jobs(service_id,kind,dedupe_key,expected_generation)
     SELECT id,'cleanup','delete-app',generation FROM services WHERE id=$1 RETURNING id)
    INSERT INTO events(app_id,service_id,actor_id,job_id,type)
    SELECT $2,$1,$3,id,'app_deleted' FROM queued`, service, id, me.UserID); err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `UPDATE releases SET source_expires_at=now() WHERE service_id=$1 AND source_ref IS NOT NULL`, service); err != nil {
				return err
			}
		}
		out.ID = id
		if s.sessions.HostedCreator(me.Email) {
			out.Quota, err = appquota.Current(ctx, tx, me.WorkspaceID)
		}
		return err
	})
	return out, err
}
