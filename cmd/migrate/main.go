package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/deploypop/server/internal/config"
	"github.com/deploypop/server/internal/postgres"
)

func main() {
	if err := run(); err != nil {
		// Driver errors can contain a connection URL or query data.
		var pgErr *pgconn.PgError
		switch {
		case errors.As(err, &pgErr):
			slog.Error("migration failed", "sqlstate", pgErr.Code)
		case errors.Is(err, context.DeadlineExceeded):
			slog.Error("migration timed out")
		default:
			slog.Error("migration failed: check DEPLOYPOP_DATABASE_URL, privileges and migration history")
		}
		os.Exit(1)
	}
}

func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dsn, err := config.DatabaseURL()
	if err != nil {
		return err
	}
	db, err := postgres.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	n, err := db.Migrate(ctx)
	if err != nil {
		return err
	}
	slog.Info("schema current", "applied", n)
	return nil
}
