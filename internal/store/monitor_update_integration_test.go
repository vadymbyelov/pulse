package store

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"pulse/internal/auth"
	"pulse/internal/checker"
	"pulse/internal/testdb"
)

// monitorSchedule contains the fields that configuration edits must coordinate.
// A nil lease means no worker currently owns a claim, like a nullable Java UUID.
type monitorSchedule struct {
	paused bool
	public bool
	lease  *string
	next   time.Time
}

// readMonitorSchedule loads scheduling state for assertions in this package.
//
// Parameters:
//   - t: test controller, marked as a helper so errors point to the assertion.
//   - ctx: cancellation and deadline for the database query.
//   - s: the isolated test store.
//   - id: the monitor fixture's UUID.
//
// Returns: its current flags, lease, and next scheduled time; fails on a query error.
func readMonitorSchedule(t *testing.T, ctx context.Context, s *Store, id string) monitorSchedule {
	t.Helper()
	var state monitorSchedule
	err := s.Pool.QueryRow(ctx, `SELECT paused,public,lease_token::text,next_check_at FROM monitors WHERE id=$1`, id).Scan(&state.paused, &state.public, &state.lease, &state.next)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// TestChangeMonitorPostgres preserves active checks while applying partial edits.
//
// Parameters:
//   - t: Go's test controller; skips without the dedicated database setting.
//
// Returns: nothing; fails if visibility/no-op edits alter scheduling or pause/resume
// fails to fence a stale result and schedule a fresh check.
//
// Each run creates an isolated schema inside pulse_test. This prevents workers
// from a parallel server integration test from claiming our resumed fixture.
// We use real Claim and Record calls to verify that an in-flight outage survives
// publication changes, and that a paused worker cannot overwrite later recovery.
func TestChangeMonitorPostgres(t *testing.T) {
	dsn := os.Getenv("PULSE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set PULSE_TEST_DATABASE_URL to the dedicated pulse_test database")
	}
	if err := testdb.Validate(dsn); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Pool.Close()
	// The generated suffix contains only hexadecimal characters, never user text.
	schema := "pulse_monitor_test_" + auth.Digest(auth.Token())[:16]
	if _, err := admin.Pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		if _, err := admin.Pool.Exec(cleanup, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("remove isolated monitor fixture: %v", err)
		}
	}()
	config := admin.Pool.Config()
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s := &Store{Pool: pool}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	a, err := s.Register(ctx, "monitor@test.example", "Monitor update test", "unused-test-hash")
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.CreateMonitor(ctx, a.ID, Monitor{Name: "Update fixture", URL: "https://example.com", Interval: 30, Timeout: 5})
	if err != nil {
		t.Fatal(err)
	}
	claim, err := s.Claim(ctx)
	if err != nil || claim.ID != m.ID {
		t.Fatalf("claim monitor=%s, error=%v", claim.ID, err)
	}
	before := readMonitorSchedule(t, ctx, s, m.ID)
	on, off := true, false
	if err := s.ChangeMonitor(ctx, m.ID, a.ID, nil, &on); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeMonitor(ctx, m.ID, a.ID, &off, nil); err != nil {
		t.Fatal(err)
	}
	after := readMonitorSchedule(t, ctx, s, m.ID)
	if after.paused || !after.public || after.lease == nil || *after.lease != claim.Lease || !after.next.Equal(before.next) {
		t.Fatalf("visibility/no-op update changed active schedule: before=%+v after=%+v", before, after)
	}
	if err := s.Record(ctx, claim, checker.Result{At: time.Now(), Status: 503, Error: "HTTP 503"}); err != nil {
		t.Fatalf("visibility update discarded the observed outage: %v", err)
	}
	incidents, err := s.Incidents(ctx, a.ID, false)
	if err != nil || len(incidents) != 1 || incidents[0].Resolved != nil {
		t.Fatalf("outage was not recorded: incidents=%+v, error=%v", incidents, err)
	}
	// Make another real claim, then pause it. The old token must be fenced off.
	if _, err := s.Pool.Exec(ctx, `UPDATE monitors SET next_check_at=now() WHERE id=$1`, m.ID); err != nil {
		t.Fatal(err)
	}
	stale, err := s.Claim(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeMonitor(ctx, m.ID, a.ID, &on, nil); err != nil {
		t.Fatal(err)
	}
	paused := readMonitorSchedule(t, ctx, s, m.ID)
	if !paused.paused || !paused.public || paused.lease != nil {
		t.Fatalf("pause did not preserve visibility and release lease: %+v", paused)
	}
	if err := s.Record(ctx, stale, checker.Result{At: time.Now(), Success: true, Status: 200}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("paused worker result error=%v, wanted stale-lease rejection", err)
	}
	if _, err := s.Pool.Exec(ctx, `UPDATE monitors SET next_check_at=now()+interval '1 hour' WHERE id=$1`, m.ID); err != nil {
		t.Fatal(err)
	}
	before = readMonitorSchedule(t, ctx, s, m.ID)
	if err := s.ChangeMonitor(ctx, m.ID, a.ID, nil, &off); err != nil {
		t.Fatal(err)
	}
	if err := s.ChangeMonitor(ctx, m.ID, a.ID, &on, nil); err != nil {
		t.Fatal(err)
	}
	after = readMonitorSchedule(t, ctx, s, m.ID)
	if !after.paused || after.public || after.lease != nil || !after.next.Equal(before.next) {
		t.Fatalf("visibility/no-op edit changed a paused monitor: before=%+v after=%+v", before, after)
	}
	if err := s.ChangeMonitor(ctx, m.ID, a.ID, &off, nil); err != nil {
		t.Fatal(err)
	}
	resumed, err := s.Claim(ctx)
	if err != nil || resumed.ID != m.ID || resumed.Lease == stale.Lease || resumed.Public {
		t.Fatalf("resume did not immediately schedule a fresh private check: %+v, error=%v", resumed, err)
	}
	if err := s.Record(ctx, resumed, checker.Result{At: time.Now(), Success: true, Status: 200}); err != nil {
		t.Fatal(err)
	}
	incidents, err = s.Incidents(ctx, a.ID, false)
	if err != nil || len(incidents) != 1 || incidents[0].Resolved == nil {
		t.Fatalf("fresh check did not record recovery: incidents=%+v, error=%v", incidents, err)
	}
}
