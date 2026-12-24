package publisher

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/deploypop/server/internal/build"
	"github.com/jackc/pgx/v5"
)

// The static server may only expose the current build and this service's
// verified history. Failed and concurrent candidates cannot grant read access.
func (q Queue) PlanAssets(ctx context.Context, j *Job) error {
	return q.guard(ctx, *j, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT CASE WHEN r.runtime IN ('static','vite')
 AND (r.restore_from IS NULL OR EXISTS (
 SELECT 1 FROM deployments d WHERE d.service_id=r.service_id AND d.release_id=r.restore_from
 AND d.state='verified' AND coalesce(d.evidence->>'asset_versions','')<>'' ))
 THEN array_to_string(ARRAY[r.id::text] || ARRAY(
 SELECT old.id::text FROM releases old JOIN deployments d ON d.release_id=old.id AND d.service_id=old.service_id
 WHERE old.service_id=r.service_id AND old.ordinal<r.ordinal AND old.status='verified' AND d.state='verified'
 AND coalesce(d.evidence->>'asset_versions','')<>''
 ORDER BY old.ordinal DESC LIMIT 4),',') ELSE '' END
 FROM releases r WHERE r.id=$1 AND r.service_id=$2`, j.Release, j.Service).Scan(&j.AssetVersions)
	})
}

func (j Job) assetVolume() string { return "dp-assets-" + j.Service }
func (j Job) assetMount() string {
	return "type=volume,source=" + j.assetVolume() + ",target=/dp-assets,volume-nocopy"
}
func (j Job) assetEnv() string { return "DP_ASSET_VERSIONS=" + j.AssetVersions }

func (j Job) validAssets() bool {
	ids := strings.Split(j.AssetVersions, ",")
	if j.Engine != "" || j.SQLite != "" || j.Volume != "" || j.Attach != "" || !uuid.MatchString(j.Service) || ids[0] != j.Release || len(ids) > 5 {
		return false
	}
	for _, id := range ids {
		if !uuid.MatchString(id) {
			return false
		}
	}
	return true
}

func (j Job) assetSpec(mounts []json.RawMessage, env []string) bool {
	return j.validAssets() && len(env) == 1 && env[0] == j.assetEnv() && len(mounts) == 1 && mountMatches(mounts[0], j.assetVolume(), "/dp-assets")
}

func (s Swarm) prepareAssets(ctx context.Context, j Job) error {
	if !j.validAssets() {
		return stale
	}
	initialized := strings.Contains(j.AssetVersions, ",")
	if err := s.ensureVolume(ctx, j.assetVolume(), j.Service, j.Service, initialized); err != nil {
		return err
	}
	if initialized {
		return nil
	}
	_, err := s.worker(ctx, "run", "--rm", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL", "--cap-add=CHOWN", "--security-opt=no-new-privileges", "--user=0:0", "--mount", j.assetMount(), "--entrypoint", "chown", build.NodeImage, "1000:1000", "/dp-assets")
	return err
}
