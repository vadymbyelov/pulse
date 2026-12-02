// Package metrics exposes a small set of Prometheus-compatible process metrics.
// This is operational telemetry, not the durable incident/check history stored
// in PostgreSQL. All counters reset when this Pulse process restarts.
//
// Java comparison: atomic.Uint64 and atomic.Int64 play a role similar to
// AtomicLong; the histogram’s shared sum and bucket array use a mutex instead.
// Counters and histogram fields are sampled separately, so a concurrent scrape
// is not a transactionally consistent snapshot of every metric.
package metrics

import (
	"fmt"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// Metrics groups mutable counters for this process. Atomic fields support
// concurrent increments; mu protects the histogram count, sum, and buckets.
// Started is initialized once and then treated as immutable.
type Metrics struct {
	Checks   atomic.Uint64
	Failures atomic.Uint64
	Errors   atomic.Uint64
	Active   atomic.Int64
	Requests atomic.Uint64
	Started  time.Time
	mu       sync.Mutex
	count    uint64
	sum      float64
	buckets  [8]uint64
}

// Bounds defines cumulative histogram upper bounds in seconds. Configure it
// before serving, if ever; mutating this exported array at runtime is unsafe.
var Bounds = [8]float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 5, 15}

// New initializes one process’s metrics and records its start time.
//
// Returns: a pointer to a Metrics value with zeroed counters and histogram buckets.
//
// Keep one instance per process and share it by pointer. Like Java lock-bearing
// objects, atomic and mutex-bearing Go structs should not be copied after use.
func New() *Metrics { return &Metrics{Started: time.Now()} }

// Observe records the duration and outcome of a completed check attempt.
//
// Parameters:
//   - seconds: elapsed request time expressed in seconds, not milliseconds.
//   - success: whether the checker classified the response as healthy.
//
// Returns: nothing; counters and histogram fields are updated in memory.
//
// Prometheus histogram buckets are cumulative: a 40 ms request contributes
// to every upper bound of at least 0.04 seconds. Failed requests are included
// in this duration histogram too; dashboard successful-response averages are
// computed independently from PostgreSQL.
func (m *Metrics) Observe(seconds float64, success bool) {
	m.Checks.Add(1)
	if !success {
		m.Failures.Add(1)
	}
	// The histogram has its own count so one lock can publish its complete state.
	// Think of count, sum, and buckets as one small transactional Java object:
	// a reader must see all of an observation or none of it.
	m.mu.Lock()
	defer m.mu.Unlock()
	m.count++
	m.sum += seconds
	for i, b := range Bounds {
		if seconds <= b {
			m.buckets[i]++
		}
	}
}

// ServeHTTP writes the current counters, gauges, and duration histogram.
//
// Parameters:
//   - w: HTTP response destination, similar to a servlet response.
//   - r: the scrape request; its body is not used.
//
// Returns: nothing; the response body uses Prometheus’s text exposition format.
//
// This method’s signature makes *Metrics an http.Handler automatically.
// Go interfaces are satisfied by methods, without an implements declaration.
// Authentication belongs to the metrics listener in cmd/pulse, not this encoder.
func (m *Metrics) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Arrays and numbers copy by value in Go. Copying under the mutex gives this
	// scrape an immutable histogram snapshot; slow network writes then cannot
	// hold up checker goroutines trying to record their next observation.
	m.mu.Lock()
	count, sum, buckets := m.count, m.sum, m.buckets
	m.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	fmt.Fprintf(w, "# TYPE pulse_checks_total counter\npulse_checks_total %d\n# TYPE pulse_check_failures_total counter\npulse_check_failures_total %d\n# TYPE pulse_worker_errors_total counter\npulse_worker_errors_total %d\n# TYPE pulse_active_checks gauge\npulse_active_checks %d\n# TYPE pulse_http_requests_total counter\npulse_http_requests_total %d\n# TYPE pulse_uptime_seconds gauge\npulse_uptime_seconds %.0f\n# TYPE go_goroutines gauge\ngo_goroutines %d\n", m.Checks.Load(), m.Failures.Load(), m.Errors.Load(), m.Active.Load(), m.Requests.Load(), time.Since(m.Started).Seconds(), runtime.NumGoroutine())
	// Prometheus expects bucket labels named le (“less than or equal”), plus
	// +Inf, _sum, and _count series. All duration units here are seconds.
	fmt.Fprintln(w, "# TYPE pulse_check_duration_seconds histogram")
	for i, b := range Bounds {
		fmt.Fprintf(w, "pulse_check_duration_seconds_bucket{le=\"%g\"} %d\n", b, buckets[i])
	}
	fmt.Fprintf(w, "pulse_check_duration_seconds_bucket{le=\"+Inf\"} %d\npulse_check_duration_seconds_sum %g\npulse_check_duration_seconds_count %d\n", count, sum, count)
}
