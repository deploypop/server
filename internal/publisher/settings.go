package publisher

import (
	"context"
	"encoding/json"
	"net/netip"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/deploypop/server/internal/runtimecfg"
	"github.com/jackc/pgx/v5"
)

const proxyName = "dp-egress"

// Reserve the last usable address of the platform's /24 overlay. Docker
// reallocates dynamic container addresses even on a normal restart.
func proxySlot(n network) string {
	if len(n.IPAM.Config) != 1 {
		return ""
	}
	c := n.IPAM.Config[0]
	prefix, err := netip.ParsePrefix(c.Subnet)
	if err != nil || prefix.Bits() != 24 || prefix.Masked() != prefix || !prefix.Addr().Is4() || !prefix.Addr().IsPrivate() {
		return ""
	}
	addr := prefix.Addr().As4()
	addr[3] = 254
	result := netip.AddrFrom4(addr).String()
	if c.Gateway == result {
		return ""
	}
	return result
}

// gVisor tasks may not reach Docker's embedded resolver. Pin the address
// on this application's verified overlay, never the proxy's uplink.
func proxyAddress(ctx context.Context, cmd command, service, networkID string) (string, error) {
	if !uuid.MatchString(service) || !dockerID.MatchString(networkID) {
		return "", stale
	}
	value, err := cmd(ctx, "inspect", "--type", "container", "--format", `{{if .State.Running}}{{with index .NetworkSettings.Networks "dp-net-`+service+`"}}{{.NetworkID}} {{.IPAddress}} {{with .IPAMConfig}}{{.IPv4Address}}{{end}}{{end}}{{end}}`, proxyName)
	id, pair, _ := strings.Cut(value, " ")
	ip, pinned, ok := strings.Cut(pair, " ")
	if err != nil || !ok || ip != pinned || id != networkID || !privateIPv4(ip) {
		return "", stale
	}
	return ip, nil
}

func (j Job) configName() string { return "dp-env-" + j.Operation }

// No shell interpretation of tenant data. Each record is passed as one
// argument to the export builtin. Newlines and reserved names are rejected.
func (j Job) runtimeLaunch() []string {
	script := "set -eu\n"
	if j.ConfigID != "" {
		script += `while IFS= read -r entry; do
 export "$entry"
done < /run/secrets/runtime_env
`
	}
	if j.Egress {
		if !privateIPv4(j.EgressIP) {
			return nil
		}
		url := "http://" + j.EgressIP + ":3128"
		script += "export HTTPS_PROXY=" + url + " https_proxy=" + url + "\n"
		if j.Runtime == "node" {
			script += "export NODE_USE_ENV_PROXY=1\n"
		}
	}
	if j.Engine != "" {
		script += j.dbLaunch()[1]
	} else if j.Runtime == "go" {
		script += "exec /app/server"
	} else {
		script += "exec npm start"
	}
	return []string{"-c", script}
}

func (j Job) settingsMatch(command, args []string, secrets []json.RawMessage) bool {
	if j.Egress && !privateIPv4(j.EgressIP) || j.Runtime != "node" && j.Runtime != "go" || !slices.Equal(command, []string{"/bin/sh"}) || !slices.Equal(args, j.runtimeLaunch()) {
		return false
	}
	cfg, db := false, false
	for _, secret := range secrets {
		if !cfg && j.ConfigID != "" && secretMatches(secret, j.ConfigID, j.configName(), "runtime_env", "1000", 0400) {
			cfg = true
		} else if !db && j.Engine != "" && j.dbValid() && privateIPv4(j.DBHost) && dockerID.MatchString(j.Instance) && secretMatches(secret, j.Secret, j.dbName()+"-app", "db_pass", "1000", 0400) {
			db = true
		} else {
			return false
		}
	}
	return cfg == (j.ConfigID != "") && db == (j.Engine != "")
}

