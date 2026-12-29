package publisher

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

type AvailabilityJob struct {
	Watch
	Wake bool
}

// Reclaim expired work on the very same service. Do not treat a resume as
// a build, a new deployment, or a change of the verified release.
func (q Queue) ClaimAvailability(ctx context.Context, cluster string) (AvailabilityJob, error) {
	var j AvailabilityJob
	err := pgx.BeginFunc(ctx, q.DB, func(tx pgx.Tx) error {
		var service string
		err := tx.QueryRow(ctx, `SELECT j.id::text,j.service_id::text,j.kind='wake' FROM jobs j
   JOIN services s ON s.id=j.service_id JOIN apps a ON a.id=s.app_id JOIN workspaces w ON w.id=a.workspace_id
   WHERE fleet_owned(s.id) AND j.kind IN ('sleep','wake') AND s.cluster_id=$1 AND j.expected_generation=s.generation
    AND j.release_id=s.verified_release_id AND a.status='active' AND w.status='active' AND s.desired_state='sleeping'
    AND ((j.state='queued' AND j.not_before<=now()) OR (j.state='leased' AND j.lease_until<=clock_timestamp()))
   ORDER BY j.created_at LIMIT 1 FOR UPDATE OF j,s SKIP LOCKED`, cluster).Scan(&j.ID, &service, &j.Wake)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err = scanWatch(tx.QueryRow(ctx, watchSQL+" AND s.id=$2", cluster, service), cluster, &j.Watch); err != nil {
			return err
		}
		j.Lease = rand.Text() + rand.Text()
		_, err = tx.Exec(ctx, `UPDATE jobs SET state='leased',attempt=attempt+1,lease_owner=$2,lease_until=clock_timestamp()+interval '120 seconds' WHERE id=$1`, j.ID, j.Lease)
		return err
	})
	return j, err
}

// Keep the public route closed until the existing binding, task and private
// HTTPS response have all been checked. Missing evidence is a failed change.
func (q Queue) FinishAvailability(ctx context.Context, j AvailabilityJob, ok bool) error {
	return pgx.BeginFunc(ctx, q.DB, func(tx pgx.Tx) error {
		result, desired, state := "failed", "sleeping", "unknown"
		if ok {
			result, state = "succeeded", "sleeping"
			if j.Wake {
				desired, state = "running", "running"
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE jobs SET state=$1,lease_owner=NULL,lease_until=NULL
    WHERE id=$2 AND lease_owner=$3 AND state='leased' AND lease_until>clock_timestamp()
    AND service_id=$4 AND release_id=$5 AND expected_generation=$6 AND kind IN ('sleep','wake') AND (kind='wake')=$7`,
			result, j.ID, j.Lease, j.Service, j.Release, j.Generation, j.Wake)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return stale
		}
		tag, err = tx.Exec(ctx, `UPDATE services SET desired_state=$1,observed_state=$2,observed_at=clock_timestamp()
    WHERE id=$3 AND verified_release_id=$4 AND generation=$5 AND desired_state='sleeping'
    AND cluster_id=$6 AND swarm_service_id=$7 AND network_ref=$8`, desired, state, j.Service, j.Release, j.Generation, j.Cluster, j.Target.ID, j.Network)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return stale
		}
		if ok {
			tag, err = tx.Exec(ctx, `UPDATE deployments SET spec_version=$1 WHERE operation_id=$2 AND release_id=$3
    AND service_id=$4 AND swarm_service_id=$5 AND state='verified' AND retired_at IS NULL AND backend_ip=$6::inet`,
				j.Target.Version, j.Operation, j.Release, j.Service, j.Target.ID, j.Target.IP)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return stale
			}
			if j.Wake {
				_, err = tx.Exec(ctx, `INSERT INTO runtime_snapshots(service_id,release_id,task_ref,gateway_started,reason)
      VALUES ($1,$2,$3,'','') ON CONFLICT(service_id) DO UPDATE SET task_ref=$3,gateway_started='',reason='',incident_at=NULL,recovered_at=NULL`, j.Service, j.Release, j.Target.Task)
				if err != nil {
					return err
				}
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO events(app_id,service_id,release_id,job_id,type)
   SELECT $1,service_id,release_id,id,kind||'.'||state FROM jobs WHERE id=$2`, j.App, j.ID)
		return err
	})
}

func (p *Publisher) changeAvailability(ctx context.Context, j *AvailabilityJob) error {
	s := p.Swarm
	cluster, err := docker(ctx, "info", "--format", "{{.Swarm.Cluster.ID}}")
	if err != nil || cluster != s.Cluster || j.Cluster != cluster || !dockerID.MatchString(j.Target.ID) || !uuid.MatchString(j.Service) || !uuid.MatchString(j.Operation) {
		return stale
	}
	var v service
	if inspect(ctx, "service", j.Target.ID, &v) != nil || v.ID != j.Target.ID || v.Spec.Mode.Replicated.Replicas != 0 && v.Spec.Mode.Replicated.Replicas != j.copies() {
		return stale
	}
	// A previous lease may have scaled the service before losing its receipt.
	replicas := v.Spec.Mode.Replicated.Replicas
	v.Spec.Mode.Replicated.Replicas = j.copies()
	if !s.validate(j.Job, Target{Network: j.Network}, v) {
		return stale
	}
	if j.Wake {
		if _, err = s.network(ctx, j.Job); err != nil {
			return err
		}
		if j.AssetVersions != "" {
			if err = s.ensureVolume(ctx, j.assetVolume(), j.Service, j.Service, true); err != nil {
				return err
			}
		}
		if j.Attach != "" {
			if err = s.ensureVolume(ctx, j.attachmentVolume(), j.Service, j.ImportID, true); err != nil {
				return err
			}
		}
		if j.SQLite != "" {
			if err = s.volume(ctx, j.Job, true); err != nil {
				return err
			}
			if replicas == 0 {
				if err = s.initialize(ctx, j.Job, true); err != nil {
					return err
				}
			}
		}
	}
	j.Target.Version, err = s.scale(ctx, j.Job, j.Target.ID, j.Wake)
	if err != nil || !j.Wake {
		return err
	}
	for range 40 {
		t, e := s.Observe(ctx, j.Job, j.Target)
		if errors.Is(e, stale) {
			return e
		}
		if e == nil && p.probe(ctx, "https://"+j.App+"."+p.Suffix, j.Job, j.Lease) {
			if _, e = s.Observe(ctx, j.Job, t); e == nil {
				j.Target = t
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return errors.New("resume check failed")
}

func (p *Publisher) ManageAvailability(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		j, err := p.Queue.ClaimAvailability(ctx, p.Swarm.Cluster)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("availability queue unavailable")
			}
			continue
		}
		if j.ID == "" {
			continue
		}
		work, cancel := context.WithTimeout(ctx, 75*time.Second)
		err = p.changeAvailability(work, &j)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Warn("availability change failed", "job", j.ID)
			if j.Wake && !errors.Is(err, stale) {
				stop, release := context.WithTimeout(ctx, 25*time.Second)
				_, _ = p.Swarm.scale(stop, j.Job, j.Target.ID, false)
				release()
			}
		}
		if e := p.Queue.FinishAvailability(ctx, j, err == nil); e != nil && ctx.Err() == nil {
			slog.Warn("availability completion pending", "job", j.ID)
		}
	}
}
