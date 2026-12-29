package publisher

import (
	"bytes"
	"context"
	"crypto/sha256"
	"os"
	"slices"

	"github.com/deploypop/server/internal/build"
	"github.com/deploypop/server/internal/platform"
	"github.com/jackc/pgx/v5"
)

// Transfers are operator-only. They never create a release or replace the
// database. Use the normal pause/resume protocol for routing and validation.
type Transfer struct {
	Service     string
	Generation  int64
	Destination string
	Archive     string
	Registry    string
	Contexts    map[string]string
}

type move struct {
	Watch
	from, to Swarm
	hash     []byte
}

func (t Transfer) inspect(ctx context.Context, tx pgx.Tx, create bool) (move, error) {
	var m move
	if !uuid.MatchString(t.Service) || !build.Local(t.Registry) {
		return m, stale
	}
	var cluster, from, to string
	// Exclusive interlock with all guarded publisher transactions and Docker calls.
	var locked bool
	if err := tx.QueryRow(ctx, "SELECT true FROM fleet_control FOR UPDATE").Scan(&locked); err != nil {
		return m, err
	}
	if err := tx.QueryRow(ctx, `SELECT s.cluster_id,n.swarm_id,x.swarm_id,p.snapshot FROM fleet_placements p
 JOIN services s ON s.id=p.service_id JOIN fleet_nodes n ON n.name=p.node
 JOIN fleet_nodes x ON x.name=$2 AND x.cluster_id=n.cluster_id AND x.name<>p.node
 WHERE p.service_id=$1 AND s.cluster_id=n.cluster_id AND s.generation=$3
 AND (p.destination=$2 OR ($4 AND p.destination IS NULL AND n.state='draining'))
 AND x.state='active' AND x.seen>clock_timestamp()-interval '20 seconds'
 AND x.capacity>=p.units+(SELECT coalesce(sum(units),0) FROM fleet_placements WHERE (node=x.name OR destination=x.name) AND service_id<>s.id)
 AND (p.destination IS NOT NULL OR x.free_units>=p.units)
 AND s.desired_state='sleeping' AND s.observed_state='sleeping'
 AND NOT EXISTS(SELECT FROM jobs WHERE service_id=s.id AND state IN ('leased','queued'))
 AND NOT EXISTS(SELECT FROM releases WHERE service_id=s.id AND status IN ('uploading','queued','building','built','deploying','verifying'))
 AND NOT EXISTS(SELECT FROM service_imports WHERE service_id=s.id)
 AND NOT EXISTS(SELECT FROM service_databases WHERE service_id=s.id)
 AND NOT EXISTS(SELECT FROM service_storage WHERE service_id=s.id AND (cluster_id<>s.cluster_id OR node_id<>n.swarm_id OR initialized_at IS NULL))
 FOR UPDATE OF s,p,n,x`, t.Service, t.Destination, t.Generation, create).Scan(&cluster, &from, &to, &m.hash); err != nil {
		return m, err
	}
	if err := scanWatch(tx.QueryRow(ctx, bindingSQL+" AND s.id=$2", cluster, t.Service), cluster, &m.Watch); err != nil {
		return m, err
	}
	if m.AssetVersions != "" || m.Engine != "" || !dockerID.MatchString(m.Target.ID) {
		return m, stale
	}
	for node, sw := range map[string]*Swarm{from: &m.from, to: &m.to} {
		ref, ok := t.Contexts[node]
		if !ok {
			return m, stale
		}
		*sw = Swarm{Node: node, Cluster: cluster, Registry: t.Registry, WorkerContext: ref}
	}
	return m, nil
}

func (m move) stopped(ctx context.Context) (service, error) {
	var v service
	actual, err := docker(ctx, "info", "--format", "{{.Swarm.Cluster.ID}}")
	if err != nil || actual != m.Cluster || inspect(ctx, "service", m.Target.ID, &v) != nil || v.ID != m.Target.ID || v.Spec.Mode.Replicated.Replicas != 0 {
		return v, stale
	}
	// A resumable transfer may already have switched the zero-replica
	// service from the shared pool to the pinned destination.
	v.Spec.Mode.Replicated.Replicas = m.copies()
	if !m.from.validate(m.Job, Target{Network: m.Network}, v) {
		pinned := m.Job
		pinned.Replicas = 1
		v.Spec.Mode.Replicated.Replicas = 1
		if !m.to.validate(pinned, Target{Network: m.Network}, v) {
			return v, stale
		}
	}
	_, err = m.from.scale(ctx, m.Job, m.Target.ID, false)
	return v, err
}

