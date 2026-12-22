package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestShutdownCutsOpenStreams(t *testing.T) {
	var running atomic.Int64
	var accounted atomic.Bool
	started := make(chan struct{})
	stream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
		time.Sleep(20 * time.Millisecond) // stands for the accounting writes
		accounted.Store(true)
	})
	reqCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	srv := &http.Server{
		Handler:           countRequests(stream, &running),
		BaseContext:       func(net.Listener) context.Context { return reqCtx },
		ReadHeaderTimeout: time.Second,
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	resp, err := http.Get("http://" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	go func() { _, _ = io.Copy(io.Discard, resp.Body) }()
	<-started

	cut := shutdownServer(srv, &running, cancelRequests, 50*time.Millisecond, 2*time.Second, newLogger("error"))
	if cut != 1 || !accounted.Load() || running.Load() != 0 {
		t.Fatalf("cut=%d accounted=%v running=%d", cut, accounted.Load(), running.Load())
	}
}

func TestShutdownWithNothingRunningCutsNothing(t *testing.T) {
	var running atomic.Int64
	srv := &http.Server{ReadHeaderTimeout: time.Second}
	cancelled := false
	cut := shutdownServer(srv, &running, func() { cancelled = true }, time.Second, time.Second, newLogger("error"))
	if cut != 0 || cancelled {
		t.Fatalf("cut=%d cancelled=%v", cut, cancelled)
	}
}
