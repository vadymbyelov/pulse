// Pulse is a local Go module, roughly the dependency/build boundary of a Maven module.
module pulse

// Minimum Go language/toolchain baseline for this module.
go 1.25.0

// pgx supplies PostgreSQL connections, queries, and pooling (the JDBC analogue).
require github.com/jackc/pgx/v5 v5.11.0

// Indirect dependencies are required by pgx; go mod tidy maintains this block.
require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	golang.org/x/sync v0.17.0 // indirect
	golang.org/x/text v0.29.0 // indirect
)
