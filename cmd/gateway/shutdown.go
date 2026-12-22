package main

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"
)

const (
	// cutGrace is how long cancelled requests get to write their accounting.
	cutGrace = 5 * time.Second
	// closeGrace is how long a request blocked on its client gets after the connection closes.
	closeGrace = time.Second
	drainPoll  = 10 * time.Millisecond
)

// countRequests keeps running at the number of requests inside next.
func countRequests(next http.Handler, running *atomic.Int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		running.Add(1)
		defer running.Add(-1)
		next.ServeHTTP(w, r)
	})
}

// shutdownServer drains srv for timeout, then cancels the requests still running and returns how many there were.
func shutdownServer(srv *http.Server, running *atomic.Int64, cancelRequests context.CancelFunc,
	timeout, grace time.Duration, log *logger,
) int64 {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.error("shutdown: %v", err)
	}
	cut := running.Load()
	if cut == 0 {
		return 0
	}
	log.warn("shutdown: cut %d requests still running after %s", cut, timeout)
	cancelRequests()
	if waitIdle(running, grace) {
		return cut
	}
	// A write to a client that stopped reading ignores the context.
	if err := srv.Close(); err != nil {
		log.error("shutdown: close: %v", err)
	}
	if !waitIdle(running, closeGrace) {
		log.error("shutdown: %d requests did not end; their accounting may be lost", running.Load())
	}
	return cut
}

func waitIdle(running *atomic.Int64, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for running.Load() > 0 {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(drainPoll)
	}
	return true
}
