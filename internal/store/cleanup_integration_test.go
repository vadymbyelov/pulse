package store

import (
	"context"
	"os"
	"testing"
	"time"

	"pulse/internal/auth"
	"pulse/internal/testdb"
)

// TestCleanupPostgres drains more than one real SQL batch while retaining new data.
//
// Parameters:
//   - t: Go's test controller; skips without the dedicated database setting.
//
// Returns: nothing; fails if SQL retention leaves an expired backlog or deletes recent checks.
//
// This test deliberately uses a paused monitor so any concurrently running
// integration-test worker cannot probe its fixture URL. The database-name guard
// prevents the global retention operation from running against the live app.
func TestCleanupPostgres(t *testing.T) {
	dsn := os.Getenv("PULSE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set PULSE_TEST_DATABASE_URL to the dedicated pulse_test database")
	}
	if err := testdb.Validate(dsn); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Pool.Close()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	a, err := s.Register(ctx, auth.Token()+"@retention.example", "Retention test", "unused-test-hash")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		// Cleanup needs its own short context even when the test deadline fired.
		cleanup, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		if _, err := s.Pool.Exec(cleanup, `DELETE FROM accounts WHERE id=$1`, a.ID); err != nil {
			t.Errorf("remove retention fixture: %v", err)
		}
	}()
	var monitor string
	err = s.Pool.QueryRow(ctx, `INSERT INTO monitors(account_id,name,url,interval_seconds,timeout_seconds,paused) VALUES($1,'Retention fixture','https://example.com',30,5,true) RETURNING id::text`, a.ID).Scan(&monitor)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pool.Exec(ctx, `INSERT INTO checks(monitor_id,checked_at,success,latency_ms,status_code,error) SELECT $1,now()-interval '31 days',true,1,200,'' FROM generate_series(1,10007)`, monitor); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pool.Exec(ctx, `INSERT INTO checks(monitor_id,checked_at,success,latency_ms,status_code,error) SELECT $1,now(),true,1,200,'' FROM generate_series(1,3)`, monitor); err != nil {
		t.Fatal(err)
	}
	if err := s.Cleanup(ctx); err != nil {
		t.Fatal(err)
	}
	var expired, recent int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FILTER(WHERE checked_at<now()-interval '30 days'),count(*) FILTER(WHERE checked_at>=now()-interval '30 days') FROM checks WHERE monitor_id=$1`, monitor).Scan(&expired, &recent); err != nil {
		t.Fatal(err)
	}
	if expired != 0 || recent != 3 {
		t.Fatalf("retention left expired=%d, recent=%d; wanted 0 and 3", expired, recent)
	}
}
