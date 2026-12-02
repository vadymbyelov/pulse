package checker

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

// TestProbeDialContextLifetime preserves both owners' cancellation signals.
//
// Parameters:
//   - t: Go's test controller.
//
// Returns: nothing; fails if a detached transport context loses probe cancellation.
//
// No socket is necessary: a DNS resolver and net.Dialer both observe this same
// context. A one-hour probe deadline lets us prove early cancellation is what
// wakes the dial, rather than accidentally relying on the timeout expiring.
func TestProbeDialContextLifetime(t *testing.T) {
	for _, owner := range []string{"probe", "transport", "cleanup"} {
		t.Run(owner, func(t *testing.T) {
			probe, cancelProbe := context.WithTimeout(context.Background(), time.Hour)
			defer cancelProbe()
			transport, cancelTransport := context.WithCancel(context.Background())
			defer cancelTransport()
			dial, cleanup := probeDialContext(transport, probe)
			defer cleanup()
			want, _ := probe.Deadline()
			got, ok := dial.Deadline()
			if !ok || !got.Equal(want) {
				t.Fatalf("dial deadline=%v, wanted probe deadline=%v", got, want)
			}
			switch owner {
			case "probe":
				cancelProbe()
			case "transport":
				cancelTransport()
			case "cleanup":
				cleanup()
			}
			select {
			case <-dial.Done():
				if !errors.Is(dial.Err(), context.Canceled) {
					t.Fatalf("dial error=%v, wanted cancellation", dial.Err())
				}
			case <-time.After(time.Second):
				t.Fatalf("%s cancellation did not reach the dial", owner)
			}
		})
	}
}

// TestProbeDialContextAlreadyCanceled stops work before a callback is scheduled.
//
// Parameters:
//   - t: Go's test controller.
//
// Returns: nothing; fails if an already-ended probe produces a live dial context.
func TestProbeDialContextAlreadyCanceled(t *testing.T) {
	probe, cancel := context.WithCancel(context.Background())
	cancel()
	dial, cleanup := probeDialContext(context.Background(), probe)
	defer cleanup()
	if !errors.Is(dial.Err(), context.Canceled) {
		t.Fatalf("already-canceled probe produced dial error=%v", dial.Err())
	}
}

// TestDialAddressesFallback reaches a healthy second address after a silent first.
//
// Parameters:
//   - t: Go's test controller.
//
// Returns: nothing; fails if the first address consumes the whole probe deadline.
//
// The first fake dial waits for its own deadline, exactly like a dropped TCP
// connection. The second returns net.Pipe: an in-memory connection requiring
// neither a real website nor permission to listen on a loopback socket.
func TestDialAddressesFallback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	parentDeadline, _ := ctx.Deadline()
	healthy, peer := net.Pipe()
	defer healthy.Close()
	defer peer.Close()
	ips := []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP("1.1.1.1")}}
	calls := 0
	conn, err := dialAddresses(ctx, "tcp", "443", ips, false, func(attempt context.Context, network, address string) (net.Conn, error) {
		calls++
		if network != "tcp" {
			t.Fatalf("unexpected network %q", network)
		}
		if calls == 1 {
			if address != "8.8.8.8:443" {
				t.Fatalf("first numeric address=%q", address)
			}
			deadline, ok := attempt.Deadline()
			if !ok || !deadline.Before(parentDeadline) {
				t.Fatal("first address was not assigned a smaller deadline")
			}
			<-attempt.Done()
			return nil, attempt.Err()
		}
		if address != "1.1.1.1:443" {
			t.Fatalf("fallback numeric address=%q", address)
		}
		return healthy, nil
	})
	if err != nil || conn != healthy || calls != 2 {
		t.Fatalf("fallback connection=%v, calls=%d, error=%v", conn, calls, err)
	}
	if ctx.Err() != nil {
		t.Fatalf("healthy fallback arrived after the probe deadline: %v", ctx.Err())
	}
}

// TestDialAddressesValidatesAllAnswers rejects unsafe DNS sets before connecting.
//
// Parameters:
//   - t: Go's test controller.
//
// Returns: nothing; fails if any socket is opened before all answers are accepted.
//
// Even a public first answer cannot make a mixed public/private answer set safe.
func TestDialAddressesValidatesAllAnswers(t *testing.T) {
	for _, private := range []string{"127.0.0.1", "10.0.0.1", "::ffff:127.0.0.1"} {
		t.Run(private, func(t *testing.T) {
			ips := []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP(private)}}
			called := false
			_, err := dialAddresses(context.Background(), "tcp", "80", ips, false, func(context.Context, string, string) (net.Conn, error) {
				called = true
				return nil, errors.New("unexpected dial")
			})
			if err == nil || called {
				t.Fatalf("unsafe DNS answer reached dial=%v, error=%v", called, err)
			}
		})
	}
}

// TestDialAddressesCancellation cancels an active attempt without starting another.
//
// Parameters:
//   - t: Go's test controller.
//
// Returns: nothing; fails if parent cancellation is ignored or fallback continues.
//
// The entered channel provides a deterministic handoff like Java CountDownLatch;
// the deadline below is only a failure guard, not a sleep guessing readiness.
func TestDialAddressesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	done := make(chan error, 1)
	ips := []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP("1.1.1.1")}}
	calls := 0
	go func() {
		_, err := dialAddresses(ctx, "tcp", "443", ips, false, func(attempt context.Context, network, address string) (net.Conn, error) {
			calls++
			if calls == 1 {
				close(entered)
			}
			<-attempt.Done()
			return nil, attempt.Err()
		})
		done <- err
	}()
	<-entered
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || calls != 1 {
			t.Fatalf("canceled dial calls=%d, error=%v", calls, err)
		}
	case <-time.After(time.Second):
		t.Fatal("parent cancellation did not stop dialing")
	}
}
