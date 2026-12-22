package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	traefikllmgateway "github.com/lukaszraczylo/traefik-llmgateway"
)

// countingGen returns a generation over h whose close increments *closes.
func countingGen(h http.Handler, closes *atomic.Int32) *generation {
	return newGeneration(h, func() { closes.Add(1) })
}

func okHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
}

func TestGenerationLifecycle(t *testing.T) {
	tests := []struct {
		run        func(g *generation)
		name       string
		wantCloses int32
	}{
		{name: "idle retire closes at once", run: func(g *generation) { g.retire(time.Hour) }, wantCloses: 1},
		{name: "retire waits for the running request", run: func(g *generation) {
			g.enter()
			g.retire(time.Hour)
		}, wantCloses: 0},
		{name: "last leave closes a retired generation", run: func(g *generation) {
			g.enter()
			g.enter()
			g.retire(time.Hour)
			g.leave()
			g.leave()
		}, wantCloses: 1},
		{name: "leave on a live generation keeps it open", run: func(g *generation) {
			g.enter()
			g.leave()
		}, wantCloses: 0},
		{name: "enter after retire is refused and closes nothing twice", run: func(g *generation) {
			g.retire(time.Hour)
			if g.enter() {
				t.Error("enter on a retired generation must return false")
			}
		}, wantCloses: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var closes atomic.Int32
			g := countingGen(okHandler(), &closes)
			tt.run(g)
			if got := closes.Load(); got != tt.wantCloses {
				t.Errorf("closes = %d, want %d", got, tt.wantCloses)
			}
		})
	}
}

func TestGenerationDrainTimeoutKeepsGatewayOpen(t *testing.T) {
	var closes atomic.Int32
	g := countingGen(okHandler(), &closes)
	var warned atomic.Int32
	g.overdue = func(int64) { warned.Add(1) }
	g.enter()
	g.retire(20 * time.Millisecond)
	deadline := time.Now().Add(2 * time.Second)
	for warned.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if warned.Load() == 0 {
		t.Fatal("no warning after the drain timeout")
	}
	if closes.Load() != 0 {
		t.Fatalf("closes = %d after the drain timeout, want 0", closes.Load())
	}
	g.leave()
	if closes.Load() != 1 {
		t.Errorf("closes = %d after the last leave, want 1", closes.Load())
	}
}

// TestSwapHandlerKeepsLongRequestOnOldGeneration: a request that started
// before a swap finishes on its own gateway, new requests reach the new
// one, and the old gateway closes only when the long request ends.
func TestSwapHandlerKeepsLongRequestOnOldGeneration(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	oldH := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.Header().Set("X-Gen", "old")
	})
	newH := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("X-Gen", "new") })

	var oldCloses, newCloses atomic.Int32
	sw := &swapHandler{}
	sw.cur.Store(countingGen(oldH, &oldCloses))

	longRec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		sw.ServeHTTP(longRec, httptest.NewRequest(http.MethodGet, "/", nil))
		close(done)
	}()
	<-started

	sw.swap(countingGen(newH, &newCloses), time.Hour)

	rec := httptest.NewRecorder()
	sw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := rec.Header().Get("X-Gen"); got != "new" {
		t.Errorf("request after swap served by %q, want new", got)
	}
	if oldCloses.Load() != 0 {
		t.Fatal("old gateway closed while its request was still running")
	}
	close(release)
	<-done
	if got := longRec.Header().Get("X-Gen"); got != "old" {
		t.Errorf("long request served by %q, want old", got)
	}
	if oldCloses.Load() != 1 || newCloses.Load() != 0 {
		t.Errorf("closes old=%d new=%d, want 1 and 0", oldCloses.Load(), newCloses.Load())
	}
}

// TestSwapHandlerNeverServesOnClosedGeneration races requests against
// swaps under -race. Each handler fails the test if its own gateway is
// already closed when it runs: that is the invariant formal/Gateway/Reload.lean
// proves for the packed state word.
func TestSwapHandlerNeverServesOnClosedGeneration(t *testing.T) {
	sw := &swapHandler{}
	var bad atomic.Int32
	mk := func() *generation {
		var closed atomic.Bool
		h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if closed.Load() {
				bad.Add(1)
			}
			w.WriteHeader(http.StatusNoContent)
		})
		return newGeneration(h, func() { closed.Store(true) })
	}
	sw.cur.Store(mk())

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				sw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
			}
		}()
	}
	for i := 0; i < 300; i++ {
		sw.swap(mk(), time.Hour)
	}
	close(stop)
	wg.Wait()
	if n := bad.Load(); n != 0 {
		t.Fatalf("%d requests ran on a closed generation", n)
	}
}

