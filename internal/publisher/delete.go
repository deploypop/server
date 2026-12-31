package publisher

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

type removal struct {
	Job
	Operations []string
	Targets    []string
}

// Cleanup has a dedicated worker so a slow volume removal cannot delay a release.
// A crashed worker leaves a durable request which becomes eligible again.
func (p *Publisher) CleanDeleted(ctx context.Context) {
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			work, cancel := context.WithTimeout(ctx, time.Minute)
			err := p.Queue.CleanupDeleted(work, p.Swarm)
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Warn("deleted application cleanup pending")
			}
		}
	}
}

// CleanupDeleted reserves one deletion, then checks the generation again before completion.
func (q Queue) CleanupDeleted(ctx context.Context, s Swarm) error {
	var j removal
	err := pgx.BeginFunc(ctx, q.DB, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `WITH picked AS (
   SELECT j.id FROM jobs j JOIN services s ON s.id=j.service_id JOIN apps a ON a.id=s.app_id
   LEFT JOIN service_databases b ON b.service_id=s.id LEFT JOIN service_storage v ON v.service_id=s.id
   WHERE (fleet_owned(s.id) OR (s.cluster_id IS NULL AND NOT EXISTS(SELECT FROM fleet_placements WHERE service_id=s.id) AND current_setting('deploypop.node',true)<>'')) AND j.kind='cleanup' AND j.dedupe_key='delete-app' AND j.state='queued' AND j.not_before<=now()
    AND j.expected_generation=s.generation AND s.desired_state='stopped' AND a.status='deleting'
    AND coalesce(s.cluster_id,$1)=$1 AND coalesce(b.cluster_id,$1)=$1 AND coalesce(v.cluster_id,$1)=$1
    AND coalesce(b.node_id,$2)=$2 AND coalesce(v.node_id,$2)=$2
   ORDER BY j.not_before,j.id LIMIT 1 FOR UPDATE OF j SKIP LOCKED
  ), reserved AS (
   UPDATE jobs SET attempt=attempt+1,not_before=now()+interval '75 seconds' WHERE id IN (SELECT id FROM picked) RETURNING *
  )
  SELECT j.id::text,s.id::text,s.app_id::text,s.generation,coalesce(s.network_ref,d.network_id,''),
   coalesce(v.id::text,''),coalesce(d.id::text,''),coalesce(d.instance_id,''),coalesce(d.secret_id,''),coalesce(i.id::text,''),
   ARRAY(SELECT operation_id::text FROM jobs WHERE kind='deploy' AND service_id=s.id),
   ARRAY(SELECT operation_id::text||':'||swarm_service_id FROM deployments WHERE service_id=s.id)
  FROM reserved j JOIN services s ON s.id=j.service_id
  LEFT JOIN service_storage v ON v.service_id=s.id LEFT JOIN service_databases d ON d.service_id=s.id
  LEFT JOIN service_imports i ON i.service_id=s.id`, s.Cluster, s.Node).Scan(&j.ID, &j.Service, &j.App, &j.Generation, &j.Network,
			&j.Volume, &j.Database, &j.Instance, &j.Secret, &j.ImportID, &j.Operations, &j.Targets)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err = j.remove(ctx, s, docker, s.worker); err != nil {
		// Swarm removes tasks asynchronously. A busy volume or network is retried.
		_ = pgx.BeginFunc(ctx, q.DB, func(tx pgx.Tx) error {
			_, e := tx.Exec(ctx, "UPDATE jobs SET not_before=now()+least(attempt,12)*interval '5 seconds' WHERE id=$1 AND state='queued'", j.ID)
			return e
		})
		return err
	}
	return pgx.BeginFunc(ctx, q.DB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE apps SET status='deleted' WHERE id=$1 AND status='deleting'
   AND EXISTS(SELECT FROM services WHERE id=$2 AND app_id=$1 AND generation=$3 AND desired_state='stopped')`, j.App, j.Service, j.Generation)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return stale
		}
		for _, sql := range []string{
			"UPDATE deployments SET retired_at=clock_timestamp() WHERE service_id=$1 AND retired_at IS NULL",
			"DELETE FROM runtime_snapshots WHERE service_id=$1",
			"UPDATE releases SET runtime_cipher=NULL,runtime_names='{}' WHERE service_id=$1",
			"DELETE FROM fleet_placements WHERE service_id=$1",
			"DELETE FROM app_traffic WHERE app_id=(SELECT app_id FROM services WHERE id=$1)",
			"UPDATE services SET observed_state='stopped',observed_at=now(),swarm_service_id=NULL,network_ref=NULL WHERE id=$1",
		} {
			if _, err := tx.Exec(ctx, sql, j.Service); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, "UPDATE jobs SET state='succeeded' WHERE id=$1", j.ID)
		return err
	})
}

type command func(context.Context, ...string) (string, error)

// Discover only resources of this service. Check their names, immutable identities
// and binding labels again before removing anything. Never prune or force removal.
func (j removal) remove(ctx context.Context, s Swarm, manager, worker command) error {
	if !uuid.MatchString(j.Service) {
		return stale
	}
	list := func(run command, kind string) ([]string, error) {
		names, err := run(ctx, kind, "ls", "--filter", "label="+owner+"="+j.Service, "--format", "{{.Name}}")
		return strings.Fields(names), err
	}
	web := map[string]string{}
	for _, op := range j.Operations {
		web["dp-web-"+op] = ""
	}
	for _, pair := range j.Targets {
		op, id, _ := strings.Cut(pair, ":")
		web["dp-web-"+op] = id
	}
	// A failed startup can leave a service or secret before its ID was recorded.
	for _, kind := range []string{"service", "secret"} {
		names, err := list(manager, kind)
		if err != nil {
			return err
		}
		for _, name := range names {
			var v service
			if !strings.HasPrefix(name, "dp-") {
				return stale
			}
			raw, err := manager(ctx, kind, "inspect", "--format", "{{json .}}", name)
			if err != nil || json.Unmarshal([]byte(raw), &v) != nil || !dockerID.MatchString(v.ID) || v.Spec.Name != name || v.Spec.Labels[owner] != j.Service {
				return stale
			}
			if id, ok := web[name]; kind == "service" && ok {
				if (id != "" && id != v.ID) || "dp-web-"+v.Spec.Labels[operation] != name {
					return stale
				}
			} else if kind == "secret" && strings.HasPrefix(name, "dp-env-") {
				op := v.Spec.Labels[operation]
				if _, ok := web["dp-web-"+op]; !ok || !uuid.MatchString(op) || name != "dp-env-"+op {
					return stale
				}
			} else {
				if j.Database == "" || v.Spec.Labels["io.deploypop.binding"] != j.Database {
					return stale
				}
				if kind == "service" {
					if name != j.dbName() || j.Instance != "" && j.Instance != v.ID {
						return stale
					}
				} else if name != j.dbName()+"-admin" && (name != j.dbName()+"-app" || j.Secret != "" && v.ID != j.Secret) {
					return stale
				}
			}
			if _, err = manager(ctx, kind, "rm", v.ID); err != nil {
				return err
			}
		}
	}
	node, err := worker(ctx, "info", "--format", "{{.Swarm.NodeID}}")
	if err != nil || node != s.Node {
		return stale
	}
	bindings := map[string]string{j.assetVolume(): j.Service, j.dbName(): j.Database, j.volumeName(): j.Volume, j.attachmentVolume(): j.ImportID}
	volumes, err := list(worker, "volume")
	if err != nil {
		return err
	}
	for _, name := range volumes {
		if bindings[name] == "" {
			return stale
		}
		raw, err := worker(ctx, "volume", "inspect", "--format", "{{json .}}", name)
		var v volumeInfo
		if err != nil || json.Unmarshal([]byte(raw), &v) != nil || !v.matches(name, j.Service, bindings[name]) {
			return stale
		}
		if _, err = worker(ctx, "volume", "rm", name); err != nil {
			return err
		}
	}
	networks, err := list(manager, "network")
	if err != nil {
		return err
	}
	for _, name := range networks {
		if name != "dp-net-"+j.Service {
			return stale
		}
		raw, err := manager(ctx, "network", "inspect", "--format", "{{json .}}", name)
		var n network
		if err != nil || json.Unmarshal([]byte(raw), &n) != nil || n.Name != name || n.Labels[owner] != j.Service || n.Driver != "overlay" || !n.Internal || !n.Attachable || !dockerID.MatchString(n.ID) || j.Network != "" && j.Network != n.ID {
			return stale
		}
		edges := s.edges()
		if s.Egress {
			edges = append(slices.Clone(edges), Edge{Container: proxyName})
		}
		for _, edge := range edges {
			attached, err := edge.run(ctx, manager, "inspect", "--type", "container", "--format", `{{with index .NetworkSettings.Networks "`+name+`"}}{{.NetworkID}}{{end}}`, edge.Container)
			if err != nil {
				return err
			}
			if attached != "" {
				if attached != n.ID {
					return stale
				}
				if _, err = edge.run(ctx, manager, "network", "disconnect", n.ID, edge.Container); err != nil {
					return err
				}
			}
		}
		if _, err = manager(ctx, "network", "rm", n.ID); err != nil {
			return err
		}
	}
	return nil
}