// Only a single clean SQLite file is supported. Never unpack a tenant archive.
// Refuse symlinks, sidecars, attachments, dirty files and differing old copies.
const transferFile = `const fs=require('node:fs'),{DatabaseSync}=require('node:sqlite');
const name=process.argv[1],file='/app/data/'+name,mode=process.argv[2];
const entries=fs.readdirSync('/app/data');
if(entries.some(x=>x!==name))process.exit(2);
let data;
if(mode==='restore'){
 data=fs.readFileSync(0);
 if(!entries.length)fs.writeFileSync(file,data,{flag:'wx',mode:0o600});
}
const st=fs.lstatSync(file);
if(!st.isFile()||st.nlink!==1||st.size<512||st.size>48*1024*1024)process.exit(3);
const raw=fs.readFileSync(file);
if(data&&!data.equals(raw))process.exit(4);
const db=new DatabaseSync(file,{readOnly:true});
if(db.prepare('PRAGMA quick_check').get().quick_check!=='ok')process.exit(5);
db.close();
process.stdout.write(raw);`

func (m move) copy(ctx context.Context, s Swarm, restore bool, b []byte) ([]byte, error) {
	if m.SQLite == "" {
		return nil, nil
	}
	if err := s.volume(ctx, m.Job, !restore); err != nil {
		return nil, err
	}
	if busy, err := s.worker(ctx, "ps", "-q", "--filter", "volume="+m.volumeName()); err != nil || busy != "" {
		return nil, stale
	}
	mode := "backup"
	if restore {
		mode = "restore"
		if _, err := s.worker(ctx, "run", "--rm", "--network=none", "--pull=never", "--read-only", "--cap-drop=ALL", "--cap-add=CHOWN", "--user=0:0", "--mount", m.mount(), "--entrypoint", "chown", build.NodeImage, "1000:1000", "/app/data"); err != nil {
			return nil, err
		}
	}
	return s.helper(ctx, "none", bytes.NewReader(b), "--mount", m.mount(), "--entrypoint", "node", build.NodeImage, "-e", transferFile, m.SQLite, mode)
}

func (t Transfer) seal(m move, b []byte) []byte {
	h := sha256.New()
	for _, v := range []string{t.Service, m.Release, m.Volume, m.from.Node, m.to.Node, m.Target.ID, m.Operation} {
		h.Write([]byte(v + "\x00"))
	}
	h.Write(b)
	return h.Sum(nil)
}

func (t Transfer) Backup(ctx context.Context, db platform.DB) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		m, err := t.inspect(ctx, tx, true)
		if err != nil {
			return err
		}
		if len(m.hash) != 0 {
			return stale
		}
		v, err := m.stopped(ctx)
		if err != nil || !m.from.validate(m.Job, m.Target, v) {
			return stale
		}
		b, err := m.copy(ctx, m.from, false, nil)
		if err != nil {
			return err
		}
		h := t.seal(m, b)
		f, err := os.OpenFile(t.Archive, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err = f.Write(b); err != nil {
			return err
		}
		if err = f.Sync(); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE fleet_placements SET destination=$2,snapshot=$3 WHERE service_id=$1", t.Service, t.Destination, h)
		return err
	})
}

