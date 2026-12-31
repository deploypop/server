package publisher

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// Watch carries the binding and observation timestamp read before any I/O.
type Watch struct {
	Job
	Target                               Target
	Observed                             time.Time
	LastTask, GatewayStart, OpenIncident string
}
type Sample struct {
	Healthy                    bool
	Reason, Task, GatewayStart string
	Lines                      []string
}

const noTrial = ` NOT EXISTS (SELECT 1 FROM deployments p WHERE p.service_id=s.id AND p.state='verifying' AND p.trial_until>clock_timestamp())`

const watchSQL = bindingSQL + " AND fleet_owned(s.id)"
const bindingSQL = `SELECT coalesce(r.runtime,''),coalesce(r.runtime_secret_id,''),r.runtime_egress,coalesce(d.evidence->>'egress_ip',''),coalesce(r.workload='static',false),coalesce((d.evidence->>'replicas')::integer,1),coalesce(d.evidence->>'asset_versions',''),coalesce(i.id::text,''),coalesce(i.attachment_dir,''),coalesce(r.database_engine,''),coalesce(db.id::text,''),coalesce(db.instance_id,''),coalesce(db.secret_id,''),coalesce(host(db.backend_ip),''),coalesce(r.sqlite_file,''),coalesce(b.id::text,''),s.id::text,s.app_id::text,s.generation,s.network_ref,s.observed_at,d.operation_id::text,d.release_id::text,d.desired_digest,
   d.swarm_service_id,d.spec_version,host(d.backend_ip),coalesce(x.task_ref,d.evidence->>'task',''),coalesce(x.gateway_started,''),CASE WHEN x.recovered_at IS NULL THEN coalesce(x.reason,'') ELSE '' END
   FROM services s JOIN deployments d ON d.release_id=s.verified_release_id AND d.service_id=s.id
   JOIN releases r ON r.id=d.release_id
 LEFT JOIN service_imports i ON i.service_id=s.id AND i.ready_at IS NOT NULL
 LEFT JOIN service_databases db ON db.id=r.database_id AND db.service_id=s.id AND db.engine=r.database_engine
 LEFT JOIN service_storage b ON b.service_id=s.id AND r.sqlite_file=b.sqlite_file JOIN apps a ON a.id=s.app_id JOIN workspaces w ON w.id=a.workspace_id
   LEFT JOIN runtime_snapshots x ON x.service_id=s.id AND x.release_id=d.release_id
   WHERE s.cluster_id=$1 AND NOT EXISTS (SELECT FROM protected_volumes WHERE service_id=s.id) AND s.cluster_id=d.cluster_id AND s.swarm_service_id=d.swarm_service_id AND d.retired_at IS NULL
   AND d.backend_ip IS NOT NULL AND s.network_ref IS NOT NULL AND s.observed_at IS NOT NULL
   AND d.state='verified' AND r.status='verified' AND a.status='active' AND w.status='active' AND ` + noTrial

func scanWatch(row pgx.Row, cluster string, w *Watch) error {
	w.Cluster = cluster
	w.Target.Cluster = cluster
	err := row.Scan(&w.Runtime, &w.ConfigID, &w.Egress, &w.EgressIP, &w.Static, &w.Replicas, &w.AssetVersions, &w.ImportID, &w.Attach, &w.Engine, &w.Database, &w.Instance, &w.Secret, &w.DBHost, &w.SQLite, &w.Volume, &w.Service, &w.App, &w.Generation, &w.Network, &w.Observed, &w.Operation, &w.Release, &w.Digest, &w.Target.ID, &w.Target.Version, &w.Target.IP, &w.LastTask, &w.GatewayStart, &w.OpenIncident)
	w.Target.Network = w.Network
	return err
}

func (q Queue) Watches(ctx context.Context, cluster string) ([]Watch, error) {
	var out []Watch
	err := pgx.BeginFunc(ctx, q.DB, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, watchSQL+` AND s.desired_state='running'
   ORDER BY s.observed_at,s.id LIMIT 32`, cluster)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var w Watch
			if err = scanWatch(rows, cluster, &w); err != nil {
				return err
			}
			out = append(out, w)
		}
		return rows.Err()
	})
	return out, err
}

// No database lock is held over Docker or HTTPS. Discard stale observations
// after a cutover, a newer observation or a change in the desired state.
func (q Queue) Record(ctx context.Context, w Watch, v Sample) error {
	state := "unhealthy"
	if v.Healthy {
		state = "running"
	}
	if v.Task == "" {
		v.Task = w.LastTask
	}
	if v.GatewayStart == "" {
		v.GatewayStart = w.GatewayStart
	}
	return pgx.BeginFunc(ctx, q.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE services s SET observed_state=$1, observed_at=clock_timestamp(),
   observed_digest=CASE WHEN $1='running' THEN $2 ELSE NULL END
   WHERE id=$3 AND verified_release_id=$4 AND generation=$5 AND observed_at=$6 AND cluster_id=$7 AND swarm_service_id=$8
   AND desired_state='running' AND `+noTrial, state, w.Digest, w.Service, w.Release, w.Generation, w.Observed, w.Cluster, w.Target.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return stale
		}
		var lines any
		if v.Lines != nil {
			lines = v.Lines
		}
		_, err = tx.Exec(ctx, `INSERT INTO runtime_snapshots AS x(service_id,release_id,task_ref,gateway_started,reason,incident_at,recovered_at,logs_at,lines)
   VALUES($1,$2,$3,$4,$5,CASE WHEN $5<>'' THEN now() END,CASE WHEN $5<>'' AND $6 THEN now() END,
    CASE WHEN $7::jsonb IS NOT NULL THEN now() END,$7)
   ON CONFLICT(service_id) DO UPDATE SET task_ref=$3,gateway_started=$4,
   reason=CASE WHEN $5<>'' THEN $5 ELSE x.reason END,
   incident_at=CASE WHEN $5<>'' AND (x.reason<>$5 OR x.recovered_at IS NOT NULL) THEN now() ELSE x.incident_at END,
   recovered_at=CASE WHEN NOT $6 THEN NULL WHEN $5<>'' THEN now() WHEN x.incident_at IS NOT NULL THEN coalesce(x.recovered_at,now()) END,
   logs_at=coalesce(excluded.logs_at,x.logs_at),lines=coalesce(excluded.lines,x.lines)
   WHERE x.release_id=excluded.release_id`, w.Service, w.Release, v.Task, v.GatewayStart, v.Reason, v.Healthy, lines)
		return err
	})
}
