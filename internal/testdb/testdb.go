// Package testdb protects database integration tests from using Pulse's live
// database. Only tests import this package; it never opens a database connection.
// For a Java reader, this is a small shared integration-test configuration guard.
package testdb

import (
	"errors"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Validate checks the database pgx would actually select from a connection string.
//
// Parameters:
//   - dsn: test connection settings, in PostgreSQL URL or keyword/value form.
//
// Returns: nil only when the effective database is pulse_test; otherwise a safe
// error that does not repeat the connection string or its possible password.
//
// A URL's path alone is not authoritative: pgx also accepts query parameters
// such as dbname and database, which can override that path. Using the same
// parser as the store checks the real target before migrations or test writes.
// ParseConfig only constructs configuration; it does not contact PostgreSQL.
func Validate(dsn string) error {
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return errors.New("invalid integration-test database configuration")
	}
	if config.ConnConfig.Database != "pulse_test" {
		return errors.New("integration tests require the effective database to be pulse_test")
	}
	return nil
}
