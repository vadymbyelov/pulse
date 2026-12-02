// Package server is Pulse’s HTTP controller, authentication, and live-update layer.
// A Java reader can think of Server as a manually wired controller/service object,
// Handler as route/filter configuration, and each small method as an endpoint.
// Persistence and actual network probing belong to other packages.
//
// Go’s net/http starts concurrent handlers. Shared mutable maps need locks;
// request-local input structs do not. All private endpoints pass through protect,
// which puts the authenticated account in the request context. Public endpoints
// use separate, explicitly redacted reads and publication checks.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/mail"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"pulse/internal/auth"
	"pulse/internal/checker"
	"pulse/internal/events"
	"pulse/internal/metrics"
	"pulse/internal/store"
	"pulse/web"
)

// Server holds application dependencies and HTTP configuration. The auth and
// observability locks protect their respective operations across requests.
// Configure BaseURL, DemoURL, Secure, and trusted proxies before serving requests.
type Server struct {
	Store                *store.Store
	Hub                  *events.Hub
	Metrics              *metrics.Metrics
	BaseURL              string
	DemoURL              string
	DemoControls         bool // Enabled by main only for the local development listener and origin.
	GrafanaURL           string
	ObservabilityCommand func(context.Context, string) error
	Secure               bool
	mu                   sync.Mutex
	observabilityMu      sync.Mutex
	attempts             map[string]attempt
	trustedProxies       []netip.Prefix
	dummyHash            string
}

// A distinct, unexported key type prevents accidental collisions with context
// values stored by another package; a plain string such as "user" would not.
type contextKey int

// accountKey identifies the authenticated Account inserted by protect.
const accountKey contextKey = 0

// New constructs the HTTP layer from already-initialized dependencies.
//
// Parameters:
//   - s: shared PostgreSQL store.
//   - h: shared account-notification hub.
//   - m: shared process metrics.
//   - base: externally visible HTTP(S) origin used for origin checks and cookie security.
//   - demo: exact permitted demo URL, or an empty string to disable that exception.
//
// Returns: a configured Server; listeners are opened later by cmd/pulse.
//
// The dummy password hash lets unknown-email logins perform password
// derivation too, reducing the obvious timing difference from known accounts.
// Treat configuration fields as immutable once requests begin.
func New(s *store.Store, h *events.Hub, m *metrics.Metrics, base, demo string) *Server {
	dummy, _ := auth.Password(auth.Token())
	return &Server{Store: s, Hub: h, Metrics: m, BaseURL: base, DemoURL: demo, Secure: strings.HasPrefix(base, "https://"), attempts: make(map[string]attempt), dummyHash: dummy}
}

