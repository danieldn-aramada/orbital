//go:build integration

package migration

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/armada/orbital/ent"
	entmigrate "github.com/armada/orbital/ent/migrate"
	"github.com/armada/orbital/ent/migrate/migrations"
)

const (
	adminDSN = "postgres://orbital:orbital-local-dev-secret@localhost:5432/postgres?sslmode=disable"
	dbDSNFmt = "postgres://orbital:orbital-local-dev-secret@localhost:5432/%s?sslmode=disable"
)

// freshDatabase creates an empty database and returns its DSN.
func freshDatabase(t *testing.T, name string) string {
	t.Helper()
	adm, err := sql.Open("pgx", adminDSN)
	if err != nil {
		t.Fatalf("open admin connection: %v", err)
	}
	t.Cleanup(func() { adm.Close() })           //nolint:errcheck
	adm.Exec("DROP DATABASE IF EXISTS " + name) //nolint:errcheck
	if _, err := adm.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatalf("create database %s: %v", name, err)
	}
	t.Cleanup(func() { adm.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)") }) //nolint:errcheck
	return fmt.Sprintf(dbDSNFmt, name)
}

// config builds what `orbital migrate` would pass, over files (nil = the embedded migrations).
func config(t *testing.T, dsn string, files fs.FS) (Config, *ent.Client) {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open %s: %v", dsn, err)
	}
	t.Cleanup(func() { db.Close() }) //nolint:errcheck
	client := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	return Config{
		DB:          db,
		OpenDB:      func() (*sql.DB, error) { return sql.Open("pgx", dsn) },
		Ent:         client,
		LockTimeout: time.Minute,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		Postgres:    files,
	}, client
}

func recordedVersion(t *testing.T, db *sql.DB) (int64, bool) {
	t.Helper()
	var (
		v     int64
		dirty bool
	)
	if err := db.QueryRow("SELECT version, dirty FROM schema_migrations").Scan(&v, &dirty); err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	return v, dirty
}

const precondition = `
DO $$
DECLARE n bigint;
BEGIN
  SELECT count(*) INTO n FROM registry_artifacts c
    WHERE c.export_job_id IS NOT NULL
      AND NOT EXISTS (SELECT 1 FROM export_jobs p WHERE p.id = c.export_job_id);
  IF n > 0 THEN
    RAISE EXCEPTION 'migration precondition failed: % orphan row(s) in registry_artifacts.export_job_id', n;
  END IF;
END $$;
ALTER TABLE registry_artifacts ADD CONSTRAINT registry_artifacts_export_job_fk
  FOREIGN KEY (export_job_id) REFERENCES export_jobs (id);
`

// Item 2: the v0.0.23 case. A foreign key over orphan rows fails its
// precondition, the whole file rolls back, the store stays dirty until forced,
// and the fixed file (clean the orphans first) then applies.
func TestMigrate_FailedFileLeavesNoChangeAndNeedsForce(t *testing.T) {
	ctx := context.Background()
	dsn := freshDatabase(t, "orbital_mig_failed_file")
	base := &fstest.MapFile{Data: []byte(`
CREATE TABLE export_jobs (id int PRIMARY KEY);
CREATE TABLE registry_artifacts (id int PRIMARY KEY, export_job_id int);
INSERT INTO export_jobs VALUES (1);
INSERT INTO registry_artifacts VALUES (1, 1), (2, 99);
`)}
	broken := fstest.MapFS{"1_base.up.sql": base, "2_fk.up.sql": {Data: []byte(precondition)}}
	c, _ := config(t, dsn, broken)

	err := Run(ctx, c)
	if err == nil || !strings.Contains(err.Error(), "migration precondition failed: 1 orphan row(s)") {
		t.Fatalf("Run = %v, want the precondition's message", err)
	}
	if !strings.Contains(err.Error(), "orbital migrate force postgres") {
		t.Errorf("error does not tell the operator how to recover: %v", err)
	}
	var fks int
	c.DB.QueryRow("SELECT count(*) FROM pg_constraint WHERE conname = 'registry_artifacts_export_job_fk'").Scan(&fks) //nolint:errcheck
	if fks != 0 {
		t.Fatal("the foreign key exists after its file failed — the file was not rolled back")
	}
	if v, dirty := recordedVersion(t, c.DB); v != 2 || !dirty {
		t.Fatalf("after the failure: version=%d dirty=%v, want 2 dirty", v, dirty)
	}

	fixed := fstest.MapFS{"1_base.up.sql": base, "2_fk.up.sql": {Data: []byte(
		"UPDATE registry_artifacts SET export_job_id = NULL WHERE export_job_id NOT IN (SELECT id FROM export_jobs);\n" + precondition)}}
	c.Postgres = fixed
	if err := Run(ctx, c); err == nil || !strings.Contains(err.Error(), "dirty") {
		t.Fatalf("Run on a dirty store = %v, want a refusal naming the dirty mark", err)
	}

	if err := Force(ctx, c, StorePostgres, 1); err != nil {
		t.Fatalf("Force: %v", err)
	}
	if err := Run(ctx, c); err != nil {
		t.Fatalf("Run after force: %v", err)
	}
	if v, dirty := recordedVersion(t, c.DB); v != 2 || dirty {
		t.Errorf("after the fix: version=%d dirty=%v, want 2 clean", v, dirty)
	}
	c.DB.QueryRow("SELECT count(*) FROM pg_constraint WHERE conname = 'registry_artifacts_export_job_fk'").Scan(&fks) //nolint:errcheck
	if fks != 1 {
		t.Error("the foreign key is missing after the fixed file ran")
	}
	var rows int
	c.DB.QueryRow("SELECT count(*) FROM registry_artifacts").Scan(&rows) //nolint:errcheck
	if rows != 2 {
		t.Errorf("registry_artifacts has %d rows, want 2: cleaning orphans must not delete rows", rows)
	}
}

