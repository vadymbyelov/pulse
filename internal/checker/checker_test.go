// The checker tests use httptest, Go’s standard-library local HTTP test server.
// Think of it as a tiny embedded test server replacing external dependencies.
// Network tests require permission to listen on loopback; the destination-policy
// test itself is pure and can run without network access.
package checker

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestDestinationValidation rejects unsupported URLs and private/special IPs.
//
// Parameters:
//   - t: Go’s test controller, used for assertions, failure reports, and skipping.
//
// Returns: nothing; all rejected examples are checked with descriptive failures.
//
// The slice literals form a small table-driven test, a common Go alternative
// to a JUnit parameterized-test fixture.
func TestDestinationValidation(t *testing.T) {
	for _, url := range []string{"file:///etc/passwd", "ftp://example.com", "http://user:password@example.com", "https://example.com/#fragment", "http://example.com:65536", "http://"} {
		if Validate(url) == nil {
			t.Errorf("accepted %q", url)
		}
	}
	for _, ip := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "100.64.0.1", "192.168.1.1", "::1", "::ffff:127.0.0.1", "fc00::1", "0.0.0.0", "198.18.0.1", "2001:db8::1", "64:ff9b::7f00:1"} {
		if PublicIP(net.ParseIP(ip)) {
			t.Errorf("accepted private/special IP %s", ip)
		}
	}
	if !PublicIP(net.ParseIP("8.8.8.8")) {
		t.Fatal("rejected public IP")
	}
}

// TestHTTPResultsAndDemoIsolation checks HTTP 200/503 outcomes and the exact
// URL scope of the local demo exception.
//
// Parameters:
//   - t: Go’s test controller, used for assertions, failure reports, and skipping.
//
// Returns: nothing; the temporary server is closed with defer.
//
// The /other request must stay blocked even though /health on the same host
// was explicitly permitted. A host-wide exception would weaken the policy.
func TestHTTPResultsAndDemoIsolation(t *testing.T) {
	var status = 200
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
	defer s.Close()
	c := Checker{DemoURL: s.URL + "/health"}
	r := c.Run(context.Background(), c.DemoURL, time.Second)
	if !r.Success || r.Status != 200 {
		t.Fatalf("healthy check: %+v", r)
	}
	status = 503
	r = c.Run(context.Background(), c.DemoURL, time.Second)
	if r.Success || r.Status != 503 || r.Error != "HTTP 503" {
		t.Fatalf("failed check: %+v", r)
	}
	r = c.Run(context.Background(), s.URL+"/other", time.Second)
	if r.Success || r.Error != "destination is not a public IP address" {
		t.Fatalf("demo exception leaked: %+v", r)
	}
}

// TestCancellation proves that parent cancellation ends an in-flight check.
//
// Parameters:
//   - t: Go’s test controller, used for assertions, failure reports, and skipping.
//
// Returns: nothing; fails if the request does not finish after cancellation.
//
// The entered channel coordinates the test with the HTTP handler, like a
// CountDownLatch. We cancel only after the request actually reaches the server,
// avoiding a timing guess based on sleeping.
func TestCancellation(t *testing.T) {
	entered := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(entered); <-r.Context().Done() }))
	defer s.Close()
	c := Checker{DemoURL: s.URL}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan Result, 1)
	go func() { done <- c.Run(ctx, s.URL, 5*time.Second) }()
	<-entered
	cancel()
	select {
	case r := <-done:
		if r.Success || r.Error != "request timed out or was canceled" {
			t.Fatalf("unexpected result %+v", r)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation did not stop request")
	}
}

// TestTimeout verifies the checker’s own deadline against a nonresponding server.
//
// Parameters:
//   - t: Go’s test controller, used for assertions, failure reports, and skipping.
//
// Returns: nothing; fails unless the result reports cancellation/timeout.
//
// The handler waits for request cancellation. Its result does not depend on
// an external website or a guessed response delay.
func TestTimeout(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer s.Close()
	c := Checker{DemoURL: s.URL}
	r := c.Run(context.Background(), s.URL, 25*time.Millisecond)
	if r.Success || r.Error != "request timed out or was canceled" {
		t.Fatalf("timeout failed: %+v", r)
	}
}

// TestRedirectDoesNotEscapeDemoException ensures a permitted demo cannot
// redirect the probe into a second loopback service.
//
// Parameters:
//   - t: Go’s test controller, used for assertions, failure reports, and skipping.
//
// Returns: nothing; fails if the second server is contacted.
//
// The target’s hit marker makes this stronger than checking the final error
// text alone: the protected destination must never receive the request.
func TestRedirectDoesNotEscapeDemoException(t *testing.T) {
	hit := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 302) }))
	defer source.Close()
	c := Checker{DemoURL: source.URL}
	r := c.Run(context.Background(), source.URL, time.Second)
	if r.Success || hit {
		t.Fatal("followed a loopback redirect")
	}
}
