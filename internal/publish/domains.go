package publish

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/gateway"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type DomainConfig struct {
	Suffix, API string
	IP          netip.Addr
	DNS         interface {
		LookupTXT(context.Context, string) ([]string, error)
		LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
	}
}

func (c *DomainConfig) allowed(host string) bool {
	return gateway.CustomName(host, c.Suffix) && gateway.CustomName(host, c.API)
}

type DomainChange struct {
	Action    string `json:"action"`
	Host      string `json:"hostname"`
	Challenge string `json:"challenge"`
}
type Domain struct {
	Host      string `json:"hostname,omitempty"`
	Challenge string `json:"challenge,omitempty"`
	Address   string `json:"address,omitempty"`
	Target    string `json:"target,omitempty"`
	Active    bool   `json:"active"`
	Problem   string `json:"problem,omitempty"`
	revision  int64
}

func (s *Service) readDomain(ctx context.Context, tx pgx.Tx, id string) (Domain, error) {
	var d Domain
	err := tx.QueryRow(ctx, `SELECT hostname,challenge,revision,COALESCE(valid_until>clock_timestamp(),false),
 CASE WHEN valid_until<=clock_timestamp() THEN 'expired' ELSE problem END FROM custom_domains WHERE app_id=$1`, id).Scan(&d.Host, &d.Challenge, &d.revision, &d.Active, &d.Problem)
	if errors.Is(err, pgx.ErrNoRows) {
		return Domain{}, nil
	}
	if err != nil {
		return Domain{}, err
	}
	d.Address = s.Domains.IP.String()
	d.Target = id + "." + s.Domains.Suffix
	return d, nil
}

// Lock the app across changes so deletion cannot leave a dangling record.
// DNS is looked up between two short, independently authorized transactions.
func (s *Service) Domain(ctx context.Context, token, id string, in DomainChange) (Domain, error) {
	var out Domain
	in.Host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(in.Host)), ".")
	owner := func(f func(pgx.Tx) error) error {
		return s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
			if !validID.MatchString(id) {
				return auth.ErrNotFound
			}
			var ready bool
			err := tx.QueryRow(ctx, `SELECT s.verified_release_id IS NOT NULL FROM apps a JOIN services s ON s.app_id=a.id WHERE a.id=$1 AND a.workspace_id=$2 AND a.status='active' FOR UPDATE OF a`, id, me.WorkspaceID).Scan(&ready)
			if errors.Is(err, pgx.ErrNoRows) {
				return auth.ErrNotFound
			}
			if err != nil {
				return err
			}
			if !ready || s.Domains == nil {
				return ErrConflict
			}
			return f(tx)
		})
	}
	err := owner(func(tx pgx.Tx) error {
		var err error
		if in.Action == "add" {
			if !s.Domains.allowed(in.Host) || in.Challenge != "" {
				return auth.ErrInvalid
			}
			_, err = tx.Exec(ctx, `INSERT INTO custom_domains(app_id,hostname,challenge) VALUES($1,$2,$3) ON CONFLICT(app_id) DO NOTHING`, id, in.Host, "deploypop-"+rand.Text())
			if err != nil {
				return err
			}
		}
		out, err = s.readDomain(ctx, tx, id)
		if err != nil {
			return err
		}
		switch in.Action {
		case "":
			return nil
		case "add":
			if out.Host != in.Host {
				return ErrConflict
			}
			return nil
		case "verify", "remove":
			if out.Host == "" || in.Host != out.Host || in.Challenge != out.Challenge {
				return ErrConflict
			}
			if in.Action == "remove" {
				_, err = tx.Exec(ctx, "DELETE FROM custom_domains WHERE app_id=$1 AND challenge=$2", id, in.Challenge)
				out = Domain{}
			}
			return err
		default:
			return auth.ErrInvalid
		}
	})
	if err != nil || in.Action != "verify" {
		return out, err
	}
	problem := s.Domains.check(ctx, out)
	err = owner(func(tx pgx.Tx) error {
		if err := saveDomainCheck(ctx, tx, out, problem); err != nil {
			return err
		}
		var err error
		out, err = s.readDomain(ctx, tx, id)
		return err
	})
	return out, err
}

func dnsError(err error, missing string) string {
	var de *net.DNSError
	if errors.As(err, &de) && de.IsNotFound {
		return missing
	}
	return "dns"
}
func (c *DomainConfig) check(ctx context.Context, d Domain) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	txt, err := c.DNS.LookupTXT(ctx, "_deploypop."+d.Host+".")
	if err != nil {
		return dnsError(err, "txt")
	}
	if !slices.Contains(txt, d.Challenge) {
		return "txt"
	}
	ips, err := c.DNS.LookupNetIP(ctx, "ip", d.Host+".")
	if err != nil {
		return dnsError(err, "address")
	}
	if len(ips) == 0 {
		return "address"
	}
	for _, ip := range ips {
		if ip.Unmap() != c.IP {
			return "address"
		}
	}
	return ""
}

func saveDomainCheck(ctx context.Context, tx pgx.Tx, d Domain, problem string) error {
	if problem == "" {
		// A verified new owner may reclaim an expired lease. Pending names never block them.
		if _, err := tx.Exec(ctx, `UPDATE custom_domains SET valid_until=NULL,next_check=NULL,problem='expired',revision=revision+1
 WHERE hostname=$1 AND challenge<>$2 AND valid_until<=clock_timestamp()`, d.Host, d.Challenge); err != nil {
			return err
		}
	}
	tag, err := tx.Exec(ctx, `UPDATE custom_domains SET revision=revision+1,problem=$3,
 next_check=CASE WHEN $3='' THEN now()+interval '6 hours'
 WHEN $3='dns' AND valid_until IS NOT NULL THEN now()+interval '15 minutes' END,
 valid_until=CASE WHEN $3='' THEN now()+interval '24 hours' WHEN $3='dns' THEN valid_until END
 WHERE challenge=$1 AND revision=$2`, d.Challenge, d.revision, problem)
	var e *pgconn.PgError
	if errors.As(err, &e) && e.ConstraintName == "custom_domain_owner" {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}

// Reserve due work for one minute. A crashed process cannot extend an authorization.
func (s *Service) RecheckDomain(ctx context.Context) (bool, error) {
	var d Domain
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `UPDATE custom_domains SET next_check=now()+interval '1 minute'
 WHERE app_id=(SELECT app_id FROM custom_domains WHERE next_check<=now() ORDER BY next_check LIMIT 1 FOR UPDATE SKIP LOCKED)
 RETURNING hostname,challenge,revision`).Scan(&d.Host, &d.Challenge, &d.revision)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	problem := s.Domains.check(ctx, d)
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error { return saveDomainCheck(ctx, tx, d, problem) })
	return true, err
}
func (s *Service) MaintainDomains(ctx context.Context) {
	for ctx.Err() == nil {
		found, err := s.RecheckDomain(ctx)
		if err != nil && !errors.Is(err, ErrConflict) {
			slog.Warn("domain recheck failed")
		}
		if found && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}
