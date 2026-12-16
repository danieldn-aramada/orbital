// Package migration brings orbital's stores to the schema its binary expects.
// `orbital migrate` and server start both call Run; see docs/reference/MIGRATIONS.md.
package migration

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	"github.com/armada/orbital/ent"
	"github.com/armada/orbital/ent/migrate/migrations"
	orbitaldb "github.com/armada/orbital/internal/db"
)

// LoggerName tags every log line a migration writes, as `logger=migrator`.
const LoggerName = "migrator"

func tagged(c Config) Config {
	c.Logger = c.Logger.With("logger", LoggerName)
	return c
}

// Store names accepted by Force.
const (
	StorePostgres = "postgres"
)

// Config is what a migration run needs.
type Config struct {
	// DB holds the migration lock and runs the one-time baseline.
	DB *sql.DB
	// OpenDB opens a *sql.DB for golang-migrate, which closes the one it is given.
	// It must not return DB.
	OpenDB func() (*sql.DB, error)
	// Ent runs the last additive auto-migration when baselining a database
	// that predates versioned migrations.
	Ent         *ent.Client
	LockTimeout time.Duration
	Logger      *slog.Logger
	// Postgres holds the PostgreSQL migration files. Nil means the files
	// embedded in the binary.
	Postgres fs.FS
	// SchemaPath is the DGraph GraphQL schema file applied to DGraphAdminURL.
	// An empty DGraphAdminURL skips DGraph.
	SchemaPath     string
	DGraphAdminURL string
}

func (c Config) postgresFiles() fs.FS {
	if c.Postgres != nil {
		return c.Postgres
	}
	return migrations.FS
}

// Run applies every pending PostgreSQL migration, then the DGraph schema, under
// the migration lock. A DGraph failure is returned as a *DGraphError.
func Run(ctx context.Context, c Config) error {
	c = tagged(c)
	return orbitaldb.WithMigrationLock(ctx, c.DB, c.LockTimeout, c.Logger, func(ctx context.Context) error {
		if err := migratePostgres(ctx, c); err != nil {
			return err
		}
		if c.DGraphAdminURL == "" {
			return nil
		}
		if err := migrateDGraph(ctx, c); err != nil {
			return &DGraphError{Err: err}
		}
		return nil
	})
}

// Force records version as the store's current, clean version without running
// anything. It is for after a person has checked a store a failed migration left dirty.
func Force(ctx context.Context, c Config, store string, version int) error {
	c = tagged(c)
	return orbitaldb.WithMigrationLock(ctx, c.DB, c.LockTimeout, c.Logger, func(ctx context.Context) error {
		switch store {
		case StorePostgres:
			return forcePostgres(c, version)
		default:
			return fmt.Errorf("unknown store %q: want %q", store, StorePostgres)
		}
	})
}

// Check reports an error when PostgreSQL is not at the binary's version. It
// changes nothing, so it is safe for a server whose role cannot run DDL.
func Check(ctx context.Context, c Config) error {
	return checkPostgres(ctx, tagged(c))
}
