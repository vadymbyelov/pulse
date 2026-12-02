package server

import (
	"context"
	"log/slog"
	"net/http"
	"net/netip"
	"time"
)

const observabilityPath = "/api/demo/observability"
const observabilityTimeout = 2 * time.Minute

func (s *Server) observabilityAvailable(r *http.Request) bool {
	if !s.DemoControls || s.ObservabilityCommand == nil || s.GrafanaURL == "" {
		return false
	}
	peer, peerErr := netip.ParseAddrPort(r.RemoteAddr)
	client, clientErr := netip.ParseAddr(s.authClientIP(r))
	return peerErr == nil && peer.Addr().Unmap().IsLoopback() && clientErr == nil && client.Unmap().IsLoopback()
}

func (s *Server) controlObservability(w http.ResponseWriter, r *http.Request) {
	if !s.observabilityAvailable(r) {
		fail(w, http.StatusNotFound, "local observability controls are unavailable")
		return
	}
	var input struct {
		Action string `json:"action"`
	}
	if !decode(w, r, &input) {
		return
	}
	var command string
	switch input.Action {
	case "start":
		command = "up"
	case "stop":
		command = "down"
	default:
		fail(w, http.StatusBadRequest, "choose start or stop")
		return
	}
	if !s.observabilityMu.TryLock() {
		fail(w, http.StatusConflict, "an observability command is already running")
		return
	}
	defer s.observabilityMu.Unlock()
	// An initial image pull may take longer than the ordinary HTTP write deadline.
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(observabilityTimeout + 5*time.Second))
	if err := s.ObservabilityCommand(r.Context(), command); err != nil {
		slog.Warn("local observability command failed", "action", input.Action, "error", err)
		if r.Context().Err() == context.DeadlineExceeded {
			fail(w, http.StatusGatewayTimeout, "the observability command timed out")
			return
		}
		fail(w, http.StatusServiceUnavailable, "could not "+input.Action+" Grafana and Prometheus. Run python3 -B scripts/observability.py "+command+" in Terminal for details.")
		return
	}
	respond(w, http.StatusOK, map[string]string{"action": input.Action})
}
