package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"pulse/internal/metrics"
	"pulse/internal/server"
)

// TestWorkspaceHandlerWiresDemoRoute checks startup's actual router wiring.
// A local command reaches the sign-in guard. Other configs have no demo route.
func TestWorkspaceHandlerWiresDemoRoute(t *testing.T) {
	const demoURL = "http://127.0.0.1:9091/health"
	for _, tc := range []struct {
		name, ip, origin, demo string
		want                   int
	}{
		{"local", "127.0.0.1", "127.0.0.1", demoURL, http.StatusUnauthorized},
		{"wildcard listener", "0.0.0.0", "localhost", demoURL, http.StatusNotFound},
		{"nonlocal origin", "127.0.0.1", "example.com", demoURL, http.StatusNotFound},
		{"no sample configured", "127.0.0.1", "localhost", "", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &server.Server{Metrics: metrics.New(), DemoURL: tc.demo}
			handler := workspaceHandler(app, net.ParseIP(tc.ip), tc.origin)
			req := httptest.NewRequest(http.MethodPost, "/api/demo/fail", nil)
			req.Header.Set("X-Pulse-Request", "1")
			req.Header.Set("Content-Type", "application/json")
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			if res.Code != tc.want || app.DemoControls != (tc.want == http.StatusUnauthorized) {
				t.Fatalf("demo_controls=%v, status=%d; want status=%d with matching demo controls", app.DemoControls, res.Code, tc.want)
			}
		})
	}
}