func TestCloseCurrentTurnsAwayLaterRequests(t *testing.T) {
	var closes atomic.Int32
	sw := &swapHandler{}
	g := countingGen(okHandler(), &closes)
	sw.cur.Store(g)
	sw.closeCurrent()
	if closes.Load() != 1 {
		t.Fatalf("closes = %d, want 1", closes.Load())
	}
	if g.enter() {
		t.Error("enter after closeCurrent must return false")
	}
	rec := httptest.NewRecorder()
	served := make(chan struct{})
	go func() {
		defer close(served)
		sw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	}()
	select {
	case <-served:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeHTTP did not return after closeCurrent")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", rec.Code)
	}
}

func TestShutStopsDrainTimer(t *testing.T) {
	var closes atomic.Int32
	g := countingGen(okHandler(), &closes)
	g.enter()
	g.retire(time.Hour)
	g.leave()
	tm := g.timer.Load()
	if tm == nil {
		t.Fatal("retire with a running request set no drain timer")
	}
	if tm.Stop() {
		t.Error("drain timer still pending after the generation closed")
	}
}

func TestParseOptionsReloadBounds(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{"defaults", nil, false},
		{"polling off", []string{"-reload-interval", "0"}, false},
		{"negative interval", []string{"-reload-interval", "-1s"}, true},
		{"zero drain", []string{"-reload-drain-timeout", "0"}, true},
		{"negative drain", []string{"-reload-drain-timeout", "-1s"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseOptions(tt.args, os.Stderr)
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// fakeBuild records each build and fails when the file holds "bad".
type fakeBuild struct {
	calls atomic.Int32
}

func (f *fakeBuild) build(raw []byte) (http.Handler, error) {
	f.calls.Add(1)
	if strings.Contains(string(raw), "bad") {
		return nil, errors.New("rejected")
	}
	body := string(raw)
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }), nil
}

func serveBody(t *testing.T, h http.Handler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	return rec.Body.String()
}

func TestReloaderAppliesOnlyChangedValidConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("one")
	fb := &fakeBuild{}
	h0, _ := fb.build([]byte("one"))
	sw := &swapHandler{}
	sw.cur.Store(newGeneration(h0, func() {}))
	r := newReloader(path, []byte("one"), fb.build, sw, time.Hour, newLogger("error"))
	fb.calls.Store(0)

	steps := []struct {
		name      string
		content   string
		wantBody  string
		polls     int // a changed file applies on its second identical read
		wantCalls int32
		force     bool
	}{
		{"same content does not rebuild", "one", "one", 1, 0, false},
		{"changed content applies", "two", "two", 2, 1, false},
		{"rejected config keeps the old gateway", "bad", "two", 2, 2, false},
		{"rejected content is retried on the next check", "bad", "two", 1, 3, false},
		{"a fixed file applies", "three", "three", 2, 4, false},
		{"applied content is not rebuilt again", "three", "three", 1, 4, false},
		{"force rebuilds unchanged content", "three", "three", 1, 5, true},
	}
	for _, s := range steps {
		write(s.content)
		for range s.polls {
			r.check(context.Background(), s.force)
		}
		if got := serveBody(t, sw); got != s.wantBody {
			t.Errorf("%s: served %q, want %q", s.name, got, s.wantBody)
		}
		if got := fb.calls.Load(); got != s.wantCalls {
			t.Errorf("%s: builds = %d, want %d", s.name, got, s.wantCalls)
		}
	}
}

func TestReloaderMissingFileKeepsServing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	fb := &fakeBuild{}
	h0, _ := fb.build([]byte("one"))
	sw := &swapHandler{}
	sw.cur.Store(newGeneration(h0, func() {}))
	r := newReloader(path, []byte("one"), fb.build, sw, time.Hour, newLogger("error"))
	r.check(context.Background(), false)
	if got := serveBody(t, sw); got != "one" {
		t.Errorf("served %q after the file vanished, want one", got)
	}
}