// Handler assembles routes and wraps them in common request safeguards.
//
// Returns: an http.Handler suitable for http.Server or httptest.NewServer.
//
// ServeMux is the standard-library router, analogous to controller routing.
// The outer HandlerFunc acts like a servlet filter: it adds security headers,
// checks mutation requests, and applies ordinary request deadlines before
// delegating. Server-sent event streams deliberately outlive the normal
// ten-second deadline.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// Liveness says the process can answer HTTP. Readiness additionally checks
	// PostgreSQL, so an orchestrator can distinguish “running” from “usable.”
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { respond(w, 200, map[string]string{"status": "alive"}) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if s.Store.Pool.Ping(ctx) != nil {
			fail(w, 503, "database unavailable")
			return
		}
		respond(w, 200, map[string]string{"status": "ready"})
	})
	mux.HandleFunc("POST /api/register", s.register)
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.protect(s.logout))
	mux.HandleFunc("GET /api/dashboard", s.protect(s.dashboard))
	if s.DemoControls {
		mux.HandleFunc("POST /api/demo/{action}", s.protect(s.controlDemo))
		if s.ObservabilityCommand != nil {
			mux.HandleFunc("POST "+observabilityPath, s.protect(s.controlObservability))
		}
	}
	mux.HandleFunc("POST /api/monitors", s.protect(s.createMonitor))
	mux.HandleFunc("PATCH /api/monitors/{id}", s.protect(s.changeMonitor))
	mux.HandleFunc("DELETE /api/monitors/{id}", s.protect(s.deleteMonitor))
	mux.HandleFunc("GET /api/monitors/{id}", s.protect(s.detail))
	mux.HandleFunc("PATCH /api/status", s.protect(s.publish))
	mux.HandleFunc("GET /api/events", s.protect(s.events))
	mux.HandleFunc("GET /api/public/{slug}", s.public)
	mux.HandleFunc("GET /api/public/{slug}/events", s.publicEvents)
	mux.HandleFunc("GET /{$}", s.page)
	mux.HandleFunc("GET /status/{slug}", s.page)
	mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServer(http.FS(web.Files))))
	// Converting this function to http.HandlerFunc gives it a ServeHTTP method.
	// That adapter lets an ordinary function satisfy the http.Handler interface.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Metrics.Requests.Add(1)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("Cache-Control", "no-store")
		// Mutations require an application-specific header and reject cross-site
		// origins. An ordinary cross-site HTML form cannot attach this custom header;
		// there is deliberately no permissive CORS response granting another site access.
		if r.Method != "GET" && r.Method != "HEAD" {
			if r.Header.Get("X-Pulse-Request") != "1" || r.Header.Get("Sec-Fetch-Site") == "cross-site" || (r.Header.Get("Origin") != "" && r.Header.Get("Origin") != s.BaseURL) {
				fail(w, 403, "request origin rejected")
				return
			}
			if r.Method != "DELETE" {
				media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
				if media != "application/json" {
					fail(w, 415, "send application/json")
					return
				}
			}
		}
		// Normal requests get a bounded lifetime. Server-sent events use per-write
		// deadlines and cancellation handling, so this overall deadline must not
		// end the stream.
		if !strings.HasSuffix(r.URL.Path, "/events") {
			timeout := 10 * time.Second
			if r.Method == http.MethodPost && r.URL.Path == observabilityPath && s.observabilityAvailable(r) {
				timeout = observabilityTimeout
			}
			ctx, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()
			r = r.WithContext(ctx)
		}
		mux.ServeHTTP(w, r)
	})
}

// respond serializes one value as a JSON HTTP response.
//
// Parameters:
//   - w: response destination.
//   - status: HTTP status code to commit before writing the body.
//   - v: any JSON-serializable Go value; any is Go’s alias for interface{}.
//
// Returns: nothing; headers, status, and body are written directly.
//
// Go’s JSON encoder respects struct tags and excludes unexported fields.
// Once the status/body is committed, an encoding or socket error cannot be
// replaced with a fresh HTTP error response; this helper does not retry writes.
func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// fail sends the consistent JSON error envelope expected by the browser.
//
// Parameters:
//   - w: response destination.
//   - status: HTTP failure code.
//   - message: safe, user-facing description without credentials or SQL details.
//
// Returns: nothing; the body contains an error string.
//
// This is a response helper, not exception throwing. Callers must return
// after fail when no further handler work should run.
func fail(w http.ResponseWriter, status int, message string) {
	respond(w, status, map[string]string{"error": message})
}

// decode reads exactly one small JSON object into a caller-owned value.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//   - v: pointer to the input struct that the decoder should populate.
//
// Returns: true on success; false after writing a 400 response for invalid input.
//
// Passing &input is like giving a deserializer a mutable destination.
// Unknown keys are rejected to catch client mistakes. The extra Decode must
// return EOF; otherwise trailing objects or garbage would be silently accepted.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		fail(w, 400, "invalid request body")
		return false
	}
	if d.Decode(new(any)) != io.EOF {
		fail(w, 400, "send one JSON object")
		return false
	}
	return true
}

// dbError translates persistence failures into safe HTTP responses.
//
// Parameters:
//   - w: response destination.
//   - err: database error returned by the store.
//
// Returns: nothing; sends 404 for absent/invalid IDs and 500 for other failures.
//
// errors.Is checks wrapped sentinel errors; errors.As finds a wrapped typed
// PostgreSQL error, similar to inspecting an exception cause. Detailed errors
// are logged server-side rather than returned to a public caller.
func (s *Server) dbError(w http.ResponseWriter, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		fail(w, 404, "not found")
		return
	}
	// errors.As needs the address of this pointer variable so it can assign the
	// matching concrete error found inside a wrapping chain.
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "22P02" {
		fail(w, 404, "not found")
		return
	}
	slog.Error("database operation failed", "error", err)
	fail(w, 500, "could not complete the request")
}

