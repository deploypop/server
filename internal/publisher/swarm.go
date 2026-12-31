package publisher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"
)

var dockerID = regexp.MustCompile("^[a-z0-9]{25}$")
var digest = regexp.MustCompile("^sha256:[a-f0-9]{64}$")
var uuid = regexp.MustCompile("^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$")

type Swarm struct {
	Egress                                          bool
	Gateways                                        []Edge
	Workers                                         map[string]string
	StaticReplicas                                  int
	AssetApp                                        string
	ImportDir                                       string
	Registry, Cluster, Node, Gateway, WorkerContext string
}

const owner = "io.deploypop.service"
const operation = "io.deploypop.operation"

func docker(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	unlock, lockErr := commandLock(ctx)
	if lockErr != nil {
		return "", lockErr
	}
	defer unlock()
	b, err := exec.CommandContext(ctx, "docker", args...).Output()
	return strings.TrimSpace(string(b)), err
}
func inspect(ctx context.Context, kind, id string, out any) error {
	raw, err := docker(ctx, kind, "inspect", "--format", "{{json .}}", id)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(raw), out)
}

type network struct {
	IPAM struct {
		Config []struct{ Subnet, Gateway string }
	}
	ID, Name, Driver     string
	Internal, Attachable bool
	Labels               map[string]string
}
type service struct {
	ID      string
	Version struct{ Index int64 }
	Spec    struct {
		Name         string
		Labels       map[string]string
		TaskTemplate struct {
			ContainerSpec struct {
				Image, User                       string
				ReadOnly, Privileged              bool
				Command, Args, Env, Groups, Hosts []string
				CapabilityAdd, CapabilityDrop     []string
				Mounts, Secrets, Configs          []json.RawMessage
			}
			Placement struct {
				Constraints []string
				MaxReplicas uint64
			}
			Networks  []struct{ Target string }
			Resources struct {
				Limits struct{ NanoCPUs, MemoryBytes, Pids int64 }
			}
		}
		Mode struct{ Replicated struct{ Replicas int } }
	}
	Endpoint struct {
		Ports      []json.RawMessage
		VirtualIPs []struct{ NetworkID, Addr string }
	}
}

func (s Swarm) network(ctx context.Context, j Job) (string, error) {
	n := "dp-net-" + j.Service
	var nw network
	if err := inspect(ctx, "network", n, &nw); err != nil {
		if j.Network != "" {
			return "", err
		}
		if _, err = docker(ctx, "network", "create", "--driver", "overlay", "--internal", "--attachable", "--label", owner+"="+j.Service, n); err != nil {
			return "", err
		}
		if err = inspect(ctx, "network", n, &nw); err != nil {
			return "", err
		}
	}
	if nw.Name != n || nw.Driver != "overlay" || !nw.Internal || !nw.Attachable || nw.Labels[owner] != j.Service || !dockerID.MatchString(nw.ID) || (j.Network != "" && j.Network != nw.ID) {
		return "", stale
	}
	if j.Egress {
		if !s.Egress {
			return "", stale
		}
		addr := proxySlot(nw)
		if addr == "" || j.EgressIP != "" && j.EgressIP != addr {
			return "", stale
		}
		if err := (Edge{Container: proxyName}).attach(ctx, docker, nw); err != nil {
			return "", err
		}
		if ip, err := proxyAddress(ctx, docker, j.Service, nw.ID); err != nil || ip != addr {
			return "", stale
		}
	}
	if err := s.attachEdges(ctx, docker, nw); err != nil {
		return "", err
	}
	return nw.ID, nil
}

func (s Swarm) validate(j Job, t Target, v service) bool {
	spec := v.Spec.TaskTemplate
	c := spec.ContainerSpec
	limits := spec.Resources.Limits
	return dockerID.MatchString(v.ID) && v.Spec.Name == "dp-web-"+j.Operation && v.Spec.Labels[owner] == j.Service && v.Spec.Labels[operation] == j.Operation &&
		(t.ID == "" || t.ID == v.ID && t.Version == v.Version.Index) && v.Spec.Mode.Replicated.Replicas == j.copies() && (j.copies() == 1 || spec.Placement.MaxReplicas == 1) &&
		c.Image == s.Registry+"/apps/"+j.App+"@"+j.Digest && c.ReadOnly && c.User == "1000:1000" && !c.Privileged &&
		launchMatches(j, c.Command, c.Args, c.Secrets) && len(c.Groups)+len(c.Hosts) == 0 &&
		storageMatches(j, c.Mounts, c.Env) && len(c.Configs)+len(c.CapabilityAdd)+len(v.Endpoint.Ports) == 0 && slices.Contains(c.CapabilityDrop, "ALL") &&
		len(spec.Networks) == 1 && spec.Networks[0].Target == t.Network &&
		slices.Equal(spec.Placement.Constraints, []string{s.constraint(j)}) &&
		limits.NanoCPUs == 1e9 && limits.MemoryBytes == 384<<20 && limits.Pids == 128
}

