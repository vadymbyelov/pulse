package testdb

import (
	"strings"
	"testing"
)

// TestValidateChecksEffectiveDatabase covers connection-string precedence.
//
// Parameters:
//   - t: Go's test controller, used like JUnit assertions and named test cases.
//
// Returns: nothing; all cases run without opening a socket or writing database data.
// Explicit hosts keep these examples independent of ordinary PGHOST defaults.
func TestValidateChecksEffectiveDatabase(t *testing.T) {
	for _, tc := range []struct {
		name, dsn string
		allowed   bool
	}{
		{"dedicated URL", "postgresql://pulse_test@127.0.0.1:5432/pulse_test", true},
		{"live URL", "postgresql://pulse_app@127.0.0.1:5432/pulse", false},
		{"dbname overrides test path", "postgresql://pulse_app@127.0.0.1:5432/pulse_test?dbname=pulse", false},
		{"database overrides test path", "postgresql://pulse_app@127.0.0.1:5432/pulse_test?database=pulse", false},
		{"effective target is test", "postgresql://pulse_test@127.0.0.1:5432/pulse?dbname=pulse_test", true},
		{"keyword test database", "host=127.0.0.1 port=5432 user=pulse_test dbname=pulse_test", true},
		{"keyword live database", "host=127.0.0.1 port=5432 user=pulse_app dbname=pulse", false},
		{"malformed URL", "postgresql://pulse_test@127.0.0.1:bad/pulse_test", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := Validate(tc.dsn); (err == nil) != tc.allowed {
				t.Fatalf("allowed=%v, want %v; error=%v", err == nil, tc.allowed, err)
			}
		})
	}
}

// TestValidateDoesNotExposeCredentials verifies errors remain safe to print.
//
// Parameters:
//   - t: Go's test controller.
//
// Returns: nothing; neither malformed configuration nor a wrong database should
// expose a synthetic password in a CI log or a developer's terminal.
func TestValidateDoesNotExposeCredentials(t *testing.T) {
	const password = "synthetic-review-password"
	for _, dsn := range []string{
		"postgresql://pulse_app:" + password + "@127.0.0.1:bad/pulse_test",
		"postgresql://pulse_app:" + password + "@127.0.0.1:5432/pulse",
	} {
		err := Validate(dsn)
		if err == nil || strings.Contains(err.Error(), password) {
			t.Fatalf("expected a credential-safe configuration error, got %v", err)
		}
	}
}
