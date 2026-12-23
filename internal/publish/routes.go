package publish

import (
	"encoding/json"
	"net/http"

	"github.com/deploypop/server/internal/gateway"
	"github.com/jackc/pgx/v5"
)

// Routes runs only on a private Unix socket. A provisional switch expires
// independently of the publisher process. The verified target is the fallback.
func (s *Service) Routes() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Path[1:]
		key := r.Header.Get(gateway.Probe)
		if r.Method != "GET" || !validID.MatchString(id) || (key != "" && len(key) != 52) {
			w.WriteHeader(404)
			return
		}
		ctx := r.Context()
		var route gateway.Route
		err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT host(d.backend_ip),r.id::text,d.desired_digest
 FROM apps a JOIN workspaces w ON w.id=a.workspace_id JOIN services s ON s.app_id=a.id
 JOIN deployments d ON d.service_id=s.id JOIN releases r ON r.id=d.release_id
 JOIN jobs j ON j.operation_id=d.operation_id AND j.release_id=r.id
 WHERE a.id=$1 AND a.status='active' AND w.status='active' AND d.retired_at IS NULL
 AND d.backend_ip IS NOT NULL AND d.desired_digest=r.image_digest
 AND (($2='' AND s.verified_release_id=r.id AND d.state='verified' AND r.status='verified')
 OR (d.state='verifying' AND r.status='verifying' AND j.state='leased'
  AND j.expected_generation=s.generation AND j.lease_until>clock_timestamp()
  AND (($2='' AND d.trial_until>clock_timestamp()) OR d.probe_key=$2)))
 ORDER BY (d.state='verifying') DESC LIMIT 1`, id, key).Scan(&route.IP, &route.Release, &route.Digest)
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
