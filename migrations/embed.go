// Package migrations embeds the ordered SQLite schema migrations.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