// Item 3: a database migrated by a newer binary is accepted, so rolling back
// to an older release still starts.
func TestMigrate_DatabaseNewerThanBinaryIsAccepted(t *testing.T) {
	ctx := context.Background()
	dsn := freshDatabase(t, "orbital_mig_newer")
	one := &fstest.MapFile{Data: []byte("CREATE TABLE a (id int);")}
	two := &fstest.MapFile{Data: []byte("CREATE TABLE b (id int);")}
	c, _ := config(t, dsn, fstest.MapFS{"1_a.up.sql": one, "2_b.up.sql": two,
		"3_c.up.sql": {Data: []byte("CREATE TABLE c (id int);")}})
	if err := Run(ctx, c); err != nil {
		t.Fatalf("newer binary: %v", err)
	}

	c.Postgres = fstest.MapFS{"1_a.up.sql": one, "2_b.up.sql": two}
	if err := Run(ctx, c); err != nil {
		t.Fatalf("older binary against a newer database: %v", err)
	}
	if v, dirty := recordedVersion(t, c.DB); v != 3 || dirty {
		t.Errorf("version=%d dirty=%v, want 3 clean: the older binary must not touch the record", v, dirty)
	}
}

// Item 4: an install from before versioned migrations keeps every row and is
// recorded at the baseline. Once a later migration exists, such a database is
// refused rather than baselined against a schema it may not have.
func TestMigrate_UnrecordedDatabaseIsBaselinedWithRowsKept(t *testing.T) {
	ctx := context.Background()
	baseline, _, err := versionRange(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	legacyInstall := func(t *testing.T, name string, files fs.FS) (Config, *ent.Client) {
		c, client := config(t, freshDatabase(t, name), files)
		if err := client.Schema.Create(ctx); err != nil {
			t.Fatalf("build a pre-migrations install: %v", err)
		}
		client.Orb.Create().SetDatacenterID("dc-1").ExecX(ctx)
		return c, client
	}

	t.Run("baselined in the adoption release", func(t *testing.T) {
		c, client := legacyInstall(t, "orbital_mig_baseline", nil)
		if err := Run(ctx, c); err != nil {
			t.Fatalf("Run: %v", err)
		}
		if n := client.Orb.Query().CountX(ctx); n != 1 {
			t.Errorf("orbs rows = %d after baselining, want 1", n)
		}
		if v, dirty := recordedVersion(t, c.DB); v != int64(baseline) || dirty {
			t.Errorf("version=%d dirty=%v, want the baseline %d clean", v, dirty, baseline)
		}
		if err := Run(ctx, c); err != nil {
			t.Errorf("second Run: %v", err)
		}
	})

	t.Run("refused once later migrations exist", func(t *testing.T) {
		later := fstest.MapFS{"99990101000000_later.up.sql": {Data: []byte("SELECT 1;")}}
		entries, _ := fs.ReadDir(migrations.FS, ".")
		for _, e := range entries {
			b, _ := fs.ReadFile(migrations.FS, e.Name())
			later[e.Name()] = &fstest.MapFile{Data: b}
		}
		c, _ := legacyInstall(t, "orbital_mig_floor", later)
		err := Run(ctx, c)
		if err == nil || !strings.Contains(err.Error(), "upgrade through") {
			t.Fatalf("Run = %v, want the upgrade-floor refusal", err)
		}
		var recorded bool
		c.DB.QueryRow("SELECT to_regclass('public.schema_migrations') IS NOT NULL").Scan(&recorded) //nolint:errcheck
		if recorded {
			t.Error("a refused database was given a version table")
		}
	})
}

// Item 6: an ent schema change committed without `make migration` leaves a
// field with no column; this fails until the migration exists.
func TestMigrations_EveryEntFieldHasAColumn(t *testing.T) {
	ctx := context.Background()
	c, _ := config(t, freshDatabase(t, "orbital_mig_columns"), nil)
	if err := Run(ctx, c); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, table := range entmigrate.Tables {
		for _, col := range table.Columns {
			var n int
			err := c.DB.QueryRow(`SELECT count(*) FROM information_schema.columns
				WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2`, table.Name, col.Name).Scan(&n)
			if err != nil {
				t.Fatalf("query columns: %v", err)
			}
			if n != 1 {
				t.Errorf("ent field %s.%s has no column after migrating — run `make migration name=<name>`", table.Name, col.Name)
			}
		}
	}
}
