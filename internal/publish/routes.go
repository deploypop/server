package publish

import (
	"encoding/json"
	"net/http"

	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/gateway"
	"github.com/jackc/pgx/v5"
)

// Routes runs only on a private Unix socket. A provisional switch expires
// independently of the publisher process. The verified target is the fallback.
func (s *Service) Routes() http.Handler { return s.RoutesWithDB(s.db) }

// RoutesWithDB uses an independent connection budget for lookups. Traffic
// accounting still goes through the normal write pool.
func (s *Service) RoutesWithDB(reads auth.DB) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/views" {
			s.recordViews(w, r)
			return
		}
		id := r.URL.Path[1:]
		key := r.Header.Get(gateway.Probe)
		custom := s.Domains != nil && s.Domains.allowed(id)
		if r.Method != "GET" || (!validID.MatchString(id) && !gateway.ValidLabel(id) && !custom) || (custom && key != "") || (key != "" && len(key) != 52) {
			w.WriteHeader(404)
			return
		}
		ctx := r.Context()
		var route gateway.Route
		err := pgx.BeginFunc(ctx, reads, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT host(d.backend_ip),r.id::text,d.desired_digest,CASE WHEN r.status='verified' THEN a.id::text ELSE '' END
 FROM apps a JOIN workspaces w ON w.id=a.workspace_id JOIN services s ON s.app_id=a.id
 JOIN deployments d ON d.service_id=s.id JOIN releases r ON r.id=d.release_id
 JOIN jobs j ON j.operation_id=d.operation_id AND j.release_id=r.id
 WHERE a.id=(CASE WHEN $3::boolean THEN (SELECT app_id FROM custom_domains WHERE hostname=$1::text AND valid_until>clock_timestamp()) WHEN length($1::text)=36 THEN $1::text::uuid ELSE (SELECT id FROM apps WHERE subdomain=$1::text) END) AND a.status='active' AND w.status='active' AND d.retired_at IS NULL
 AND (NOT EXISTS(SELECT FROM fleet_control) OR EXISTS(
  SELECT FROM fleet_placements fp JOIN fleet_nodes fn ON fn.name=fp.node
  WHERE fp.service_id=s.id AND fp.destination IS NULL AND fn.state IN ('active','draining')
  AND (fn.seen>clock_timestamp()-interval '20 seconds' OR (r.workload='static' AND (d.evidence->>'replicas')::int>1)) AND fn.cluster_id=d.cluster_id))
 AND d.backend_ip IS NOT NULL AND d.desired_digest=r.image_digest
 AND ((s.verified_release_id=r.id AND d.state='verified' AND r.status='verified'
 AND (($2='' AND s.desired_state='running') OR ($2<>'' AND s.desired_state='sleeping' AND EXISTS (
   SELECT FROM jobs wake WHERE wake.service_id=s.id AND wake.release_id=r.id AND wake.kind='wake'
    AND wake.expected_generation=s.generation AND wake.state='leased' AND wake.lease_owner=$2 AND wake.lease_until>clock_timestamp()))))
 OR (NOT $3 AND d.state='verifying' AND r.status='verifying' AND j.state='leased'
  AND j.expected_generation=s.generation AND j.lease_until>clock_timestamp()
  AND (($2='' AND d.trial_until>clock_timestamp()) OR d.probe_key=$2)))
 ORDER BY (d.state='verifying') DESC LIMIT 1`, id, key, custom).Scan(&route.IP, &route.Release, &route.Digest, &route.App)
		})
		if err != nil {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(route)
	})
}
