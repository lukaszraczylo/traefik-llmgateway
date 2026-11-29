package traefikllmgateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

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
