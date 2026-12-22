package traefikllmgateway

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func estimateLogOf(t *testing.T, usageChunk string) string {
	t.Helper()
	gw := newResidualGateway(t, providerTypeOpenAI, "gpt-5", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 5; i++ {
			_, _ = io.WriteString(w, sseTestChunk)
		}
		if usageChunk != "" {
			_, _ = io.WriteString(w, usageChunk)
		}
	})
	return captureStderr(t, func() {
		residualPost(gw, "/up/v1/native-endpoint", `{"model":"gpt-5","stream":true,"messages":[]}`)
	})
}

func TestPassthroughSSE_EstimateLogNamesOnlyEstimatedParts(t *testing.T) {
	t.Run("completion only", func(t *testing.T) {
		out := estimateLogOf(t, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":42,\"completion_tokens\":0}}\n\n")
		if !strings.Contains(out, "logged as estimated (completion tokens estimated from the stream event count)") {
			t.Errorf("log = %q, want a completion-only estimate", out)
		}
		if strings.Contains(out, "prompt tokens estimated") {
			t.Errorf("log claims the prompt was estimated: %q", out)
		}
	})
	t.Run("prompt and completion", func(t *testing.T) {
		out := estimateLogOf(t, "")
		if !strings.Contains(out, "prompt tokens estimated from the request size") || !strings.Contains(out, "completion tokens estimated from the stream event count") {
			t.Errorf("log = %q, want both parts named", out)
		}
	})
}

const sseTestChunk = "data: {\"id\":\"c1\",\"model\":\"gpt-5\",\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"

func newSSEEstimateGateway(t *testing.T, upstream http.HandlerFunc) *Gateway {
	t.Helper()
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: "openai", BaseURL: srv.URL, APIKey: "sk-up"}}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: &LimitsConfig{}}}}
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw, ok := h.(*Gateway)
	if !ok {
		t.Fatal("handler is not *Gateway")
	}
	gw.limiter.spawn = func(f func()) { f() }
	return gw
}

func postSSE(gw *Gateway) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/native-endpoint", strings.NewReader(`{"model":"gpt-5","stream":true,"messages":[]}`))
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	return rec
}

func tokOutOf(gw *Gateway) int64 {
	v, _ := gw.limiter.getCounter("user", "alice", metricTokOut, windowDay, time.Now())
	return v
}

func TestPassthroughSSE_NoUsageChunkBillsEstimatedCompletion(t *testing.T) {
	gw := newSSEEstimateGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 30; i++ {
			_, _ = io.WriteString(w, sseTestChunk)
		}
	})
	if rec := postSSE(gw); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	got := tokOutOf(gw)
	if got < 30 || got > 31 {
		t.Errorf("tokout = %d, want 30..31 (one per data event)", got)
	}
	if cost, _ := gw.limiter.getCounter("user", "alice", metricCost, windowDay, time.Now()); cost <= 0 {
		t.Errorf("cost = %d, want > 0", cost)
	}
}

func TestPassthroughSSE_ReportedUsageWins(t *testing.T) {
	gw := newSSEEstimateGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 30; i++ {
			_, _ = io.WriteString(w, sseTestChunk)
		}
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[],\"usage\":{\"prompt_tokens\":42,\"completion_tokens\":9}}\n\ndata: [DONE]\n\n")
	})
	postSSE(gw)
	if got := tokOutOf(gw); got != 9 {
		t.Errorf("tokout = %d, want 9 (reported)", got)
	}
	if got, _ := gw.limiter.getCounter("user", "alice", metricTokIn, windowDay, time.Now()); got != 42 {
		t.Errorf("tokin = %d, want 42 (reported)", got)
	}
}

func TestPassthroughSSE_HangupBeforeUsageBillsEstimate(t *testing.T) {
	gw := newSSEEstimateGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 5; i++ {
			_, _ = io.WriteString(w, sseTestChunk)
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
	})
	front := httptest.NewServer(gw)
	defer front.Close()

	req, _ := http.NewRequest(http.MethodPost, front.URL+"/openai/v1/native-endpoint", strings.NewReader(`{"model":"gpt-5","stream":true,"messages":[]}`))
	req.Header.Set("Authorization", "Bearer sk-alice")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rd := bufio.NewReader(resp.Body)
	for i := 0; i < 5; i++ {
		for {
			line, rerr := rd.ReadString('\n')
			if rerr != nil {
				t.Fatalf("read: %v", rerr)
			}
			if line == "\n" {
				break
			}
		}
	}
	_ = resp.Body.Close()

	deadline := time.Now().Add(3 * time.Second)
	for tokOutOf(gw) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := tokOutOf(gw); got < 1 || got > 6 {
		t.Errorf("tokout = %d, want 1..6 after a client hang-up", got)
	}
}

