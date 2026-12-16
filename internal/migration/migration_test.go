package migration

import (
	"testing"

	atlas "ariga.io/atlas/sql/migrate"
)

// Item 9: a migration edited by hand without `make migration-hash` fails here,
// so atlas.sum keeps turning concurrent migrations into a merge conflict.
func TestMigrationDir_SumMatches(t *testing.T) {
	dir, err := atlas.NewLocalDir("../../ent/migrate/migrations")
	if err != nil {
		t.Fatal(err)
	}
	if err := atlas.Validate(dir); err != nil {
		t.Fatalf("atlas.sum does not match the migration files — run `make migration-hash`: %v", err)
	}
}
