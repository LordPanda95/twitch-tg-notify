// Package migrations embeds the database schema. Applied migrations are never
// edited, only new ones are added.
package migrations

import "embed"

// FS contains the goose migrations.
//
//go:embed *.sql
var FS embed.FS