func TestPassthroughJSON_NoUsageStaysNoOp(t *testing.T) {
	gw := newSSEEstimateGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"file-1","object":"file"}`)
	})
	if rec := postSSE(gw); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := tokOutOf(gw); got != 0 {
		t.Errorf("tokout = %d, want 0", got)
	}
	if got, _ := gw.limiter.getCounter("user", "alice", metricTokIn, windowDay, time.Now()); got != 0 {
		t.Errorf("tokin = %d, want 0", got)
	}
}

func TestSSEAccountingBuffer_CountsDataEvents(t *testing.T) {
	var b sseAccountingBuffer
	_, _ = b.Write([]byte(sseTestChunk + sseTestChunk))
	_, _ = b.Write([]byte(": keepalive\n\n"))
	_, _ = b.Write([]byte("data: [DONE]\n\n"))
	if b.events != 3 {
		t.Errorf("events = %d, want 3", b.events)
	}
}

func TestPassthroughSSE_ReportedPromptWithoutCompletionKeptWithoutRequestBody(t *testing.T) {
	gw := newSSEEstimateGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"model\":\"gpt-5\",\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":0}}\n\n")
	})
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/native-endpoint", nil)
	req.Header.Set("Authorization", "Bearer sk-alice")
	gw.ServeHTTP(httptest.NewRecorder(), req)
	if got, _ := gw.limiter.getCounter("user", "alice", metricTokIn, windowDay, time.Now()); got != 7 {
		t.Errorf("tokin = %d, want 7 (reported prompt usage must not be dropped)", got)
	}
}

func geminiThoughtsBody() string {
	return `{"candidates":[{"content":{"parts":[{"text":"hi"}]}}],"usageMetadata":{"promptTokenCount":700,"candidatesTokenCount":60,"thoughtsTokenCount":29940},"modelVersion":"gemini-x"}`
}

func TestPassthroughGemini_ThoughtsTokensBilledAsCompletion(t *testing.T) {
	gw := newResidualGateway(t, providerTypeGemini, "gemini-x", jsonUpstream(geminiThoughtsBody))
	residualPost(gw, "/up/v1beta/models/gemini-x:generateContent", `{"contents":[]}`)
	in, out := residualCounters(gw)
	if in != residualPrompt || out != residualCompletion {
		t.Fatalf("tokens in/out = %d/%d, want %d/%d", in, out, residualPrompt, residualCompletion)
	}
}

func TestPassthroughGeminiSSE_ThoughtsTokensBilledAsCompletion(t *testing.T) {
	gw := newResidualGateway(t, providerTypeGemini, "gemini-x", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+geminiThoughtsBody()+"\n\n")
	})
	residualPost(gw, "/up/v1beta/models/gemini-x:streamGenerateContent?alt=sse", `{"contents":[]}`)
	in, out := residualCounters(gw)
	if in != residualPrompt || out != residualCompletion {
		t.Fatalf("tokens in/out = %d/%d, want %d/%d", in, out, residualPrompt, residualCompletion)
	}
}

const (
	residualPrompt     = 700
	residualCompletion = 30000
	residualDailyLimit = 20000
)

func newResidualGateway(t *testing.T, providerType, model string, upstream http.HandlerFunc) *Gateway {
	t.Helper()
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"up": {Type: providerType, BaseURL: srv.URL, APIKey: "sk-up", Models: []string{model}}}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: &LimitsConfig{TokensPerDay: residualDailyLimit}}}}
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw, ok := h.(*Gateway)
	if !ok {
		t.Fatal("handler is not *Gateway")
	}
	gw.limiter.spawn = func(f func()) { f() }
	return gw
}

func residualPost(gw *Gateway, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-alice")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	return rec
}

func residualCounters(gw *Gateway) (int64, int64) {
	in, _ := gw.limiter.getCounter("user", "alice", metricTokIn, windowDay, time.Now())
	out, _ := gw.limiter.getCounter("user", "alice", metricTokOut, windowDay, time.Now())
	return in, out
}

func jsonUpstream(body func() string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body())
	}
}

func overCapFiller() string { return strings.Repeat("a", maxAccountingTeeBytes+200<<10) }

func TestPassthroughJSON_OverTeeCapBillsReportedUsageFromTail(t *testing.T) {
	gw := newResidualGateway(t, providerTypeOpenAI, "gpt-5", jsonUpstream(func() string {
		return `{"id":"c1","model":"gpt-5","choices":[{"message":{"content":"` + overCapFiller() + `"}}],"usage":{"prompt_tokens":700,"completion_tokens":30000}}`
	}))
	if rec := residualPost(gw, "/up/v1/native-endpoint", `{"model":"gpt-5","messages":[]}`); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	in, out := residualCounters(gw)
	if in != residualPrompt || out != residualCompletion {
		t.Fatalf("tokens in/out = %d/%d, want %d/%d", in, out, residualPrompt, residualCompletion)
	}
	if rec := residualPost(gw, "/up/v1/native-endpoint", `{"model":"gpt-5","messages":[]}`); rec.Code != http.StatusTooManyRequests {
		t.Errorf("second request status = %d, want 429", rec.Code)
	}
}

func TestPassthroughJSON_OverTeeCapGeminiUsageMetadataFromTail(t *testing.T) {
	gw := newResidualGateway(t, providerTypeGemini, "gemini-x", jsonUpstream(func() string {
		return `{"candidates":[{"content":{"parts":[{"text":"` + overCapFiller() + `"}]}}],"usageMetadata":{"promptTokenCount":700,"candidatesTokenCount":30000},"modelVersion":"gemini-x"}`
	}))
	if rec := residualPost(gw, "/up/v1beta/models/gemini-x:generateContent", `{"contents":[]}`); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	in, out := residualCounters(gw)
	if in != residualPrompt || out != residualCompletion {
		t.Fatalf("tokens in/out = %d/%d, want %d/%d", in, out, residualPrompt, residualCompletion)
	}
}

func TestPassthroughJSON_UsageTextInsideStringNotParsed(t *testing.T) {
	gw := newResidualGateway(t, providerTypeOpenAI, "gpt-5", jsonUpstream(func() string {
		fake := `{\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}`
		return `{"model":"gpt-5","choices":[{"message":{"content":"` + overCapFiller() + `"}}],"usage":{"prompt_tokens":700,"completion_tokens":30000},"note":"` + fake + `"}`
	}))
	residualPost(gw, "/up/v1/native-endpoint", `{"model":"gpt-5","messages":[]}`)
	in, out := residualCounters(gw)
	if in != residualPrompt || out != residualCompletion {
		t.Fatalf("tokens in/out = %d/%d, want %d/%d", in, out, residualPrompt, residualCompletion)
	}
}

func TestPassthroughJSON_OverTeeCapWithoutUsageKeepsPromptEstimate(t *testing.T) {
	gw := newResidualGateway(t, providerTypeOpenAI, "gpt-5", jsonUpstream(func() string {
		return `{"model":"gpt-5","data":[{"b64_json":"` + overCapFiller() + `"}]}`
	}))
	body := `{"model":"gpt-5","prompt":"` + strings.Repeat("p", 400) + `"}`
	residualPost(gw, "/up/v1/native-endpoint", body)
	in, out := residualCounters(gw)
	if want := estimatePromptTokens(int64(len(body))); in != want {
		t.Errorf("tokin = %d, want request-size estimate %d", in, want)
	}
	if out != 0 {
		t.Errorf("tokout = %d, want 0", out)
	}
}

func TestPassthroughJSON_UsageStraddlingTeeCapBilled(t *testing.T) {
	gw := newResidualGateway(t, providerTypeOpenAI, "gpt-5", jsonUpstream(func() string {
		pre := `{"model":"gpt-5","c":"` + strings.Repeat("a", maxAccountingTeeBytes-20-len(`{"model":"gpt-5","c":"`)) + `"`
		return pre + `,"usage":{"prompt_tokens":700,"completion_tokens":30000}}`
	}))
	residualPost(gw, "/up/v1/native-endpoint", `{"model":"gpt-5","messages":[]}`)
	in, out := residualCounters(gw)
	if in != residualPrompt || out != residualCompletion {
		t.Fatalf("tokens in/out = %d/%d, want %d/%d", in, out, residualPrompt, residualCompletion)
	}
}

