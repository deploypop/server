package publish

import (
	"context"
	"errors"
	"strconv"

	"github.com/deploypop/server/internal/auth"
	"github.com/jackc/pgx/v5"
)

type AvailabilityChange struct {
	Action     string `json:"action"`
	Verified   string `json:"verified_release_id"`
	Generation int64  `json:"generation"`
}

// SetAvailability operates on the reviewed version, never on a name or a
// container supplied by a client. Keep the verified pointer and all bindings.
func (s *Service) SetAvailability(ctx context.Context, token, id string, in AvailabilityChange) (App, error) {
	var out App
	err := s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
		if !validID.MatchString(id) {
			return auth.ErrNotFound
		}
		if !validID.MatchString(in.Verified) || in.Generation < 1 || (in.Action != "pause" && in.Action != "resume") {
			return auth.ErrInvalid
		}
		var service string
		err := tx.QueryRow(ctx, `SELECT s.id::text FROM services s JOIN apps a ON a.id=s.app_id
   WHERE a.id=$1 AND a.workspace_id=$2 AND a.status='active' FOR UPDATE OF s,a`, id, me.WorkspaceID).Scan(&service)
		if errors.Is(err, pgx.ErrNoRows) {
			return auth.ErrNotFound
		}
		if err != nil {
			return err
		}
		a, err := app(ctx, tx, me, id)
		if err != nil {
			return err
		}
		if !s.PublisherEnabled || a.Verified != in.Verified || a.Active != "" {
			return ErrConflict
		}
		// Only replay the immediately preceding request for the same direction.
		if a.Generation == in.Generation+1 && (in.Action == "pause" && (a.Availability == "pausing" || a.Availability == "offline" || a.Availability == "pause_failed") ||
			in.Action == "resume" && (a.Availability == "resuming" || a.Availability == "online" || a.Availability == "resume_failed")) {
			out = a
			return nil
		}
		if a.Generation != in.Generation || a.changing() {
			return ErrConflict
		}
		kind := "sleep"
		if in.Action == "resume" {
			kind = "wake"
		}
		if kind == "wake" && a.Availability == "online" || kind == "sleep" && a.Availability == "offline" {
			out = a
			return nil
		}
		// Both changes close public routing. Only a successful private probe can
		// reopen it. Normal publishing and the runtime monitor skip sleeping apps.
		_, err = tx.Exec(ctx, `WITH changed AS (
    UPDATE services SET desired_state='sleeping',generation=generation+1 WHERE id=$1 RETURNING generation
   ), queued AS (
    INSERT INTO jobs(service_id,release_id,kind,dedupe_key,expected_generation)
    SELECT $1,$2,$3,$4,generation FROM changed RETURNING id)
   INSERT INTO events(app_id,service_id,release_id,job_id,actor_id,type)
   SELECT $5,$1,$2,id,$6,$7 FROM queued`, service, a.Verified, kind, "availability:"+strconv.FormatInt(a.Generation+1, 10), id, me.UserID, "app."+in.Action)
		if err != nil {
			return err
		}
		out, err = app(ctx, tx, me, id)
		return err
	})
	return out, err
}

func (a App) changing() bool { return a.Availability == "pausing" || a.Availability == "resuming" }
