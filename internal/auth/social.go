package auth

import (
	"context"
	"encoding/hex"
	"errors"

	"github.com/deploypop/server/internal/appquota"
	"github.com/jackc/pgx/v5"
)

type SocialResult struct {
	Session *Login `json:"session,omitempty"`
	Ticket  string `json:"link_ticket,omitempty"`
}

func (s *Service) Exchange(ctx context.Context, in Exchange, source string) (SocialResult, error) {
	if _, ok := s.providers[in.Provider]; !ok {
		return SocialResult{}, ErrInvalid
	}
	// Account for unsuccessful exchanges before making any outbound requests.
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO usage_buckets AS b(subject_type,subject_id,metric,window_start,used,quota)
  VALUES('source',$1,'social_login',date_trunc('minute',now()),1,120)
  ON CONFLICT (subject_type,subject_id,metric,window_start) DO UPDATE SET used=b.used+1
  WHERE b.used < b.quota`, hex.EncodeToString(s.mac("social", source)))
		if err == nil && tag.RowsAffected() != 1 {
			return ErrLimited
		}
		return err
	})
	if err != nil {
		return SocialResult{}, err
	}
	who, err := s.identify(ctx, in)
	if err != nil {
		return SocialResult{}, err
	}
	return s.social(ctx, who, in.Link)
}

func (s *Service) social(ctx context.Context, who external, link bool) (SocialResult, error) {
	var result SocialResult
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var email string
		err := tx.QueryRow(ctx, `SELECT u.email_key FROM login_identities i JOIN users u ON u.id=i.user_id
   WHERE i.provider=$1 AND i.client_id=$2 AND i.subject=$3`, who.provider, who.client, who.subject).Scan(&email)
		fresh := errors.Is(err, pgx.ErrNoRows)
		if err != nil && !fresh {
			return err
		}
		if !fresh && link {
			return ErrDenied
		}
		newOnly := fresh
		if fresh {
			email = who.email
			// identify only accepts Google-verified Gmail or Workspace addresses.
			// A different subject may never replace a prior Google binding.
			var exists, bound bool
			if email != "" {
				err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM users WHERE email_key=$1),
                    EXISTS(SELECT FROM users u JOIN login_identities i ON i.user_id=u.id
                           WHERE u.email_key=$1 AND i.provider=$2)`, email, who.provider).Scan(&exists, &bound)
				if err != nil {
					return err
				}
			}
			reuse := exists && who.provider == "google" && !bound
			if link || (exists && !reuse) || email == "" || email == s.operator || s.HostedCreator(email) && !s.signup {
				if _, err := tx.Exec(ctx, "DELETE FROM login_links WHERE expires_at<=now()"); err != nil {
					return err
				}
				ticket := random()
				result.Ticket = hex.EncodeToString(ticket)
				_, err := tx.Exec(ctx, `INSERT INTO login_links(ticket_hash,provider,client_id,subject,expires_at)
     VALUES($1,$2,$3,$4,now()+interval '10 minutes')`, digest(ticket), who.provider, who.client, who.subject)
				return err
			}
			newOnly = !reuse
		}
		if email == s.operator {
			return ErrDenied
		}
		if fresh && s.HostedCreator(email) {
			if _, err := tx.Exec(ctx, `INSERT INTO login_invitations(email_key) VALUES($1) ON CONFLICT DO NOTHING`, email); err != nil {
				return err
			}
		}
		if err := s.invited(ctx, tx, email, "", true); err != nil {
			return err
		}
		a, err := createSession(ctx, tx, email, "DeployPop Web · "+who.provider, newOnly)
		if err != nil {
			return err
		}
		if a.Token == "" {
			return ErrDenied
		}
		if fresh {
			if err := bind(ctx, tx, a.UserID, who); err != nil {
				return err
			}
		}
		if s.HostedCreator(email) {
			a.AppQuota, err = appquota.Current(ctx, tx, a.WorkspaceID)
			if err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, "UPDATE login_invitations SET accepted_at=coalesce(accepted_at,clock_timestamp()) WHERE email_key=$1 AND revoked_at IS NULL", email)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return ErrDenied
			}
		}
		result.Session = &a
		return nil
	})
	if err != nil {
		return SocialResult{}, err
	}
	return result, nil
}

func bind(ctx context.Context, tx pgx.Tx, user string, who external) error {
	tag, err := tx.Exec(ctx, `INSERT INTO login_identities(provider,client_id,subject,user_id)
 VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, who.provider, who.client, who.subject, user)
	if err == nil && tag.RowsAffected() != 1 {
		return ErrDenied
	}
	return err
}

func (s *Service) consumeLink(ctx context.Context, tx pgx.Tx, user, ticket string) error {
	raw, ok := decode(ticket)
	if !ok {
		return ErrDenied
	}
	var who external
	err := tx.QueryRow(ctx, `DELETE FROM login_links WHERE ticket_hash=$1 AND expires_at>clock_timestamp()
 RETURNING provider,client_id,subject`, digest(raw)).Scan(&who.provider, &who.client, &who.subject)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrDenied
	}
	if err != nil {
		return err
	}
	if s.providers[who.provider].id != who.client {
		return ErrDenied
	}
	return bind(ctx, tx, user, who)
}