func TestPassthroughJSON_EchoedUsageAfterRealOneIgnored(t *testing.T) {
	gw := newResidualGateway(t, providerTypeOpenAI, "gpt-5", jsonUpstream(func() string {
		return `{"model":"gpt-5","c":"` + overCapFiller() + `","usage":{"prompt_tokens":700,"completion_tokens":30000},"metadata":{"usage":"x"}}`
	}))
	residualPost(gw, "/up/v1/native-endpoint", `{"model":"gpt-5","messages":[]}`)
	in, out := residualCounters(gw)
	if in != residualPrompt || out != residualCompletion {
		t.Fatalf("tokens in/out = %d/%d, want %d/%d", in, out, residualPrompt, residualCompletion)
	}
}

func TestPassthroughJSON_EchoedObjectAfterRealUsageIgnored(t *testing.T) {
	gw := newResidualGateway(t, providerTypeOpenAI, "gpt-5", jsonUpstream(func() string {
		return `{"model":"gpt-5","c":"` + overCapFiller() + `","usage":{"prompt_tokens":700,"completion_tokens":30000},"tool":{"usage":{"prompt_tokens":1,"completion_tokens":9000000}}}`
	}))
	residualPost(gw, "/up/v1/native-endpoint", `{"model":"gpt-5","messages":[]}`)
	in, out := residualCounters(gw)
	if in != residualPrompt || out != residualCompletion {
		t.Fatalf("tokens in/out = %d/%d, want %d/%d", in, out, residualPrompt, residualCompletion)
	}
}

