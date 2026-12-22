package traefikllmgateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const deadlineBody = `{"model":"openai/m1","max_tokens":5,"messages":[{"role":"user","content":"x"}]}`

func TestMaxTotalDuration(t *testing.T) {
	slow := func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, upstreamReply)
		}
	}
	for _, tc := range []struct {
		key    string
		status int
	}{{"100ms", 504}, {"", 200}, {"0", 200}, {"10s", 200}} {
		t.Run(tc.key, func(t *testing.T) {
			gw, sink := newLogGateway(t, slow, func(c *Config) { c.MaxTotalDuration = tc.key })
			rec := httptest.NewRecorder()
			gw.ServeHTTP(rec, logRequest("POST", "/v1/messages", "sk-alice-secret", deadlineBody))
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			line := sink.one(t)
			if line["status"] != float64(tc.status) {
				t.Errorf("line = %v", line)
			}
			if tc.status == 504 {
				if !strings.Contains(rec.Body.String(), `"type":"error"`) || strings.Count(rec.Body.String(), "\n") != 1 {
					t.Errorf("body = %q, want one Anthropic error", rec.Body.String())
				}
				if line["outcome"] != "deadline" || line["clientCanceled"] != false {
					t.Errorf("line = %v, want a deadline and no client cancel", line)
				}
				if ev := gw.events.ring.snapshot(1); len(ev) != 1 || ev[0].Kind != eventKindTimeout {
					t.Errorf("events = %+v", ev)
				}
			}
		})
	}
}

func TestMaxTotalDuration_StartedStreamIsNotCut(t *testing.T) {
	gw, sink := newLogGateway(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(300 * time.Millisecond)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}, func(c *Config) { c.MaxTotalDuration = "100ms" })
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, logRequest("POST", "/openai/v1/chat/completions", "sk-alice-secret", `{"model":"m1","stream":true}`))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "[DONE]") {
		t.Errorf("status %d body %q", rec.Code, rec.Body.String())
	}
	if line := sink.one(t); line["outcome"] != "ok" {
		t.Errorf("line = %v", line)
	}
}

func TestDeadlineGuard_OneWinner(t *testing.T) {
	_, g := startDeadline(context.Background(), time.Hour)
	first, second := g.commit(), g.commit()
	if !first || !second || g.fired() {
		t.Error("a committed guard must stay committed")
	}
	g.stop()
	ctx, g := startDeadline(context.Background(), time.Millisecond)
	<-ctx.Done()
	if g.commit() || !g.fired() {
		t.Error("a fired guard must refuse the write")
	}
	g.stop()
}
