// These streaming tests use an in-memory HTTP response writer, not a listening
// server. Access checks are callbacks, like Java test doubles for a repository,
// so temporary database failure and genuine revocation can be tested separately.
package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"pulse/internal/events"
)

// streamRecorder notifies a test whenever the handler flushes a server-sent event.
// The callback runs synchronously, so no sleeps or timing guesses are necessary.
type streamRecorder struct {
	*httptest.ResponseRecorder
	onFlush func()
}

// Flush implements http.Flusher and then invokes the test's observation hook.
//
// Returns: nothing; the embedded recorder marks its response as flushed.
func (w *streamRecorder) Flush() {
	w.ResponseRecorder.Flush()
	if w.onFlush != nil {
		w.onFlush()
	}
}

// TestStreamAccessFailures distinguishes loss of authorization from an outage.
//
// Parameters:
//   - t: Go's test controller, used here for table-driven subtests and assertions.
//
// Returns: nothing; each case verifies the actual emitted server-sent event sequence.
// A temporary error must close without revoked so the browser may reconnect.
func TestStreamAccessFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		revoked bool
	}{
		{"database unavailable", errors.New("temporary database failure"), false},
		{"database deadline", context.DeadlineExceeded, false},
		{"session expired", pgx.ErrNoRows, true},
		{"wrapped revocation", fmt.Errorf("lookup: %w", pgx.ErrNoRows), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := events.New()
			s := &Server{Hub: hub}
			w := &streamRecorder{ResponseRecorder: httptest.NewRecorder()}
			calls := 0
			// The first flush proves that subscription is installed. Publishing now
			// deterministically wakes the loop and makes it perform its access check.
			w.onFlush = func() { hub.Publish("account-a") }
			s.streamUpdates(w, httptest.NewRequest(http.MethodGet, "/api/events", nil), "account-a", func(context.Context) error { calls++; return tc.err })
			body := w.Body.String()
			if calls != 1 || !strings.Contains(body, "event: update") {
				t.Fatalf("stream did not validate after initial event: calls=%d body=%q", calls, body)
			}
			if got := strings.Contains(body, "event: revoked"); got != tc.revoked {
				t.Fatalf("revoked=%v want=%v body=%q", got, tc.revoked, body)
			}
		})
	}
}

// TestStreamContinuesAfterSuccessfulAccess verifies the normal update path.
//
// Parameters:
//   - t: test controller, analogous to the assertions/lifecycle part of JUnit.
//
// Returns: after a second update and cancellation, without a revoked event.
func TestStreamContinuesAfterSuccessfulAccess(t *testing.T) {
	hub := events.New()
	s := &Server{Hub: hub}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := &streamRecorder{ResponseRecorder: httptest.NewRecorder()}
	flushes := 0
	w.onFlush = func() {
		flushes++
		if flushes == 1 {
			hub.Publish("account-a")
		} else {
			cancel()
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/api/events", nil).WithContext(ctx)
	s.streamUpdates(w, r, "account-a", func(context.Context) error { return nil })
	if got := strings.Count(w.Body.String(), "event: update"); got != 2 {
		t.Fatalf("got %d update events, want 2", got)
	}
	if strings.Contains(w.Body.String(), "revoked") {
		t.Fatal("valid access was revoked")
	}
}
