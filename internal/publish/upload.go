package publish

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/build"
	"github.com/jackc/pgx/v5"
)

func New(db auth.DB, sessions *auth.Service, root string) (*Service, error) {
	info, err := os.Lstat(root)
	if !filepath.IsAbs(root) || err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("source directory must be absolute, private and pre-created")
	}
	return &Service{sessions: sessions, db: db, root: root, slots: make(chan struct{}, 2)}, nil
}

type claim struct {
	Release
	name    string
	attempt int
}

func (s *Service) claim(ctx context.Context, token, id string, size int64) (claim, error) {
	var c claim
	err := s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
		if !validID.MatchString(id) {
			return auth.ErrNotFound
		}
		var generation int64
		err := tx.QueryRow(ctx, `SELECT s.generation FROM releases r JOIN services s ON r.service_id=s.id
   JOIN apps a ON a.id=s.app_id WHERE r.id=$1 AND r.workspace_id=$2 AND a.status='active'
   FOR UPDATE OF s,r,a`, id, me.WorkspaceID).Scan(&generation)
		if errors.Is(err, pgx.ErrNoRows) {
			return auth.ErrNotFound
		}
		if err != nil {
			return err
		}
		c.Release, err = release(ctx, tx, me, id)
		if err != nil {
			return err
		}
		if size != c.Bytes {
			return ErrContent
		}
		switch c.Status {
		case "expired":
			return ErrExpired
		case "queued", "building", "built", "deploying", "verifying", "verified":
			return nil
		case "waiting_upload":
			if c.Migration != "" && !c.Received {
				return ErrConflict
			}
		default:
			return ErrConflict
		}
		// Serialize workspace-wide admission briefly. No row locks during transfer.
		if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,73))", me.WorkspaceID); err != nil {
			return err
		}
		var busy bool
		if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM releases WHERE workspace_id=$1 AND upload_lease_until>clock_timestamp())", me.WorkspaceID).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return auth.ErrLimited
		}
		c.name = rand.Text() + ".zip"
		return tx.QueryRow(ctx, `UPDATE releases SET candidate_ref=$2,upload_attempt=upload_attempt+1,
    upload_generation=$3,upload_lease_until=clock_timestamp()+interval '5 minutes'
    WHERE id=$1 RETURNING upload_attempt`, id, c.name, generation).Scan(&c.attempt)
	})
	return c, err
}

func (s *Service) Upload(ctx context.Context, token, id string, size int64, body io.Reader) (Release, error) {
	if size > MaxZIP {
		return Release{}, ErrLarge
	}
	if size < 1 {
		return Release{}, ErrContent
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return Release{}, auth.ErrLimited
	}
	c, err := s.claim(ctx, token, id, size)
	if err != nil {
		return Release{}, err
	}
	if c.name == "" {
		// Duplicate PUT after a lost acknowledgement still has to match the original bytes.
		return c.Release, copyChecked(io.Discard, body, c)
	}
	// Release only this attempt on failure. A successful COMMIT clears the
	// candidate itself, including when the response was lost.
	defer func() {
		if err == nil {
			return
		}
		clean, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = pgx.BeginFunc(clean, s.db, func(tx pgx.Tx) error {
			_, e := tx.Exec(clean, "UPDATE releases SET candidate_ref=NULL,upload_lease_until=NULL WHERE id=$1 AND candidate_ref=$2", id, c.name)
			return e
		})
	}()
	if !s.current(s.root) {
		err = ErrConflict
		return Release{}, err
	}
	if err = s.save(c, body); err == nil {
		err = s.replicate(c)
	}
	if err != nil {
		return Release{}, err
	}
	// A lost commit acknowledgement is ambiguous. The sweeper checks database
	// references before removing an abandoned object.
	err = s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
		var service string
		err := tx.QueryRow(ctx, `SELECT s.id::text FROM services s JOIN apps a ON a.id=s.app_id
   WHERE a.id=$1 AND a.workspace_id=$2 AND a.status='active' FOR UPDATE OF s,a`, c.AppID, me.WorkspaceID).Scan(&service)
		if errors.Is(err, pgx.ErrNoRows) {
			return auth.ErrNotFound
		}
		if err != nil {
			return err
		}
		var generation int64
		err = tx.QueryRow(ctx, `UPDATE releases r SET source_ref=candidate_ref,source_expires_at=now()+interval '24 hours',
   status='queued',candidate_ref=NULL,upload_lease_until=NULL,session_id=$5
   FROM services s WHERE r.id=$1 AND r.service_id=$2 AND r.candidate_ref=$3 AND r.upload_attempt=$4
   AND s.id=r.service_id AND s.generation=r.upload_generation AND r.status='uploading'
   AND r.upload_lease_until>clock_timestamp() AND r.source_digest=$6 AND r.source_bytes=$7 RETURNING s.generation`,
			id, service, c.name, c.attempt, me.SessionID, "sha256:"+c.SHA, c.Bytes).Scan(&generation)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `WITH j AS (INSERT INTO jobs(service_id,release_id,kind,dedupe_key,expected_generation)
   VALUES($1,$2,'build',$3,$4) RETURNING id)
   INSERT INTO events(app_id,service_id,release_id,job_id,actor_id,type)
   SELECT $5,$1,$2,id,$6,'source.queued' FROM j`, service, id, "build:"+id, generation, c.AppID, me.UserID)
		if err != nil {
			return err
		}
		c.Release, err = release(ctx, tx, me, id)
		return err
	})
	return c.Release, err
}