func TestPassthroughJSON_UsageInHeadBilled(t *testing.T) {
	gw := newResidualGateway(t, providerTypeOpenAI, "gpt-5", jsonUpstream(func() string {
		return `{"model":"gpt-5","usage":{"prompt_tokens":700,"completion_tokens":30000},"c":"` + overCapFiller() + `"}`
	}))
	residualPost(gw, "/up/v1/native-endpoint", `{"model":"gpt-5","messages":[]}`)
	in, out := residualCounters(gw)
	if in != residualPrompt || out != residualCompletion {
		t.Fatalf("tokens in/out = %d/%d, want %d/%d", in, out, residualPrompt, residualCompletion)
	}
}

func TestPassthroughJSON_HangupAfterEchoedObjectKeepsHeadUsage(t *testing.T) {
	gw := newResidualGateway(t, providerTypeOpenAI, "gpt-5", func(w http.ResponseWriter, r *http.Request) {
		body := `{"model":"gpt-5","usage":{"prompt_tokens":6,"completion_tokens":10000},"c":"` + overCapFiller() + `","echo":{"usage":{"prompt_tokens":1,"completion_tokens":0}}`
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)+1000))
		_, _ = io.WriteString(w, body)
	})
	residualPost(gw, "/up/v1/native-endpoint", `{"model":"gpt-5","messages":[]}`)
	in, out := residualCounters(gw)
	if in != 6 || out != 10000 {
		t.Fatalf("tokens in/out = %d/%d, want 6/10000", in, out)
	}
}

func TestPassthroughJSON_OverTeeCapGeminiArrayReplyBilled(t *testing.T) {
	gw := newResidualGateway(t, providerTypeGemini, "gemini-x", jsonUpstream(func() string {
		return `[{"candidates":[{"content":{"parts":[{"text":"` + overCapFiller() + `"}]}}],"usageMetadata":{"promptTokenCount":700,"candidatesTokenCount":30000},"modelVersion":"gemini-x"}]`
	}))
	residualPost(gw, "/up/v1beta/models/gemini-x:streamGenerateContent", `{"contents":[]}`)
	in, out := residualCounters(gw)
	if in != residualPrompt || out != residualCompletion {
		t.Fatalf("tokens in/out = %d/%d, want %d/%d", in, out, residualPrompt, residualCompletion)
	}
}

const (
	responsesJSONBody = `{"id":"resp_1","model":"gpt-5","usage":{"input_tokens":1000,"output_tokens":50000,"input_tokens_details":{"cached_tokens":200}}}`
	geminiArrayBody   = `[{"candidates":[{"content":{"parts":[{"text":"a"}]}}]},{"candidates":[],"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":50000,"cachedContentTokenCount":200},"modelVersion":"gemini-2.5"}]`
	responsesSSEBody  = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"model\":\"gpt-5\",\"usage\":null}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"gpt-5\",\"usage\":{\"input_tokens\":1000,\"output_tokens\":50000,\"input_tokens_details\":{\"cached_tokens\":200}}}}\n\n"
	geminiSSEBody = "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"a\"}]}}],\"usageMetadata\":{\"promptTokenCount\":1000,\"candidatesTokenCount\":10}}\n\n" +
		"data: {\"candidates\":[],\"usageMetadata\":{\"promptTokenCount\":1000,\"candidatesTokenCount\":50000,\"cachedContentTokenCount\":200},\"modelVersion\":\"gemini-2.5\"}\n\n"
	chatSSEBody = "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":50000}}\n\n" +
		"data: [DONE]\n\n"
)

func TestExtractPassthroughUsage_OpenAIResponsesShape(t *testing.T) {
	u, model, err := extractPassthroughUsage(providerTypeOpenAI, "p", []byte(responsesJSONBody))
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if u.prompt != 1000 || u.completion != 50000 || u.cached != 200 || model != "gpt-5" {
		t.Errorf("got %+v model %q, want 1000/50000 cached 200 gpt-5", u, model)
	}
}

