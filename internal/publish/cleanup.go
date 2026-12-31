package publish

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
)

var objectName = regexp.MustCompile("^[a-zA-Z2-7]{26}[.]zip$")

func (s *Service) Maintain(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		if err := s.Sweep(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("storage cleanup incomplete, retry scheduled")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Only generated object names in the dedicated store are eligible. Snapshot
// directory entries before reading references so new uploads cannot be swept.
func (s *Service) Sweep(ctx context.Context) error {
	snapshots := map[string][]os.DirEntry{}
	for _, dir := range s.stores() {
		if !s.current(dir) {
			return ErrConflict
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		snapshots[dir] = entries
	}
	live := make(map[string]bool)
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE app_traffic SET slots=NULL
     WHERE slots IS NOT NULL AND day < (now() AT TIME ZONE 'Asia/Hong_Kong')::date-6`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE runtime_snapshots SET lines=NULL,logs_at=NULL
    WHERE logs_at <= now()-interval '24 hours'`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE releases SET status='failed',error_code='UPLOAD_EXPIRED',
    upload_lease_until=NULL,candidate_ref=NULL WHERE status='uploading' AND upload_expires_at<=now()
    AND (upload_lease_until IS NULL OR upload_lease_until<=now())`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `WITH expired AS (
      UPDATE jobs j SET state='cancelled' FROM releases r
      WHERE j.release_id=r.id AND j.state='queued' AND j.kind='build' AND r.status='queued'
      AND r.source_expires_at<=now() RETURNING j.release_id)
    UPDATE releases SET status='failed',error_code='SOURCE_EXPIRED' WHERE id IN (SELECT release_id FROM expired)`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE releases SET runtime_cipher=NULL WHERE status IN ('failed','cancelled') AND runtime_cipher IS NOT NULL"); err != nil {
			return err
		}
		// Lock expired attempts before discarding their references. A concurrent
		// finalization either commits first or fails its candidate check.
		if _, err := tx.Exec(ctx, `UPDATE releases SET candidate_ref=NULL,upload_lease_until=NULL
          WHERE candidate_ref IS NOT NULL AND upload_lease_until<=now()`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT source_ref FROM releases WHERE source_ref IS NOT NULL AND source_expires_at>now()
   UNION ALL SELECT id::text||'.import' FROM releases WHERE migration_sha256 IS NOT NULL
 AND status IN ('uploading','queued','building','built','deploying','verifying') AND created_at>now()-interval '24 hours'
 UNION ALL SELECT candidate_ref FROM releases WHERE candidate_ref IS NOT NULL`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				return err
			}
			live[key] = true
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	for dir, entries := range snapshots {
		if !s.current(dir) {
			return ErrConflict
		}
		for _, entry := range entries {
			k := entry.Name()
			if !objectName.MatchString(k) && !(len(k) == 43 && validID.MatchString(k[:36]) && k[36:] == ".import") || live[k] || !entry.Type().IsRegular() {
				continue
			}
			if err := os.Remove(filepath.Join(dir, k)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}
