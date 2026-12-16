package testutil

import (
	"context"
	"database/sql"
	"io"
	"log/slog"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/armada/orbital/ent"
	"github.com/armada/orbital/internal/migration"
)

// MigrateE applies orbital's migrations to the database at dsn, the way
// `orbital migrate` does, so tests run against the schema production gets.
func MigrateE(ctx context.Context, dsn string, client *ent.Client) error {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return err
	}
	defer db.Close() //nolint:errcheck
	return migration.Run(ctx, migration.Config{
		DB:     db,
		OpenDB: func() (*sql.DB, error) { return sql.Open("pgx", dsn) },
		Ent:    client,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}
