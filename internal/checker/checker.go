// Package checker performs one HTTP probe and turns its outcome into a Result.
// It has no scheduling or persistence responsibilities. This makes it the Go
// counterpart of a focused Java HTTP-client service that can be tested alone.
//
// Every outbound connection validates its resolved IP addresses. Checking only
// the URL text would not stop DNS rebinding or redirects into a private network.
// The explicitly configured demo URL is the sole loopback exception.
package checker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Result is a value object for one attempt, similar to a Java record.
// At records request start, latency is milliseconds, and Status stays zero
// when no HTTP response arrives. Error is a safe summary, not a raw exception.
type Result struct {
	At        time.Time
	Success   bool
	LatencyMS float64
	Status    int
	Error     string
}

// Checker holds immutable probe configuration. An empty DemoURL disables
// loopback access. Keep this value unchanged while workers are using it.
type Checker struct{ DemoURL string }

// Validate checks the syntax and supported shape of a monitor URL.
//
// Parameters:
//   - raw: the complete URL supplied by the user.
//
// Returns: nil for an acceptable HTTP(S) URL, otherwise a readable validation error.
//
// This is deliberately not a network call. Passing validation does not prove
// the destination is reachable or public; Run enforces that at dial time.
func Validate(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" {
		return errors.New("enter an http:// or https:// URL without credentials or a fragment")
	}
	if p := u.Port(); p != "" {
		n, e := strconv.Atoi(p)
		if e != nil || n < 1 || n > 65535 {
			return errors.New("invalid port")
		}
	}
	return nil
}

// PublicIP applies the checker’s IP-address policy before a connection opens.
//
// Parameters:
//   - ip: one address returned by DNS, or a parsed IP literal.
//
// Returns: true when the address passes the global-unicast, private-network, and explicit special-range checks.
//
// IPv4-mapped IPv6 addresses are normalized first so an IPv6 spelling cannot
// hide an IPv4 loopback/private destination. The explicit ranges complement
// netip’s built-in classifications; they are a local policy list, not a full
// registry of every future special-purpose allocation.
func PublicIP(ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	a = a.Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsUnspecified() {
		return false
	}
	for _, s := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001:db8::/32", "2001::/32", "2002::/16", "64:ff9b::/96"} {
		if netip.MustParsePrefix(s).Contains(a) {
			return false
		}
	}
	return true
}

// Run performs one cancellable GET request and describes what happened.
//
// Parameters:
//   - ctx: parent cancellation/deadline, normally the worker’s application context.
//   - raw: the URL to probe.
//   - timeout: total time allowed for resolution, connection, redirects, and reading.
//
// Returns: a Result; operational failures are represented by Success=false and Error, rather than a second error return.
//
// A pointer receiver, (c *Checker), is similar to an instance method using
// this in Java. Run reads configuration from c but does not mutate it.
// The request accepts only 2xx responses as healthy, reads at most 1 MiB, and
// closes the body. It retains coarse error messages instead of URL-bearing
// client errors that could expose query-string secrets.
func (c *Checker) Run(ctx context.Context, raw string, timeout time.Duration) Result {
	start := time.Now()
	result := Result{At: start.UTC()}
	if err := Validate(raw); err != nil {
		result.Error = err.Error()
		return result
	}
	// The child context inherits parent cancellation and adds this check’s deadline.
	// defer runs when Run returns, much like finally or try-with-resources cleanup;
	// it releases the timer even if the request finishes before its deadline.
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// net/http may detach a dial from its request's cancellation/deadline so a
	// shared transport could reuse the connection. Ours belongs to one probe;
	// keep that probe context so both its deadline and early cancellation reach DNS/dial.
	probeCtx := ctx
	demo := c.DemoURL != "" && raw == c.DemoURL
	// A dedicated transport avoids reusing a connection that bypasses a fresh DNS
	// policy check. Proxy=nil also avoids routing probes through environment proxies.
	// DialContext is a callback: the HTTP client invokes it when it needs a socket.
	transport := &http.Transport{Proxy: nil, DisableKeepAlives: true, TLSHandshakeTimeout: timeout, ResponseHeaderTimeout: timeout,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			ctx, cancelDial := probeDialContext(ctx, probeCtx)
			defer cancelDial()
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, errors.New("DNS lookup failed")
			}
			return dialAddresses(ctx, network, port, ips, demo, (&net.Dialer{}).DialContext)
		}}
	defer transport.CloseIdleConnections()
	// Every redirected connection goes through the same dial policy. The demo
	// exception is stricter: it permits no redirect at all, even to another loopback URL.
	client := &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if demo {
			return errors.New("demo redirects are disabled")
		}
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return Validate(req.URL.String())
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err == nil {
		req.Header.Set("User-Agent", "Pulse/1.0 (+HTTP uptime monitor)")
		var resp *http.Response
		resp, err = client.Do(req)
		if err == nil {
			result.Status = resp.StatusCode
			// Consume only a bounded body so a large download cannot monopolize a worker.
			// The status code is the health criterion; we do not interpret response content.
			// Close is still needed after reading, just as with a Java InputStream.
			_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024*1024))
			resp.Body.Close()
			if err == nil {
				result.Success = resp.StatusCode >= 200 && resp.StatusCode < 300
				if !result.Success {
					result.Error = fmt.Sprintf("HTTP %d", resp.StatusCode)
				}
			}
		}
	}
	result.LatencyMS = float64(time.Since(start).Microseconds()) / 1000
	if err != nil {
		switch {
		case ctx.Err() != nil:
			result.Error = "request timed out or was canceled"
		case strings.Contains(err.Error(), "not a public"):
			result.Error = "destination is not a public IP address"
		default:
			result.Error = "connection, TLS, DNS, or redirect failure"
		}
	}
	return result
}