func TestExtractPassthroughUsage_GeminiJSONArray(t *testing.T) {
	u, model, err := extractPassthroughUsage(providerTypeGemini, "p", []byte(geminiArrayBody))
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if u.prompt != 1000 || u.completion != 50000 || u.cached != 200 || model != "gemini-2.5" {
		t.Errorf("got %+v model %q, want 1000/50000 cached 200 gemini-2.5", u, model)
	}
}

func TestExtractPassthroughUsage_GeminiJSONArray_Truncated(t *testing.T) {
	u, model, _ := extractPassthroughUsage(providerTypeGemini, "p", []byte(geminiArrayBody[:len(geminiArrayBody)-30]))
	if u.total() != 0 || model != "unknown/p" {
		t.Errorf("got %+v model %q, want zero usage and fallback model", u, model)
	}
}

func TestExtractPassthroughUsage_ChatShapeUnchanged(t *testing.T) {
	u, model, err := extractPassthroughUsage(providerTypeOpenAI, "p", []byte(`{"model":"m","usage":{"prompt_tokens":7,"completion_tokens":3,"input_tokens":99,"output_tokens":99}}`))
	if err != nil || u.prompt != 7 || u.completion != 3 || model != "m" {
		t.Errorf("got %+v model %q err %v, want 7/3 m", u, model, err)
	}
}

func TestExtractPassthroughUsage_AnthropicShapeUnchanged(t *testing.T) {
	u, _, err := extractPassthroughUsage(providerTypeAnthropic, "p", []byte(`{"model":"m","usage":{"input_tokens":10,"output_tokens":4,"cache_read_input_tokens":5,"cache_creation_input_tokens":2}}`))
	if err != nil || u.prompt != 17 || u.completion != 4 || u.cached != 5 || u.cacheWrite != 2 {
		t.Errorf("got %+v err %v, want prompt 17 completion 4 cached 5 write 2", u, err)
	}
}

func TestParseSSEUsageChunk_OpenAIResponsesCompleted(t *testing.T) {
	u, model := parseSSEUsageChunk(providerTypeOpenAI, []byte(responsesSSEBody))
	if u.prompt != 1000 || u.completion != 50000 || u.cached != 200 || model != "gpt-5" {
		t.Errorf("got %+v model %q, want 1000/50000 cached 200 gpt-5", u, model)
	}
}

func TestParseSSEUsageChunk_GeminiUsageMetadata(t *testing.T) {
	u, model := parseSSEUsageChunk(providerTypeGemini, []byte(geminiSSEBody))
	if u.prompt != 1000 || u.completion != 50000 || u.cached != 200 || model != "gemini-2.5" {
		t.Errorf("got %+v model %q, want last chunk 1000/50000 cached 200 gemini-2.5", u, model)
	}
}

func TestPassthroughUsageShapes_BillReportedTokens(t *testing.T) {
	tests := []struct {
		name, provType, path, ctype, body string
	}{
		{"responses json", "openai", "/openai/v1/responses", "application/json", responsesJSONBody},
		{"responses sse", "openai", "/openai/v1/responses", "text/event-stream", responsesSSEBody},
		{"chat sse", "openai", "/openai/v1/chat/completions", "text/event-stream", chatSSEBody},
		{"gemini json array", "gemini", "/gemini/v1beta/models/gemini-2.5:streamGenerateContent", "application/json", geminiArrayBody},
		{"gemini sse", "gemini", "/gemini/v1beta/models/gemini-2.5:streamGenerateContent?alt=sse", "text/event-stream", geminiSSEBody},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tt.ctype)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			cfg := CreateConfig()
			cfg.Providers = map[string]*ProviderConfig{tt.provType: {Type: tt.provType, BaseURL: srv.URL, APIKey: "sk-up"}}
			cfg.Groups = map[string]*GroupConfig{"default": {}}
			cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: &LimitsConfig{}}}}
			h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			gw, ok := h.(*Gateway)
			if !ok {
				t.Fatal("handler is not *Gateway")
			}
			gw.limiter.spawn = func(f func()) { f() }

			req := httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(`{"model":"m","input":"hi"}`))
			req.Header.Set("Authorization", "Bearer sk-alice")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
			}
			if rec.Body.String() != tt.body {
				t.Errorf("client body altered")
			}
			tokIn, _ := gw.limiter.getCounter("user", "alice", metricTokIn, windowDay, time.Now())
			tokOut, _ := gw.limiter.getCounter("user", "alice", metricTokOut, windowDay, time.Now())
			if tokIn != 1000 || tokOut != 50000 {
				t.Errorf("tokin/tokout = %d/%d, want 1000/50000", tokIn, tokOut)
			}
		})
	}
}

