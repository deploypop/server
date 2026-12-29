package platform

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	hexenc "encoding/hex"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
)

type DB interface {
	Begin(context.Context) (pgx.Tx, error)
}

type Member struct {
	Name           string
	Roles          []string
	Capacity       int
	Cluster, Swarm string
}
type Status struct {
	Member
	State              string
	Healthy            bool
	Free, Used, Builds int
	Beat               int64
	Leader             bool
	Term               int64
}
type Credential struct {
	Name, Key string
}

func Secret() string {
	var data [32]byte
	rand.Read(data[:])
	return hexenc.EncodeToString(data[:])
}

func Hash(key string) []byte {
	if len(key) != 64 {
		return nil
	}
	b := sha256.Sum256([]byte(key))
	return b[:]
}

var ErrFenced = errors.New("fleet operation refused")

func one(row pgx.Row) error {
	var ok bool
	if err := row.Scan(&ok); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrFenced
		}
		return err
	}
	if !ok {
		return ErrFenced
	}
	return nil
}

// Admin methods are deliberately not registered with either HTTP server.
func Invite(ctx context.Context, db DB, m Member, init bool) (string, error) {
	key := Secret()
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if init {
			// Stop legacy claims before switching from a shared to a per-node capability.
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(74,1); INSERT INTO fleet_control DEFAULT VALUES"); err != nil {
				return err
			}
			if err := one(tx.QueryRow(ctx, "SELECT NOT EXISTS(SELECT FROM jobs WHERE state='leased')")); err != nil {
				return err
			}
		} else if err := one(tx.QueryRow(ctx, "SELECT true FROM fleet_control FOR UPDATE")); err != nil {
			return err
		}
		return one(tx.QueryRow(ctx, `INSERT INTO fleet_nodes(name,roles,capacity,cluster_id,swarm_id,state,ticket,expires)
 SELECT $1,$2,$3,nullif($4,''),nullif($5,''),'invited',$6,clock_timestamp()+interval '5 minutes'
 WHERE NOT $7::boolean OR 'manage'=ANY($2::text[]) RETURNING true`, m.Name, m.Roles, m.Capacity, m.Cluster, m.Swarm, Hash(key), init))
	})
	if err != nil {
		return "", err
	}
	return key, nil
}

func Join(ctx context.Context, db DB, name, ticket string) (Credential, error) {
	c := Credential{name, Secret()}
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		return one(tx.QueryRow(ctx, `UPDATE fleet_nodes SET identity_hash=$3,ticket=NULL,expires=NULL,state='active'
 WHERE name=$1 AND ticket=$2 AND state='invited' AND expires>clock_timestamp() RETURNING true`, name, Hash(ticket), Hash(c.Key)))
	})
	if err != nil {
		return Credential{}, err
	}
	return c, nil
}

func (c Credential) Heartbeat(ctx context.Context, db DB, seq int64, free int) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		return one(tx.QueryRow(ctx, `UPDATE fleet_nodes SET seen=clock_timestamp(),beat=$3,free_units=$4
 WHERE name=$1 AND identity_hash=$2 AND beat<$3 AND state IN ('active','draining') RETURNING true`, c.Name, Hash(c.Key), seq, free))
	})
}

