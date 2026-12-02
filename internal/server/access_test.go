// These tests exercise the real HTTP authorization boundary without PostgreSQL.
// A deliberately blocked connection factory stands in for an unavailable store;
// it never opens a socket. This is similar to a Java DataSource test double.
package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"pulse/internal/metrics"
	"pulse/internal/store"
)

// TestStreamInitialAccessIsBounded prevents a stuck initial database lookup from
// leaving a browser waiting forever for the first streaming response.
//
// Parameters:
//   - t: Go's test controller, with subtests for private and public streams.
//
// Returns: nothing; fails if the handler needs the browser's cancellation to end.
// The connection factory stays blocked until cleanup, so only an operation-level
// deadline can return an error while the original request is still alive.
func TestStreamInitialAccessIsBounded(t *testing.T) {
	for _, path := range []string{"/api/events", "/api/public/example/events"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			cfg, err := pgxpool.ParseConfig("postgresql://unused@127.0.0.1/pulse_test?sslmode=disable")
			if err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			cfg.ConnConfig.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
				select {
				case <-release:
					return nil, errors.New("test database unavailable")
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			// Defers run last-in-first-out: release the fake dial before Pool.Close
			// joins the pool's connection-construction goroutines.
			defer close(release)
			s := &Server{Store: &store.Store{Pool: pool}, Metrics: metrics.New()}
			watchdog, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			r := httptest.NewRequest(http.MethodGet, path, nil).WithContext(watchdog)
			r.AddCookie(&http.Cookie{Name: "pulse_session", Value: "test-session"})
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if watchdog.Err() != nil {
				t.Fatal("initial authorization had no shorter deadline than the browser request")
			}
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("unavailable database status=%d, want 500", w.Code)
			}
		})
	}
}

// TestMonitorPatchRequiresAChange rejects empty, null, and incorrectly typed
// changes before accessing the store or authenticated account.
//
// Parameters:
//   - t: Go's test controller.
//
// Returns: nothing; each invalid request must produce a useful client error.
func TestMonitorPatchRequiresAChange(t *testing.T) {
	for _, body := range []string{`{}`, `null`, `{"paused":null}`, `{"public":null}`, `{"paused":"false"}`, `{"unknown":true}`} {
		t.Run(body, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPatch, "/api/monitors/example", strings.NewReader(body))
			(&Server{}).changeMonitor(w, r)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status=%d, want 400", w.Code)
			}
		})
	}
}
