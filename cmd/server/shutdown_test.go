package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"
)

// startSlow serves one handler that takes `work` to answer, and returns once a
// request to it is in flight.
func startSlow(t *testing.T, work time.Duration) (*http.Server, <-chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		time.Sleep(work)
		_, _ = io.WriteString(w, "done")
	})}
	go func() { _ = srv.Serve(ln) }()

	result := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		result <- err
	}()
	<-started
	return srv, result
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))
var noSockets = func(context.Context) bool { return true }
var zero = func() int64 { return 0 }

// A call longer than the old fixed 15s HTTP wait must finish when the grace
// allows it: the provider bills it whether or not the caller gets the answer.
func TestDrainWaitsForInFlightHTTPUpToGrace(t *testing.T) {
	srv, result := startSlow(t, 600*time.Millisecond)
	if !drainAll(quiet, srv, noSockets, zero, 3*time.Second) {
		t.Error("drain reported unclean with the request inside the grace")
	}
	if err := <-result; err != nil {
		t.Errorf("in-flight request cut: %v", err)
	}
}

func TestDrainGivesUpAtGrace(t *testing.T) {
	srv, _ := startSlow(t, 5*time.Second)
	start := time.Now()
	if drainAll(quiet, srv, noSockets, zero, 200*time.Millisecond) {
		t.Error("drain reported clean with a request still running")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("drain took %v; the grace is the whole wait", took)
	}
}

// HTTP and sockets share one deadline: time spent on HTTP is not given again
// to the sockets.
func TestDrainSharesOneDeadline(t *testing.T) {
	srv, _ := startSlow(t, 400*time.Millisecond)
	var socketBudget time.Duration
	drain := func(ctx context.Context) bool {
		d, _ := ctx.Deadline()
		socketBudget = time.Until(d)
		return true
	}
	drainAll(quiet, srv, drain, zero, time.Second)
	if socketBudget > 700*time.Millisecond {
		t.Errorf("sockets got %v after HTTP took ~400ms of a 1s grace", socketBudget)
	}
}
