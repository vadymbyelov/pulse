package worker

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestCleanupRetrySchedule checks the maintenance delay without real-time waits.
//
// Parameters:
//   - t: Go's test controller.
//
// Returns: nothing; fails if unfinished cleanup waits a full hour to resume.
func TestCleanupRetrySchedule(t *testing.T) {
	if got := cleanupDelay(nil); got != time.Hour {
		t.Fatalf("completed cleanup delay=%v, wanted one hour", got)
	}
	for _, err := range []error{context.DeadlineExceeded, errors.New("database unavailable")} {
		if got := cleanupDelay(err); got != time.Minute {
			t.Errorf("unfinished cleanup delay=%v, wanted one minute", got)
		}
	}
}
