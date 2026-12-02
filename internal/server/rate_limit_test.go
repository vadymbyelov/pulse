package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pulse/internal/metrics"
)

// TestAuthClientIP checks proxy-chain trust without opening any network sockets.
//
// Parameters:
//   - t: Go's test controller, comparable to the assertion context in JUnit.
//
// Returns: nothing; each named table row proves a different trust-boundary case.
// httptest.NewRequest constructs a request in memory, so the peer/header fields
// here represent what a direct client or a reverse proxy would send to Pulse.
func TestAuthClientIP(t *testing.T) {
	for _, tc := range []struct {
		name, trust, peer string
		forwarded         []string
		want              string
	}{
		{"default ignores spoof", "", "192.0.2.1:1234", []string{"198.51.100.8"}, "192.0.2.1"},
		{"untrusted peer ignores spoof", "127.0.0.1", "192.0.2.1:1234", []string{"198.51.100.8"}, "192.0.2.1"},
		{"trusted proxy identifies client", "127.0.0.1", "127.0.0.1:1234", []string{"192.0.2.1"}, "192.0.2.1"},
		{"spoof before real client ignored", "127.0.0.1", "127.0.0.1:1234", []string{"198.51.100.8, 192.0.2.1"}, "192.0.2.1"},
		{"all configured proxy hops", "127.0.0.1,10.20.0.0/24", "127.0.0.1:1234", []string{"192.0.2.1, 10.20.0.4"}, "192.0.2.1"},
		{"stop at untrusted middle hop", "127.0.0.1,10.20.0.0/24", "127.0.0.1:1234", []string{"198.51.100.8, 192.0.2.1, 10.20.0.4"}, "192.0.2.1"},
		{"repeated header lines", "127.0.0.1,10.20.0.0/24", "127.0.0.1:1234", []string{"192.0.2.1", "10.20.0.4"}, "192.0.2.1"},
		{"IPv6 client", "::1", "[::1]:1234", []string{"2001:db8::8"}, "2001:db8::8"},
		{"mapped IPv4 peer", "127.0.0.1", "[::ffff:127.0.0.1]:1234", []string{"::ffff:192.0.2.1"}, "192.0.2.1"},
		{"mapped IPv4 CIDR", "::ffff:127.0.0.0/104", "127.0.0.1:1234", []string{"192.0.2.1"}, "192.0.2.1"},
		{"missing header uses peer", "127.0.0.1", "127.0.0.1:1234", nil, "127.0.0.1"},
		{"malformed header uses peer", "127.0.0.1", "127.0.0.1:1234", []string{"not-an-ip,192.0.2.1"}, "127.0.0.1"},
		{"empty element uses peer", "127.0.0.1", "127.0.0.1:1234", []string{"192.0.2.1,"}, "127.0.0.1"},
		{"zone identifier rejected", "127.0.0.1", "127.0.0.1:1234", []string{"fe80::1%en0"}, "127.0.0.1"},
		{"too many hops uses peer", "127.0.0.1", "127.0.0.1:1234", []string{strings.Repeat("192.0.2.1,", 64) + "192.0.2.1"}, "127.0.0.1"},
		{"invalid peer shares fallback", "127.0.0.1", "not-a-peer", []string{"192.0.2.1"}, "unknown-peer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{}
			if err := s.SetTrustedProxies(tc.trust); err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodPost, "/api/login", nil)
			r.RemoteAddr = tc.peer
			for _, value := range tc.forwarded {
				r.Header.Add("X-Forwarded-For", value)
			}
			// Alternative headers must not override the single supported trust policy.
			r.Header.Set("X-Real-IP", "203.0.113.99")
			r.Header.Set("Forwarded", "for=203.0.113.99")
			if got := s.authClientIP(r); got != tc.want {
				t.Fatalf("client IP = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestTrustedProxyConfiguration rejects unusable proxy configuration at startup.
//
// Parameters:
//   - t: Go's test controller.
//
// Returns: nothing; also verifies that failed parsing cannot partially replace
// a previously valid allowlist, much like validating a Java value before assignment.
func TestTrustedProxyConfiguration(t *testing.T) {
	s := &Server{}
	if err := s.SetTrustedProxies(" 127.0.0.1, ::1 "); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"localhost", "127.0.0.1:8080", "127.0.0.1,", "10.0.0.0/99", "fe80::1%en0", "::ffff:127.0.0.1/80"} {
		if err := s.SetTrustedProxies(value); err == nil {
			t.Errorf("accepted invalid trusted proxies %q", value)
		}
		if len(s.trustedProxies) != 2 {
			t.Fatal("invalid configuration changed the prior allowlist")
		}
	}
	if err := s.SetTrustedProxies(" "); err != nil || len(s.trustedProxies) != 0 {
		t.Fatalf("empty configuration should disable proxy trust: %v", err)
	}
}

// TestProxyAuthBudgets proves the original shared-proxy lockout is fixed.
//
// Parameters:
//   - t: Go's test controller.
//
// Returns: nothing; a second visitor remains able to reach input validation after
// the first visitor exhausts the login budget. Malformed JSON intentionally stops
// before database access, so this regression test needs no PostgreSQL instance.
func TestProxyAuthBudgets(t *testing.T) {
	s := &Server{BaseURL: "https://pulse.example", Metrics: metrics.New()}
	if err := s.SetTrustedProxies("127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	// request models the same reverse proxy forwarding different visitors. The
	// prefix is attacker-controlled text; the proxy appends the observed client IP.
	request := func(path, client, prefix string) int {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{"))
		r.RemoteAddr = "127.0.0.1:40000"
		r.Header.Set("Origin", s.BaseURL)
		r.Header.Set("X-Pulse-Request", "1")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Forwarded-For", prefix+client)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for i := 0; i < 30; i++ {
		if got := request("/api/login", "192.0.2.1", ""); got != http.StatusBadRequest {
			t.Fatalf("attempt %d returned %d, want input validation", i+1, got)
		}
	}
	if got := request("/api/login", "192.0.2.1", "198.51.100.9, "); got != http.StatusTooManyRequests {
		t.Fatalf("spoofed prefix bypassed exhausted budget: %d", got)
	}
	if got := request("/api/register", "192.0.2.1", ""); got != http.StatusTooManyRequests {
		t.Fatalf("signup bypassed the same client's exhausted budget: %d", got)
	}
	if got := request("/api/login", "192.0.2.2", ""); got != http.StatusBadRequest {
		t.Fatalf("a different proxied client was locked out: %d", got)
	}
}

// TestAuthBudgetConcurrencyAndExpiry verifies the shared map remains synchronized.
//
// Parameters:
//   - t: Go's test controller.
//
// Returns: nothing; exactly thirty concurrent calls may pass, and an expired
// bucket regains its budget. WaitGroup acts like a Java task join/countdown latch,
// while atomic.Int32 collects successful admissions without introducing a race.
func TestAuthBudgetConcurrencyAndExpiry(t *testing.T) {
	s := &Server{}
	r := httptest.NewRequest(http.MethodPost, "/api/login", nil)
	r.RemoteAddr = "192.0.2.1:1234"
	var admitted atomic.Int32
	var done sync.WaitGroup
	for i := 0; i < 64; i++ {
		done.Add(1)
		go func() {
			defer done.Done()
			if s.authAllowed(r) {
				admitted.Add(1)
			}
		}()
	}
	done.Wait()
	if got := admitted.Load(); got != 30 {
		t.Fatalf("concurrent admissions = %d, want 30", got)
	}
	// All concurrent requests have joined; advancing the stored deadline avoids
	// an arbitrary sleep and tests the actual expiration branch immediately.
	s.attempts["192.0.2.1"] = attempt{count: 30, until: time.Now().Add(-time.Second)}
	if !s.authAllowed(r) {
		t.Fatal("expired bucket still denied the client")
	}
}
