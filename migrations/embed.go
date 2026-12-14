package migrations

import "embed"

// FS embeds all SQL migration files for programmatic test/CLI execution.
//
//go:embed *.sql
var FS embed.FS
