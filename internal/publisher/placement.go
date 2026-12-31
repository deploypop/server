package publisher

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type Edge struct {
	Node, Context, Container string
}

var localName = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$")

func (s Swarm) edges() []Edge {
	if len(s.Gateways) > 0 {
		return s.Gateways
	}
	return []Edge{{Container: s.Gateway}}
}

func (e Edge) run(ctx context.Context, cmd command, args ...string) (string, error) {
	if e.Context != "" {
		flags := []string{"--context", e.Context}
		node, err := cmd(ctx, append(flags, "info", "--format", "{{.Swarm.NodeID}}")...)
		if err != nil || node != e.Node {
			return "", stale
		}
		args = append(flags, args...)
	}
	return cmd(ctx, args...)
}

func (e Edge) attach(ctx context.Context, cmd command, nw network) error {
	check := func() (string, error) {
		return e.run(ctx, cmd, "inspect", "--type", "container", "--format", `{{with index .NetworkSettings.Networks "`+nw.Name+`"}}{{.NetworkID}}{{end}}`, e.Container)
	}
	id, err := check()
	if err != nil {
		return err
	}
	if id == nw.ID {
		return nil
	}
	if id != "" {
		return stale
	}
	args := []string{"network", "connect"}
	if e.Container == proxyName {
		ip := proxySlot(nw)
		if ip == "" {
			return stale
		}
		args = append(args, "--ip", ip)
	}
	_, _ = e.run(ctx, cmd, append(args, nw.ID, e.Container)...)
	if id, err = check(); err != nil || id != nw.ID {
		return stale
	}
	return nil
}

func (s Swarm) attachEdges(ctx context.Context, cmd command, nw network) error {
	// Reconcile all edges, including restarted ones. One missing edge must
	// not disable the healthy paths. Removal, in contrast, requires every ack.
	edges := s.edges()
	replies := make(chan error, len(edges))
	for _, edge := range edges {
		go func() { replies <- edge.attach(ctx, cmd, nw) }()
	}
	ready := false
	for range edges {
		if err := <-replies; err == nil {
			ready = true
		}
	}
	if !ready {
		return errors.New("gateway network unavailable")
	}
	return nil
}

// Only immutable static images without a local binding may move freely.
// The desired count is stored with the verified deployment, not recomputed
// from the number of nodes currently reachable.
func (j Job) portable() bool {
	return j.Static && j.SQLite == "" && j.Volume == "" && j.Engine == "" && j.Database == "" &&
		j.Attach == "" && j.ImportID == "" && j.Migration == "" && j.AssetVersions == ""
}
func (j Job) copies() int {
	if j.portable() && j.Replicas > 1 {
		return j.Replicas
	}
	return 1
}
func (s Swarm) constraint(j Job) string {
	if j.copies() > 1 {
		return "node.labels.deploypop.pool==" + s.Cluster
	}
	return "node.id==" + s.Node
}
func (s Swarm) scheduling(j Job) []string {
	args := []string{"--constraint", s.constraint(j), "--replicas", strconv.Itoa(j.copies())}
	if j.copies() > 1 {
		args = append(args, "--replicas-max-per-node", "1")
	}
	return args
}

func (s Swarm) observeTasks(ctx context.Context, j Job, t Target, image, raw string, cmd command) (Target, error) {
	ids := strings.Fields(raw)
	if len(ids) != j.copies() {
		return t, errors.New("waiting for tasks")
	}
	slices.Sort(ids)
	nodes := map[string]bool{}
	for _, id := range ids {
		if !dockerID.MatchString(id) {
			return t, stale
		}
		var task struct {
			ID, ServiceID, NodeID string
			Status                struct{ State string }
			Spec                  struct{ ContainerSpec struct{ Image string } }
		}
		data, err := cmd(ctx, "inspect", "--type", "task", "--format", "{{json .}}", id)
		if err != nil || json.Unmarshal([]byte(data), &task) != nil || task.Status.State != "running" {
			return t, errors.New("task not running")
		}
		_, known := s.Workers[task.NodeID]
		if task.ID != id || task.ServiceID != t.ID || nodes[task.NodeID] || task.Spec.ContainerSpec.Image != image ||
			(j.copies() == 1 && task.NodeID != s.Node) || (j.copies() > 1 && !known) {
			return t, stale
		}
		nodes[task.NodeID] = true
	}
	tasks := strings.Join(ids, ",")
	if t.Task != "" && t.Task != tasks {
		return t, stale
	}
	t.Task = tasks
	return t, nil
}
