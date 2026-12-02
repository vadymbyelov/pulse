package server

import (
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// demoClient sends commands straight to the local sample service. A dedicated
// transport ignores environment proxies, and redirects cannot change the target.
// Like a shared Java HTTP client, this instance can serve concurrent requests.
var demoClient = &http.Client{
	Transport: &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
	Timeout: 3 * time.Second,
}

// ValidDemoURL reports whether raw identifies the local sample health endpoint,
// including its explicit port. Startup and the command handler share this rule.
func ValidDemoURL(raw string) bool {
	target, err := url.Parse(raw)
	if err != nil {
		return false
	}
	port, err := strconv.ParseUint(target.Port(), 10, 16)
	return err == nil && port > 0 && target.Scheme == "http" && target.Hostname() == "127.0.0.1" &&
		target.EscapedPath() == "/health" && target.User == nil && target.RawQuery == "" && !target.ForceQuery && target.Fragment == ""
}

// controlDemo forwards a signed-in user's fail or recover command to the
// configured sample service. It writes a JSON acknowledgment on success or a
// JSON error if the command cannot be delivered. The request supplies only the
// action, never a target URL. Scheduled probes still own incident recording.
func (s *Server) controlDemo(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	if action != "fail" && action != "recover" {
		fail(w, http.StatusNotFound, "unknown demo action")
		return
	}
	if !ValidDemoURL(s.DemoURL) {
		fail(w, http.StatusNotFound, "local demo controls are unavailable")
		return
	}
	target, _ := url.Parse(s.DemoURL) // The shared validator has already parsed this value.
	target.Path = "/" + action
	target.RawPath = ""
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target.String(), nil)
	if err != nil {
		fail(w, http.StatusServiceUnavailable, "could not send the demo command")
		return
	}
	req.Header.Set("X-Pulse-Demo", "1")
	resp, err := demoClient.Do(req)
	if err != nil {
		fail(w, http.StatusServiceUnavailable, "could not reach the demo service. Run make demo in another terminal.")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fail(w, http.StatusBadGateway, "the demo service did not accept the command")
		return
	}
	respond(w, http.StatusOK, map[string]string{"action": action})
}
