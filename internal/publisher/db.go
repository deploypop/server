// Package publisher owns Swarm mutations. The API, gateway and build agent
// cannot choose a node, Docker spec or probe address in a release request.
package publisher

import (
	"context"
	"crypto/rand"
	"errors"
	"time"

	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/platform"
	"github.com/jackc/pgx/v5"
)

type Job struct {
	Runtime, ConfigID, EgressIP                                string
	Egress                                                     bool
	Static                                                     bool
	Replicas                                                   int
	AssetVersions                                              string
	Migration, ImportID, Attach                                string
	Imported                                                   bool
	Engine, Database, Instance, Secret, DBHost                 string
	SQLite, Volume                                             string
	ID, Operation, Release, Service, App, Digest, Lease, Probe string
	Cluster, Network, Previous                                 string
	Generation                                                 int64
}
type Target struct {
	ID, Cluster, Network, IP, Task string
	Version                        int64
}
type Queue struct{ DB auth.DB }

var stale = errors.New("stale deployment")

const binding = ` FROM jobs j JOIN releases r ON r.id=j.release_id AND j.service_id=r.service_id
 JOIN services s ON s.id=j.service_id JOIN apps a ON a.id=s.app_id
 JOIN workspaces w ON w.id=a.workspace_id JOIN workspace_members m ON m.workspace_id=w.id AND m.user_id=r.actor_id
 JOIN users u ON u.id=m.user_id JOIN cli_sessions c ON c.id=r.session_id AND c.user_id=u.id `
const authorized = `a.status='active' AND w.status='active' AND m.status='active' AND m.role='owner' AND u.status='active'
 AND c.revoked_at IS NULL AND c.expires_at>clock_timestamp() AND c.last_used_at>clock_timestamp()-interval '7 days'
 AND j.expected_generation=s.generation AND r.policy_version=1`

// A reclaimed job keeps its operation ID, and therefore its candidate name.
// Each attempt receives a new lease and probe key.
func (q Queue) Claim(ctx context.Context) (Job, error) {
	var job Job
	err := pgx.BeginFunc(ctx, q.DB, func(tx pgx.Tx) error {
		var managed bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM fleet_control)").Scan(&managed); err != nil {
			return err
		}
		scope, scoped := q.DB.(platform.FencedDB)
		if scoped != managed {
			return platform.ErrFenced
		}
		var allowed bool
		var attempt int
		err := tx.QueryRow(ctx, `SELECT coalesce(r.workload='static',false),j.id::text,j.operation_id::text,r.id::text,s.id::text,a.id::text,r.image_digest,s.generation,
 coalesce(s.cluster_id,''),coalesce(s.network_ref,''),coalesce(s.swarm_service_id,''),coalesce(r.sqlite_file,''),coalesce(r.database_engine,''),coalesce(r.migration_sha256,''),
 coalesce((SELECT id::text FROM service_imports WHERE service_id=s.id),''),
 coalesce((SELECT attachment_dir FROM service_imports WHERE service_id=s.id),''),
 EXISTS(SELECT FROM service_imports WHERE service_id=s.id AND ready_at IS NOT NULL),j.attempt,(`+authorized+`)`+binding+`
 WHERE j.kind='deploy' AND (fleet_owned(s.id) OR ($1::boolean AND s.cluster_id IS NULL
 AND NOT EXISTS(SELECT FROM fleet_placements WHERE service_id=s.id)
 AND fleet_pick($2,CASE WHEN r.database_engine IS NULL THEN 1 ELSE 4 END) IS NOT NULL))
 AND ((j.state='queued' AND r.status='built' AND j.not_before<=now()) OR
 (j.state='leased' AND r.status IN ('deploying','verifying') AND j.lease_until<=clock_timestamp()))
 ORDER BY fleet_owned(s.id) DESC,j.created_at,j.id LIMIT 1 FOR UPDATE OF j,r,s SKIP LOCKED`, managed, scope.Cluster).Scan(&job.Static, &job.ID, &job.Operation, &job.Release, &job.Service, &job.App, &job.Digest, &job.Generation, &job.Cluster, &job.Network, &job.Previous, &job.SQLite, &job.Engine, &job.Migration, &job.ImportID, &job.Attach, &job.Imported, &attempt, &allowed)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !allowed || attempt >= 3 {
			reason := "PUBLISH_AUTH_EXPIRED"
			if attempt >= 3 {
				reason = "PUBLISH_LEASE_EXPIRED"
			}
			err = fail(ctx, tx, job, reason)
			job = Job{}
			return err
		}
		if managed {
			cost := 1
			if job.Engine != "" {
				cost = 4
			}
			node, e := platform.Place(ctx, tx, job.Service, scope.Cluster, cost)
			if e != nil {
				return e
			}
			if node != scope.Node {
				job = Job{}
				return nil
			}
		}
		job.Lease = rand.Text() + rand.Text()
		job.Probe = rand.Text() + rand.Text()
		_, err = tx.Exec(ctx, `WITH lease AS (UPDATE jobs SET state='leased',attempt=attempt+1,lease_owner=$2,lease_until=clock_timestamp()+interval '150 seconds' WHERE id=$1 RETURNING release_id)
 UPDATE releases SET status='deploying' WHERE id IN(SELECT release_id FROM lease)`, job.ID, job.Lease)
		return err
	})
	return job, err
}