func (p *Publisher) prepareSettings(ctx context.Context, j *Job) error {
	var encrypted []byte
	var names []string
	if err := p.Queue.guard(ctx, *j, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `UPDATE releases SET runtime_egress=(runtime_egress OR ($2 AND runtime IN ('node','go'))) WHERE id=$1
 RETURNING runtime, runtime_egress, runtime_names, runtime_cipher, coalesce(runtime_secret_id,'')`, j.Release, p.Swarm.Egress).Scan(&j.Runtime, &j.Egress, &names, &encrypted, &j.ConfigID)
	}); err != nil {
		return err
	}
	if j.Egress {
		id, err := p.Swarm.network(ctx, *j)
		if err != nil {
			return err
		}
		j.Network = id
		j.EgressIP, err = proxyAddress(ctx, docker, j.Service, id)
		if err != nil {
			return err
		}
	}
	if len(names) == 0 {
		if j.ConfigID != "" || len(encrypted) > 0 {
			return stale
		}
		return nil
	}
	if j.Runtime != "node" && j.Runtime != "go" || !uuid.MatchString(j.Operation) {
		return stale
	}
	v, err := p.ConfigKey.Open(j.Service, j.Release, encrypted)
	if err != nil || !slices.Equal(v.Names(), names) {
		return stale
	}
	id, err := j.ensureConfig(ctx, v)
	if err != nil {
		return err
	}
	j.ConfigID = id
	return p.Queue.guard(ctx, *j, func(tx pgx.Tx) error {
		tag, e := tx.Exec(ctx, "UPDATE releases SET runtime_secret_id=$2 WHERE id=$1 AND (runtime_secret_id IS NULL OR runtime_secret_id=$2)", j.Release, id)
		if e != nil || tag.RowsAffected() != 1 {
			return stale
		}
		return nil
	})
}

func (v *service) configMatches(j Job) bool {
	return dockerID.MatchString(v.ID) && v.Spec.Name == j.configName() && v.Spec.Labels[owner] == j.Service && v.Spec.Labels[operation] == j.Operation && (j.ConfigID == "" || v.ID == j.ConfigID)
}
func configInput(v runtimecfg.Values) string {
	var b strings.Builder
	for _, n := range v.Names() {
		b.WriteString(n + "=" + v[n] + "\n")
	}
	return b.String()
}
func (j Job) ensureConfig(ctx context.Context, v runtimecfg.Values) (string, error) {
	var info service
	if inspect(ctx, "secret", j.configName(), &info) != nil {
		if j.ConfigID != "" || !v.Valid() {
			return "", stale
		}
		child, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		unlock, e := commandLock(child)
		if e != nil {
			return "", e
		}
		cmd := exec.CommandContext(child, "docker", "secret", "create", "--label", owner+"="+j.Service, "--label", operation+"="+j.Operation, j.configName(), "-")
		cmd.Stdin = strings.NewReader(configInput(v))
		e = cmd.Run()
		unlock()
		if e != nil || inspect(ctx, "secret", j.configName(), &info) != nil {
			return "", stale
		}
	}
	if !info.configMatches(j) {
		return "", stale
	}
	return info.ID, nil
}
func (j Job) removeConfig(ctx context.Context) error {
	if j.ConfigID == "" {
		return nil
	}
	var info service
	if inspect(ctx, "secret", j.ConfigID, &info) != nil {
		ids, e := docker(ctx, "secret", "ls", "-q", "--filter", "id="+j.ConfigID)
		if e != nil || ids != "" {
			return stale
		}
		return nil
	}
	if !info.configMatches(j) {
		return stale
	}
	_, err := docker(ctx, "secret", "rm", j.ConfigID)
	return err
}

// A candidate can fail after the secret is created but before Swarm reports
// a task. Those failures have no deployment row for Retire to discover.
func (q Queue) retireUnaccepted(ctx context.Context, s Swarm) error {
	var j Job
	err := pgx.BeginFunc(ctx, q.DB, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT r.id::text,r.service_id::text,j.operation_id::text,r.runtime_secret_id
    FROM releases r JOIN jobs j ON j.release_id=r.id AND j.service_id=r.service_id
    JOIN services s ON s.id=r.service_id
    WHERE r.runtime_secret_id IS NOT NULL AND r.status='failed' AND j.kind='deploy' AND j.state='failed'
    AND fleet_owned(s.id) AND (s.cluster_id IS NULL OR s.cluster_id=$1)
    AND s.verified_release_id IS DISTINCT FROM r.id AND NOT EXISTS(SELECT FROM deployments d WHERE d.release_id=r.id)
    ORDER BY r.id LIMIT 1`, s.Cluster).Scan(&j.Release, &j.Service, &j.Operation, &j.ConfigID)
	})
	if err == pgx.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	id, err := s.candidate(ctx, j)
	if err != nil {
		return err
	}
	if id != "" {
		return s.Remove(ctx, j, id)
	}
	if err = j.removeConfig(ctx); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, q.DB, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "UPDATE releases SET runtime_secret_id=NULL,runtime_cipher=NULL WHERE id=$1 AND service_id=$2 AND status='failed' AND runtime_secret_id=$3", j.Release, j.Service, j.ConfigID)
		return err
	})
}
