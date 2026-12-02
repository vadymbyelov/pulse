package metrics

import (
	"bytes"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// histogramGate pauses a scrape after its histogram snapshot was captured.
// The channels act like Java CountDownLatches; no network socket is needed.
type histogramGate struct {
	*httptest.ResponseRecorder
	entered chan struct{}
	release chan struct{}
}

// Write implements the response writer's controlled histogram pause.
//
// Parameters:
//   - p: the next encoded response chunk.
//
// Returns: the bytes accepted by the in-memory recorder and its write error.
func (w *histogramGate) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("# TYPE pulse_check_duration_seconds histogram")) {
		close(w.entered)
		<-w.release
	}
	return w.ResponseRecorder.Write(p)
}

// TestHistogramSnapshotDuringObservation verifies coherent, nonblocking scrapes.
//
// Parameters:
//   - t: the test controller used for assertions and deadlines.
//
// Returns: nothing; fails if a slow writer blocks observations or mixes snapshots.
//
// A scrape paused before its histogram output must retain the old snapshot.
// A later scrape must include every part of the new 1 ms observation together.
func TestHistogramSnapshotDuringObservation(t *testing.T) {
	m := New()
	w := &histogramGate{httptest.NewRecorder(), make(chan struct{}), make(chan struct{})}
	served := make(chan struct{})
	go func() {
		m.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		close(served)
	}()
	<-w.entered
	observed := make(chan struct{})
	go func() { m.Observe(0.001, true); close(observed) }()
	select {
	case <-observed:
	case <-time.After(time.Second):
		close(w.release)
		<-served
		<-observed
		t.Fatal("a paused scrape blocked recording another observation")
	}
	close(w.release)
	<-served
	for _, line := range []string{
		"pulse_check_duration_seconds_bucket{le=\"0.01\"} 0\n",
		"pulse_check_duration_seconds_bucket{le=\"+Inf\"} 0\n",
		"pulse_check_duration_seconds_sum 0\n",
		"pulse_check_duration_seconds_count 0\n",
	} {
		if !strings.Contains(w.Body.String(), line) {
			t.Errorf("old snapshot missing %q: %s", line, w.Body.String())
		}
	}
	next := httptest.NewRecorder()
	m.ServeHTTP(next, httptest.NewRequest("GET", "/metrics", nil))
	for _, line := range []string{
		"pulse_check_duration_seconds_bucket{le=\"0.01\"} 1\n",
		"pulse_check_duration_seconds_bucket{le=\"15\"} 1\n",
		"pulse_check_duration_seconds_bucket{le=\"+Inf\"} 1\n",
		"pulse_check_duration_seconds_sum 0.001\n",
		"pulse_check_duration_seconds_count 1\n",
	} {
		if !strings.Contains(next.Body.String(), line) {
			t.Errorf("new snapshot missing %q: %s", line, next.Body.String())
		}
	}
}