func copyChecked(dst io.Writer, src io.Reader, c claim) error {
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, c.Bytes+1))
	if err != nil {
		return err
	}
	if n != c.Bytes || hex.EncodeToString(h.Sum(nil)) != c.SHA {
		return ErrContent
	}
	return nil
}

func (s *Service) save(c claim, body io.Reader) error {
	path := filepath.Join(s.root, c.name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	err = copyChecked(f, body, c)
	if err == nil {
		if build.ValidateZIP(f, c.Bytes, c.Runtime) != nil {
			err = ErrContent
		}
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		var d *os.File
		if d, err = os.Open(s.root); err == nil {
			err = d.Sync()
			d.Close()
		}
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

const MaxMigration = 64 << 20

// Migrate admits an opaque snapshot separately from build inputs. The agent
// has no route for these objects. Recheck session and release after transfer.
func (s *Service) Migrate(ctx context.Context, token, id string, size int64, body io.Reader) (Release, error) {
	var out Release
	if size > MaxMigration {
		return out, ErrLarge
	}
	if size < 1 {
		return out, ErrContent
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return out, auth.ErrLimited
	}
	check := func(b []byte) error {
		return s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
			var err error
			out, err = release(ctx, tx, me, id)
			if err != nil {
				return err
			}
			if out.Status == "expired" {
				return ErrExpired
			}
			if out.Status != "waiting_upload" || out.Migration == "" {
				return ErrConflict
			}
			if b == nil {
				return nil
			}
			hash := sha256.Sum256(b)
			if hex.EncodeToString(hash[:]) != out.Migration {
				return ErrContent
			}
			tag, err := tx.Exec(ctx, `UPDATE releases SET migration_received=true WHERE id=$1 AND workspace_id=$2
 AND session_id=$3 AND status='uploading' AND upload_expires_at>clock_timestamp() AND upload_lease_until IS NULL`, id, me.WorkspaceID, me.SessionID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return ErrConflict
			}
			name := filepath.Join(s.root, id+".import")
			f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if errors.Is(err, os.ErrExist) {
				old, e := os.ReadFile(name)
				if e != nil || sha256.Sum256(old) != hash {
					return ErrConflict
				}
			} else {
				if err != nil {
					return err
				}
				_, err = f.Write(b)
				if err == nil {
					err = f.Sync()
				}
				closeErr := f.Close()
				if err != nil || closeErr != nil {
					os.Remove(name)
					return errors.Join(err, closeErr)
				}
			}
			out.Received = true
			return nil
		})
	}
	if err := check(nil); err != nil {
		return out, err
	}
	b, err := io.ReadAll(io.LimitReader(body, size+1))
	if err != nil || int64(len(b)) != size {
		return out, ErrContent
	}
	err = check(b)
	return out, err
}