func TestCappedAccountingBuffer_KeepsBoundedRollingTailAfterCap(t *testing.T) {
	c := &cappedAccountingBuffer{}
	chunk := bytes.Repeat([]byte("x"), 32<<10)
	total := 0
	for total <= maxAccountingTeeBytes+3*sseAccountingTailBytes {
		if n, err := c.Write(chunk); n != len(chunk) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
		total += len(chunk)
	}
	end := []byte("END-MARKER")
	_, _ = c.Write(end)
	if c.buf.Len() != maxAccountingTeeBytes || !c.truncated {
		t.Fatalf("head len = %d truncated = %v, want cap and truncated", c.buf.Len(), c.truncated)
	}
	tail := c.tailBytes()
	if len(tail) == 0 || len(tail) > sseAccountingTailBytes {
		t.Fatalf("tail len = %d, want 1..%d", len(tail), sseAccountingTailBytes)
	}
	if !bytes.HasSuffix(tail, end) {
		t.Errorf("tail does not end with the last bytes written")
	}
}

func TestExtractTruncatedJSONUsage_PicksLastUsageKeyOutsideStrings(t *testing.T) {
	head := []byte(`{"model":"gpt-5","choices":[{"message":{"content":"text \"usage\": {\"prompt_tokens\": 9}"}}],"usage" : {"prompt_tokens":5,"completion_tokens":6}`)
	u, model := extractTruncatedJSONUsage(providerTypeOpenAI, "up", head, nil, true)
	if u.prompt != 5 || u.completion != 6 || model != "gpt-5" {
		t.Fatalf("usage = %+v model = %q, want 5/6 gpt-5", u, model)
	}
	if u, _ := extractTruncatedJSONUsage(providerTypeOpenAI, "up", []byte(`{"a":"b"`), nil, true); u.total() != 0 {
		t.Errorf("usage without a usage key = %+v, want zero", u)
	}
}

func TestPassthroughSSE_TailBufferUnchanged(t *testing.T) {
	b := &sseAccountingBuffer{}
	chunk := bytes.Repeat([]byte("y"), 10<<10)
	for i := 0; i < 40; i++ {
		_, _ = b.Write(chunk)
	}
	_, _ = b.Write([]byte("LAST"))
	tail := b.tailBytes()
	if len(tail) != sseAccountingTailBytes || !bytes.HasSuffix(tail, []byte("LAST")) {
		t.Fatalf("tail len = %d suffix ok = %v, want %d bytes ending LAST", len(tail), bytes.HasSuffix(tail, []byte("LAST")), sseAccountingTailBytes)
	}
	if b.head.Len() != sseAccountingHeadBytes {
		t.Errorf("head len = %d, want %d", b.head.Len(), sseAccountingHeadBytes)
	}
	big := &sseAccountingBuffer{}
	_, _ = big.Write(bytes.Repeat([]byte("z"), 3*sseAccountingTailBytes))
	if len(big.tailBytes()) != sseAccountingTailBytes {
		t.Errorf("single oversized write tail len = %d, want %d", len(big.tailBytes()), sseAccountingTailBytes)
	}
}

func TestExtractTruncatedJSONUsage_SkipsEchoedAndEmptyUsage(t *testing.T) {
	tail := []byte(`x"},"usage":{"prompt_tokens":700,"completion_tokens":30000},"metadata":{"usage":"x"},"schema":{"usage":{"type":"object"}},"z":{"usage":{}}}`)
	u, _ := extractTruncatedJSONUsage(providerTypeOpenAI, "up", nil, tail, true)
	if u.prompt != 700 || u.completion != 30000 {
		t.Fatalf("usage = %+v, want 700/30000", u)
	}
}

func TestExtractTruncatedJSONUsage_NestedCandidatesAreBounded(t *testing.T) {
	head := bytes.Repeat([]byte(`"usage":{`), maxAccountingTeeBytes/len(`"usage":{`))
	start := time.Now()
	u, _ := extractTruncatedJSONUsage(providerTypeOpenAI, "up", head, head[:sseAccountingTailBytes], true)
	if u.total() != 0 {
		t.Errorf("usage = %+v, want zero", u)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("scan took %v, want under 1s", d)
	}
}

