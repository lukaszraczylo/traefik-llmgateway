package traefikllmgateway

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// deliveryLog is a client that records what reaches it, and when, relative to the upstream.
type deliveryLog struct {
	header  http.Header
	flushed chan struct{}
	events  []string
	mu      sync.Mutex
	once    sync.Once
	wrote   bool
}

func (d *deliveryLog) add(event string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.events = append(d.events, event)
}

func (d *deliveryLog) Header() http.Header { return d.header }

func (d *deliveryLog) WriteHeader(status int) {
	d.wrote = true
	var lines []string
	for k, v := range d.header {
		if k != "X-Request-Id" {
			lines = append(lines, fmt.Sprintf("%s=%v", k, v))
		}
	}
	sort.Strings(lines)
	d.add(fmt.Sprintf("header %d %s", status, strings.Join(lines, ";")))
}

func (d *deliveryLog) Write(b []byte) (int, error) {
	if !d.wrote {
		d.WriteHeader(http.StatusOK)
	}
	d.add("write " + string(b))
	return len(b), nil
}

func (d *deliveryLog) Flush() {
	d.add("flush")
	d.once.Do(func() { close(d.flushed) })
}

// recordDelivery streams one routed request whose upstream sends a role event, waits for the
// client to see it, and then sends the answer.
func recordDelivery(t *testing.T, mut func(*SmartRouterConfig)) []string {
	t.Helper()
	log := &deliveryLog{header: http.Header{}, flushed: make(chan struct{})}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, roleEvent)
		w.(http.Flusher).Flush()
		select {
		case <-log.flushed:
		case <-time.After(300 * time.Millisecond):
		}
		log.add("upstream sends the answer")
		_, _ = io.WriteString(w, textEvent+finishEvent)
	}))
	t.Cleanup(up.Close)
	b := &routerBackend{srv: up}
	cfg := routerTestConfig(b, b, b, []SmartRouterTier{{Name: "t0", MinScore: 0, Models: []string{"a1", "b1"}}})
	cfg.SmartRouters[routerName].FirstByteTimeout = "5s"
	if mut != nil {
		mut(cfg.SmartRouters[routerName])
	}
	h, _ := buildRouterGateway(t, cfg)
	h.ServeHTTP(log, newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", map[string]any{
		"model": routerName, "stream": true, "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}))
	return log.events
}
