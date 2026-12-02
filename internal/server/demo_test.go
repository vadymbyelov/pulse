package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"pulse/internal/metrics"
)

// TestDemoCommandsRequireLocalModeAndLogin exercises the real router and
// mutation guards without opening a socket or contacting PostgreSQL.
func TestDemoCommandsRequireLocalModeAndLogin(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		header  string
		origin  string
		want    int
	}{
		{"disabled", false, "1", "", http.StatusNotFound},
		{"signed out", true, "1", "", http.StatusUnauthorized},
		{"missing command header", true, "", "", http.StatusForbidden},
		{"cross-origin", true, "1", "http://other.example", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{Metrics: metrics.New(), DemoControls: tc.enabled, BaseURL: "http://127.0.0.1:8080"}
			req := httptest.NewRequest(http.MethodPost, "/api/demo/fail", nil)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Pulse-Request", tc.header)
			req.Header.Set("Origin", tc.origin)
			res := httptest.NewRecorder()
			s.Handler().ServeHTTP(res, req)
			if res.Code != tc.want {
				t.Fatalf("status = %d; want %d", res.Code, tc.want)
			}
		})
	}
}
