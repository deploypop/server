package publish

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/gateway"
	"github.com/jackc/pgx/v5"
)

// The last verified table lets the data plane outlive all
// controllers. Explicit withdrawal, transfer, and lease expiry still apply.
const publicRoutes = `SELECT a.id::text,coalesce(a.subdomain,''),host(d.backend_ip),
 r.id::text,d.desired_digest,d.operation_id::text,d.state='verifying',
 least(d.trial_until,j.lease_until,$1),coalesce(c.hostname,''),coalesce(c.valid_until,$1),coalesce(c.challenge,'')
 FROM apps a JOIN workspaces w ON w.id=a.workspace_id
 JOIN services s ON s.app_id=a.id JOIN deployments d ON d.service_id=s.id
 JOIN releases r ON r.id=d.release_id
 JOIN jobs j ON j.operation_id=d.operation_id AND j.release_id=r.id
 LEFT JOIN custom_domains c ON c.app_id=a.id AND c.valid_until IS NOT NULL
 WHERE a.status='active' AND w.status='active' AND d.retired_at IS NULL
 AND d.backend_ip IS NOT NULL AND d.desired_digest=r.image_digest
 AND (NOT EXISTS(SELECT FROM fleet_control) OR EXISTS(
 SELECT FROM fleet_placements fp JOIN fleet_nodes fn ON fn.name=fp.node
 WHERE fp.service_id=s.id AND fp.destination IS NULL AND fn.state IN ('active','draining') AND fn.cluster_id=d.cluster_id
 AND (d.state='verified' OR fn.seen>statement_timestamp()-interval '20 seconds') ))
 AND ((s.verified_release_id=r.id AND d.state='verified' AND r.status='verified' AND s.desired_state='running')
 OR (d.state='verifying' AND r.status='verifying' AND j.state='leased'
 AND j.expected_generation=s.generation AND j.lease_until>statement_timestamp()
 AND d.trial_until>statement_timestamp()))
 ORDER BY (d.state='verifying') DESC`

func (s *Service) RoutingTable(ctx context.Context, db auth.DB, suffix string) (gateway.Table, error) {
	return s.TableAfter(ctx, db, suffix, "")
}

func (s *Service) TableAfter(ctx context.Context, db auth.DB, suffix, base string) (gateway.Table, error) {
	t := gateway.Table{Base: base, Suffix: suffix, Routes: make(map[string][]gateway.Binding)}
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		// READ COMMITTED takes a fresh view for the SELECT after the revision lock.
		if err := tx.QueryRow(ctx, "UPDATE route_revision SET revision=revision+1 RETURNING revision,clock_timestamp()").Scan(&t.Revision, &t.Issued); err != nil {
			return err
		}
		if base != "" {
			var known bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM route_history WHERE checkpoint=$1::uuid)", base).Scan(&known); err != nil {
				return err
			}
			if !known {
				return errors.New("missing route history, reconcile before serving updates")
			}
		}
		until := t.Issued.Add(gateway.Freshness)
		rows, err := tx.Query(ctx, publicRoutes, until)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var b gateway.Binding
			var app, label, custom, challenge string
			var trial bool
			var lease, expires time.Time
			if err := rows.Scan(&app, &label, &b.IP, &b.Release, &b.Digest, &b.Operation, &trial, &lease, &custom, &expires, &challenge); err != nil {
				return err
			}
			b.App = app
			b.Durable = true
			if trial {
				b.App = ""
				b.Owner = app
				b.Durable = false
				b.Until = lease
			}
			t.Routes[app] = append(t.Routes[app], b)
			if label != "" {
				t.Routes[label] = append(t.Routes[label], b)
			}
			if !trial && s.Domains != nil && s.Domains.allowed(custom) {
				b.Domain = &gateway.Ownership{Challenge: challenge, Address: s.Domains.IP.String(), VerifiedUntil: expires}
				t.Routes[custom] = []gateway.Binding{b}
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		// Only changes to the canonical routing view create history entries.
		body, err := json.Marshal(t.Routes)
		if err != nil {
			return err
		}
		digest := sha256.Sum256(body)
		err = tx.QueryRow(ctx, "SELECT checkpoint::text FROM (SELECT checkpoint,content FROM route_history ORDER BY revision DESC LIMIT 1) prev WHERE content=$1", digest[:]).Scan(&t.Head)
		if errors.Is(err, pgx.ErrNoRows) {
			return tx.QueryRow(ctx, "INSERT INTO route_history(revision,content) VALUES($1,$2) RETURNING checkpoint::text", t.Revision, digest[:]).Scan(&t.Head)
		}
		return err
	})
	return t, err
}

// SignedRoutes is mounted only on the existing private route socket.
func (s *Service) SignedRoutes(db auth.DB, suffix string, key ed25519.PrivateKey) http.Handler {
	fallback := s.RoutesWithDB(db)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != gateway.FeedPath {
			fallback.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != "GET" {
			w.WriteHeader(405)
			return
		}
		base := r.Header.Get("X-Deploypop-Checkpoint")
		if base != "" && !validID.MatchString(base) {
			w.WriteHeader(400)
			return
		}
		t, err := s.TableAfter(r.Context(), db, suffix, base)
		if err != nil {
			w.WriteHeader(503)
			return
		}
		data, err := t.Signed(key)
		if err != nil {
			w.WriteHeader(503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	})
}