// account retrieves the identity inserted by the authentication wrapper.
//
// Parameters:
//   - r: request that has already passed protect.
//
// Returns: the authenticated Account stored in its context.
//
// The .(store.Account) type assertion resembles a Java cast. Calling this
// without protect is a programming error and will panic. The private key type
// avoids collisions with unrelated context values.
func account(r *http.Request) store.Account { return r.Context().Value(accountKey).(store.Account) }

// protect wraps a handler with server-side session authentication.
//
// Parameters:
//   - next: handler to call only after its session resolves to an account.
//
// Returns: a handler closure that returns 401 on missing/expired sessions.
//
// Go functions are values, like Java functional-interface instances. The
// closure captures next and s. WithContext returns a shallow request copy;
// it does not mutate the original request’s context in place.
func (s *Server) protect(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("pulse_session")
		if err != nil {
			fail(w, 401, "sign in to continue")
			return
		}
		// Authorization must finish promptly even for a server-sent event stream,
		// whose overall lifetime intentionally has no deadline. Bound this database
		// lookup separately, then keep the original request context for streaming.
		// Canceling this child releases its timer without canceling the browser.
		authCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		a, err := s.Store.BySession(authCtx, cookie.Value)
		cancel()
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				fail(w, 401, "your session has expired")
			} else {
				s.dbError(w, err)
			}
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), accountKey, a)))
	}
}

// signIn creates a server-side session and issues its browser cookie.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//   - a: account whose credentials have just been accepted.
//
// Returns: nothing; sends the account as JSON, or an error if session insertion fails.
//
// HttpOnly hides the token from JavaScript. Secure follows the configured
// HTTPS origin; SameSite=Lax adds a browser cookie restriction. Only a token
// digest is persisted, and the response’s PasswordHash field is JSON-excluded.
func (s *Server) signIn(w http.ResponseWriter, r *http.Request, a store.Account) {
	token := auth.Token()
	if err := s.Store.Session(r.Context(), a.ID, token); err != nil {
		s.dbError(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "pulse_session", Value: token, Path: "/", MaxAge: 7 * 24 * 3600, HttpOnly: true, Secure: s.Secure, SameSite: http.SameSiteLaxMode})
	respond(w, 200, a)
}

// register validates a new workspace account and signs it in.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//
// Returns: nothing; the handler writes a response or delegates to another response-producing helper.
//
// Reads email, password, and name from JSON. Applies rate limiting and input
// validation, derives a password hash, and maps duplicate email to HTTP 409.
// The account insert and subsequent session insert are separate operations.
func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	if !s.authAllowed(r) {
		fail(w, 429, "too many attempts; try again in 15 minutes")
		return
	}
	var in struct{ Email, Password, Name string }
	if !decode(w, r, &in) {
		return
	}
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	in.Name = strings.TrimSpace(in.Name)
	address, err := mail.ParseAddress(in.Email)
	if err != nil || address.Address != in.Email || len(in.Email) > 254 || len(in.Name) < 1 || len(in.Name) > 80 {
		fail(w, 400, "enter a valid email and workspace name (1–80 characters)")
		return
	}
	hash, err := auth.Password(in.Password)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	a, err := s.Store.Register(r.Context(), in.Email, in.Name, hash)
	if err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23505" {
			fail(w, 409, "this email is already registered")
			return
		}
		s.dbError(w, err)
		return
	}
	s.signIn(w, r, a)
}

// login checks credentials and creates a fresh server-side session.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//
// Returns: nothing; the handler writes a response or delegates to another response-producing helper.
//
// Unknown emails and wrong passwords share the same 401 message. Password
// verification runs even when the email lookup fails; genuine database
// failures still produce a server error rather than an incorrect-password claim.
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	if !s.authAllowed(r) {
		fail(w, 429, "too many attempts; try again in 15 minutes")
		return
	}
	var in struct{ Email, Password string }
	if !decode(w, r, &in) {
		return
	}
	a, err := s.Store.ByEmail(r.Context(), strings.ToLower(strings.TrimSpace(in.Email)))
	hash := a.PasswordHash
	if err != nil {
		hash = s.dummyHash
	}
	ok := auth.Verify(hash, in.Password)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.dbError(w, err)
		return
	}
	if !ok || err != nil {
		fail(w, 401, "incorrect email or password")
		return
	}
	s.signIn(w, r, a)
}

