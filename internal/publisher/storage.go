package publisher

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/deploypop/server/internal/build"
	"github.com/jackc/pgx/v5"
)

var filename = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9_-]{0,62}[.](db|sqlite|sqlite3)$")

// Reserve only after a successful build. A lease retry must keep the original
// volume, even if the first release never reached verification.
func (q Queue) Reserve(ctx context.Context, j *Job, cluster, node string) (bool, error) {
	var initialized bool
	err := q.guard(ctx, *j, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO service_storage AS b(service_id,cluster_id,node_id,sqlite_file)
   VALUES($1,$2,$3,$4) ON CONFLICT(service_id) DO UPDATE SET service_id=b.service_id
   WHERE b.cluster_id=excluded.cluster_id AND b.node_id=excluded.node_id AND b.sqlite_file=excluded.sqlite_file
   RETURNING id::text,initialized_at IS NOT NULL`, j.Service, cluster, node, j.SQLite).Scan(&j.Volume, &initialized)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE releases SET storage_id=$1 WHERE id=$2 AND (storage_id IS NULL OR storage_id=$1)`, j.Volume, j.Release)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return stale
		}
		return nil
	})
	return initialized, err
}

func (q Queue) Initialized(ctx context.Context, j Job) error {
	return q.guard(ctx, j, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE service_storage SET initialized_at=coalesce(initialized_at,now())
   WHERE service_id=$1 AND id=$2 AND sqlite_file=$3`, j.Service, j.Volume, j.SQLite)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return stale
		}
		return nil
	})
}

func (j Job) volumeName() string { return "dp-data-" + j.Volume }
func (j Job) mount() string {
	return "type=volume,source=" + j.volumeName() + ",target=/app/data,volume-nocopy"
}
func storageMatches(j Job, mounts []json.RawMessage, env []string) bool {
	if j.AssetVersions != "" {
		return j.assetSpec(mounts, env)
	}
	if j.Attach != "" {
		if len(mounts) == 0 || !j.validAttachment() {
			return false
		}
		idx := slices.IndexFunc(mounts, func(m json.RawMessage) bool { return mountMatches(m, j.attachmentVolume(), "/app/"+j.Attach) })
		if idx < 0 {
			return false
		}
		mounts = append(slices.Clone(mounts[:idx]), mounts[idx+1:]...)
	}
	if j.SQLite == "" {
		return len(mounts)+len(env) == 0 && j.Volume == ""
	}
	if len(mounts) != 1 || !uuid.MatchString(j.Volume) || !filename.MatchString(j.SQLite) || !slices.Equal(env, []string{"DATA_DIR=/app/data"}) {
		return false
	}
	return mountMatches(mounts[0], j.volumeName(), "/app/data")
}
func mountMatches(raw json.RawMessage, name, target string) bool {
	var m struct {
		Type, Source, Target string
		ReadOnly             bool
		VolumeOptions        struct {
			NoCopy       bool
			DriverConfig map[string]json.RawMessage
			Subpath      string
			Labels       map[string]string
		}
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	return dec.Decode(&m) == nil && m.Type == "volume" && m.Source == name && m.Target == target &&
		!m.ReadOnly && m.VolumeOptions.NoCopy && len(m.VolumeOptions.DriverConfig) == 0 && m.VolumeOptions.Subpath == "" && len(m.VolumeOptions.Labels) == 0
}

// The administrator may supply a separate Docker context for a remote worker.
// Prove the target node before making any local-volume changes.
func (s Swarm) worker(ctx context.Context, args ...string) (string, error) {
	if s.WorkerContext != "" {
		args = append([]string{"--context", s.WorkerContext}, args...)
	}
	return docker(ctx, args...)
}

type volumeInfo struct {
	Name, Driver, Scope string
	Labels, Options     map[string]string
}

func (v volumeInfo) matches(name, serviceID, bindingID string) bool {
	return v.Name == name && v.Driver == "local" && v.Scope == "local" && len(v.Options) == 0 &&
		v.Labels[owner] == serviceID && v.Labels["io.deploypop.binding"] == bindingID
}

func (s Swarm) volume(ctx context.Context, j Job, initialized bool) error {
	if !uuid.MatchString(j.Volume) || !filename.MatchString(j.SQLite) || !uuid.MatchString(j.Service) {
		return stale
	}
	return s.ensureVolume(ctx, j.volumeName(), j.Service, j.Volume, initialized)
}
func (s Swarm) ensureVolume(ctx context.Context, name, serviceID, bindingID string, initialized bool) error {
	node, err := s.worker(ctx, "info", "--format", "{{.Swarm.NodeID}}")
	if err != nil || node != s.Node {
		return stale
	}

	if !initialized {
		if _, err = s.worker(ctx, "volume", "create", "--driver", "local", "--label", owner+"="+serviceID, "--label", "io.deploypop.binding="+bindingID, name); err != nil {
			return err
		}
	}
	raw, err := s.worker(ctx, "volume", "inspect", "--format", "{{json .}}", name)
	var v volumeInfo
	if err != nil || json.Unmarshal([]byte(raw), &v) != nil || !v.matches(name, serviceID, bindingID) {
		return stale
	}
	return nil
}

// A trusted, networkless helper initializes the file before project code runs.
// Only chown the mount root, never walk tenant-controlled files as root.
const bootstrap = `const fs=require('node:fs'), {DatabaseSync}=require('node:sqlite');
const file='/app/data/'+process.argv[1], create=process.argv[2]==='create';
if (!create || fs.existsSync(file)) {
 const f=fs.lstatSync(file);
 if (!f.isFile() || f.nlink!==1 || (!create && f.size<512)) process.exit(2);
}
const db=new DatabaseSync(file);
if(create && fs.statSync(file).size===0) db.exec('PRAGMA user_version=0');
if (db.prepare('PRAGMA quick_check(1)').get().quick_check!=='ok') process.exit(3);
db.close();`

func (s Swarm) initialize(ctx context.Context, j Job, initialized bool) error {
	busy, err := s.worker(ctx, "ps", "-q", "--filter", "volume="+j.volumeName())
	if err != nil || busy != "" {
		return stale
	}
	common := []string{"run", "--rm", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--memory=256m", "--pids-limit=64", "--mount", j.mount()}
	mode := "check"
	if !initialized {
		mode = "create"
		if _, err = s.worker(ctx, append(common, "--cap-add=CHOWN", "--user=0:0", "--entrypoint", "chown", build.NodeImage, "1000:1000", "/app/data")...); err != nil {
			return err
		}
	}
	_, err = s.worker(ctx, append(common, "--user=1000:1000", "--entrypoint", "node", build.NodeImage, "-e", bootstrap, j.SQLite, mode)...)
	return err
}

// Never run two writers. Wait for actual task termination, not just a change
// to Swarm's desired replica count. A stale/unreachable worker fails closed.
func (s Swarm) scale(ctx context.Context, j Job, id string, up bool) (int64, error) {
	var v service
	if !dockerID.MatchString(id) || inspect(ctx, "service", id, &v) != nil || v.ID != id || v.Spec.Labels[owner] != j.Service || v.Spec.Name != "dp-web-"+v.Spec.Labels[operation] {
		return 0, stale
	}
	desired, arg := 0, "0"
	if up {
		desired, arg = j.copies(), strconv.Itoa(j.copies())
	}
	if v.Spec.Mode.Replicated.Replicas != desired {
		if _, err := docker(ctx, "service", "scale", "--detach=true", id+"="+arg); err != nil {
			return 0, err
		}
	}
	for i := 0; i < 40; i++ {
		if inspect(ctx, "service", id, &v) != nil || v.ID != id {
			return 0, stale
		}
		if v.Spec.Mode.Replicated.Replicas == desired {
			if up {
				return v.Version.Index, nil
			}
			states, err := docker(ctx, "service", "ps", "--no-trunc", "--format", "{{.CurrentState}}", id)
			if err != nil {
				return 0, err
			}
			done := true
			for line := range strings.SplitSeq(states, "\n") {
				state, _, _ := strings.Cut(line, " ")
				if !slices.Contains([]string{"", "Shutdown", "Complete", "Failed", "Rejected", "Remove"}, state) {
					done = false
				}
			}
			if done {
				return v.Version.Index, nil
			}
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return 0, errors.New("writer still active")
}

// A retry may encounter its own running candidate. Re-adopt it in Start, but
// never initialize a volume under a running process or join another writer.
func (p *Publisher) prepare(ctx context.Context, j *Job) error {
	s := p.Swarm
	cluster, err := docker(ctx, "info", "--format", "{{.Swarm.Cluster.ID}}")
	if err != nil || cluster != s.Cluster || j.Cluster != "" && j.Cluster != cluster {
		return stale
	}
	initialized, err := p.Queue.Reserve(ctx, j, s.Cluster, s.Node)
	if err != nil {
		return err
	}
	if err = s.volume(ctx, *j, initialized); err != nil {
		return err
	}
	if j.Previous != "" {
		if _, err = s.scale(ctx, *j, j.Previous, false); err != nil {
			return err
		}
	}
	existing, err := s.candidate(ctx, *j)
	if err != nil {
		return err
	}
	if existing != "" {
		if !initialized {
			return stale
		}
		return nil
	}
	if err = s.initialize(ctx, *j, initialized); err != nil {
		return err
	}
	return p.Queue.Initialized(ctx, *j)
}

func (s Swarm) candidate(ctx context.Context, j Job) (string, error) {
	id, err := docker(ctx, "service", "ls", "--filter", "label="+operation+"="+j.Operation, "-q")
	if err == nil && id != "" && !strings.Contains(id, "\n") {
		id, err = docker(ctx, "service", "inspect", "--format", "{{.ID}}", "dp-web-"+j.Operation)
	}
	if err != nil || id != "" && !dockerID.MatchString(id) {
		return "", stale
	}
	return id, nil
}

// If an update fails, quiesce its writer before allowing the verified service
// to restart. Do not undo a verification whose commit acknowledgement was lost.
func (p *Publisher) resume(parent context.Context, j Job) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 28*time.Second)
	defer cancel()
	q, s := p.Queue, p.Swarm
	var prior Job
	var ip string
	if err := q.guard(ctx, j, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT r.runtime,coalesce(r.runtime_secret_id,''),r.runtime_egress,coalesce(d.evidence->>'egress_ip',''),d.operation_id::text,d.desired_digest,host(d.backend_ip),coalesce(r.sqlite_file,'')
   FROM services s JOIN deployments d ON d.release_id=s.verified_release_id JOIN releases r ON r.id=d.release_id
   WHERE s.id=$1 AND s.swarm_service_id=$2 AND d.swarm_service_id=$2 AND s.cluster_id=$3`, j.Service, j.Previous, s.Cluster).Scan(&prior.Runtime, &prior.ConfigID, &prior.Egress, &prior.EgressIP, &prior.Operation, &prior.Digest, &ip, &prior.SQLite)
	}); err != nil {
		return err
	}
	if err := s.volume(ctx, j, true); err != nil {
		return err
	}
	prior.App, prior.Service = j.App, j.Service
	prior.Attach, prior.ImportID = j.Attach, j.ImportID
	if prior.SQLite != "" {
		prior.Volume = j.Volume
	}
	var v service
	if inspect(ctx, "service", j.Previous, &v) != nil {
		return stale
	}
	if v.Spec.Mode.Replicated.Replicas == 1 {
		return nil
	}
	v.Spec.Mode.Replicated.Replicas = 1
	if v.ID != j.Previous || !s.validate(prior, Target{Network: j.Network}, v) {
		return stale
	}
	id, err := s.candidate(ctx, j)
	if err != nil {
		return err
	}
	if id != "" {
		if _, err = s.scale(ctx, j, id, false); err != nil {
			return err
		}
	}
	if prior.SQLite != "" {
		if err = s.initialize(ctx, j, true); err != nil {
			return err
		}
	}
	version, err := s.scale(ctx, j, j.Previous, true)
	if err != nil {
		return err
	}
	return q.guard(ctx, j, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE deployments SET spec_version=$1 WHERE service_id=$2 AND swarm_service_id=$3 AND operation_id=$4 AND backend_ip=$5::inet`, version, j.Service, j.Previous, prior.Operation, ip)
		return err
	})
}
