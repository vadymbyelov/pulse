// Package events provides in-process “something changed” notifications.
// Imagine a Java event bus keyed by account ID, with a one-slot queue for each
// subscriber. Events contain no account data: browsers must refetch through the
// authenticated API or the redacted public API to obtain the current state.
//
// This is intentionally process-local. Database leases coordinate workers across
// processes, while periodic browser-stream refreshes cover missed notifications.
package events

import "sync"

// Hub maps account IDs to sets of subscriber channels. Go has no built-in set,
// so the inner map uses Boolean values for membership. mu protects both maps.
type Hub struct {
	mu      sync.Mutex
	clients map[string]map[chan struct{}]bool
}

// New creates an empty notification hub.
//
// Returns: a pointer to an initialized Hub that can be shared by handlers and workers.
//
// make allocates the map before use; the zero value of a map can be read but
// cannot accept insertions. A Hub contains a mutex and must not be copied after use.
func New() *Hub { return &Hub{clients: make(map[string]map[chan struct{}]bool)} }

// Subscribe registers one listener for an account’s change notifications.
//
// Parameters:
//   - id: the internal account ID used as the notification topic.
//
// Returns: a receive-only channel and a cleanup function; the caller must invoke cleanup when it disconnects.
//
// The <-chan spelling prevents the caller from sending on this channel.
// The returned function closes over its channel, much like a Java lambda
// capturing a listener registration. Removing the listener does not close the
// channel; request cancellation is what tells the consumer to stop waiting.
func (h *Hub) Subscribe(id string) (<-chan struct{}, func()) {
	// Lock plus deferred Unlock is the Go equivalent of a tightly scoped
	// synchronized block. The defer executes even on an early return.
	h.mu.Lock()
	defer h.mu.Unlock()
	// A capacity of one allows one pending wake-up without a receiver being ready.
	// struct{} has no fields; this channel carries notifications, not business data.
	c := make(chan struct{}, 1)
	if h.clients[id] == nil {
		h.clients[id] = make(map[chan struct{}]bool)
	}
	h.clients[id][c] = true
	// Return an unsubscribe closure together with the channel. No listener is
	// closed here, so a publisher cannot accidentally send to a closed channel.
	return c, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.clients[id], c)
		if len(h.clients[id]) == 0 {
			delete(h.clients, id)
		}
	}
}

// Publish tells currently subscribed listeners that fresh state is available.
//
// Parameters:
//   - id: the account whose state changed.
//
// Returns: nothing; notifications are best-effort and never block waiting for a consumer.
//
// The empty struct value is a signal with no payload. When a subscriber
// already has one unread signal, the nonblocking select takes default and
// coalesces another update. Readers fetch a snapshot, so no event count is needed.
func (h *Hub) Publish(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients[id] {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}