func Nodes(ctx context.Context, db DB) ([]Status, error) {
	var out []Status
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT name,roles,capacity,coalesce(cluster_id,''),coalesce(swarm_id,''),state,
 coalesce(seen>clock_timestamp()-interval '20 seconds' AND state IN ('active','draining'),false),free_units,
 (SELECT coalesce(sum(units),0) FROM fleet_placements WHERE node=name OR destination=name),
 (SELECT count(*) FROM jobs WHERE fleet_worker=name AND state='leased' AND lease_until>clock_timestamp()),beat,
 coalesce(leader=name AND valid_until>clock_timestamp(),false),term FROM fleet_nodes CROSS JOIN fleet_control ORDER BY name`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s Status
			if err = rows.Scan(&s.Name, &s.Roles, &s.Capacity, &s.Cluster, &s.Swarm, &s.State, &s.Healthy, &s.Free, &s.Used, &s.Builds, &s.Beat, &s.Leader, &s.Term); err != nil {
				return err
			}
			out = append(out, s)
		}
		return rows.Err()
	})
	return out, err
}

func Change(ctx context.Context, db DB, name, action string) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if err := one(tx.QueryRow(ctx, "SELECT true FROM fleet_control FOR UPDATE")); err != nil {
			return err
		}
		var stmt string
		switch action {
		case "drain":
			stmt = "SET state='draining' WHERE name=$1 AND state IN ('active','draining')"
		case "resume":
			stmt = "SET state='active' WHERE name=$1 AND state='draining'"
		case "revoke":
			stmt = "SET state='revoked',identity_hash=NULL,ticket=NULL,free_units=0 WHERE name=$1 AND state IN ('invited','active','draining')"
		case "leave":
			stmt = `SET state='left',identity_hash=NULL,free_units=0 WHERE name=$1 AND state IN ('draining','revoked')
 AND NOT EXISTS(SELECT FROM fleet_placements WHERE node=$1 OR destination=$1)
 AND NOT EXISTS(SELECT FROM jobs WHERE fleet_worker=$1 AND state='leased')`
		default:
			return ErrFenced
		}
		if err := one(tx.QueryRow(ctx, "UPDATE fleet_nodes "+stmt+" RETURNING true", name)); err != nil {
			return err
		}
		if action != "resume" {
			_, err := tx.Exec(ctx, "UPDATE fleet_control SET valid_until='-infinity' WHERE leader=$1", name)
			return err
		}
		return nil
	})
}

// A process nonce distinguishes two processes using the same node identity.
// An expired holder can only campaign again as a new term.
type Leader struct {
	Credential
	Session string
	Term    int64
}

func (l *Leader) Elect(ctx context.Context, db DB) error {
	if l.Session == "" {
		l.Session = Secret()
	}
	var term int64
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL idle_in_transaction_session_timeout='15s'"); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `UPDATE fleet_control SET leader=$1,session_hash=$3,
 term=term+CASE WHEN $4::bigint=0 THEN 1 ELSE 0 END, valid_until=clock_timestamp()+interval '12 seconds'
 WHERE EXISTS(SELECT FROM fleet_nodes WHERE name=$1 AND identity_hash=$2 AND 'manage'=ANY(roles)
 AND state='active' AND seen>clock_timestamp()-interval '20 seconds')
 AND (($4=0 AND valid_until<=clock_timestamp()) OR
 ($4>0 AND leader=$1 AND session_hash=$3 AND term=$4 AND valid_until>clock_timestamp())) RETURNING term`, l.Name, Hash(l.Key), Hash(l.Session), l.Term).Scan(&term)
	})
	if err == nil {
		l.Term = term
	}
	return err
}

func (l Leader) Guard(ctx context.Context, tx pgx.Tx) error {
	return one(tx.QueryRow(ctx, `SELECT true FROM fleet_control WHERE leader=$1 AND session_hash=$2 AND term=$3
 AND valid_until>clock_timestamp() AND EXISTS(SELECT FROM fleet_nodes
 WHERE name=leader AND state='active' AND seen>clock_timestamp()-interval '20 seconds') FOR SHARE`, l.Name, Hash(l.Session), l.Term))
}

// Scope every publisher transaction, including monitor, retirement and cleanup.
type FencedDB struct {
	DB
	Leader        Leader
	Node, Cluster string
}

func (d FencedDB) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := d.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	// A paused or disconnected controller may strand a FOR SHARE lock.
	// Limit its lifetime even when the client can no longer cancel the query.
	if _, err = tx.Exec(ctx, "SET LOCAL idle_in_transaction_session_timeout='15s'"); err == nil {
		err = d.Leader.Guard(ctx, tx)
	}
	if err == nil {
		err = one(tx.QueryRow(ctx, `SELECT set_config('deploypop.node',name,true)=$1 FROM fleet_nodes WHERE name=$1
 AND cluster_id=$2 AND 'run'=ANY(roles) AND state IN ('active','draining') AND seen>clock_timestamp()-interval '20 seconds' FOR SHARE`, d.Node, d.Cluster))
	}
	if err != nil {
		tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

// Place must run in the same transaction as the lease. Unassigned services
// with old bindings need explicit adoption, never a best guess.
func Place(ctx context.Context, tx pgx.Tx, service, cluster string, cost int) (string, error) {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(74,2)"); err != nil {
		return "", err
	}
	var name string
	err := tx.QueryRow(ctx, `SELECT node FROM fleet_placements WHERE service_id=$1 AND destination IS NULL`, service).Scan(&name)
	if !errors.Is(err, pgx.ErrNoRows) {
		return name, err
	}
	err = tx.QueryRow(ctx, `INSERT INTO fleet_placements(service_id,node,units)
 SELECT s.id,n.name,$3 FROM services s JOIN fleet_nodes n ON n.name=(SELECT fleet_pick($2,$3))
 WHERE s.id=$1 AND s.cluster_id IS NULL AND NOT EXISTS(SELECT FROM service_storage WHERE service_id=s.id)
 AND NOT EXISTS(SELECT FROM service_databases WHERE service_id=s.id) RETURNING node`, service, cluster, cost).Scan(&name)
	return name, err
}

func ParseRoles(s string) []string { return strings.Split(s, ",") }
