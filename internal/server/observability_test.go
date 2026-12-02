package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"pulse/internal/metrics"
)

func TestObservabilityControl(t *testing.T) {
	for _, tc := range []struct {
		name, peer, action, command string
		busy                        bool
		want                        int
	}{
		{"start", "127.0.0.1:1234", "start", "up", false, http.StatusOK},
		{"stop", "[::1]:1234", "stop", "down", false, http.StatusOK},
		{"invalid action", "127.0.0.1:1234", "setup", "", false, http.StatusBadRequest},
		{"remote peer", "192.0.2.1:1234", "start", "", false, http.StatusNotFound},
		{"busy", "127.0.0.1:1234", "stop", "", true, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var command string
			s := &Server{DemoControls: true, GrafanaURL: "http://127.0.0.1:3000/d/pulse-incidents/pulse-incidents", ObservabilityCommand: func(_ context.Context, action string) error {
				command = action
				return nil
			}}
			if tc.busy {
				s.observabilityMu.Lock()
				defer s.observabilityMu.Unlock()
			}
			req := httptest.NewRequest(http.MethodPost, observabilityPath, strings.NewReader(`{"action":"`+tc.action+`"}`))
			req.RemoteAddr = tc.peer
			res := httptest.NewRecorder()
			s.controlObservability(res, req)
			if res.Code != tc.want || command != tc.command {
				t.Fatalf("status %d, command %q, want %d and %q", res.Code, command, tc.want, tc.command)
			}
		})
	}
}

func TestObservabilityRouteRequiresLocalDemoAndSignIn(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		s := &Server{Metrics: metrics.New(), DemoControls: enabled, GrafanaURL: "http://127.0.0.1:3000", ObservabilityCommand: func(context.Context, string) error {
			t.Fatal("an unauthenticated request ran a command")
			return nil
		}}
		req := httptest.NewRequest(http.MethodPost, observabilityPath, strings.NewReader(`{"action":"start"}`))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("X-Pulse-Request", "1")
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		s.Handler().ServeHTTP(res, req)
		want := http.StatusNotFound
		if enabled {
			want = http.StatusUnauthorized
		}
		if res.Code != want {
			t.Fatalf("demo enabled=%t: got status %d, want %d", enabled, res.Code, want)
		}
	}
}
