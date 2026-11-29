package traefikllmgateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const nonObjectUpstreamBody = `[1,2,3]`

func serveNonObjectMessages(t *testing.T) (*Gateway, *httptest.ResponseRecorder) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(nonObjectUpstreamBody))
	}))
	t.Cleanup(srv.Close)
	gw := newMessagesTestGateway(t, srv.URL, "")
	body := map[string]any{"model": "claude-test", "max_tokens": 10, "messages": []any{map[string]any{"role": "user", "content": strings.Repeat("hello ", 400)}}}
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, newMessagesRequest(t, body, "x-api-key", "sk-alice"))
	return gw, rec
}

func TestMessagesPassthrough_NonObjectBodyDeliveredVerbatim(t *testing.T) {
	_, rec := serveNonObjectMessages(t)
	if rec.Code != http.StatusOK || rec.Body.String() != nonObjectUpstreamBody {
		t.Fatalf("status=%d body=%q, want 200 and the upstream body verbatim", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
}

func TestMessagesPassthrough_NonObjectBodyStillBilledEstimate(t *testing.T) {
	gw, _ := serveNonObjectMessages(t)
	tokIn, ok := gw.limiter.getCounter("user", "alice", metricTokIn, windowDay, time.Now())
	if !ok || tokIn <= 0 {
		t.Fatalf("tokin/day = %d (ok=%v), want a positive request-size estimate", tokIn, ok)
	}
}
