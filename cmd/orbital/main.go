// @title           Orbital API
// @version         0.0.0-dev
// @description     API-first, graph-native source of truth for modular data centers.
//
// @tag.name         audit
// @tag.name         backup
// @tag.name         divergence
// @tag.name         export
// @tag.name         graphql
// @tag.name         oci
// @tag.name         users

package main

import (
	"context"
	"crypto/fips140"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"

	"github.com/armada/orbital/docs"
	"github.com/armada/orbital/ent"
	"github.com/armada/orbital/internal/config"
	orbitaldb "github.com/armada/orbital/internal/db"
	"github.com/armada/orbital/internal/metrics"
	"github.com/armada/orbital/internal/migration"
	"github.com/armada/orbital/internal/server"
	"github.com/armada/orbital/internal/version"
)

func main() {
	root := &cobra.Command{
		Use:          "orbital",
		Short:        "Run the orbital server",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE:         func(cmd *cobra.Command, _ []string) error { serve(); return nil },
	}
	root.AddCommand(migrateCmd())
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

func migrateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Apply pending database migrations, then exit",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withStores(func(ctx context.Context, mc migration.Config) error {
				log := slog.Default().With("logger", migration.LoggerName)
				if err := migration.Run(ctx, mc); err != nil {
					log.Error("migrate failed", "err", err)
					// Logged above; Cobra would print it again, untagged.
					cmd.SilenceErrors = true
					return err
				}
				log.Info("migrate complete")
				return nil
			})
		},
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "force <store> <version>",
		Short: "Record a store's version and clear its dirty mark, after checking the store by hand",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			v, err := strconv.Atoi(args[1])
			if err != nil {
				return fmt.Errorf("version %q: %w", args[1], err)
			}
			return withStores(func(ctx context.Context, mc migration.Config) error {
				if err := migration.Force(ctx, mc, args[0], v); err != nil {
					slog.Default().With("logger", migration.LoggerName).Error("migrate force failed", "err", err)
					cmd.SilenceErrors = true
					return err
				}
				return nil
			})
		},
	})
	return cmd
}

// withStores opens orbital's stores for a migrate subcommand.
func withStores(fn func(context.Context, migration.Config) error) error {
	cfg, err := config.New()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	slog.SetDefault(slog.New(cfg.LogHandler(os.Stdout)))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	pool, sqlDB, db, err := openPostgres(ctx, cfg)
	if err != nil {
		return err
	}
	defer pool.Close()
	defer db.Close()
	return fn(ctx, migrationConfig(cfg, pool, sqlDB, db))
}

// openPostgres opens the process's one pool. Under managed identity its password is
// minted per connection, so every consumer must come from this pool - a second
// sql.Open would bypass that hook and connect with no password.
func openPostgres(ctx context.Context, cfg *config.Config) (*pgxpool.Pool, *sql.DB, *ent.Client, error) {
	cred, err := orbitaldb.CredentialFor(cfg.DBUseAzMI, "")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("db credential: %w", err)
	}
	pool, err := orbitaldb.NewPool(ctx, cfg.DatabaseDSN(), cred, orbitaldb.DefaultMaxConns)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("db: %w", err)
	}
	sqlDB := orbitaldb.SQLDB(pool)
	return pool, sqlDB, ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB))), nil
}

func migrationConfig(cfg *config.Config, pool *pgxpool.Pool, sqlDB *sql.DB, db *ent.Client) migration.Config {
	return migration.Config{
		DB: sqlDB,
		// A fresh wrapper over the same pool: golang-migrate closes the *sql.DB
		// it is given, and closing this one leaves the pool open.
		OpenDB:         func() (*sql.DB, error) { return orbitaldb.SQLDB(pool), nil },
		Ent:            db,
		LockTimeout:    cfg.MigrationLockTimeout,
		Logger:         slog.Default(),
		SchemaPath:     cfg.SchemaPath,
		DGraphAdminURL: cfg.DGraphAdminURL,
	}
}

func serve() {
	cfg, err := config.New()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	slog.SetDefault(slog.New(cfg.LogHandler(os.Stdout)))
	slog.Info("orbital starting", "version", version.Version)
	// FIPS-140 runtime enforcement (GODEBUG=fips140=on/only) restricts crypto to
	// FIPS-approved algorithms. Log it prominently: fips140=only is currently
	// INCOMPATIBLE with OIDC bearer auth — go-oidc's JWKS keyset
	// update (RemoteKeySet.updateKeys) uses SHA-1, which panics under
	// fips140=only and crashes the process on the first token verification.
	// Verified 2026-07-27 with go-oidc v3.18.0. Surfacing it here turns that
	// crash from a mystery into a one-line clue at startup.
	if fips140.Enabled() {
		slog.Warn("fips140 ENABLED — crypto restricted to FIPS-approved algorithms. INCOMPATIBLE with OIDC bearer auth: go-oidc JWKS verification uses SHA-1 and will PANIC the process on first token verification. Do not combine fips140=only with bearer auth until go-oidc is FIPS-clean.", "fips140", true)
	} else {
		slog.Info("fips140 disabled", "fips140", false)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	docs.SwaggerInfo.BasePath = cfg.BasePath
	docs.SwaggerInfo.Version = version.Version

	pool, sqlDB, db, err := openPostgres(ctx, cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer pool.Close()
	defer db.Close()

	mc := migrationConfig(cfg, pool, sqlDB, db)
	mlog := slog.Default().With("logger", migration.LoggerName)
	if cfg.StartupMigrationEnabled {
		var dgErr *migration.DGraphError
		if err := migration.Run(ctx, mc); errors.As(err, &dgErr) {
			// Serving without the schema degrades pages; refusing to start takes all of them down.
			mlog.Error("DGraph schema NOT applied; serving anyway", "err", err)
		} else if err != nil {
			mlog.Error("migrate failed; refusing to start", "err", err)
			os.Exit(1)
		}
	} else if err := migration.Check(ctx, mc); err != nil {
		mlog.Error("migrate check failed; refusing to start", "err", err)
		os.Exit(1)
	}
	// Append-only enforcement, in the database rather than by convention. Runs
	// after migration because the tables must exist, and deliberately does not
	// fail startup — see EnsureAuditGuard.
	orbitaldb.EnsureAuditGuard(ctx, sqlDB, slog.Default(), metrics.SetAuditTablesUnprotected)

	srv, err := server.New(cfg, db, sqlDB)
	if err != nil {
		log.Fatalf("server: %v", err)
	}

	if err := srv.Start(ctx); err != nil {
		log.Fatal(err)
	}
}
