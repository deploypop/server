package publisher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// Monitor runs alongside the publisher. Swarm handles task replacement,
// including when the worker rejoins. The monitor never redeploys an image.
func (p *Publisher) Monitor(ctx context.Context) {
	for ctx.Err() == nil {
		if err := p.monitorRound(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("runtime checks unavailable")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (p *Publisher) monitorRound(ctx context.Context) error {
	s := p.Swarm
	cluster, err := docker(ctx, "info", "--format", "{{.Swarm.Cluster.ID}}")
	if err != nil || cluster != s.Cluster {
		return stale
	}
	watches, err := p.Queue.Watches(ctx, cluster)
	if err != nil {
		return err
	}
	if len(watches) == 0 {
		return nil
	}
	node, err := docker(ctx, "node", "inspect", "--format", "{{.Status.State}}", s.Node)
	if err != nil {
		return err
	}
	started := ""
	for _, edge := range s.edges() {
		value, e := edge.run(ctx, docker, "inspect", "--type", "container", "--format", "{{if .State.Running}}{{.State.StartedAt}}{{end}}", edge.Container)
		if e == nil && value != "" {
			started = value
			break
		}
	}
	var group sync.WaitGroup
	slots := make(chan struct{}, 4)
	for _, w := range watches {
		if ctx.Err() != nil {
			break
		}
		slots <- struct{}{}
		group.Go(func() {
			defer func() { <-slots }()
			timeout, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			sample := p.sample(timeout, w, node, started)
			if err := p.Queue.Record(ctx, w, sample); err != nil && !errors.Is(err, stale) && ctx.Err() == nil {
				slog.Warn("runtime snapshot unavailable")
			}
		})
	}
	group.Wait()
	return nil
}

func taskFailure(ctx context.Context, w Watch) string {
	if !dockerID.MatchString(w.LastTask) {
		return ""
	}
	raw, err := docker(ctx, "inspect", "--type", "task", "--format", "{{json .}}", w.LastTask)
	var task struct {
		ID, ServiceID string
		Status        struct {
			State           string
			ContainerStatus struct{ ExitCode int }
		}
	}
	if err != nil || json.Unmarshal([]byte(raw), &task) != nil || task.ID != w.LastTask || task.ServiceID != w.Target.ID {
		return ""
	}
	switch task.Status.State {
	case "failed", "complete":
		return fmt.Sprintf("PROCESS_EXIT_%d", task.Status.ContainerStatus.ExitCode)
	case "shutdown", "orphaned":
		return "TASK_REPLACED"
	}
	return ""
}

func (p *Publisher) sample(ctx context.Context, w Watch, node, started string) Sample {
	result := Sample{GatewayStart: started}
	if node != "ready" {
		result.Reason = "NODE_UNAVAILABLE"
		return result
	}
	if started == "" {
		result.Reason = "GATEWAY_UNAVAILABLE"
		return result
	}
	if !dockerID.MatchString(w.Target.ID) || !dockerID.MatchString(w.Network) || !uuid.MatchString(w.Service) || !uuid.MatchString(w.App) ||
		!uuid.MatchString(w.Operation) || !digest.MatchString(w.Digest) {
		result.Reason = "BINDING_CHANGED"
		return result
	}
	s := p.Swarm
	t, err := s.Observe(ctx, w.Job, w.Target)
	if errors.Is(err, stale) {
		result.Reason = "BINDING_CHANGED"
		return result
	}
	if err != nil || w.LastTask != t.Task {
		result.Reason = taskFailure(ctx, w)
		if err == nil && result.Reason == "" && w.OpenIncident == "" {
			result.Reason = "TASK_REPLACED"
		}
		if w.OpenIncident == "NODE_UNAVAILABLE" {
			result.Reason = ""
		}
	}
	if err != nil {
		if result.Reason == "" && w.OpenIncident == "" {
			result.Reason = "TASK_UNAVAILABLE"
		}
		if w.ConfigID == "" {
			result.Lines = readLogs(ctx, w.Target.ID)
		}
		return result
	}
	result.Task = t.Task
	// Only reconnect to the already bound, labelled internal network.
	if _, err = s.network(ctx, w.Job); err != nil {
		result.Reason = "GATEWAY_NETWORK"
		return result
	}
	if w.GatewayStart != "" && w.GatewayStart != started {
		result.Reason = "GATEWAY_RESTARTED"
	}
	result.Healthy = p.probe(ctx, "https://"+w.App+"."+p.Suffix, w.Job, "")
	if !result.Healthy && result.Reason == "" && w.OpenIncident == "" {
		result.Reason = "HTTP_CHECK_FAILED"
	}
	if w.ConfigID == "" {
		result.Lines = readLogs(ctx, w.Target.ID)
	}
	return result
}
