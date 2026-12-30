package auth

import (
	"context"
	"crypto/hmac"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/deploypop/server/internal/appquota"
	"github.com/jackc/pgx/v5"
)

type Identity struct {
	AppQuota    *appquota.Usage `json:"app_quota,omitempty"`
	UserID      string          `json:"user_id"`
	Email       string          `json:"email"`
	WorkspaceID string          `json:"workspace_id"`
	SessionID   string          `json:"session_id"`
	Expires     time.Time       `json:"expires_at"`
}

type Login struct {
	Identity
	Token string `json:"token"`
}

type Device struct {
	ID       string    `json:"session_id"`
	Name     string    `json:"device_name"`
	LastUsed time.Time `json:"last_used_at"`
	Current  bool      `json:"current"`
}

func createSession(ctx context.Context, tx pgx.Tx, email, device string, newOnly bool) (Login, error) {
	out := Login{Identity: Identity{Email: email}}
	var status string
	// Conflict waits for another first login. Never reactivate an existing user or membership.
	err := tx.QueryRow(ctx, `INSERT INTO users(email,email_key,verified_at) VALUES($1,$1,now())
  ON CONFLICT (email_key) DO NOTHING RETURNING id::text`, email).Scan(&out.UserID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if newOnly {
			return Login{}, ErrDenied
		}
		err = tx.QueryRow(ctx, `SELECT u.id::text,w.id::text,u.status
   FROM users u JOIN workspaces w ON w.personal_owner_id=u.id
   JOIN workspace_members m ON m.workspace_id=w.id AND m.user_id=u.id
   WHERE u.email_key=$1 AND w.status='active' AND m.status='active' AND m.role='owner'
   FOR SHARE OF u,w,m`, email).Scan(&out.UserID, &out.WorkspaceID, &status)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && status != "active" {
			return Login{}, nil
		}
	case err == nil:
		err = tx.QueryRow(ctx, "INSERT INTO workspaces(personal_owner_id) VALUES($1) RETURNING id::text", out.UserID).Scan(&out.WorkspaceID)
		if err == nil {
			_, err = tx.Exec(ctx, "INSERT INTO workspace_members(workspace_id,user_id) VALUES($1,$2)", out.WorkspaceID, out.UserID)
		}
	}
	if err != nil {
		return Login{}, err
	}
	secret := random()
	err = tx.QueryRow(ctx, `INSERT INTO cli_sessions(user_id,token_hash,device_name,expires_at)
 VALUES($1,$2,$3,now()+interval '30 days') RETURNING id::text,expires_at`, out.UserID, digest(secret), device).Scan(&out.SessionID, &out.Expires)
	if err != nil {
		return Login{}, err
	}
	out.Token = out.SessionID + "." + hex.EncodeToString(secret)
	return out, nil
}

// Resolve identity and authorize the entire operation in a single transaction.
func (s *Service) authorized(ctx context.Context, token string, run func(pgx.Tx, Identity, bool) error) error {
	id, key, _ := strings.Cut(token, ".")
	secret, ok := decode(key)
	if !ok || !idPattern.MatchString(id) {
		return ErrDenied
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		me := Identity{SessionID: id}
		var hash []byte
		var recent bool
		err := tx.QueryRow(ctx, `SELECT u.id::text,u.email,w.id::text,c.token_hash,c.expires_at,c.created_at>clock_timestamp()-interval '5 minutes'
   FROM cli_sessions c JOIN users u ON u.id=c.user_id
   JOIN workspaces w ON w.personal_owner_id=u.id
   JOIN workspace_members m ON m.user_id=u.id AND m.workspace_id=w.id
   WHERE c.id=$1 AND c.revoked_at IS NULL AND c.expires_at>clock_timestamp()
   AND c.last_used_at>clock_timestamp()-interval '7 days'
   AND u.status='active' AND w.status='active' AND m.status='active' AND m.role='owner'
   FOR UPDATE OF c`, id).Scan(&me.UserID, &me.Email, &me.WorkspaceID, &hash, &me.Expires, &recent)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrDenied
		}
		if err != nil {
			return err
		}
		if !hmac.Equal(hash, digest(secret)) {
			return ErrDenied
		}
		if s.HostedCreator(me.Email) {
			var active bool
			if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM login_invitations WHERE email_key=$1 AND revoked_at IS NULL)", me.Email).Scan(&active); err != nil {
				return err
			}
			if !active {
				return ErrDenied
			}
		}
		if _, err = tx.Exec(ctx, "UPDATE cli_sessions SET last_used_at=clock_timestamp() WHERE id=$1", id); err != nil {
			return err
		}
		return run(tx, me, recent)
	})
}

func (s *Service) Me(ctx context.Context, token string) (Identity, error) {
	var out Identity
	err := s.authorized(ctx, token, func(tx pgx.Tx, me Identity, _ bool) error {
		out = me
		if !s.HostedCreator(me.Email) {
			return nil
		}
		var err error
		out.AppQuota, err = appquota.Current(ctx, tx, me.WorkspaceID)
		return err
	})
	return out, err
}

func (s *Service) Devices(ctx context.Context, token string) ([]Device, error) {
	var out []Device
	err := s.authorized(ctx, token, func(tx pgx.Tx, me Identity, _ bool) error {
		rows, err := tx.Query(ctx, `SELECT id::text,device_name,last_used_at,id=$2 FROM cli_sessions WHERE user_id=$1 AND revoked_at IS NULL
    AND expires_at>now() AND last_used_at>now()-interval '7 days' ORDER BY last_used_at DESC`, me.UserID, me.SessionID)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Device])
		return err
	})
	return out, err
}

func (s *Service) Logout(ctx context.Context, token, target string) error {
	return s.authorized(ctx, token, func(tx pgx.Tx, me Identity, recent bool) error {
		if target == "current" {
			target = me.SessionID
		}
		if !idPattern.MatchString(target) {
			return ErrNotFound
		}
		if target != me.SessionID && !recent {
			return ErrRecent
		}
		tag, err := tx.Exec(ctx, "UPDATE cli_sessions SET revoked_at=clock_timestamp() WHERE id=$1 AND user_id=$2 AND revoked_at IS NULL", target, me.UserID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrNotFound
		}
		return nil
	})
}

// WithIdentity resolves the bearer in the same transaction as the operation.
// Never perform network or filesystem transfers inside f.
func (s *Service) WithIdentity(ctx context.Context, token string, f func(pgx.Tx, Identity) error) error {
	return s.authorized(ctx, token, func(tx pgx.Tx, me Identity, _ bool) error { return f(tx, me) })
}
