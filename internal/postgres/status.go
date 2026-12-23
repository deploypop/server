package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// AppStatus separates the last attempt, the verified release and what the
// runtime last reported. A new app may have no service or releases yet.
type AppStatus struct {
	Name            string
	Hostname        *string
	LatestOrdinal   *int64
	LatestStatus    *string
	VerifiedOrdinal *int64
	ObservedState   *string
}

var ErrAppNotFound = errors.New("app not found")

// StatusForUser requires a server-authenticated user ID, never a request field.
// Hidden and missing apps deliberately produce the same error.
func (s *Store) StatusForUser(ctx context.Context, userID, appID string) (AppStatus, error) {
	const query = `
 SELECT a.name, s.hostname, latest.ordinal, latest.status, verified.ordinal, s.observed_state
 FROM apps a
 JOIN workspaces w ON w.id = a.workspace_id
 JOIN workspace_members m ON m.workspace_id = w.id
 JOIN users u ON u.id = m.user_id
 LEFT JOIN services s ON s.app_id = a.id AND s.environment = 'production' AND s.kind = 'web'
 LEFT JOIN releases verified ON verified.id = s.verified_release_id
 LEFT JOIN LATERAL (
   SELECT ordinal, status FROM releases WHERE service_id = s.id ORDER BY ordinal DESC LIMIT 1
 ) latest ON true
 WHERE a.id = $1 AND u.id = $2 AND u.status = 'active' AND w.status = 'active'
   AND m.status = 'active' AND m.role = 'owner' AND a.status <> 'deleted'`
	var a AppStatus
	err := s.pool.QueryRow(ctx, query, appID, userID).Scan(&a.Name, &a.Hostname, &a.LatestOrdinal, &a.LatestStatus, &a.VerifiedOrdinal, &a.ObservedState)
	if errors.Is(err, pgx.ErrNoRows) {
		return AppStatus{}, ErrAppNotFound
	}
	if err != nil {
		return AppStatus{}, err
	}
	return a, nil
}