func (q Queue) guard(ctx context.Context, j Job, f func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, q.DB, func(tx pgx.Tx) error {
		var ok bool
		err := tx.QueryRow(ctx, `SELECT (`+authorized+`)`+binding+`
 WHERE fleet_owned(s.id) AND j.id=$1 AND j.lease_owner=$2 AND j.state='leased' AND j.lease_until>clock_timestamp()
 AND j.operation_id=$3 AND j.kind='deploy' AND r.id=$4 AND r.image_digest=$5 AND s.generation=$6
 AND s.id=$7 AND a.id=$8 AND coalesce(r.sqlite_file,'')=$9 AND coalesce(r.database_engine,'')=$10 AND coalesce(r.migration_sha256,'')=$11 AND r.status IN ('deploying','verifying') FOR UPDATE OF j,r,s FOR SHARE OF a,w,m,u,c`,
			j.ID, j.Lease, j.Operation, j.Release, j.Digest, j.Generation, j.Service, j.App, j.SQLite, j.Engine, j.Migration).Scan(&ok)
		if err != nil {
			return err
		}
		if !ok {
			return stale
		}
		return f(tx)
	})
}

func (q Queue) Accepted(ctx context.Context, j Job, t Target) error {
	return q.guard(ctx, j, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO deployments(service_id,release_id,operation_id,cluster_id,swarm_service_id,spec_version,desired_digest,state)
 VALUES($1,$2,$3,$4,$5,$6,$7,'accepted') ON CONFLICT(release_id) DO UPDATE
 SET state='accepted',trial_until=NULL,probe_key=NULL
 WHERE deployments.operation_id=excluded.operation_id AND deployments.swarm_service_id=excluded.swarm_service_id
 AND deployments.cluster_id=excluded.cluster_id AND deployments.spec_version=excluded.spec_version AND deployments.desired_digest=excluded.desired_digest`,
			j.Service, j.Release, j.Operation, t.Cluster, t.ID, t.Version, j.Digest)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return stale
		}
		return nil
	})
}

func (q Queue) Preview(ctx context.Context, j Job, t Target) error {
	return q.guard(ctx, j, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `WITH ready AS (UPDATE deployments SET state='verifying',backend_ip=$2::inet,probe_key=$3
  WHERE operation_id=$1 AND state='accepted' AND swarm_service_id=$4 AND spec_version=$5 RETURNING release_id)
  UPDATE releases SET status='verifying' WHERE id IN (SELECT release_id FROM ready)`, j.Operation, t.IP, j.Probe, t.ID, t.Version)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return stale
		}
		return nil
	})
}
func (q Queue) Trial(ctx context.Context, j Job) error {
	return q.guard(ctx, j, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE deployments SET trial_until=clock_timestamp()+interval '15 seconds'
   WHERE operation_id=$1 AND probe_key=$2 AND state='verifying'`, j.Operation, j.Probe)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return stale
		}
		return nil
	})
}