// probeDialContext combines transport cancellation with the probe's lifetime.
//
// Parameters:
//   - transportCtx: the HTTP transport's dial context; keep its values and cancellation.
//   - probeCtx: the actual probe context, including its deadline and parent shutdown signal.
//
// Returns: a context canceled by either owner, plus a cleanup function callers must invoke.
//
// net/http can intentionally detach its dial context from the request. Restoring
// a deadline alone would miss an earlier shutdown. AfterFunc registers a small
// cancellation callback, similar to chaining completion handlers on Java futures;
// stopping that callback when dialing finishes releases its registration.
func probeDialContext(transportCtx, probeCtx context.Context) (context.Context, context.CancelFunc) {
	var ctx context.Context
	var cancel context.CancelFunc
	if deadline, ok := probeCtx.Deadline(); ok {
		ctx, cancel = context.WithDeadline(transportCtx, deadline)
	} else {
		ctx, cancel = context.WithCancel(transportCtx)
	}
	stop := context.AfterFunc(probeCtx, cancel)
	// AfterFunc schedules callbacks asynchronously. Handle an already-canceled
	// probe immediately so DNS cannot start while its callback is still queued.
	if probeCtx.Err() != nil {
		cancel()
	}
	return ctx, func() {
		stop()
		cancel()
	}
}

// dialAddresses validates DNS answers and divides the connection budget among them.
//
// Parameters:
//   - ctx: the probe's remaining deadline, including time already spent on DNS.
//   - network: the transport's socket network, normally "tcp".
//   - port: the destination port; every attempt uses a validated numeric IP.
//   - ips: all addresses returned by the one DNS lookup for this connection.
//   - demo: whether this exact configured demo URL may reach loopback.
//   - dial: opens a connection; production uses net.Dialer and tests use an in-memory fake.
//
// Returns: the first successful connection, or a policy, cancellation, or dial error.
//
// We check every answer before opening any socket, then dial numeric addresses
// without resolving the hostname again. This preserves DNS-rebinding protection.
// Each attempt receives a fair share of the remaining deadline, so a silent
// first address cannot consume the entire budget and hide healthy alternatives.
// The HTTP URL still supplies its original Host header and TLS server name.
func dialAddresses(ctx context.Context, network, port string, ips []net.IPAddr, demo bool, dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	if len(ips) == 0 {
		return nil, errors.New("DNS returned no addresses")
	}
	// range returns both index and value. The blank identifier _ discards the
	// index here, similar to a Java enhanced for-loop over the address objects.
	for _, ip := range ips {
		if !PublicIP(ip.IP) && !(demo && ip.IP.IsLoopback()) {
			return nil, errors.New("destination is not a public IP address")
		}
	}
	var last error
	for i, ip := range ips {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Run always supplies a deadline. The fallback keeps this internal helper
		// bounded even if a future caller supplies a context without one.
		budget := 5 * time.Second
		if deadline, ok := ctx.Deadline(); ok {
			budget = time.Until(deadline) / time.Duration(len(ips)-i)
		}
		attempt, cancel := context.WithTimeout(ctx, budget)
		conn, err := dial(attempt, network, net.JoinHostPort(ip.IP.String(), port))
		cancel()
		if err == nil {
			// Cancellation may race with a successful dial. Close that connection
			// before returning the cancellation, just as try-with-resources would.
			if err := ctx.Err(); err != nil {
				conn.Close()
				return nil, err
			}
			return conn, nil
		}
		last = err
	}
	return nil, last
}
