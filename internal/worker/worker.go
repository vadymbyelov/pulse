// Package worker connects scheduling, HTTP checks, persistence, and live updates.
// The database is the durable job schedule: each goroutine claims one due monitor,
// checks it, and commits the outcome before asking for more work.
//
// A goroutine is a lightweight task managed by Go’s runtime. Think of the fixed
// worker count as an ExecutorService concurrency limit, rather than creating an
// unbounded new task for every monitor. Context cancellation stops the group.
package worker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"pulse/internal/checker"
	"pulse/internal/events"
	"pulse/internal/metrics"
	"pulse/internal/store"
)

// Worker is a bundle of shared service dependencies, comparable to constructor-
// injected collaborators in Java. All workers share the store, hub, and metrics.
type Worker struct {
	Store   *store.Store
	Checker *checker.Checker
	Hub     *events.Hub
	Metrics *metrics.Metrics
}

// Run starts a bounded worker group plus one periodic maintenance task.
//
// Parameters:
//   - ctx: cancellation shared by workers, database operations, and cleanup.
//   - n: number of concurrent checker goroutines; the application currently uses four.
//
// Returns: only after cancellation and after every started goroutine has exited.
//
// The WaitGroup is comparable to coordinating a group of Java futures or a
// CountDownLatch. Add runs before go starts the task, and deferred Done marks
// every return path. Run blocks, so main launches it in its own goroutine.
func (w *Worker) Run(ctx context.Context, n int) {
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		// go launches this function concurrently; it does not wait for completion.
		// Done is deferred so every normal return from loop releases the WaitGroup.
		go func() { defer wg.Done(); w.loop(ctx) }()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		// Run once at startup to catch up after downtime. A reusable one-shot
		// timer lets unfinished maintenance retry sooner than ordinary upkeep.
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			// select waits for whichever channel is ready first: cancellation or a timer.
			// Reading ctx.Done() is a cooperative cancellation signal, not an exception.
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				// Give all delete batches one total deadline. Call cancel immediately
				// after the query; deferring inside an endless loop would accumulate cleanup.
				op, cancel := context.WithTimeout(ctx, 30*time.Second)
				err := w.Store.Cleanup(op)
				cancel()
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					slog.Error("retention cleanup failed", "error", err)
				}
				// A deadline can mean more expired rows remain. Retry soon while
				// allowing normal probes and requests plenty of database time.
				timer.Reset(cleanupDelay(err))
			}
		}
	}()
	wg.Wait()
}

// cleanupDelay chooses when maintenance should run again.
//
// Parameters:
//   - err: the previous pass's result; any error leaves completion unproven.
//
// Returns: one minute after unfinished work, or one hour after a drained backlog.
//
// This small policy is separate from timer management so its retry behavior
// can be verified without waiting a real minute or hour in a test.
func cleanupDelay(err error) time.Duration {
	if err != nil {
		return time.Minute
	}
	return time.Hour
}

// loop repeatedly claims and executes one due monitor at a time.
//
// Parameters:
//   - ctx: parent application context; canceling it ends this worker.
//
// Returns: nothing; this method exits when ctx is canceled.
//
// An empty schedule is normal, represented by pgx.ErrNoRows. The worker
// waits one second before polling again rather than spinning. Successful
// claims use a database lease, and Record rejects work whose lease became
// stale after a pause, delete, or another claim.
func (w *Worker) loop(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		op, cancel := context.WithTimeout(ctx, 5*time.Second)
		m, err := w.Store.Claim(op)
		cancel()
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) && ctx.Err() == nil {
				w.Metrics.Errors.Add(1)
				slog.Error("claim failed", "error", err)
			}
			timer.Reset(time.Second)
			continue
		}
		w.Metrics.Active.Add(1)
		r := w.Checker.Run(ctx, m.URL, time.Duration(m.Timeout)*time.Second)
		w.Metrics.Active.Add(-1)
		// Do not record shutdown-induced cancellation as a customer outage. The
		// unfinished lease will expire and become eligible when the service returns.
		if ctx.Err() != nil {
			return
		}
		w.Metrics.Observe(r.LatencyMS/1000, r.Success)
		op, cancel = context.WithTimeout(ctx, 5*time.Second)
		err = w.Store.Record(op, m, r)
		cancel()
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				w.Metrics.Errors.Add(1)
				slog.Error("record failed", "monitor", m.ID, "error", err)
			}
		} else {
			// Notify browsers only after the database commit succeeds. A notification
			// is a prompt to refetch the committed snapshot, not the check result itself.
			w.Hub.Publish(m.AccountID)
			slog.Info("check completed", "monitor", m.ID, "success", r.Success, "latency_ms", r.LatencyMS)
		}
		timer.Reset(0)
	}
}