// logout revokes the current session and expires its browser cookie.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//
// Returns: nothing; the handler writes a response or delegates to another response-producing helper.
//
// Requires protect. Publishing a change also wakes account streams so they
// can recheck their sessions; other valid sessions remain valid.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	cookie, _ := r.Cookie("pulse_session")
	if err := s.Store.Logout(r.Context(), cookie.Value); err != nil {
		s.dbError(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "pulse_session", Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.Secure, SameSite: http.SameSiteLaxMode})
	s.Hub.Publish(account(r).ID)
	respond(w, 200, map[string]bool{"ok": true})
}

// snapshot assembles the account, monitors, and incident list for a page.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//   - a: account whose workspace is being represented.
//   - public: true to request redacted public data and hide internal account fields.
//
// Returns: nothing; writes one JSON page snapshot or a database error.
//
// The store filters individual public monitors and strips their diagnostics.
// This method additionally removes account email/ID and the local demo URL.
// The two data reads are separate queries, not a single database snapshot.
func (s *Server) snapshot(w http.ResponseWriter, r *http.Request, a store.Account, public bool) {
	monitors, err := s.Store.Monitors(r.Context(), a.ID, public)
	if err != nil {
		s.dbError(w, err)
		return
	}
	incidents, err := s.Store.Incidents(r.Context(), a.ID, public)
	if err != nil {
		s.dbError(w, err)
		return
	}
	demo := ""
	if public {
		a.ID = ""
		a.Email = ""
	} else {
		demo = s.DemoURL
	}
	data := map[string]any{"account": a, "monitors": monitors, "incidents": incidents, "demo_url": demo, "demo_controls": !public && s.DemoControls, "now": time.Now().UTC()}
	if !public && s.observabilityAvailable(r) {
		data["grafana_url"] = s.GrafanaURL
	}
	respond(w, 200, data)
}

// dashboard sends the authenticated workspace’s private snapshot.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//
// Returns: nothing; the handler writes a response or delegates to another response-producing helper.
//
// Requires protect, which supplies the account. Private monitor URLs and
// diagnostics are available here because the request has passed authentication.
func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	s.snapshot(w, r, account(r), false)
}

// public serves the published, redacted snapshot selected by a slug.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//
// Returns: nothing; the handler writes a response or delegates to another response-producing helper.
//
// No account login is required. An unknown or unpublished slug returns 404,
// and only monitors explicitly marked public are included.
func (s *Server) public(w http.ResponseWriter, r *http.Request) {
	a, err := s.Store.PublicAccount(r.Context(), r.PathValue("slug"))
	if err != nil {
		s.dbError(w, err)
		return
	}
	s.snapshot(w, r, a, true)
}

// createMonitor validates settings and inserts an owned HTTP monitor.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//
// Returns: nothing; the handler writes a response or delegates to another response-producing helper.
//
// Requires protect. V1 accepts fixed interval/timeout choices, with a faster
// five-second interval only for the exact configured demo URL. Successful
// creation returns HTTP 201 and wakes workspace subscribers.
func (s *Server) createMonitor(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name     string `json:"name"`
		URL      string `json:"url"`
		Interval int    `json:"interval"`
		Timeout  int    `json:"timeout"`
		Public   bool   `json:"public"`
	}
	if !decode(w, r, &in) {
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	in.URL = strings.TrimSpace(in.URL)
	if len(in.Name) == 0 || len(in.Name) > 80 {
		fail(w, 400, "name must be 1–80 characters")
		return
	}
	if err := checker.Validate(in.URL); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if in.Interval != 30 && in.Interval != 60 && in.Interval != 300 && !(in.Interval == 5 && s.DemoURL != "" && in.URL == s.DemoURL) {
		fail(w, 400, "choose a 30, 60, or 300 second interval")
		return
	}
	if in.Timeout != 5 && in.Timeout != 10 && in.Timeout != 15 {
		fail(w, 400, "choose a 5, 10, or 15 second timeout")
		return
	}
	a := account(r)
	m, err := s.Store.CreateMonitor(r.Context(), a.ID, store.Monitor{Name: in.Name, URL: in.URL, Interval: in.Interval, Timeout: in.Timeout, Public: in.Public})
	if err != nil {
		if errors.Is(err, store.ErrLimit) {
			fail(w, 409, err.Error())
		} else {
			s.dbError(w, err)
		}
		return
	}
	s.Hub.Publish(a.ID)
	respond(w, 201, m)
}

