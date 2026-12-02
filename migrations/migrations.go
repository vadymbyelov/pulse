// Package migrations bundles the numbered SQL files into the application binary.
// Think of embed.FS as a read-only classpath resource collection packaged in a JAR.
// The store reads these files at startup and records each applied filename in
// schema_migrations. Add a new numbered migration instead of changing applied SQL.
package migrations

import "embed"

// Files contains the ordered, immutable schema migrations.
//
//go:embed *.sql
var Files embed.FS
