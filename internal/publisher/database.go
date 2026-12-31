package publisher

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Pin multi-platform indexes, never accept an image or a SQL fragment from the API.
const (
	mysqlImage    = "mysql@sha256:40cbe63f35f4ebcf8261d4bf3eceabce8a7d0043fef38b36315206a0c91a60ea"
	postgresImage = "postgres@sha256:e7642ac3e515e24afb33f63eb6a21f3326e4c0ae6110129f5ef206ee48502c93"
)

func (q Queue) ReserveDB(ctx context.Context, j *Job, cluster, node string) error {
	return q.guard(ctx, *j, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO service_databases AS b(service_id,engine,cluster_id,node_id,network_id)
 VALUES($1,$2,$3,$4,$5) ON CONFLICT(service_id) DO UPDATE SET service_id=b.service_id
 WHERE b.engine=excluded.engine AND b.cluster_id=excluded.cluster_id AND b.node_id=excluded.node_id AND b.network_id=excluded.network_id
 RETURNING id::text,coalesce(instance_id,''),coalesce(secret_id,''),coalesce(host(backend_ip),'')`, j.Service, j.Engine, cluster, node, j.Network).Scan(&j.Database, &j.Instance, &j.Secret, &j.DBHost)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE releases SET database_id=$1 WHERE id=$2 AND (database_id IS NULL OR database_id=$1)`, j.Database, j.Release)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return stale
		}
		return nil
	})
}