// TestReloadRealGateway reloads a real gateway from a config file and
// checks that the model list follows the file.
func TestReloadRealGateway(t *testing.T) {
	const tmpl = `providers:
  openai:
    type: openai
    apiKey: test-key
    models:
      - %s
groups:
  default:
    providers: []
users:
  inline:
    - name: tester
      group: default
      apiKey: test-user-key
`
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfgFor := func(model string) []byte { return []byte(strings.Replace(tmpl, "%s", model, 1)) }
	if err := os.WriteFile(path, cfgFor("model-a"), 0o600); err != nil {
		t.Fatal(err)
	}
	log := newLogger("error")
	build := gatewayBuilder(context.Background(), path, "test", log)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := build(raw)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	sw := &swapHandler{}
	sw.cur.Store(newGeneration(h, func() { closeGateway(h, log) }))
	r := newReloader(path, raw, build, sw, time.Hour, log)
	t.Cleanup(sw.closeCurrent)

	models := func() string {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer test-user-key")
		sw.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("/v1/models = %d: %s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	if body := models(); !strings.Contains(body, "model-a") {
		t.Fatalf("initial models lack model-a: %s", body)
	}
	if err := os.WriteFile(path, cfgFor("model-b"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.check(context.Background(), false)
	r.check(context.Background(), false)
	body := models()
	if !strings.Contains(body, "model-b") || strings.Contains(body, "model-a") {
		t.Fatalf("models after reload = %s, want model-b only", body)
	}
}

// TestGatewayBuilderRejectsUnknownField keeps the strict decode on reload.
func TestGatewayBuilderRejectsUnknownField(t *testing.T) {
	build := gatewayBuilder(context.Background(), "config.yaml", "test", newLogger("error"))
	if _, err := build([]byte("providers: {}\nnotAField: 1\n")); err == nil {
		t.Fatal("unknown field accepted on reload")
	}
}

var _ http.Handler = (*traefikllmgateway.Gateway)(nil)

// drainCounter is a gateway stand-in that counts DrainIdleStreams calls.
type drainCounter struct {
	http.Handler
	drains atomic.Int32
}

func (d *drainCounter) DrainIdleStreams() { d.drains.Add(1) }

func TestIdleStreamsDrainedOnRetireAndShutdown(t *testing.T) {
	old := &drainCounter{Handler: okHandler()}
	sw := &swapHandler{}
	sw.cur.Store(newGeneration(old, func() {}))
	g := sw.cur.Load()
	g.enter() // a request is still running, so the close waits for it
	sw.swap(newGeneration(okHandler(), func() {}), time.Hour)
	if old.drains.Load() != 1 {
		t.Errorf("retired gateway drains = %d, want 1: its idle MCP streams would hold it open", old.drains.Load())
	}
	g.leave()

	cur := &drainCounter{Handler: okHandler()}
	sw.cur.Store(newGeneration(cur, func() {}))
	sw.drainIdleStreams()
	if cur.drains.Load() != 1 {
		t.Errorf("serving gateway drains = %d, want 1 on shutdown", cur.drains.Load())
	}
}

// fakeRedis stands in for the shared Redis client: closing it makes later use fail, as in a real closed pool.
type fakeRedis struct {
	closed atomic.Bool
	writes atomic.Int32
	failed atomic.Int32
}

func (f *fakeRedis) incr() {
	if f.closed.Load() {
		f.failed.Add(1)
		return
	}
	f.writes.Add(1)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestGenerationOutlivingDrainTimeoutStaysOpen: a request that runs past the drain timeout still reaches its
// Redis-backed state, and the generation closes only after that request leaves.
func TestGenerationOutlivingDrainTimeoutStaysOpen(t *testing.T) {
	redis := &fakeRedis{}
	var closes atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		redis.incr()
		w.WriteHeader(http.StatusNoContent)
	})
	oldGen := newGeneration(h, func() { closes.Add(1); redis.closed.Store(true) })
	var warned atomic.Int32
	oldGen.overdue = func(int64) { warned.Add(1) }
	sw := &swapHandler{}
	sw.cur.Store(oldGen)

	done := make(chan struct{})
	rec := httptest.NewRecorder()
	go func() {
		sw.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		close(done)
	}()
	<-started
	sw.swap(newGeneration(okHandler(), func() {}), 15*time.Millisecond)

	waitFor(t, "the overdue warning", func() bool { return warned.Load() >= 1 })
	if closes.Load() != 0 {
		t.Fatalf("generation closed %d times under a running request", closes.Load())
	}
	close(release)
	<-done
	if redis.writes.Load() != 1 || redis.failed.Load() != 0 {
		t.Errorf("request after the timeout: writes=%d failed=%d, want 1 and 0", redis.writes.Load(), redis.failed.Load())
	}
	if closes.Load() != 1 {
		t.Errorf("closes = %d after the last request left, want 1", closes.Load())
	}
}

func TestGenerationWarnsRepeatedlyWithRunningCount(t *testing.T) {
	var closes atomic.Int32
	g := countingGen(okHandler(), &closes)
	var mu sync.Mutex
	var counts []int64
	g.overdue = func(n int64) {
		mu.Lock()
		counts = append(counts, n)
		mu.Unlock()
	}
	g.enter()
	g.enter()
	g.retire(10 * time.Millisecond)
	waitFor(t, "two warnings", func() bool { mu.Lock(); defer mu.Unlock(); return len(counts) >= 2 })
	g.leave()
	g.leave()
	if closes.Load() != 1 {
		t.Fatalf("closes = %d, want 1", closes.Load())
	}
	mu.Lock()
	n := len(counts)
	first := counts[0]
	mu.Unlock()
	if first != 2 {
		t.Errorf("first warning counted %d running requests, want 2", first)
	}
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(counts) != n {
		t.Errorf("warnings continued after the generation closed: %d then %d", n, len(counts))
	}
}

func TestGenerationNoWarningWhenDrainedInTime(t *testing.T) {
	var closes atomic.Int32
	g := countingGen(okHandler(), &closes)
	var warned atomic.Int32
	g.overdue = func(int64) { warned.Add(1) }
	g.enter()
	g.retire(20 * time.Millisecond)
	g.leave()
	time.Sleep(60 * time.Millisecond)
	if warned.Load() != 0 || closes.Load() != 1 {
		t.Errorf("warned=%d closes=%d, want 0 and 1", warned.Load(), closes.Load())
	}
}

// TestLoggedGenerationWarnsWhenOverdue covers the generation that main installs first: its first replacement must warn too.
func TestLoggedGenerationWarnsWhenOverdue(t *testing.T) {
	g := loggedGeneration(okHandler(), newLogger("info"), 10*time.Millisecond)
	g.enter()
	out := captureTelemetryStderr(t, func() {
		// Called directly: a timer callback could still log while captureTelemetryStderr restores os.Stderr.
		g.overdue(1)
	})
	if !strings.Contains(out, "still has 1 running requests") {
		t.Errorf("no overdue warning from the initial generation: %q", out)
	}
}

const reloadTargetMarker = "DUMMY-RELOAD-TARGET-0006"

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() { os.Stderr = orig }()
	fn()
	_ = w.Close()
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

func TestReloadRejectionLog_OmitsTargetCredential(t *testing.T) {
	const tmpl = `providers:
  openai:
    type: openai
    apiKey: test-key
    models:
      - model-a
mcpServers:
  alpha:
    url: "%s"
`
	for name, raw := range map[string]string{
		"mistyped scheme": "htps://mcp.invalid/mcp?api-key=" + reloadTargetMarker,
		"unparseable":     "https://u:" + reloadTargetMarker + "@mcp.invalid:99x/mcp",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(strings.Replace(tmpl, "%s", raw, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
			log := newLogger("error")
			build := gatewayBuilder(context.Background(), path, "test", log)
			sw := &swapHandler{}
			sw.cur.Store(newGeneration(okHandler(), func() {}))
			r := newReloader(path, []byte("previous"), build, sw, time.Hour, log)
			t.Cleanup(sw.closeCurrent)
			out := captureStderr(t, func() {
				r.check(context.Background(), false)
				r.check(context.Background(), false)
			})
			if !strings.Contains(out, "rejected") {
				t.Fatalf("precondition: no rejection logged: %q", out)
			}
			if strings.Contains(out, reloadTargetMarker) {
				t.Errorf("rejection log carries the target credential: %q", out)
			}
		})
	}
}

// TestReloadFailureShowsOnMetrics follows the gauge through a rejected file, a
// fix, a revert to the serving content and a missing file.
func TestReloadFailureShowsOnMetrics(t *testing.T) {
	const good = `providers:
  openai:
    type: openai
    apiKey: test-key
    models:
      - %s
metrics:
  enabled: true
groups:
  default:
    providers: []
users:
  inline:
    - name: tester
      group: default
      apiKey: test-admin-key
      admin: true
`
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfgFor := func(model string) []byte { return []byte(strings.Replace(good, "%s", model, 1)) }
	write := func(raw []byte) {
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	raw := cfgFor("model-a")
	write(raw)
	log := newLogger("error")
	build := gatewayBuilder(context.Background(), path, "test", log)
	h, err := build(raw)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	sw := &swapHandler{}
	sw.cur.Store(newGeneration(h, func() { closeGateway(h, log) }))
	t.Cleanup(sw.closeCurrent)
	r := newReloader(path, raw, build, sw, time.Hour, log)
	srv := httptest.NewUnstartedServer(sw)
	srv.Config.BaseContext = func(net.Listener) context.Context { return r.context(context.Background()) }
	srv.Start()
	t.Cleanup(srv.Close)

	expect := func(step, want string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.URL+"/metrics", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer test-admin-key")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), "\nllmgateway_config_reload_failed "+want+"\n") {
			t.Fatalf("%s: want gauge %s, status %d, body:\n%s", step, want, resp.StatusCode, body)
		}
	}
	// A polled change applies on the second identical read.
	poll := func() {
		r.check(context.Background(), false)
		r.check(context.Background(), false)
	}

	expect("startup", "0")
	write([]byte("unknownKey: true\n"))
	poll()
	expect("rejected file", "1")
	write(cfgFor("model-b"))
	poll()
	expect("fixed file", "0")
	write([]byte("unknownKey: true\n"))
	poll()
	write(cfgFor("model-b"))
	poll()
	expect("reverted to the serving content", "0")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	poll()
	expect("missing file", "1")
	write(cfgFor("model-b"))
	poll()
	expect("file back", "0")
}