// An operation has a deterministic name. After a lost acknowledgement only
// adopt a service that matches the complete platform binding.
func (s Swarm) Start(ctx context.Context, j Job) (Target, error) {
	var t Target
	if j.Egress && !privateIPv4(j.EgressIP) || !uuid.MatchString(j.App) || !uuid.MatchString(j.Service) || !uuid.MatchString(j.Operation) || !digest.MatchString(j.Digest) || j.Cluster != "" && j.Cluster != s.Cluster {
		return t, stale
	}
	actual, err := docker(ctx, "info", "--format", "{{.Swarm.Cluster.ID}}")
	if err != nil || actual != s.Cluster {
		return t, stale
	}
	t.Cluster = actual
	if j.Previous != "" {
		var old service
		if inspect(ctx, "service", j.Previous, &old) != nil || old.ID != j.Previous || old.Spec.Labels[owner] != j.Service {
			return t, errors.New("binding mismatch")
		}
	}
	if t.Network, err = s.network(ctx, j); err != nil {
		return t, errors.New("network")
	}
	name := "dp-web-" + j.Operation
	var v service
	if err = inspect(ctx, "service", name, &v); err != nil {
		args := []string{"service", "create", "--detach=true", "--name", name,
			"--label", owner + "=" + j.Service, "--label", operation + "=" + j.Operation, "--with-registry-auth", "--no-resolve-image",
			"--network", t.Network,
			"--limit-cpu", "1", "--limit-memory", "384M", "--limit-pids", "128",
			"--cap-drop", "ALL", "--user", "1000:1000", "--read-only",
			"--restart-condition", "any", "--restart-delay", "5s", "--restart-max-attempts", "5", "--restart-window", "120s"}
		args = append(args, s.scheduling(j)...)
		if j.AssetVersions != "" {
			if !j.validAssets() {
				return t, stale
			}
			args = append(args, "--mount", j.assetMount(), "--env", j.assetEnv())
		}
		if j.SQLite != "" {
			if !uuid.MatchString(j.Volume) || !filename.MatchString(j.SQLite) {
				return t, stale
			}
			args = append(args, "--mount", j.mount(), "--env", "DATA_DIR=/app/data")
		}
		if j.Attach != "" {
			if !j.validAttachment() {
				return t, stale
			}
			args = append(args, "--mount", j.attachmentMount())
		}
		image := s.Registry + "/apps/" + j.App + "@" + j.Digest
		if j.ConfigID != "" {
			if !dockerID.MatchString(j.ConfigID) {
				return t, stale
			}
			args = append(args, "--secret", "source="+j.configName()+",target=runtime_env,uid=1000,gid=1000,mode=0400")
			// Do not persist stdout from code that can read application secrets.
			args = append(args, "--log-driver", "none")
		} else {
			args = append(args, "--log-driver", "json-file", "--log-opt", "max-size=1m", "--log-opt", "max-file=2")
		}
		if j.Engine != "" {
			if !j.dbValid() || !privateIPv4(j.DBHost) || !dockerID.MatchString(j.Instance) || !dockerID.MatchString(j.Secret) {
				return t, stale
			}
			args = append(args, "--secret", "source="+j.dbName()+"-app,target=db_pass,uid=1000,gid=1000,mode=0400")
		}
		if j.Egress || j.ConfigID != "" || j.Engine != "" {
			args = append(args, "--entrypoint", "/bin/sh", image)
			args = append(args, j.runtimeLaunch()...)
		} else {
			args = append(args, image)
		}
		_, createErr := docker(ctx, args...)
		if err = inspect(ctx, "service", name, &v); err != nil {
			return t, fmt.Errorf("create service: %v", createErr)
		}
	}
	// A newly scheduled service can acquire its VIP after create returns.
	// Pin its version only once the network assignment has settled. Never
	// relax the previously recorded version in Observe or on adoption.
	for attempt := 0; attempt < 30; attempt++ {
		if !s.validate(j, t, v) {
			return t, errors.New("spec mismatch")
		}
		for _, vip := range v.Endpoint.VirtualIPs {
			if vip.NetworkID != t.Network {
				continue
			}
			addr, err := netip.ParsePrefix(vip.Addr)
			if err != nil || !privateIPv4(addr.Addr().String()) {
				return t, stale
			}
			t.IP = addr.Addr().String()
			t.ID = v.ID
			t.Version = v.Version.Index
			return t, nil
		}
		select {
		case <-ctx.Done():
			return t, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
		id := v.ID
		v = service{}
		if inspect(ctx, "service", id, &v) != nil || v.ID != id {
			return t, stale
		}
	}
	return t, errors.New("service has no internal address")
}

func (s Swarm) Observe(ctx context.Context, j Job, t Target) (Target, error) {
	var v service
	if inspect(ctx, "service", t.ID, &v) != nil || !s.validate(j, t, v) {
		return t, stale
	}
	wantIP := t.IP
	t.IP = ""
	for _, vip := range v.Endpoint.VirtualIPs {
		if vip.NetworkID == t.Network {
			addr, err := netip.ParsePrefix(vip.Addr)
			if err != nil || !addr.Addr().IsPrivate() || !addr.Addr().Is4() {
				return t, stale
			}
			if wantIP != "" && wantIP != addr.Addr().String() {
				return t, stale
			}
			t.IP = addr.Addr().String()
		}
	}
	raw, err := docker(ctx, "service", "ps", "--no-trunc", "--filter", "desired-state=running", "-q", t.ID)
	if err != nil || t.IP == "" {
		return t, errors.New("waiting for task")
	}
	return s.observeTasks(ctx, j, t, v.Spec.TaskTemplate.ContainerSpec.Image, raw, docker)
}

func (s Swarm) Remove(ctx context.Context, j Job, id string) error {
	var v service
	if !dockerID.MatchString(id) || inspect(ctx, "service", id, &v) != nil || v.ID != id || v.Spec.Labels[owner] != j.Service ||
		v.Spec.Labels[operation] != j.Operation || v.Spec.Name != "dp-web-"+j.Operation {
		return stale
	}
	_, err := docker(ctx, "service", "rm", id)
	return err
}
