package publisher

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"reflect"
	"time"

	"github.com/deploypop/server/internal/platform"
	"github.com/jackc/pgx/v5"
)

// Only the operator maps worker IDs to local Docker contexts. The manager
// owns service mutations and the gateway, workers own their local volumes.
type FleetConfig struct {
	Gateways       []Edge
	StaticReplicas int
	Manager        platform.Credential
	Workers        map[string]string
}
type guardKey struct{}

func commandLock(ctx context.Context) (func(), error) {
	db, ok := ctx.Value(guardKey{}).(platform.FencedDB)
	if !ok {
		return func() {}, nil
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return func() { _ = tx.Rollback(context.Background()) }, nil
}

func loadFleet(file string) (FleetConfig, error) {
	st, err := os.Lstat(file)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 {
		return FleetConfig{}, stale
	}
	b, err := os.ReadFile(file)
	var cfg FleetConfig
	if err != nil || json.Unmarshal(b, &cfg) != nil || len(cfg.Manager.Key) != 64 || cfg.Manager.Name == "" {
		return FleetConfig{}, stale
	}
	if cfg.StaticReplicas < 0 || cfg.StaticReplicas > 1 && cfg.StaticReplicas > len(cfg.Workers) {
		return FleetConfig{}, stale
	}
	seen := map[string]bool{}
	for _, e := range cfg.Gateways {
		if !dockerID.MatchString(e.Node) || !localName.MatchString(e.Context) || !localName.MatchString(e.Container) || seen[e.Node] {
			return FleetConfig{}, stale
		}
		seen[e.Node] = true
	}
	for node := range cfg.Workers {
		if !dockerID.MatchString(node) {
			return FleetConfig{}, stale
		}
	}
	return cfg, nil
}
func (p *Publisher) ServeFleet(ctx context.Context, file string) error {
	cfg, err := loadFleet(file)
	if err != nil {
		return err
	}
	db := p.Queue.DB
	l := platform.Leader{Credential: cfg.Manager}
	workers := map[string]context.CancelFunc{}
	defer func() {
		for _, cancel := range workers {
			cancel()
		}
	}()
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		probe, stop := context.WithTimeout(ctx, 5*time.Second)
		updated, e := loadFleet(file)
		if e != nil || updated.Manager != cfg.Manager {
			stop()
			return stale
		}
		for id, worker := range cfg.Workers {
			if current, ok := updated.Workers[id]; ok && current != worker {
				stop()
				return stale
			}
		}
		if !reflect.DeepEqual(cfg, updated) {
			for name, cancel := range workers {
				cancel()
				delete(workers, name)
			}
		}
		cfg = updated
		err = l.Elect(probe, db)
		if err == nil {
			nodes, e := platform.Nodes(probe, db)
			if e != nil {
				stop()
				return e
			}
			keep := map[string]bool{}
			for _, n := range nodes {
				if n.Cluster != p.Swarm.Cluster || !n.Healthy {
					continue
				}
				worker, ok := cfg.Workers[n.Swarm]
				if !ok {
					continue
				}
				keep[n.Name] = true
				if workers[n.Name] != nil {
					continue
				}
				child := *p
				child.Swarm.Node = n.Swarm
				child.Swarm.StaticReplicas = cfg.StaticReplicas
				child.Swarm.Gateways = cfg.Gateways
				child.Swarm.Workers = cfg.Workers
				child.Swarm.WorkerContext = worker
				scope := platform.FencedDB{DB: db, Leader: l, Node: n.Name, Cluster: n.Cluster}
				child.Queue = Queue{DB: scope}
				work, cancel := context.WithCancel(context.WithValue(ctx, guardKey{}, scope))
				workers[n.Name] = cancel
				go child.Monitor(work)
				go child.CleanDeleted(work)
				go child.ManageAvailability(work)
				go child.Run(work)
			}
			for name, cancel := range workers {
				if !keep[name] {
					cancel()
					delete(workers, name)
				}
			}
		} else if l.Term != 0 {
			stop()
			slog.Warn("lost management lease")
			return platform.ErrFenced
		} else if !errors.Is(err, pgx.ErrNoRows) {
			slog.Warn("standby waiting for management lock")
		}
		stop()
		select {
		case <-tick.C:
		case <-ctx.Done():
			return nil
		}
	}
	return nil
}
