package migration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"

	gomigrate "github.com/golang-migrate/migrate/v4"
	pgxmigrate "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/golang-migrate/migrate/v4/source/iofs"

	orbitaldb "github.com/armada/orbital/internal/db"
)

// legacySentinel is a table every orbital install has had since before
// versioned migrations, so its presence without a version table identifies one.
const legacySentinel = "orbs"

func migratePostgres(ctx context.Context, c Config) error {
	files := c.postgresFiles()
	baseline, newest, err := versionRange(files)
	if err != nil {
		return err
	}
	legacy, err := predatesVersioning(ctx, c.DB)
	if err != nil {
		return err
	}
	if legacy {
		return baselinePostgres(ctx, c, files, baseline, newest)
	}

	m, err := openPostgres(c, files)
	if err != nil {
		return err
	}
	defer closeMigrate(c, m)

	v, dirty, err := m.Version()
	switch {
	case errors.Is(err, gomigrate.ErrNilVersion):
	case err != nil:
		return fmt.Errorf("postgres: read version: %w", err)
	case dirty:
		return dirtyError(StorePostgres, v)
	case v > newest:
		c.Logger.Info("postgres is newer than this binary; nothing to apply", "version", v, "binary_newest", newest)
		return nil
	}

	err = m.Up()
	switch {
	case errors.Is(err, gomigrate.ErrNoChange):
		c.Logger.Info("postgres is up to date", "version", v)
		return nil
	case err != nil:
		if v, dirty, verr := m.Version(); verr == nil && dirty {
			return fmt.Errorf("postgres migration %d failed and was rolled back; fix it, then run "+
				"`orbital migrate force %s <last good version>`: %w", v, StorePostgres, err)
		}
		return fmt.Errorf("postgres migration: %w", err)
	}
	v, _, _ = m.Version()
	c.Logger.Info("postgres migrated", "version", v)
	return nil
}

// baselinePostgres adopts a database created by ent's auto-migration. It runs
// that auto-migration one last time to fill anything an older release left out,
// then records the baseline as applied without running it. That is only sound
// while the ent schema still equals the baseline, hence the floor.
func baselinePostgres(ctx context.Context, c Config, files fs.FS, baseline, newest uint) error {
	if newest != baseline {
		return fmt.Errorf("postgres predates versioned migrations; upgrade through the first "+
			"release with migration %d before this one", baseline)
	}
	if err := c.Ent.Schema.Create(ctx); err != nil {
		return fmt.Errorf("postgres baseline: ent auto-migration: %w", err)
	}
	conn, err := c.DB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("postgres baseline: %w", err)
	}
	n, err := orbitaldb.BackfillApprovalDecisions(ctx, conn)
	conn.Close() //nolint:errcheck
	if err != nil {
		return fmt.Errorf("postgres baseline: backfill approval decisions: %w", err)
	}

	m, err := openPostgres(c, files)
	if err != nil {
		return err
	}
	defer closeMigrate(c, m)
	if err := m.Force(int(baseline)); err != nil {
		return fmt.Errorf("postgres baseline: record version %d: %w", baseline, err)
	}
	c.Logger.Info("postgres baselined: existing database recorded at the baseline migration",
		"version", baseline, "backfilled_approval_decisions", n)
	return nil
}

func forcePostgres(c Config, version int) error {
	m, err := openPostgres(c, c.postgresFiles())
	if err != nil {
		return err
	}
	defer closeMigrate(c, m)
	if err := m.Force(version); err != nil {
		return fmt.Errorf("postgres: force version %d: %w", version, err)
	}
	c.Logger.Info("postgres version forced", "version", version)
	return nil
}

// checkPostgres reads the version table directly: opening golang-migrate would
// create that table, which is DDL a server without migrate privileges cannot run.
func checkPostgres(ctx context.Context, c Config) error {
	_, newest, err := versionRange(c.postgresFiles())
	if err != nil {
		return err
	}
	var exists bool
	if err := c.DB.QueryRowContext(ctx, "SELECT to_regclass('public.schema_migrations') IS NOT NULL").Scan(&exists); err != nil {
		return fmt.Errorf("postgres: check version: %w", err)
	}
	if !exists {
		return behindError(newest, "no migration has been recorded")
	}
	var (
		version int64
		dirty   bool
	)
	err = c.DB.QueryRowContext(ctx, "SELECT version, dirty FROM schema_migrations LIMIT 1").Scan(&version, &dirty)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return behindError(newest, "no migration has been recorded")
	case err != nil:
		return fmt.Errorf("postgres: check version: %w", err)
	case dirty:
		return dirtyError(StorePostgres, uint(version))
	case uint(version) < newest:
		return behindError(newest, fmt.Sprintf("it is at %d", version))
	}
	return nil
}

func behindError(newest uint, state string) error {
	return fmt.Errorf("postgres is behind this binary (wants migration %d; %s). "+
		"Run `orbital migrate`, or set ORBITAL_STARTUP_MIGRATION_ENABLED=true", newest, state)
}

func dirtyError(store string, v uint) error {
	return fmt.Errorf("%s is marked dirty at version %d: a migration failed part-way. "+
		"Check the database, fix the migration, then run `orbital migrate force %s <last good version>`", store, v, store)
}

func predatesVersioning(ctx context.Context, db *sql.DB) (bool, error) {
	var legacy bool
	err := db.QueryRowContext(ctx,
		"SELECT to_regclass('public.schema_migrations') IS NULL AND to_regclass('public."+legacySentinel+"') IS NOT NULL").Scan(&legacy)
	if err != nil {
		return false, fmt.Errorf("postgres: inspect schema: %w", err)
	}
	return legacy, nil
}

// versionRange returns the oldest and newest migration versions in files.
func versionRange(files fs.FS) (oldest, newest uint, err error) {
	entries, err := fs.ReadDir(files, ".")
	if err != nil {
		return 0, 0, fmt.Errorf("postgres: read migrations: %w", err)
	}
	for _, e := range entries {
		mig, err := source.DefaultParse(e.Name())
		if err != nil || mig.Direction != source.Up {
			continue
		}
		if oldest == 0 || mig.Version < oldest {
			oldest = mig.Version
		}
		newest = max(newest, mig.Version)
	}
	if newest == 0 {
		return 0, 0, errors.New("postgres: no migration files")
	}
	return oldest, newest, nil
}

func openPostgres(c Config, files fs.FS) (*gomigrate.Migrate, error) {
	src, err := iofs.New(files, ".")
	if err != nil {
		return nil, fmt.Errorf("postgres: read migrations: %w", err)
	}
	db, err := c.OpenDB()
	if err != nil {
		src.Close() //nolint:errcheck
		return nil, fmt.Errorf("postgres: open: %w", err)
	}
	drv, err := pgxmigrate.WithInstance(db, &pgxmigrate.Config{})
	if err != nil {
		src.Close() //nolint:errcheck
		db.Close()  //nolint:errcheck
		return nil, fmt.Errorf("postgres: open migration driver: %w", err)
	}
	m, err := gomigrate.NewWithInstance("iofs", src, "pgx5", drv)
	if err != nil {
		src.Close() //nolint:errcheck
		drv.Close() //nolint:errcheck
		return nil, fmt.Errorf("postgres: %w", err)
	}
	return m, nil
}

func closeMigrate(c Config, m *gomigrate.Migrate) {
	if srcErr, dbErr := m.Close(); srcErr != nil || dbErr != nil {
		c.Logger.Warn("postgres: closing the migration driver", "source_err", srcErr, "db_err", dbErr)
	}
}
