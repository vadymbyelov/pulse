// Package server_test exercises the application through its public package API.
// The _test suffix makes this an external test package, similar to a Java test
// that imports production classes instead of accessing package-private helpers.
//
// This suite needs a dedicated PostgreSQL pulse_test database and loopback sockets.
// It performs real HTTP requests, session-cookie handling, worker execution, and
// SQL writes. No mocked repository can prove those integration boundaries.
package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pulse/internal/auth"
	"pulse/internal/checker"
	"pulse/internal/events"
	"pulse/internal/metrics"
	"pulse/internal/server"
	"pulse/internal/store"
	"pulse/internal/testdb"
	"pulse/internal/worker"
)

// TestEndToEnd runs the account-to-monitor-to-incident recovery journey.
//
// Parameters:
//   - t: Go’s test controller, used for assertions, failure reports, and skipping.
//
// Returns: nothing; skips when PULSE_TEST_DATABASE_URL is absent and fails on violated contracts.
//
// It verifies auth, tenant isolation, publication/redaction, server-sent events,
// repeated-failure deduplication, recovery, chart/history data, and deletion.
// A test database name guard prevents running mutations against the live database.
// Accounts use random emails and deferred deletes; the deferred worker join runs
// first so background checks stop before their fixture data is removed.
func TestEndToEnd(t *testing.T) {
	dsn := os.Getenv("PULSE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("run make db-test && make integration to exercise PostgreSQL")
	}
	if err := testdb.Validate(dsn); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	s, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Pool.Close()
	if err = s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.Migrate(ctx); err != nil {
		t.Fatalf("migrations not idempotent: %v", err)
	}
	var failing atomic.Bool
	sampleRoutes := http.NewServeMux()
	sampleRoutes.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		if failing.Load() {
			w.WriteHeader(503)
		} else {
			w.WriteHeader(200)
		}
	})
	for _, action := range []string{"fail", "recover"} {
		sampleRoutes.HandleFunc("POST /"+action, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Pulse-Demo") != "1" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			failing.Store(action == "fail")
		})
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("the demo service requires an IPv4 loopback listener: %v", err)
	}
	sample := &httptest.Server{Listener: listener, Config: &http.Server{Handler: sampleRoutes}}
	sample.Start()
	defer sample.Close()
	demoURL := sample.URL + "/health"
	h := events.New()
	m := metrics.New()
	app := server.New(s, h, m, "http://127.0.0.1", demoURL)
	app.DemoControls = true
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	app.BaseURL = srv.URL
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	otherJar, _ := cookiejar.New(nil)
	other := &http.Client{Jar: otherJar, Timeout: 5 * time.Second}
	// request is a reusable JSON client helper: c carries one user’s cookie jar,
	// method/path choose the endpoint, body is serialized input, and want is the
	// expected status. It returns decoded JSON or fails the owning test. t.Helper
	// points failures at the calling assertion, much like a good JUnit helper.
	request := func(c *http.Client, method, path string, body any, want int) map[string]any {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequestWithContext(ctx, method, srv.URL+path, bytes.NewReader(b))
		req.Header.Set("X-Pulse-Request", "1")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", srv.URL)
		resp, e := c.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		var data map[string]any
		json.NewDecoder(resp.Body).Decode(&data)
		if resp.StatusCode != want {
			t.Fatalf("%s %s: status=%d want=%d body=%v", method, path, resp.StatusCode, want, data)
		}
		return data
	}
	email := auth.Token()[:12] + "@test.example"
	a := request(client, "POST", "/api/register", map[string]string{"email": email, "name": "Integration workspace", "password": "integration-password-123"}, 200)
	id := a["id"].(string)
	defer s.Pool.Exec(context.Background(), "DELETE FROM accounts WHERE id=$1", id)
	b := request(other, "POST", "/api/register", map[string]string{"email": auth.Token()[:12] + "@test.example", "name": "Other workspace", "password": "integration-password-123"}, 200)
	defer s.Pool.Exec(context.Background(), "DELETE FROM accounts WHERE id=$1", b["id"])
	request(&http.Client{}, "GET", "/api/dashboard", nil, 401)
	request(&http.Client{}, "POST", "/api/demo/fail", map[string]any{}, 401)
	request(client, "POST", "/api/demo/unknown", map[string]any{}, 404)
	if request(client, "GET", "/api/dashboard", nil, 200)["demo_controls"] != true {
		t.Fatal("private dashboard did not advertise demo controls")
	}
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/api/logout", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatal("missing CSRF header accepted")
	}
	req, _ = http.NewRequestWithContext(ctx, "POST", srv.URL+"/api/logout", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Pulse-Request", "1")
	req.Header.Set("Origin", "https://evil.example")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatal("cross-origin mutation accepted")
	}
	request(client, "POST", "/api/monitors", map[string]any{"name": "bad", "url": "file:///etc/passwd", "interval": 30, "timeout": 5}, 400)
	monitor := request(client, "POST", "/api/monitors", map[string]any{"name": "Demo API", "url": demoURL, "interval": 5, "timeout": 5, "public": true}, 201)
	mid := monitor["id"].(string)
	private := request(client, "POST", "/api/monitors", map[string]any{"name": "Private service", "url": demoURL, "interval": 5, "timeout": 5, "public": false}, 201)
	privatePath := "/api/monitors/" + private["id"].(string)
	// Independent controls send independent fields. Publishing must not resume
	// a paused service, and pausing must not change its visibility. Exercise the
	// real JSON decoder and SQL update together, like an HTTP/JDBC integration test.
	request(client, "PATCH", privatePath, map[string]bool{"public": true}, 200)
	request(client, "PATCH", privatePath, map[string]bool{"paused": true}, 200)
	privateDetail := request(client, "GET", privatePath, nil, 200)["monitor"].(map[string]any)
	if privateDetail["paused"] != true || privateDetail["public"] != true {
		t.Fatal("pausing changed an omitted visibility flag")
	}
	request(client, "PATCH", privatePath, map[string]bool{"public": false}, 200)
	privateDetail = request(client, "GET", privatePath, nil, 200)["monitor"].(map[string]any)
	if privateDetail["paused"] != true || privateDetail["public"] != false {
		t.Fatal("visibility edit changed an omitted pause flag")
	}
	for _, method := range []string{"GET", "PATCH", "DELETE"} {
		request(other, method, "/api/monitors/"+mid, map[string]bool{"paused": true, "public": true}, 404)
	}
	slug := a["slug"].(string)
	request(&http.Client{}, "GET", "/api/public/"+slug, nil, 404)
	request(client, "PATCH", "/api/status", map[string]bool{"published": true}, 200)
	public := request(&http.Client{}, "GET", "/api/public/"+slug, nil, 200)
	if public["demo_controls"] != false {
		t.Fatal("public snapshot advertised demo controls")
	}
	raw, _ := json.Marshal(public)
	if strings.Contains(string(raw), email) || strings.Contains(string(raw), sample.URL) || strings.Contains(string(raw), "Private service") || strings.Contains(string(raw), "password") {
		t.Fatalf("private information leaked: %s", raw)
	}
	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()
	streamReq, _ := http.NewRequestWithContext(streamCtx, "GET", srv.URL+"/api/public/"+slug+"/events", nil)
	stream, err := http.DefaultClient.Do(streamReq)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	eventLines := make(chan string, 100)
	// Read server-sent event lines concurrently so the main test can keep sending
	// actions while this response is open. The buffered channel forwards event
	// headers; context cancellation stops the forwarding goroutine.
	go func() {
		defer close(eventLines)
		scanner := bufio.NewScanner(stream.Body)
		for scanner.Scan() {
			if strings.HasPrefix(scanner.Text(), "event:") {
				select {
				case eventLines <- scanner.Text():
				case <-streamCtx.Done():
					return
				}
			}
		}
	}()
	// awaitEvent consumes stream notifications until the requested event arrives,
	// failing if the connection closes or the waiting interval expires. It returns
	// only after the event is observed; it does not manufacture an event locally.
	awaitEvent := func(want string) {
		t.Helper()
		for {
			select {
			case line, ok := <-eventLines:
				if !ok {
					t.Fatal("stream closed")
				}
				if line == "event: "+want {
					return
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("missing SSE %s", want)
			}
		}
	}
	awaitEvent("update")
	workerCtx, stopWorker := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&worker.Worker{Store: s, Checker: &checker.Checker{DemoURL: demoURL}, Hub: h, Metrics: m}).Run(workerCtx, 4)
	}()
	defer func() { stopWorker(); <-done }()
	// awaitState polls committed PostgreSQL state until it matches want. The ticker
	// is a condition-check interval, not a fixed sleep pretending the worker finished.
	// The parent context provides the overall test deadline.
	awaitState := func(want string) {
		t.Helper()
		ticker := time.NewTicker(30 * time.Millisecond)
		defer ticker.Stop()
		for {
			current, e := s.Monitor(ctx, mid, id)
			if e != nil {
				t.Fatal(e)
			}
			if current.State == want {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("monitor never reached %s", want)
			case <-ticker.C:
			}
		}
	}
	// trigger moves this test monitor’s due time forward so the next worker poll
	// can check it immediately. It changes no observed result or incident directly.
	trigger := func() {
		t.Helper()
		if _, e := s.Pool.Exec(ctx, "UPDATE monitors SET next_check_at=now() WHERE id=$1", mid); e != nil {
			t.Fatal(e)
		}
	}
	awaitState("up")
	awaitEvent("update")
	request(client, "POST", "/api/demo/fail", map[string]any{}, 200)
	trigger()
	awaitState("down")
	awaitEvent("update")
	incidents, err := s.Incidents(ctx, id, false)
	if err != nil || len(incidents) != 1 || incidents[0].Resolved != nil {
		t.Fatalf("incident not opened: %+v %v", incidents, err)
	}
	// Force a second failure and wait for a new recorded check; no duplicate incident.
	before, _ := s.Checks(ctx, mid)
	trigger()
	ticker := time.NewTicker(30 * time.Millisecond)
	for {
		after, _ := s.Checks(ctx, mid)
		if len(after) > len(before) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("no repeated check")
		case <-ticker.C:
		}
	}
	ticker.Stop()
	incidents, _ = s.Incidents(ctx, id, false)
	if len(incidents) != 1 {
		t.Fatal("duplicate incident")
	}
	public = request(&http.Client{}, "GET", "/api/public/"+slug, nil, 200)
	if public["monitors"].([]any)[0].(map[string]any)["state"] != "down" {
		t.Fatal("public status did not change")
	}
	request(client, "POST", "/api/demo/recover", map[string]any{}, 200)
	trigger()
	awaitState("up")
	incidents, _ = s.Incidents(ctx, id, false)
	if len(incidents) != 1 || incidents[0].Resolved == nil {
		t.Fatal("recovery not recorded")
	}
	detail := request(client, "GET", "/api/monitors/"+mid, nil, 200)
	if len(detail["chart"].([]any)) == 0 || len(detail["checks"].([]any)) < 4 {
		t.Fatal("chart/history missing")
	}
	public = request(&http.Client{}, "GET", "/api/public/"+slug, nil, 200)
	if public["monitors"].([]any)[0].(map[string]any)["state"] != "up" {
		t.Fatal("public recovery missing")
	}
	request(client, "PATCH", "/api/status", map[string]bool{"published": false}, 200)
	awaitEvent("revoked")
	request(&http.Client{}, "GET", "/api/public/"+slug, nil, 404)
	request(client, "POST", "/api/logout", map[string]any{}, 200)
	request(client, "GET", "/api/dashboard", nil, 401)
	request(client, "POST", "/api/login", map[string]string{"email": email, "password": "wrong-password"}, 401)
	request(client, "POST", "/api/login", map[string]string{"email": email, "password": "integration-password-123"}, 200)
	request(client, "DELETE", "/api/monitors/"+mid, nil, 200)
	request(client, "GET", "/api/monitors/"+mid, nil, 404)
	if m.Checks.Load() < 4 || m.Failures.Load() < 2 {
		t.Fatal("monitoring metrics incomplete")
	}
	t.Log(fmt.Sprintf("Verified %d checks, outage/recovery, SSE, auth, isolation, chart data, publication, and deletion", m.Checks.Load()))
}
