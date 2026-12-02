// Command pulse is the application’s composition root and lifecycle owner.
// For a Java reader, start here: main is analogous to public static void main,
// and run manually wires the services that a Spring configuration might inject.
// Go does not require a dependency-injection framework for this small graph.
//
// This module loads configuration, migrates PostgreSQL, starts the HTTP and
// metrics listeners, and supervises workers until shutdown. Credentials are read
// from the environment; connection strings must not appear in diagnostic logs.
package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"pulse/internal/checker"
	"pulse/internal/events"
	"pulse/internal/metrics"
	"pulse/internal/server"
	"pulse/internal/store"
	"pulse/internal/worker"
)

// env reads an optional environment setting with a practical default.
//
// Parameters:
//   - name: environment variable to inspect.
//   - fallback: value used when the variable is missing or empty.
//
// Returns: the nonempty environment value, or fallback.
//
// The short declaration inside if scopes s to that if statement. This is a
// common Go idiom for keeping temporary values near their only use.
func env(name, fallback string) string {
	if s := os.Getenv(name); s != "" {
		return s
	}
	return fallback
}

// main runs Pulse and converts a startup/runtime error into an exit code.
//
// Returns: nothing; a failure is logged and terminates the process with status 1.
//
// The resource-owning work lives in run because os.Exit does not execute
// deferred calls in the current goroutine. run’s deferred cleanup executes
// before its error reaches this wrapper.
func main() {
	if err := run(); err != nil {
		slog.Error("pulse stopped", "error", err)
		os.Exit(1)
	}
}

// run constructs the service graph and supervises the application lifetime.
//
// Returns: nil on orderly shutdown, or an error when configuration/startup/serving fails.
//
// Configuration comes from flags and environment variables. -migrate applies
// the schema and exits before opening listeners. Normal mode serves the app,
// serves metrics on a separate listener, and starts four checker goroutines.
// Cancellation first stops work; a fresh context then gives HTTP shutdown
// its own grace period. The store remains open until worker completion.
func run() error {
	// flag.Bool returns a *bool populated by flag.Parse. Dereferencing *migrate
	// reads its value; this is a pointer, not a Java boxed Boolean wrapper.
	migrate := flag.Bool("migrate", false, "apply database migrations and exit")
	flag.Parse()
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	// Ctrl-C/SIGTERM cancels this root context. Child HTTP requests and workers
	// inherit that cancellation, giving shutdown one shared coordination signal.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errorText("set DATABASE_URL or run scripts/dev after scripts/database.py setup")
	}
	startup, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	s, err := store.Open(startup, dsn)
	if err != nil {
		return errorText("cannot connect to PostgreSQL; check DATABASE_URL and Colima")
	}
	defer s.Pool.Close()
	if err = s.Migrate(startup); err != nil {
		return err
	}
	if *migrate {
		slog.Info("migrations applied")
		return nil
	}
	addr := env("PULSE_ADDR", "127.0.0.1:8080")
	base := env("PULSE_BASE_URL", "http://127.0.0.1:8080")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || (u.Path != "" && u.Path != "/") {
		return errorText("PULSE_BASE_URL must be an http(s) origin")
	}
	base = strings.TrimRight(base, "/")
	demo := os.Getenv("PULSE_DEMO_URL")
	if demo != "" && !server.ValidDemoURL(demo) {
		return errorText("PULSE_DEMO_URL must be http://127.0.0.1:<port>/health")
	}
	metricsAddr := env("PULSE_METRICS_ADDR", "127.0.0.1:9108")
	token := os.Getenv("PULSE_METRICS_TOKEN")
	host, _, err := net.SplitHostPort(metricsAddr)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if (ip == nil || !ip.IsLoopback()) && len(token) < 32 {
		return errorText("non-loopback metrics require PULSE_METRICS_TOKEN of at least 32 characters")
	}
	h := events.New()
	m := metrics.New()
	app := server.New(s, h, m, base, demo)
	if os.Getenv("PULSE_OBSERVABILITY_CONTROLS") == "1" {
		if err := configureObservability(app); err != nil {
			return err
		}
	}
	// Trust forwarding headers only from these explicitly configured proxy IPs/CIDRs.
	// For a local HTTPS proxy, for example, set PULSE_TRUSTED_PROXIES=127.0.0.1,::1.
	// The proxy must append the real peer address or replace X-Forwarded-For itself.
	// Configure this before serving, just as immutable bean wiring precedes requests.
	if err = app.SetTrustedProxies(os.Getenv("PULSE_TRUSTED_PROXIES")); err != nil {
		return err
	}
	// There is no whole-response WriteTimeout here because server-sent events
	// can keep a response open for hours.
	// The stream sets its own short write deadlines. BaseContext supplies the root
	// cancellation context to connections accepted by this listener.
	httpServer := &http.Server{Addr: addr, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384, BaseContext: func(net.Listener) context.Context { return ctx }}
	metricsMux := http.NewServeMux()
	// This callback is the metrics endpoint’s access guard. A configured token
	// is compared without data-dependent early exit for equal-length values; the
	// metrics encoder itself intentionally knows nothing about credentials.
	metricsMux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		if token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "unauthorized", 401)
			return
		}
		m.ServeHTTP(w, r)
	})
	metricsServer := &http.Server{Addr: metricsAddr, Handler: metricsMux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer listener.Close()
	httpServer.Handler = workspaceHandler(app, listener.Addr().(*net.TCPAddr).IP, u.Hostname())
	ml, err := net.Listen("tcp", metricsAddr)
	if err != nil {
		return err
	}
	defer ml.Close()
	// Closing done broadcasts completion; receiving from it later joins the
	// worker supervisor. An empty struct needs no payload because completion is enough.
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&worker.Worker{Store: s, Checker: &checker.Checker{DemoURL: demo}, Hub: h, Metrics: m}).Run(ctx, 4)
	}()
	// Each serving goroutine can report one terminal result without blocking,
	// even if the supervisor is already handling the other server’s failure.
	errors := make(chan error, 2)
	go func() { errors <- httpServer.Serve(listener) }()
	go func() { errors <- metricsServer.Serve(ml) }()
	slog.Info("Pulse ready", "url", base, "metrics", metricsAddr)
	select {
	case <-ctx.Done():
	case err = <-errors:
		stop()
	}
	stop()
	// The root context has already been canceled. Derive graceful shutdown from
	// Background instead, or Shutdown would start with an already-expired context.
	shutdown, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	httpServer.Shutdown(shutdown)
	metricsServer.Shutdown(shutdown)
	<-done
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

