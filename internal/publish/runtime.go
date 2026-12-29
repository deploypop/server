package publish

import (
	"context"
	"time"

	"github.com/deploypop/server/internal/auth"
	"github.com/jackc/pgx/v5"
)

type Runtime struct {
	State     string     `json:"state"`
	Ordinal   int64      `json:"ordinal,omitempty"`
	Observed  *time.Time `json:"observed_at,omitempty"`
	Reason    string     `json:"reason,omitempty"`
	Incident  *time.Time `json:"incident_at,omitempty"`
	Recovered *time.Time `json:"recovered_at,omitempty"`
	LogsAt    *time.Time `json:"logs_at,omitempty"`
	Lines     []string   `json:"lines,omitempty"`
}

// Runtime never accepts a Swarm identifier from the client. Resolve both the
// service and its current version within the caller's workspace.
func (s *Service) Runtime(ctx context.Context, token, id string, logs bool) (Runtime, error) {
	var result Runtime
	err := s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
		if _, err := app(ctx, tx, me, id); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT CASE
   WHEN r.id IS NULL THEN 'unpublished'
   WHEN s.desired_state='sleeping' THEN CASE WHEN s.observed_state='sleeping' THEN 'sleeping' ELSE 'unknown' END
   WHEN x.service_id IS NULL OR s.observed_at IS NULL OR s.observed_at<clock_timestamp()-interval '30 seconds' THEN 'unknown'
   ELSE s.observed_state END, coalesce(r.ordinal,0),s.observed_at,coalesce(x.reason,''),x.incident_at,x.recovered_at,
   CASE WHEN $3 AND x.logs_at>now()-interval '24 hours' THEN x.logs_at END,
   CASE WHEN $3 AND x.logs_at>now()-interval '24 hours' THEN x.lines END
   FROM services s JOIN apps a ON s.app_id=a.id
   LEFT JOIN releases r ON r.id=s.verified_release_id
   LEFT JOIN runtime_snapshots x ON x.service_id=s.id AND x.release_id=r.id
   WHERE a.id=$1 AND a.workspace_id=$2 AND a.status='active'`, id, me.WorkspaceID, logs).
			Scan(&result.State, &result.Ordinal, &result.Observed, &result.Reason, &result.Incident, &result.Recovered, &result.LogsAt, &result.Lines)
	})
	return result, err
}
