package publisher

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// WarmTarget is read-only. Never export the database URL or a candidate route.
type WarmTarget struct {
	App, Site, Release, Digest string
	Ordinal                    int64
}

func (q Queue) WarmTarget(ctx context.Context, app string) (t WarmTarget, err error) {
	err = pgx.BeginFunc(ctx, q.DB, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT a.id::text,s.site_url,r.id::text,d.desired_digest,r.ordinal
 FROM apps a JOIN workspaces w ON a.workspace_id=w.id
 JOIN services s ON s.app_id=a.id
 JOIN releases r ON r.id=s.verified_release_id AND r.service_id=s.id
 JOIN deployments d ON d.release_id=r.id AND d.service_id=s.id
 WHERE a.id=$1 AND a.status='active' AND w.status='active' AND s.desired_state='running'
 AND r.runtime IN ('static','vite') AND r.status='verified' AND d.state='verified'
 AND d.retired_at IS NULL AND d.desired_digest=r.image_digest
 AND split_part(d.evidence->>'asset_versions',',',1)=r.id::text
 AND NOT EXISTS (SELECT FROM deployments x WHERE x.service_id=s.id
 AND x.state='verifying' AND x.trial_until>clock_timestamp())`, app).Scan(&t.App, &t.Site, &t.Release, &t.Digest, &t.Ordinal)
	})
	return
}
