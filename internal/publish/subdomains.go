package publish

import (
	"context"
	"errors"

	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/gateway"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type Subdomain struct {
	Label string `json:"label"`
}

type Availability struct {
	Available bool `json:"available"`
}

var ErrTaken = errors.New("subdomain taken")

func labelConflict(err error) error {
	var e *pgconn.PgError
	if errors.As(err, &e) && e.Code == "23505" && e.ConstraintName == "apps_subdomain_unique" {
		return ErrTaken
	}
	return err
}

func (s *Service) Available(ctx context.Context, token string, in Subdomain) (Availability, error) {
	var out Availability
	if !gateway.ValidLabel(in.Label) {
		return out, auth.ErrInvalid
	}
	err := s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
		return tx.QueryRow(ctx, "SELECT NOT EXISTS (SELECT 1 FROM apps WHERE subdomain=$1)", in.Label).Scan(&out.Available)
	})
	return out, err
}

// Claim is write-once. A retry of the same claim is safe. Never reassign an origin.
func (s *Service) Claim(ctx context.Context, token, id string, in Subdomain) (App, error) {
	var out App
	if !gateway.ValidLabel(in.Label) {
		return out, auth.ErrInvalid
	}
	err := s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
		a, err := app(ctx, tx, me, id)
		if err != nil {
			return err
		}
		if a.Verified == "" {
			return ErrConflict
		}
		tag, err := tx.Exec(ctx, "UPDATE apps SET subdomain=$1 WHERE id=$2 AND workspace_id=$3 AND status='active' AND (subdomain IS NULL OR subdomain=$1)", in.Label, id, me.WorkspaceID)
		if err != nil {
			return labelConflict(err)
		}
		if tag.RowsAffected() != 1 {
			return ErrConflict
		}
		out, err = app(ctx, tx, me, id)
		return err
	})
	return out, err
}