func (q Queue) Verified(ctx context.Context, j Job, t Target, site, hostname string) error {
	return q.guard(ctx, j, func(tx pgx.Tx) error {
		if j.Migration != "" || j.ImportID != "" {
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM service_imports WHERE service_id=$1 AND id::text=$2 AND ready_at IS NOT NULL AND attachment_dir=$3 AND ($4='' OR release_id=$5))`, j.Service, j.ImportID, j.Attach, j.Migration, j.Release).Scan(&ok); err != nil || !ok {
				return stale
			}
		}
		if j.SQLite != "" {
			var ok bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM service_storage WHERE service_id=$1 AND id=$2 AND sqlite_file=$3 AND cluster_id=$4 AND initialized_at IS NOT NULL)", j.Service, j.Volume, j.SQLite, t.Cluster).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return stale
			}
		}
		if j.Engine != "" {
			var ok bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM service_databases b JOIN releases r ON r.database_id=b.id
 WHERE r.id=$1 AND b.service_id=$2 AND b.id=$3 AND b.engine=$4 AND b.cluster_id=$5 AND b.network_id=$6
 AND b.instance_id=$7 AND b.secret_id=$8 AND b.backend_ip=$9 AND b.initialized_at IS NOT NULL)`, j.Release, j.Service, j.Database, j.Engine, t.Cluster, t.Network, j.Instance, j.Secret, j.DBHost).Scan(&ok); err != nil {
				return err
			}
			if !ok {
				return stale
			}
		}
		var runtimeOK bool
		if err := tx.QueryRow(ctx, "SELECT runtime_egress=$2 AND coalesce(runtime_secret_id,'')=$3 AND (cardinality(runtime_names)=0)=(runtime_secret_id IS NULL) FROM releases WHERE id=$1", j.Release, j.Egress, j.ConfigID).Scan(&runtimeOK); err != nil || !runtimeOK {
			return stale
		}
		if _, err := tx.Exec(ctx, "UPDATE releases SET runtime_cipher=NULL WHERE service_id=$1 AND id<>$2 AND runtime_cipher IS NOT NULL", j.Service, j.Release); err != nil {
			return err
		}
		// Evidence first. Foreign keys forbid moving a verified pointer ahead of it.
		tag, err := tx.Exec(ctx, `UPDATE deployments SET state='verified',verified_at=clock_timestamp(),trial_until=NULL,probe_key=NULL,
 evidence=jsonb_build_object('task',$3::text,'url',$4::text,'release',release_id,'digest',desired_digest,'checks',3,'asset_versions',$8::text,'replicas',$9::int,'egress_ip',$10::text)
 WHERE operation_id=$1 AND probe_key=$2 AND state='verifying' AND trial_until>clock_timestamp()
 AND backend_ip=$5::inet AND swarm_service_id=$6 AND spec_version=$7`, j.Operation, j.Probe, t.Task, site, t.IP, t.ID, t.Version, j.AssetVersions, j.copies(), j.EgressIP)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return stale
		}
		if _, err = tx.Exec(ctx, "UPDATE releases SET status='verified' WHERE id=$1", j.Release); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE services SET generation=generation+1,cluster_id=$2,network_ref=$3,swarm_service_id=$4,
 desired_state='running',observed_state='running',observed_at=clock_timestamp(),observed_digest=$5,verified_release_id=$6,site_url=$7,hostname=$8 WHERE id=$1`,
			j.Service, t.Cluster, t.Network, t.ID, j.Digest, j.Release, site, hostname)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, "DELETE FROM runtime_snapshots WHERE service_id=$1", j.Service); err != nil {
			return err
		}
		return terminal(ctx, tx, j, "succeeded")
	})
}

func terminal(ctx context.Context, tx pgx.Tx, j Job, state string) error {
	_, err := tx.Exec(ctx, `WITH done AS (UPDATE jobs SET state=$2,lease_until=NULL,lease_owner=NULL WHERE id=$1 RETURNING id,release_id)
 INSERT INTO events(app_id,service_id,release_id,job_id,actor_id,type)
 SELECT $3,r.service_id,r.id,d.id,r.actor_id,$4 FROM done d JOIN releases r ON r.id=d.release_id`, j.ID, state, j.App, "deploy."+state)
	return err
}
func fail(ctx context.Context, tx pgx.Tx, j Job, reason string) error {
	if _, err := tx.Exec(ctx, "UPDATE deployments SET state='failed',probe_key=NULL,trial_until=NULL WHERE operation_id=$1 AND state<>'verified'", j.Operation); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE releases SET status='failed',error_code=$2 WHERE id=$1", j.Release, reason); err != nil {
		return err
	}
	return terminal(ctx, tx, j, "failed")
}

func (q Queue) Failed(j Job, reason string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return pgx.BeginFunc(ctx, q.DB, func(tx pgx.Tx) error {
		var id string
		if err := tx.QueryRow(ctx, `SELECT id::text FROM jobs WHERE id=$1 AND state='leased' AND lease_owner=$2 AND operation_id=$3
 AND kind='deploy' AND release_id=$4 AND service_id=$5 AND lease_until>clock_timestamp() FOR UPDATE`, j.ID, j.Lease, j.Operation, j.Release, j.Service).Scan(&id); err != nil {
			return err
		}
		return fail(ctx, tx, j, reason)
	})
}

// Retire one superseded or failed target per pass. Re-read the active binding
// before deletion. The provider additionally checks the immutable ID and labels.
func (q Queue) Retire(ctx context.Context, s Swarm) error {
	var j Job
	var id string
	err := pgx.BeginFunc(ctx, q.DB, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT d.service_id::text,d.operation_id::text,d.swarm_service_id,coalesce((SELECT runtime_secret_id FROM releases WHERE id=d.release_id),'') FROM deployments d
  JOIN services s ON s.id=d.service_id LEFT JOIN deployments live ON live.release_id=s.verified_release_id
  WHERE fleet_owned(s.id) AND d.cluster_id=$1 AND d.retired_at IS NULL AND d.swarm_service_id IS DISTINCT FROM s.swarm_service_id
  AND (d.state='failed' OR (d.state='verified' AND live.verified_at < now()-interval '8 seconds'))
  ORDER BY d.id LIMIT 1`, s.Cluster).Scan(&j.Service, &j.Operation, &id, &j.ConfigID)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return q.retireUnaccepted(ctx, s)
	}
	if err != nil {
		return err
	}
	if err = s.Remove(ctx, j, id); err != nil {
		if rows, e := docker(ctx, "service", "ls", "-q", "--filter", "id="+id); e != nil || rows != "" {
			return err
		}
	}
	if err = j.removeConfig(ctx); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, q.DB, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE deployments SET retired_at=clock_timestamp() WHERE operation_id=$1`, j.Operation)
		return err
	})
}