func (q Queue) ReadyDB(ctx context.Context, j Job) error {
	if !j.dbValid() || !privateIPv4(j.DBHost) || !dockerID.MatchString(j.Instance) || !dockerID.MatchString(j.Secret) {
		return stale
	}
	return q.guard(ctx, j, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE service_databases SET instance_id=$3,secret_id=$4,backend_ip=$5,initialized_at=coalesce(initialized_at,now())
 WHERE service_id=$1 AND id=$2 AND (instance_id IS NULL OR (instance_id=$3 AND secret_id=$4 AND backend_ip=$5))`, j.Service, j.Database, j.Instance, j.Secret, j.DBHost)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return stale
		}
		return nil
	})
}

func (j Job) dbName() string { return "dp-db-" + j.Database }
func (j Job) dbValid() bool {
	return uuid.MatchString(j.Database) && uuid.MatchString(j.Service) && j.SQLite == "" && (j.Engine == "mysql" || j.Engine == "postgresql")
}

// Secret bytes go only to stdin. Recover an interrupted create by checking
// the original service and binding labels, never regenerate on a live binding.
func (j Job) ensureSecret(ctx context.Context, kind string) (string, error) {
	name := j.dbName() + "-" + kind
	var info struct {
		ID   string
		Spec struct {
			Name   string
			Labels map[string]string
		}
	}
	if err := inspect(ctx, "secret", name, &info); err != nil {
		if j.Instance != "" {
			return "", stale
		}
		var b [24]byte
		if _, err = rand.Read(b[:]); err != nil {
			return "", err
		}
		child, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		unlock, lockErr := commandLock(ctx)
		if lockErr != nil {
			return "", lockErr
		}
		defer unlock()
		cmd := exec.CommandContext(child, "docker", "secret", "create", "--label", owner+"="+j.Service, "--label", "io.deploypop.binding="+j.Database, name, "-")
		cmd.Stdin = strings.NewReader(hex.EncodeToString(b[:]))
		if cmd.Run() != nil || inspect(ctx, "secret", name, &info) != nil {
			return "", stale
		}
	}
	if !dockerID.MatchString(info.ID) || info.Spec.Name != name || info.Spec.Labels[owner] != j.Service || info.Spec.Labels["io.deploypop.binding"] != j.Database {
		return "", stale
	}
	return info.ID, nil
}

func secretMatches(raw json.RawMessage, id, name, target, uid string, mode int) bool {
	var r struct {
		SecretID, SecretName string
		File                 struct {
			Name, UID, GID string
			Mode           int
		}
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	return dec.Decode(&r) == nil && dockerID.MatchString(id) && r.SecretID == id && r.SecretName == name && r.File.Name == target && r.File.UID == uid && r.File.GID == uid && r.File.Mode == mode
}

// Fixed script and aliases. Neither a password nor a URL containing one
// appears in the service environment, command arguments, image or release.
func (j Job) dbLaunch() []string {
	script := `set -eu
export DB_HOST=` + j.DBHost + `
export DB_USER=appuser DB_USERNAME=appuser DB_NAME=appdb DB_DATABASE=appdb DB_DATABASE_NAME=appdb
DB_PASSWORD="$(cat /run/secrets/db_pass)"
test -n "$DB_PASSWORD"
export DB_PASSWORD DB_PASS="$DB_PASSWORD"
`
	if j.Engine == "mysql" {
		script += `export DB_PORT=3306
export MYSQL_HOST="$DB_HOST" MYSQL_PORT="$DB_PORT" MYSQL_USER="$DB_USER" MYSQL_PASSWORD="$DB_PASSWORD" MYSQL_DATABASE="$DB_NAME" MYSQL_DB="$DB_NAME"
export DATABASE_URL="mysql://$DB_USER:$DB_PASSWORD@$DB_HOST:$DB_PORT/$DB_NAME"
export MYSQL_URL="$DATABASE_URL"
`
	} else {
		script += `export DB_PORT=5432
export PGHOST="$DB_HOST" PGPORT="$DB_PORT" PGUSER="$DB_USER" PGPASSWORD="$DB_PASSWORD" PGDATABASE="$DB_NAME"
export POSTGRES_HOST="$DB_HOST" POSTGRES_PORT="$DB_PORT" POSTGRES_USER="$DB_USER" POSTGRES_PASSWORD="$DB_PASSWORD" POSTGRES_DB="$DB_NAME"
export DATABASE_URL="postgresql://$DB_USER:$DB_PASSWORD@$DB_HOST:$DB_PORT/$DB_NAME"
export POSTGRES_URL="$DATABASE_URL" POSTGRESQL_URL="$DATABASE_URL"
`
	}
	return []string{"-c", script + `export DB_URL="$DATABASE_URL" DB_CONNECTION_STRING="$DATABASE_URL"
exec npm start`}
}

func launchMatches(j Job, command, args []string, secrets []json.RawMessage) bool {
	if j.Egress || j.ConfigID != "" {
		return j.settingsMatch(command, args, secrets)
	}
	if j.Engine == "" {
		return len(command)+len(args)+len(secrets) == 0
	}
	return j.dbValid() && privateIPv4(j.DBHost) && dockerID.MatchString(j.Instance) && slices.Equal(command, []string{"/bin/sh"}) && slices.Equal(args, j.dbLaunch()) && len(secrets) == 1 && secretMatches(secrets[0], j.Secret, j.dbName()+"-app", "db_pass", "1000", 0400)
}

type dbConfig struct {
	image, target string
	env           []string
}

func (j Job) dbConfig() dbConfig {
	if j.Engine == "mysql" {
		return dbConfig{mysqlImage, "/var/lib/mysql", []string{"MYSQL_ROOT_PASSWORD_FILE=/run/secrets/db_admin", "MYSQL_ROOT_HOST=localhost", "MYSQL_DATABASE=appdb", "MYSQL_USER=appuser", "MYSQL_PASSWORD_FILE=/run/secrets/db_pass"}}
	}
	return dbConfig{postgresImage, "/var/lib/postgresql/data", []string{"POSTGRES_PASSWORD_FILE=/run/secrets/db_admin", "POSTGRES_DB=appdb"}}
}

func (s Swarm) validDB(j Job, v service, admin string) bool {
	spec := v.Spec.TaskTemplate
	c := spec.ContainerSpec
	config := j.dbConfig()
	limits := spec.Resources.Limits
	if limits.NanoCPUs != 1e9 || limits.MemoryBytes != 1<<30 || limits.Pids != 256 {
		return false
	}
	if !j.dbValid() || !dockerID.MatchString(v.ID) || j.Instance != "" && v.ID != j.Instance || v.Spec.Name != j.dbName() || v.Spec.Labels[owner] != j.Service || v.Spec.Labels["io.deploypop.binding"] != j.Database ||
		v.Spec.Mode.Replicated.Replicas != 1 || len(spec.Networks) != 1 || spec.Networks[0].Target != j.Network || !slices.Equal(spec.Placement.Constraints, []string{"node.id==" + s.Node}) ||
		c.Image != config.image || c.User != "" || c.Privileged || len(c.Command)+len(c.Args)+len(c.Groups)+len(c.Hosts)+len(c.CapabilityAdd)+len(c.Configs)+len(v.Endpoint.Ports) != 0 ||
		!slices.Equal(c.Env, config.env) || len(c.Mounts) != 1 || !mountMatches(c.Mounts[0], j.dbName(), config.target) || len(c.Secrets) != 2 {
		return false
	}
	okAdmin, okApp := false, false
	for _, r := range c.Secrets {
		okAdmin = okAdmin || secretMatches(r, admin, j.dbName()+"-admin", "db_admin", "0", 0444)
		okApp = okApp || secretMatches(r, j.Secret, j.dbName()+"-app", "db_pass", "0", 0444)
	}
	return okAdmin && okApp
}

func (s Swarm) dbService(ctx context.Context, j *Job, admin string) error {
	config := j.dbConfig()
	name := j.dbName()
	var v service
	if err := inspect(ctx, "service", name, &v); err != nil {
		if j.Instance != "" {
			return stale
		}
		args := []string{"service", "create", "--detach=true", "--no-resolve-image", "--name", name, "--label", owner + "=" + j.Service, "--label", "io.deploypop.binding=" + j.Database,
			"--constraint", "node.id==" + s.Node, "--replicas", "1", "--network", j.Network, "--limit-cpu", "1", "--limit-memory", "1G", "--limit-pids", "256", "--log-driver", "none",
			"--mount", "type=volume,source=" + name + ",target=" + config.target + ",volume-nocopy",
			"--secret", "source=" + name + "-admin,target=db_admin", "--secret", "source=" + name + "-app,target=db_pass"}
		for _, v := range config.env {
			args = append(args, "--env", v)
		}
		if _, err = docker(ctx, append(args, config.image)...); err != nil {
			return err
		}
		if err = inspect(ctx, "service", name, &v); err != nil {
			return err
		}
	}
	if !s.validDB(*j, v, admin) {
		return stale
	}
	j.Instance = v.ID
	return nil
}

// Probe as the *application* over TCP. The official images briefly run a
// socket-only setup server, which must not count as ready.
const mysqlReady = `set -eu
export MYSQL_PWD="$(cat /run/secrets/db_pass)"
exec mysql --connect-timeout=2 -h127.0.0.1 -uappuser -Dappdb -Nse 'SELECT 1'`
const pgReady = `set -eu
export PGCONNECT_TIMEOUT=2 PGPASSWORD="$(cat /run/secrets/db_pass)"
exec psql -X -w -h 127.0.0.1 -U appuser -d appdb -Atqc 'SELECT 1'`

// The official PostgreSQL image would make POSTGRES_USER a superuser.
// Keep that role private and create a separate login only on first setup.
const pgInit = `set -eu
export PGCONNECT_TIMEOUT=2 PGPASSWORD="$(cat /run/secrets/db_admin)"
export APP_PASS="$(cat /run/secrets/db_pass)"
psql -X -w -h 127.0.0.1 -U postgres -d appdb -v ON_ERROR_STOP=1 -q <<'SQL'
\getenv pw APP_PASS
BEGIN;
SELECT format('CREATE ROLE appuser LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD %L', :'pw')
WHERE NOT EXISTS (SELECT FROM pg_roles WHERE rolname='appuser') \gexec
GRANT CONNECT ON DATABASE appdb TO appuser;
GRANT USAGE, CREATE ON SCHEMA public TO appuser;
COMMIT;
SQL
`

func (s Swarm) waitDatabase(ctx context.Context, j Job, first bool) error {
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	probe := mysqlReady
	if j.Engine == "postgresql" {
		probe = pgReady
	}
	for ctx.Err() == nil {
		id, err := s.worker(ctx, "ps", "--filter", "label=com.docker.swarm.service.id="+j.Instance, "-q", "--no-trunc")
		if err == nil && len(id) == 64 && !strings.Contains(id, "\n") {
			if first && j.Engine == "postgresql" {
				if _, err = s.worker(ctx, "exec", id, "sh", "-c", pgInit); err == nil {
					first = false
				}
			}
			if v, err := s.worker(ctx, "exec", id, "sh", "-c", probe); err == nil && v == "1" {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return ctx.Err()
}

func privateIPv4(host string) bool {
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Is4() && ip.IsPrivate()
}

// Resolve the stable service VIP on the application's own network. A
// sandbox need not have access to Docker's embedded DNS resolver.
func (s Swarm) resolveDB(ctx context.Context, j *Job, admin string) error {
	var v service
	if inspect(ctx, "service", j.Instance, &v) != nil || !s.validDB(*j, v, admin) {
		return stale
	}
	for _, vip := range v.Endpoint.VirtualIPs {
		if vip.NetworkID != j.Network {
			continue
		}
		prefix, err := netip.ParsePrefix(vip.Addr)
		if err != nil {
			return stale
		}
		host := prefix.Addr().String()
		if !privateIPv4(host) || j.DBHost != "" && j.DBHost != host {
			return stale
		}
		j.DBHost = host
		return nil
	}
	return stale
}

func (p *Publisher) prepareDatabase(ctx context.Context, j *Job) error {
	s := p.Swarm
	cluster, err := docker(ctx, "info", "--format", "{{.Swarm.Cluster.ID}}")
	if err != nil || cluster != s.Cluster || j.Cluster != "" && cluster != j.Cluster || !uuid.MatchString(j.Service) {
		return stale
	}
	if j.Network, err = s.network(ctx, *j); err != nil {
		return err
	}
	if err = p.Queue.ReserveDB(ctx, j, cluster, s.Node); err != nil || !j.dbValid() {
		return stale
	}
	first := j.Instance == ""
	if err = s.ensureVolume(ctx, j.dbName(), j.Service, j.Database, !first); err != nil {
		return err
	}
	admin, err := j.ensureSecret(ctx, "admin")
	if err != nil {
		return err
	}
	secret, err := j.ensureSecret(ctx, "app")
	if err != nil || !first && secret != j.Secret {
		return stale
	}
	j.Secret = secret
	if err = s.dbService(ctx, j, admin); err != nil {
		return err
	}
	if err = s.waitDatabase(ctx, *j, first); err != nil {
		return err
	}
	if err = s.resolveDB(ctx, j, admin); err != nil {
		return err
	}
	return p.Queue.ReadyDB(ctx, *j)
}
