package postgres

import (
	"context"
	"crypto/sha256"
	"embed"
	"fmt"
	"io/fs"
	"time"

	"github.com/jackc/pgx/v5"
)

//go:embed migrations/*.sql
var files embed.FS

type migration struct{ name, sql, checksum string }

var migrations = load(files)

func load(fsys fs.FS) []migration {
	names, err := fs.Glob(fsys, "migrations/*.sql")
	if err != nil || len(names) == 0 {
		panic("missing embedded migrations")
	}
	var list []migration
	for _, name := range names {
		b, err := fs.ReadFile(fsys, name)
		if err != nil || len(b) == 0 {
			panic("invalid migration " + name)
		}
		list = append(list, migration{name, string(b), fmt.Sprintf("%x", sha256.Sum256(b))})
	}
	return list
}

const historySQL = "SELECT name, checksum FROM deploypop.schema_migrations ORDER BY name COLLATE \"C\""

func validateHistory(rows pgx.Rows, list []migration) (int, error) {
	defer rows.Close()
	n := 0
	for rows.Next() {
		var name, sum string
		if err := rows.Scan(&name, &sum); err != nil {
			return 0, err
		}
		if n >= len(list) || name != list[n].name || sum != list[n].checksum {
			return 0, fmt.Errorf("unexpected migration or checksum at position %d", n+1)
		}
		n++
	}
	return n, rows.Err()
}

// Migrate applies all pending files atomically. The advisory lock is released
// with the transaction, even when a statement fails.
func (s *Store) Migrate(ctx context.Context) (int, error) { return s.apply(ctx, migrations) }

func (s *Store) apply(ctx context.Context, list []migration) (int, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	_, err = tx.Exec(ctx, `
 SELECT pg_advisory_xact_lock(710071, 1);
 CREATE SCHEMA IF NOT EXISTS deploypop;
 SET LOCAL search_path TO deploypop, pg_catalog;
 CREATE TABLE IF NOT EXISTS deploypop.schema_migrations (
   name text PRIMARY KEY, checksum text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now()
 )`)
	if err != nil {
		return 0, err
	}
	rows, err := tx.Query(ctx, historySQL)
	if err != nil {
		return 0, err
	}
	start, err := validateHistory(rows, list)
	if err != nil {
		return 0, err
	}
	for _, m := range list[start:] {
		if _, err = tx.Exec(ctx, m.sql); err != nil {
			return 0, fmt.Errorf("%s: %w", m.name, err)
		}
		if _, err = tx.Exec(ctx, "INSERT INTO deploypop.schema_migrations(name,checksum) VALUES ($1,$2)", m.name, m.checksum); err != nil {
			return 0, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, err
	}
	return len(list) - start, nil
}
