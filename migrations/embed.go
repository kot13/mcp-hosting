// Package migrations contains the embedded, ordered platform database
// migrations. Files are named <version>_<name>.sql and are applied exactly once
// by internal/storage/sqlite.Migrate.
package migrations

import "embed"

// FS holds all migration files of the module.
//
//go:embed *.sql
var FS embed.FS