// workspaceHandler configures demo mode from the actual listener and browser
// origin before building routes. Both must be local because the sample is
// shared across workspaces. The same setting controls the route and the UI.
func workspaceHandler(app *server.Server, listenerIP net.IP, originHost string) http.Handler {
	app.DemoControls = app.DemoURL != "" && listenerIP.IsLoopback() &&
		(strings.EqualFold(originHost, "localhost") || net.ParseIP(originHost).IsLoopback())
	return app.Handler()
}

func configureObservability(app *server.Server) error {
	port, err := strconv.ParseUint(env("PULSE_GRAFANA_PORT", "3000"), 10, 16)
	if err != nil || port == 0 {
		return errorText("PULSE_GRAFANA_PORT must be a valid TCP port")
	}
	script, err := filepath.Abs("scripts/observability.py")
	if err != nil {
		return err
	}
	app.GrafanaURL = "http://127.0.0.1:" + strconv.FormatUint(port, 10) + "/d/pulse-incidents/pulse-incidents"
	app.ObservabilityCommand = func(ctx context.Context, action string) error {
		cmd := exec.CommandContext(ctx, "python3", "-B", script, action)
		// Docker Compose runs as a child of the Python launcher. Cancel the
		// entire command so a timed-out request does not leave it running.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool {
			key, _, _ := strings.Cut(entry, "=")
			return key == "DATABASE_URL" || key == "PULSE_TEST_DATABASE_URL" || key == "PULSE_METRICS_TOKEN"
		})
		return cmd.Run()
	}
	return nil
}

// errorText is a named string type that implements error below. A named Go
// type can have methods without needing a struct or class body.
type errorText string

// Error supplies the human-readable message required by Go’s error interface.
//
// Parameters:
//   - e: a small string-backed error value.
//
// Returns: the underlying message as an ordinary string.
//
// There is no explicit implements error declaration. Defining Error() string
// is enough, similar in purpose to a Java exception’s getMessage() method.
func (e errorText) Error() string { return string(e) }