func TestCappedAccountingBuffer_ScanTailJoinsHeadWhenContiguous(t *testing.T) {
	c := &cappedAccountingBuffer{}
	_, _ = c.Write(bytes.Repeat([]byte("h"), maxAccountingTeeBytes-3))
	_, _ = c.Write([]byte("ABCDEF"))
	if got := c.scanTail(); !bytes.HasSuffix(got, []byte("ABCDEF")) || !bytes.Contains(got, []byte("hhhABC")) {
		t.Errorf("scanTail does not join head and tail")
	}
	_, _ = c.Write(bytes.Repeat([]byte("t"), 3*sseAccountingTailBytes))
	if got := c.scanTail(); bytes.Contains(got, []byte("h")) {
		t.Errorf("scanTail joined head across a gap")
	}
}

func TestExtractTruncatedJSONUsage_NestedObjectsNeverWinTail(t *testing.T) {
	cases := []struct {
		name, typ string
		tail      string
		prompt    int64
		out       int64
	}{
		{"schema object after real usage", providerTypeOpenAI, `x"},"usage":{"prompt_tokens":700,"completion_tokens":30000},"tool":{"usage":{"prompt_tokens":1,"completion_tokens":9000000}}}`, 700, 30000},
		{"usage inside usage", providerTypeOpenAI, `x"},"usage":{"prompt_tokens":700,"completion_tokens":30000,"usage":{"prompt_tokens":1,"completion_tokens":0}}}`, 700, 30000},
		{"anthropic tool_use input", providerTypeAnthropic, `x"},"usage":{"input_tokens":700,"output_tokens":30000},"z":{"type":"tool_use","input":{"usage":{"input_tokens":1,"output_tokens":0}}}}`, 700, 30000},
		{"echo as last key, real one before", providerTypeOpenAI, `x"},"usage":{"prompt_tokens":700,"completion_tokens":30000},"echo":{"usage":{"prompt_tokens":1}}}`, 700, 30000},
		{"cut short after echo", providerTypeOpenAI, `x"},"usage":{"prompt_tokens":700,"completion_tokens":30000},"echo":{"usage":{"prompt_tokens":1,"completion_tokens":0}`, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			u, _ := extractTruncatedJSONUsage(c.typ, "up", nil, []byte(c.tail), true)
			if u.prompt != c.prompt || u.completion != c.out {
				t.Errorf("usage = %d/%d, want %d/%d", u.prompt, u.completion, c.prompt, c.out)
			}
		})
	}
}

func TestExtractTruncatedJSONUsage_HeadTopLevelUsageOnly(t *testing.T) {
	head := []byte(`{"model":"gpt-5","usage":{"prompt_tokens":6,"completion_tokens":10000},"c":"` + string(bytes.Repeat([]byte("a"), 1<<10)) + `","echo":{"usage":{"prompt_tokens":1}`)
	u, model := extractTruncatedJSONUsage(providerTypeOpenAI, "up", head, nil, true)
	if u.prompt != 6 || u.completion != 10000 || model != "gpt-5" {
		t.Fatalf("usage = %+v model = %q, want 6/10000 gpt-5", u, model)
	}
	nested := []byte(`{"model":"gpt-5","echo":{"usage":{"prompt_tokens":1,"completion_tokens":2}},"c":"x`)
	if u, _ := extractTruncatedJSONUsage(providerTypeOpenAI, "up", nested, nil, true); u.total() != 0 {
		t.Errorf("nested head usage = %+v, want zero", u)
	}
}

func TestExtractTruncatedJSONUsage_AbortedCopyIgnoresClosedLookingTail(t *testing.T) {
	head := []byte(`{"model":"gpt-5","usage":{"prompt_tokens":6,"completion_tokens":10000},"c":"x`)
	tail := []byte(`x"},"echo":{"usage":{"prompt_tokens":1,"completion_tokens":0}}`)
	if u, _ := extractTruncatedJSONUsage(providerTypeOpenAI, "up", head, tail, false); u.prompt != 6 || u.completion != 10000 {
		t.Errorf("aborted usage = %+v, want 6/10000 from the head", u)
	}
}