// changeMonitor changes an owned monitor’s pause/public flags.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//
// Returns: nothing; the handler writes a response or delegates to another response-producing helper.
//
// Requires protect. Each optional Boolean changes only its own setting. Pointers
// distinguish omitted fields (nil) from an explicit false, much like a nullable
// Boolean in Java. This prevents independent clicks or browser tabs from copying
// an old value over another setting. SQL enforces ownership and preserves omitted
// values; subscribers are notified after the write completes.
func (s *Server) changeMonitor(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Paused *bool `json:"paused"`
		Public *bool `json:"public"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Paused == nil && in.Public == nil {
		fail(w, 400, "supply paused or public")
		return
	}
	a := account(r)
	if err := s.Store.ChangeMonitor(r.Context(), r.PathValue("id"), a.ID, in.Paused, in.Public); err != nil {
		s.dbError(w, err)
		return
	}
	s.Hub.Publish(a.ID)
	respond(w, 200, map[string]bool{"ok": true})
}

// deleteMonitor deletes an owned monitor and its retained history.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//
// Returns: nothing; the handler writes a response or delegates to another response-producing helper.
//
// Requires protect. The store’s owner-filtered DELETE cascades to checks and
// incidents. The handler publishes a refresh signal only after a successful write.
func (s *Server) deleteMonitor(w http.ResponseWriter, r *http.Request) {
	a := account(r)
	if err := s.Store.DeleteMonitor(r.Context(), r.PathValue("id"), a.ID); err != nil {
		s.dbError(w, err)
		return
	}
	s.Hub.Publish(a.ID)
	respond(w, 200, map[string]bool{"ok": true})
}

// detail returns an owned monitor, its chart buckets, and recent checks.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//
// Returns: nothing; the handler writes a response or delegates to another response-producing helper.
//
// Requires protect. Ownership is verified first using Monitor; only then are
// the ID-only Chart and Checks helpers allowed to read its history.
func (s *Server) detail(w http.ResponseWriter, r *http.Request) {
	m, err := s.Store.Monitor(r.Context(), r.PathValue("id"), account(r).ID)
	if err != nil {
		s.dbError(w, err)
		return
	}
	chart, err := s.Store.Chart(r.Context(), m.ID)
	if err != nil {
		s.dbError(w, err)
		return
	}
	checks, err := s.Store.Checks(r.Context(), m.ID)
	if err != nil {
		s.dbError(w, err)
		return
	}
	respond(w, 200, map[string]any{"monitor": m, "chart": chart, "checks": checks})
}

// publish enables or disables the current account’s public status page.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//
// Returns: nothing; the handler writes a response or delegates to another response-producing helper.
//
// Requires protect. The JSON published flag controls the workspace page,
// independently from monitor visibility. The hub notification prompts open
// public streams to revalidate access when the page is unpublished.
func (s *Server) publish(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Published bool `json:"published"`
	}
	if !decode(w, r, &in) {
		return
	}
	a := account(r)
	if err := s.Store.Publish(r.Context(), a.ID, in.Published); err != nil {
		s.dbError(w, err)
		return
	}
	s.Hub.Publish(a.ID)
	respond(w, 200, map[string]bool{"ok": true})
}

// page serves the embedded HTML shell for app and status-page URLs.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//
// Returns: nothing; the handler writes a response or delegates to another response-producing helper.
//
// The HTML contains no private account data. JavaScript obtains actual data
// through the authorized JSON API, so serving the shell is not an access grant.
func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	b, err := web.Files.ReadFile("index.html")
	if err != nil {
		fail(w, 500, "page unavailable")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(b)
}

// events opens an authenticated workspace update stream.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//
// Returns: nothing; the handler writes a response or delegates to another response-producing helper.
//
// Requires protect before calling stream. stream keeps rechecking the session
// while the connection is open, rather than trusting authentication forever.
func (s *Server) events(w http.ResponseWriter, r *http.Request) { s.stream(w, r, account(r), false) }

// publicEvents opens an update stream for a published status page.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//
// Returns: nothing; the handler writes a response or delegates to another response-producing helper.
//
// The slug must resolve to a currently published account before the stream
// starts. stream revalidates publication for subsequent update events.
func (s *Server) publicEvents(w http.ResponseWriter, r *http.Request) {
	// Checking publication is a short database operation, even though the stream
	// it authorizes can last hours. Use a child context only for this lookup so
	// an exhausted pool cannot leave a new subscriber waiting indefinitely.
	authCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	a, err := s.Store.PublicAccount(authCtx, r.PathValue("slug"))
	cancel()
	if err != nil {
		s.dbError(w, err)
		return
	}
	s.stream(w, r, a, true)
}

// stream maintains a server-sent events connection that asks a browser to
// refetch state.
//
// Parameters:
//   - w: response writer; this method writes the HTTP result directly.
//   - r: request carrying route values, JSON input, and cancellation.
//   - a: account topic to subscribe to.
//   - public: whether to revalidate page publication rather than a login session.
//
// Returns: when the client disconnects, authorization fails, or a write fails.
//
// Server-sent events use a long-lived HTTP response, not a WebSocket. Each event
// carries an empty object so the stream never broadcasts private data. A fifteen-second
// tick rechecks access and also refreshes state when in-process notifications
// were missed. Request cancellation releases the subscription and timer.
func (s *Server) stream(w http.ResponseWriter, r *http.Request, a store.Account, public bool) {
	// Keep identity lookup in this small adapter. The streaming loop below only
	// needs an access-check function, which also makes failure handling testable
	// without a live database (similar to passing a Java functional interface).
	checkAccess := func(ctx context.Context) error {
		if public {
			_, err := s.Store.PublicAccount(ctx, a.Slug)
			return err
		}
		cookie, err := r.Cookie("pulse_session")
		if err != nil {
			return pgx.ErrNoRows
		}
		_, err = s.Store.BySession(ctx, cookie.Value)
		return err
	}
	s.streamUpdates(w, r, a.ID, checkAccess)
}

// streamUpdates sends refresh signals while the caller still has access.
//
// Parameters:
//   - w: streaming response destination, which must implement http.Flusher.
//   - r: request whose context ends when the browser disconnects.
//   - accountID: internal account notification topic; no account data is emitted.
//   - checkAccess: callback returning nil for access, pgx.ErrNoRows for revoked
//     access, or another error for a temporary failure to determine access.
//
// Returns: when cancellation, an access error, or a failed write ends the stream.
//
// A failed database lookup is not proof that access was revoked. For a temporary
// failure we end this already-open HTTP response and let EventSource reconnect.
// Only a definite missing/expired identity sends the permanent revoked event.
func (s *Server) streamUpdates(w http.ResponseWriter, r *http.Request, accountID string, checkAccess func(context.Context) error) {
	// The two-result type assertion asks whether this writer supports streaming.
	// Unlike the one-result assertion, a failed check sets ok=false instead of panicking.
	f, ok := w.(http.Flusher)
	if !ok {
		fail(w, 500, "streaming unavailable")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	ch, unsub := s.Hub.Subscribe(accountID)
	defer unsub()
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	// send writes one complete server-sent event and flushes it immediately.
	// The blank line terminates the event. Returning false stops the owner loop after
	// a failed write, and the short deadline bounds a slow/disconnected client.
	send := func(event string) bool {
		http.NewResponseController(w).SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, err := fmt.Fprintf(w, "event: %s\ndata: {}\n\n", event)
		f.Flush()
		return err == nil
	}
	if !send("update") {
		return
	}
	for {
		// Wait for disconnect, a periodic revalidation tick, or a hub notification.
		// A notification is intentionally empty: the browser refetches authorized data.
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
		case <-ch:
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		err := checkAccess(ctx)
		cancel()
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				send("revoked")
			} else if r.Context().Err() == nil {
				slog.Warn("stream access check unavailable; client may reconnect", "error", err)
			}
			return
		}
		if !send("update") {
			return
		}
	}
}