func (t Transfer) Restore(ctx context.Context, db platform.DB) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		m, err := t.inspect(ctx, tx, false)
		if err != nil {
			return err
		}
		st, err := os.Lstat(t.Archive)
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 48<<20 {
			return stale
		}
		b, err := os.ReadFile(t.Archive)
		if err != nil || !bytes.Equal(t.seal(m, b), m.hash) {
			return stale
		}
		v, err := m.stopped(ctx)
		if err != nil {
			return err
		}
		got, err := m.copy(ctx, m.to, true, b)
		if err != nil || !bytes.Equal(got, b) {
			return stale
		}
		if slices.Equal(v.Spec.TaskTemplate.Placement.Constraints, []string{m.from.constraint(m.Job)}) {
			if _, err = docker(ctx, "service", "update", "--detach=true", "--no-resolve-image", "--constraint-rm", m.from.constraint(m.Job), "--constraint-add", "node.id=="+m.to.Node, m.Target.ID); err != nil {
				return err
			}
		}
		m.Replicas = 1
		v, err = m.stopped(ctx)
		if err != nil || !m.to.validate(m.Job, Target{Network: m.Network}, v) {
			return stale
		}
		if m.SQLite != "" {
			tag, e := tx.Exec(ctx, "UPDATE service_storage SET node_id=$2 WHERE service_id=$1 AND id=$3 AND node_id=$4", t.Service, m.to.Node, m.Volume, m.from.Node)
			if e != nil || tag.RowsAffected() != 1 {
				return stale
			}
		}
		if _, err = tx.Exec(ctx, "UPDATE deployments SET spec_version=$2,evidence=evidence || jsonb_build_object('replicas',1) WHERE release_id=$1", m.Release, v.Version.Index); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, "UPDATE fleet_placements SET node=destination,destination=NULL,snapshot=NULL,generation=generation+1 WHERE service_id=$1", t.Service); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, "UPDATE services SET generation=generation+1 WHERE id=$1", t.Service); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO events(app_id,service_id,release_id,type) VALUES($1,$2,$3,'fleet.moved')", m.App, t.Service, m.Release)
		return err
	})
}

// Bind attaches a reviewed, already running service without creating any
// Docker objects or changing release history. Caller supplies its generation.
func (t Transfer) Bind(ctx context.Context, db platform.DB) error {
	if !uuid.MatchString(t.Service) || !build.Local(t.Registry) {
		return stale
	}
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(ctx, "SELECT true FROM fleet_control FOR UPDATE").Scan(&locked); err != nil {
			return err
		}
		var sw Swarm
		if err := tx.QueryRow(ctx, `SELECT n.cluster_id,n.swarm_id FROM services s
 JOIN fleet_nodes n ON n.cluster_id=s.cluster_id AND n.name=$2
 WHERE s.id=$1 AND s.generation=$3 AND s.desired_state='running'
 AND n.state='active' AND n.seen>clock_timestamp()-interval '20 seconds'
 AND NOT EXISTS(SELECT FROM fleet_placements WHERE service_id=s.id AND (node<>n.name OR destination IS NOT NULL))
 AND NOT EXISTS(SELECT FROM service_storage WHERE service_id=s.id AND (node_id<>n.swarm_id OR cluster_id<>n.cluster_id OR initialized_at IS NULL))
 AND NOT EXISTS(SELECT FROM service_databases WHERE service_id=s.id)
 AND NOT EXISTS(SELECT FROM service_imports WHERE service_id=s.id)
 AND NOT EXISTS(SELECT FROM jobs WHERE service_id=s.id AND state IN ('leased','queued'))
 AND NOT EXISTS(SELECT FROM releases WHERE service_id=s.id AND status IN ('uploading','queued','building','built','deploying','verifying'))
 FOR UPDATE OF s,n`, t.Service, t.Destination, t.Generation).Scan(&sw.Cluster, &sw.Node); err != nil {
			return err
		}
		ref, ok := t.Contexts[sw.Node]
		if !ok {
			return stale
		}
		sw.WorkerContext = ref
		sw.Registry = t.Registry
		var w Watch
		if err := scanWatch(tx.QueryRow(ctx, bindingSQL+" AND s.id=$2", sw.Cluster, t.Service), sw.Cluster, &w); err != nil {
			return err
		}
		if w.AssetVersions != "" || !dockerID.MatchString(w.Target.ID) || !uuid.MatchString(w.Operation) {
			return stale
		}
		actual, err := docker(ctx, "info", "--format", "{{.Swarm.Cluster.ID}}")
		if err != nil || actual != sw.Cluster {
			return stale
		}
		if _, err = sw.Observe(ctx, w.Job, w.Target); err != nil {
			return err
		}
		if w.SQLite != "" {
			if err = sw.volume(ctx, w.Job, true); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `INSERT INTO fleet_placements(service_id,node,units) VALUES ($1,$2,1) ON CONFLICT(service_id) DO NOTHING`, t.Service, t.Destination)
		return err
	})
}
