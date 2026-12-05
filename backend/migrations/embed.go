// Package migrations embeds the SQL migration files. The SQL files are the
// source of truth for the database schema.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