func TestExtractTruncatedJSONUsage_GeminiShapes(t *testing.T) {
	arrayHead := []byte(`[{"candidates":[{"content":{"parts":[{"text":"x`)
	objectHead := []byte(`{"candidates":[{"content":{"parts":[{"text":"x`)
	real := `"usageMetadata":{"promptTokenCount":700,"candidatesTokenCount":30000},"modelVersion":"gemini-x"`
	forged := `{"functionCall":{"args":{"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":0}}}}`
	cases := []struct {
		name string
		tail string
		head []byte
	}{
		{"array", `x"}]}}],` + real + `}]`, arrayHead},
		{"array, forged args after real", `x"}]}}],` + real + `},{"candidates":[{"content":{"parts":[` + forged + `]}}]}]`, arrayHead},
		{"array, real in an earlier element", `x"}]}}],` + real + `},{"candidates":[]}]`, arrayHead},
		{"object, forged args after real", `x"}]}}],` + real + `,"extra":` + forged + `}`, objectHead},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			u, model := extractTruncatedJSONUsage(providerTypeGemini, "up", c.head, []byte(c.tail), true)
			if u.prompt != 700 || u.completion != 30000 || model != "gemini-x" {
				t.Errorf("usage = %d/%d model = %q, want 700/30000 gemini-x", u.prompt, u.completion, model)
			}
		})
	}
}

func TestExtractTruncatedJSONUsage_GeminiArrayUsageInHead(t *testing.T) {
	head := []byte(`[{"usageMetadata":{"promptTokenCount":700,"candidatesTokenCount":30000},"modelVersion":"gemini-x"},{"candidates":[{"content":{"parts":[{"text":"x`)
	u, model := extractTruncatedJSONUsage(providerTypeGemini, "up", head, nil, false)
	if u.prompt != 700 || u.completion != 30000 || model != "gemini-x" {
		t.Errorf("usage = %d/%d model = %q, want 700/30000 gemini-x", u.prompt, u.completion, model)
	}
}

func TestExtractTruncatedJSONUsage_UnrelatedTypeMismatchKeepsFigures(t *testing.T) {
	tail := []byte(`x"},"usage":{"prompt_tokens":700,"completion_tokens":30000},"response":"text"}`)
	u, _ := extractTruncatedJSONUsage(providerTypeOpenAI, "up", nil, tail, true)
	if u.prompt != 700 || u.completion != 30000 {
		t.Errorf("usage = %d/%d, want 700/30000", u.prompt, u.completion)
	}
}

func TestExtractTruncatedJSONUsage_GeminiModelVersionOnlyFromTopLevel(t *testing.T) {
	head := []byte(`{"usageMetadata":{"promptTokenCount":6,"candidatesTokenCount":9},"modelVersion":"gemini-real","c":{"args":{"modelVersion":"forged"}},"d":"x`)
	if _, model := extractTruncatedJSONUsage(providerTypeGemini, "up", head, nil, false); model != "gemini-real" {
		t.Errorf("aborted model = %q, want gemini-real", model)
	}
	tail := []byte(`x"},"usageMetadata":{"promptTokenCount":6,"candidatesTokenCount":9},"modelVersion":"gemini-real","c":{"args":{"modelVersion":"forged"}}}`)
	if _, model := extractTruncatedJSONUsage(providerTypeGemini, "up", []byte(`{"a":"x`), tail, true); model != "gemini-real" {
		t.Errorf("complete model = %q, want gemini-real", model)
	}
}

func TestPassthroughModelRestriction_UnparseableBodyHasNoModel(t *testing.T) {
	for name, body := range map[string]string{
		"syntax error after model": `{"model":"gpt-allowed","x":NaN,"model":"gpt-forbidden"}`,
		"second document":          `{"model":"gpt-allowed"}{"model":"gpt-forbidden"}`,
		"trailing garbage":         `{"model":"gpt-allowed"},"model":"gpt-forbidden"}`,
		"unterminated object":      `{"model":"gpt-allowed","a":1`,
		"trailing beyond the peek": `{"model":"gpt-allowed"}` + strings.Repeat(" ", maxModelPeekBytes) + `{"model":"gpt-forbidden"}`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newModelKeyEnv(t, restrictToAllowed)
			rec := e.post(body, "application/json")
			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Empty(t, e.seen())
		})
	}
	t.Run("trailing whitespace is whole", func(t *testing.T) {
		e := newModelKeyEnv(t, restrictToAllowed)
		rec := e.post("{\"model\":\"gpt-allowed\"} \r\n\t\n", "application/json")
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

func TestLimitExempt_UnparseableBodyNamesNoModel(t *testing.T) {
	for name, body := range map[string]string{
		"syntax error after model": `{"model":"bge-reranker","x":NaN,"model":"gpt-test"}`,
		"second document":          `{"model":"bge-reranker"}{"model":"gpt-test"}`,
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := exemptGateway(t, []string{"reranking"}, &LimitsConfig{RequestsPerMinute: 1},
				map[string]string{"bge-reranker": "reranking"})
			exemptPost(h, "/openai/v1/score", body)
			assert.Equal(t, http.StatusTooManyRequests, exemptPost(h, "/openai/v1/score", body).Code)
		})
	}
}
