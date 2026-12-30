// Package auth owns email challenges, personal workspaces and CLI sessions.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/deploypop/server/internal/appquota"
	"github.com/jackc/pgx/v5"
)

var (
	ErrInvalid     = errors.New("invalid input")
	ErrDenied      = errors.New("authentication failed")
	ErrLimited     = errors.New("try again later")
	ErrUnavailable = errors.New("delivery unavailable")
	ErrRecent      = errors.New("recent login required")
	ErrNotFound    = errors.New("unknown session")
	idPattern      = regexp.MustCompile("^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$")
	codePattern    = regexp.MustCompile("^[0-9]{8}$")
	domainPattern  = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")
)

type DB interface {
	Begin(context.Context) (pgx.Tx, error)
}

type Sender interface {
	Send(context.Context, string, string) error
}

type Service struct {
	origin    string
	providers map[string]provider
	transport http.RoundTripper
	db        DB
	key       [32]byte
	sender    Sender
	pilot     string
	operator  string
	local     Sender
	mailLimit int
	signup    bool
}

func New(db DB, key [32]byte, sender Sender) *Service {
	return &Service{db: db, key: key, sender: sender}
}

// NewPilot restricts new challenges before consuming the shared mail budget.
func NewPilot(db DB, key [32]byte, sender Sender, allowed string) (*Service, error) {
	email, err := address(allowed)
	if err != nil {
		return nil, err
	}
	s := New(db, key, sender)
	s.pilot = email
	return s, nil
}

type Challenge struct {
	ID       string    `json:"challenge_id"`
	Expires  time.Time `json:"expires_at"`
	ResendAt time.Time `json:"resend_at"`
}

type Start struct {
	Email       string `json:"email"`
	RequestHash string `json:"request_hash"`
}

type Verify struct {
	LinkTicket string `json:"link_ticket,omitempty"`
	ID         string `json:"challenge_id"`
	Proof      string `json:"proof"`
	Code       string `json:"code"`
	Device     string `json:"device_name"`
}

func address(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	a, err := mail.ParseAddress(v)
	if err != nil || a.Address != v || len(v) > 254 || strings.IndexFunc(v, func(r rune) bool { return r > 126 || r <= 32 }) != -1 {
		return "", ErrInvalid
	}
	local, domain, ok := strings.Cut(v, "@")
	domain = strings.ToLower(domain)
	if !ok || len(local) > 64 || !strings.Contains(domain, ".") {
		return "", ErrInvalid
	}
	for _, label := range strings.Split(domain, ".") {
		if !domainPattern.MatchString(label) {
			return "", ErrInvalid
		}
	}
	return local + "@" + domain, nil
}

func decode(s string) ([]byte, bool) {
	b, e := hex.DecodeString(s)
	return b, e == nil && len(b) == 32
}

func digest(b []byte) []byte { v := sha256.Sum256(b); return v[:] }

func random() []byte { b := make([]byte, 32); rand.Read(b); return b }

func (s *Service) mac(parts ...string) []byte {
	m := hmac.New(sha256.New, s.key[:])
	for _, v := range parts {
		m.Write([]byte(v))
		m.Write([]byte{0})
	}
	return m.Sum(nil)
}

func (s *Service) verifier(id, email string, proofHash []byte, generation int, code string) []byte {
	return s.mac("login", id, email, hex.EncodeToString(proofHash), strconv.Itoa(generation), code)
}

type limit struct {
	kind, subject string
	max           int
}

// Counters roll back together on denial. Use the database clock across API instances.
func (s *Service) budget(ctx context.Context, tx pgx.Tx, metric, email, source string) error {
	limits := []limit{{"email", email, 6}, {"source", source, 60}, {"global", "login", 500}}
	if metric == "login_attempt" {
		limits = []limit{{"email", email, 24}, {"source", source, 180}}
	}
	for _, l := range limits {
		seconds := 3600
		if l.kind == "global" {
			seconds = 86400
		}
		tag, err := tx.Exec(ctx, `INSERT INTO usage_buckets AS b(subject_type,subject_id,metric,window_start,used,quota)
  VALUES($1,$2,$3,to_timestamp(floor(extract(epoch from now()) / $4::integer) * $4),1,$5)
  ON CONFLICT (subject_type,subject_id,metric,window_start) DO UPDATE SET used=b.used+1
  WHERE b.used < b.quota`, l.kind, hex.EncodeToString(s.mac("budget", l.kind, l.subject)), metric, seconds, l.max)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrLimited
		}
	}
	return nil
}

func (s *Service) Start(ctx context.Context, in Start, source string) (Challenge, error) {
	email, err := address(in.Email)
	hash, ok := decode(in.RequestHash)
	if err != nil || !ok {
		return Challenge{}, ErrInvalid
	}
	if s.pilot != "" && email != s.pilot {
		return Challenge{}, ErrDenied
	}
	return s.issue(ctx, email, hash, "", source)
}

func (s *Service) Resend(ctx context.Context, id, proof, source string) (Challenge, error) {
	secret, ok := decode(proof)
	if !ok || !idPattern.MatchString(id) {
		return Challenge{}, ErrDenied
	}
	return s.issue(ctx, "", digest(secret), id, source)
}

