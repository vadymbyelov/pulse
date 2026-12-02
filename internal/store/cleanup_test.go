package store

import (
	"context"
	"errors"
	"testing"
)

// TestDrainExpiredChecks exercises work larger than one maintenance batch.
//
// Parameters:
//   - t: Go's test controller.
//
// Returns: nothing; fails unless cleanup drains the whole supplied backlog.
//
// A fake database operation returns actual deleted counts, like a small Java
// stub repository. This verifies the loop without needing a PostgreSQL process.
func TestDrainExpiredChecks(t *testing.T) {
	counts := []int64{10000, 10000, 37}
	calls := 0
	err := drainExpiredChecks(context.Background(), func(context.Context) (int64, error) {
		if calls >= len(counts) {
			t.Fatal("continued after the final partial batch")
		}
		n := counts[calls]
		calls++
		return n, nil
	})
	if err != nil || calls != len(counts) {
		t.Fatalf("cleanup calls=%d, error=%v; wanted all %d batches", calls, err, len(counts))
	}
}

// TestDrainExpiredChecksCancellation stops unfinished work between transactions.
//
// Parameters:
//   - t: Go's test controller.
//
// Returns: nothing; fails if cancellation is swallowed or another batch begins.
func TestDrainExpiredChecksCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	err := drainExpiredChecks(ctx, func(context.Context) (int64, error) {
		calls++
		cancel()
		return 10000, nil
	})
	if !errors.Is(err, context.Canceled) || calls != 1 {
		t.Fatalf("cleanup calls=%d, error=%v; wanted one canceled pass", calls, err)
	}
}

// TestDrainExpiredChecksFailure preserves the first database error for retry.
//
// Parameters:
//   - t: Go's test controller.
//
// Returns: nothing; fails if a failed batch is treated as a completed backlog.
func TestDrainExpiredChecksFailure(t *testing.T) {
	want := errors.New("database unavailable")
	err := drainExpiredChecks(context.Background(), func(context.Context) (int64, error) {
		return 0, want
	})
	if !errors.Is(err, want) {
		t.Fatalf("cleanup error=%v, wanted %v", err, want)
	}
}
