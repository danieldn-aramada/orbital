// Package migrations holds orbital's versioned PostgreSQL migrations, generated
// from the ent schema by `make migration` and applied by `orbital migrate`.
package migrations

import "embed"

// FS holds the migration files compiled into the binary.
//
//go:embed *.up.sql
var FS embed.FS