func (s *Service) issue(ctx context.Context, email string, hash []byte, id, source string) (Challenge, error) {
	var c Challenge
	var generation int
	original := id
	n, err := rand.Int(rand.Reader, big.NewInt(100000000))
	if err != nil {
		return c, err
	}
	code := fmt.Sprintf("%08d", n.Int64())
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if id == "" {
			if err := tx.QueryRow(ctx, "SELECT gen_random_uuid()::text").Scan(&id); err != nil {
				return err
			}
			generation = 1
		} else {
			var prev []byte
			var allowed bool
			err := tx.QueryRow(ctx, `SELECT email_key,request_hash,generation,sent_at <= clock_timestamp()-interval '60 seconds'
   FROM login_challenges WHERE id=$1 AND consumed_at IS NULL AND attempts<5 AND expires_at>clock_timestamp() FOR UPDATE`, id).Scan(&email, &prev, &generation, &allowed)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrDenied
			}
			if err != nil {
				return err
			}
			if !hmac.Equal(prev, hash) {
				return ErrDenied
			}
			if !allowed {
				return ErrLimited
			}
			generation++
		}
		if err := s.invited(ctx, tx, email, original, false); err != nil {
			return err
		}
		if err := s.reserveMail(ctx, tx, email); err != nil {
			return err
		}
		if err := s.budget(ctx, tx, "login_mail", email, source); err != nil {
			return err
		}
		v := s.verifier(id, email, hash, generation, code)
		c.ID = id
		const result = " RETURNING expires_at,sent_at + interval '60 seconds'"
		if generation == 1 {
			return tx.QueryRow(ctx, `INSERT INTO login_challenges(id,email,email_key,request_hash,code_verifier,expires_at)
    VALUES ($1,$2,$2,$3,$4,now()+interval '5 minutes')`+result, id, email, hash, v).Scan(&c.Expires, &c.ResendAt)
		}
		return tx.QueryRow(ctx, `UPDATE login_challenges SET code_verifier=$2, generation=$3,
    sent_at=clock_timestamp(),expires_at=clock_timestamp()+interval '5 minutes', delivery='pending'
    WHERE id=$1`+result, id, v, generation).Scan(&c.Expires, &c.ResendAt)
	})
	if err != nil {
		return Challenge{}, err
	}
	// Do not hold a transaction open across SMTP. An uncertain result is not retried.
	state := "sent"
	sender := s.sender
	if email == s.operator {
		sender = s.local
	}
	if err := sender.Send(ctx, email, code); err != nil {
		state = "failed"
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	err = pgx.BeginFunc(finish, s.db, func(tx pgx.Tx) error {
		tag, e := tx.Exec(finish, "UPDATE login_challenges SET delivery=$3 WHERE id=$1 AND generation=$2", id, generation, state)
		if e == nil && tag.RowsAffected() != 1 {
			return ErrDenied
		}
		return e
	})
	if err != nil {
		return Challenge{}, err
	}
	if state != "sent" {
		return Challenge{}, ErrUnavailable
	}
	return c, nil
}

func (s *Service) Login(ctx context.Context, in Verify, source string) (Login, error) {
	proof, ok := decode(in.Proof)
	if !ok || !idPattern.MatchString(in.ID) || !codePattern.MatchString(in.Code) {
		return Login{}, ErrDenied
	}
	in.Device = strings.TrimSpace(in.Device)
	if in.Device == "" || utf8.RuneCountInString(in.Device) > 128 || strings.IndexFunc(in.Device, unicode.IsControl) >= 0 {
		return Login{}, ErrInvalid
	}
	var out Login
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var email string
		var hash, expected []byte
		var generation int
		err := tx.QueryRow(ctx, `SELECT email_key,request_hash,code_verifier,generation FROM login_challenges
   WHERE id=$1 AND delivery='sent' AND consumed_at IS NULL AND attempts<5 AND expires_at>clock_timestamp() FOR UPDATE`, in.ID).Scan(&email, &hash, &expected, &generation)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrDenied
		}
		if err != nil {
			return err
		}
		if !hmac.Equal(hash, digest(proof)) {
			return ErrDenied
		}
		if err := s.invited(ctx, tx, email, in.ID, true); err != nil {
			return err
		}
		if err = s.budget(ctx, tx, "login_attempt", email, source); err != nil {
			return err
		}
		if !hmac.Equal(expected, s.verifier(in.ID, email, hash, generation, in.Code)) {
			// Return nil here so the failed attempt is committed.
			_, err = tx.Exec(ctx, "UPDATE login_challenges SET attempts=attempts+1 WHERE id=$1", in.ID)
			return err
		}
		tag, err := tx.Exec(ctx, "UPDATE login_challenges SET consumed_at=statement_timestamp() WHERE id=$1 AND expires_at>statement_timestamp()", in.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrDenied
		}
		if err = s.enroll(ctx, tx, email, in.ID); err != nil {
			return err
		}
		out, err = createSession(ctx, tx, email, in.Device, false)
		if err == nil && out.Token != "" && in.LinkTicket != "" {
			if email == s.operator {
				return ErrDenied
			}
			if err = s.consumeLink(ctx, tx, out.UserID, in.LinkTicket); err != nil {
				return err
			}
		}
		if err == nil && out.Token != "" && s.HostedCreator(email) {
			out.AppQuota, err = appquota.Current(ctx, tx, out.WorkspaceID)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, "UPDATE login_invitations SET accepted_at=clock_timestamp() WHERE email_key=$1 AND accepted_at IS NULL", email)
		}
		return err
	})
	if err != nil {
		return Login{}, err
	}
	if out.Token == "" {
		return Login{}, ErrDenied
	}
	return out, nil
}
