// Command demo runs the small sample service used for the outage walkthrough.
// It starts healthy, switches to HTTP 503 on POST /fail, and becomes healthy again
// on POST /recover. The state is in memory, so restarting resets it to healthy.
//
// The default address is loopback. The -addr flag can override the address; this
// is a development tool, not a hardened public administration service.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"sync/atomic"
	"time"
)

// main registers the demo endpoints and starts their HTTP server.
//
// Returns: nothing during normal operation; log.Fatal terminates if serving fails.
//
// An atomic Boolean lets concurrent request handlers share the failure flag
// safely, much like Java’s AtomicBoolean. The custom request header on the
// mutation endpoints helps reject accidental browser form submissions. It is
// a development guard, not user authentication.
func main() {
	addr := flag.String("addr", "127.0.0.1:9091", "loopback listen address")
	flag.Parse()
	var failing atomic.Bool
	mux := http.NewServeMux()
	// The health callback only observes state. Concurrent /fail and /recover
	// requests update the same atomic flag without a data race.
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if failing.Load() {
			w.WriteHeader(503)
			fmt.Fprintln(w, `{"status":"down","service":"demo-api"}`)
		} else {
			fmt.Fprintln(w, `{"status":"up","service":"demo-api"}`)
		}
	})
	// This callback deliberately causes HTTP-level failure while leaving the
	// process reachable, which makes the interview demo easy to reverse.
	mux.HandleFunc("POST /fail", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Pulse-Demo") != "1" {
			http.Error(w, "missing demo header", 403)
			return
		}
		failing.Store(true)
		fmt.Fprintln(w, "Demo service is returning HTTP 503")
	})
	// Recovery changes the response back to 200. Pulse’s next successful check,
	// not this demo endpoint, is responsible for resolving the incident.
	mux.HandleFunc("POST /recover", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Pulse-Demo") != "1" {
			http.Error(w, "missing demo header", 403)
			return
		}
		failing.Store(false)
		fmt.Fprintln(w, "Demo service is returning HTTP 200")
	})
	log.Printf("Demo service: http://%s/health", *addr)
	log.Fatal((&http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}).ListenAndServe())
}
