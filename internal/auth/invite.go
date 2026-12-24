package auth

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// NewInvited gates every challenge on an operator grant. An optional existing
// operator address keeps its separate, local-only delivery path during rollout.
func NewInvited(db DB, key [32]byte, sender Sender, limit int, operator string, local Sender) (*Service, error) {
	if sender == nil || limit <= 0 || (operator == "") != (local == nil) {
		return nil, ErrInvalid
	}
	s := New(db, key, sender)
	if operator != "" {
		email, err := address(operator)
		if err != nil {
			return nil, err
		}
		s.operator = email
		s.local = local
	}
	s.mailLimit = limit
	return s, nil
}

// Invite is an operator-only command, never registered on an HTTP mux.
// Repeated grants keep the original invitation and outstanding challenges.
func Invite(ctx context.Context, db DB, action, raw string) (string, error) {
	email, err := address(raw)
	if err != nil {
		return "", err
	}
	state := "absent"
	err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		switch action {
		case "grant":
			_, err = tx.Exec(ctx, `INSERT INTO login_invitations(email_key) VALUES($1)
 ON CONFLICT(email_key) DO UPDATE SET granted_at=clock_timestamp(),accepted_at=NULL,revoked_at=NULL
 WHERE login_invitations.revoked_at IS NOT NULL`, email)
		case "revoke":
			_, err = tx.Exec(ctx, `UPDATE login_invitations SET revoked_at=clock_timestamp()
 WHERE email_key=$1 AND revoked_at IS NULL`, email)
			if err == nil {
				_, err = tx.Exec(ctx, `UPDATE cli_sessions SET revoked_at=clock_timestamp()
 WHERE user_id=(SELECT id FROM users WHERE email_key=$1) AND revoked_at IS NULL`, email)
			}
		case "status":
		default:
			return ErrInvalid
		}
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `SELECT CASE WHEN revoked_at IS NOT NULL THEN 'revoked'
 WHEN accepted_at IS NOT NULL THEN 'accepted' ELSE 'invited' END
 FROM login_invitations WHERE email_key=$1`, email).Scan(&state)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	})
	return state, err
}

// RequiresInvitation identifies hosted creators from the authenticated
// address. Local development and the separate operator login are not grants.
func (s *Service) RequiresInvitation(email string) bool {
	return s.mailLimit > 0 && email != s.operator
}

func (s *Service) invited(ctx context.Context, tx pgx.Tx, email, id string, login bool) error {
	if s.pilot != "" && email != s.pilot {
		return ErrDenied
	}
	if !s.RequiresInvitation(email) {
		return nil
	}
	// A re-grant must never revive an earlier challenge, including a resend.
	query := `SELECT true FROM login_invitations WHERE email_key=$1 AND revoked_at IS NULL`
	args := []any{email}
	if id != "" {
		query += ` AND granted_at <= (SELECT created_at FROM login_challenges WHERE id=$2)`
		args = append(args, id)
	}
	if login {
		query += " FOR UPDATE"
	} else {
		query += " FOR SHARE"
	}
	var ok bool
	err := tx.QueryRow(ctx, query, args...).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrDenied
	}
	return err
}

func (s *Service) reserveMail(ctx context.Context, tx pgx.Tx, email string) error {
	if !s.RequiresInvitation(email) {
		return nil
	}
	tag, err := tx.Exec(ctx, `UPDATE login_mail_usage SET reserved=reserved+1 WHERE singleton AND reserved<$1`, s.mailLimit)
	if err == nil && tag.RowsAffected() != 1 {
		return ErrLimited
	}
	return err
}
