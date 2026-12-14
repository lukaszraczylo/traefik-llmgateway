package traefikllmgateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	workersAITestModel  = "@cf/google/embeddinggemma-2"
	workersAITestResult = `{"id":"embd-1","object":"list","model":"@cf/google/embeddinggemma-2","data":[{"index":0,"object":"embedding","embedding":[0.1,0.2]}],"usage":{"prompt_tokens":6,"total_tokens":6}}`
)

func newWorkersAIAdapter(base string) *openaiAdapter {
	a := newOpenAIAdapter("cf", base, "cf-token")
	a.embeddingsDialect = embeddingsDialectWorkersAI
	return a
}

func TestWorkersAIEmbeddings_CallsRunEndpointAndUnwrapsResult(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":` + workersAITestResult + `,"success":true,"errors":[],"messages":[]}`))
	}))
	defer srv.Close()

	rec := httptest.NewRecorder()
	u, err := newWorkersAIAdapter(srv.URL+"/accounts/abc/ai").embeddings(context.Background(), rec,
		map[string]any{"model": workersAITestModel, "input": []any{"hello"}, "dimensions": 256, gatewayAliasKey: "alias"})
	if err != nil {
		t.Fatalf("embeddings: %v", err)
	}
	if want := "/accounts/abc/ai/run/" + workersAITestModel; gotPath != want {
		t.Errorf("path = %q, want %q", gotPath, want)
	}
	if gotAuth != "Bearer cf-token" {
		t.Errorf("Authorization = %q, want the provider key as a bearer token", gotAuth)
	}
	if _, ok := gotBody["model"]; ok {
		t.Errorf("upstream body carries model %v; the run endpoint takes it in the path", gotBody["model"])
	}
	if _, ok := gotBody[gatewayAliasKey]; ok {
		t.Errorf("upstream body carries the gateway alias key")
	}
	if gotBody["dimensions"] != float64(256) || len(gotBody["input"].([]any)) != 1 {
		t.Errorf("upstream body = %v, want input and dimensions forwarded", gotBody)
	}
	if rec.Code != http.StatusOK || rec.Body.String() != workersAITestResult {
		t.Errorf("response = %d %q, want 200 and the bare result object", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	if u.prompt != 6 || u.completion != 0 {
		t.Errorf("usage = %+v, want prompt 6 and completion 0", u)
	}
}

func TestWorkersAIEmbeddings_UnsuccessfulEnvelopeIsUpstreamError(t *testing.T) {
	for name, body := range map[string]string{
		"success false": `{"result":{},"success":false,"errors":[{"code":5006,"message":"bad input"}]}`,
		"no result":     `{"success":true}`,
		"null result":   `{"result":null,"success":true}`,
		"not json":      `<html>bad gateway</html>`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()

			rec := httptest.NewRecorder()
			_, err := newWorkersAIAdapter(srv.URL).embeddings(context.Background(), rec, map[string]any{"model": workersAITestModel, "input": "x"})
			if !errors.Is(err, errUpstream) {
				t.Fatalf("err = %v, want an errUpstream error", err)
			}
			if rec.Body.Len() != 0 {
				t.Errorf("wrote %q to the client before the error", rec.Body.String())
			}
		})
	}
}

func TestWorkersAIEmbeddings_Non2xxIsProviderHTTPError(t *testing.T) {
	const errBody = `{"result":{},"success":false,"errors":[{"code":5006,"message":"bad input"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(errBody))
	}))
	defer srv.Close()

	rec := httptest.NewRecorder()
	_, err := newWorkersAIAdapter(srv.URL).embeddings(context.Background(), rec, map[string]any{"model": workersAITestModel, "input": "x"})
	var pe *providerHTTPError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want *providerHTTPError", err)
	}
	if pe.status != http.StatusBadRequest || string(pe.body) != errBody {
		t.Errorf("providerHTTPError = %d %q, want 400 and the upstream body", pe.status, pe.body)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("wrote %q to the client before the error", rec.Body.String())
	}
}

func TestWorkersAIEmbeddings_RejectsModelThatCannotBeAPath(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"result":` + workersAITestResult + `,"success":true}`))
	}))
	defer srv.Close()

	for _, model := range []string{"", "@cf/../../user/tokens", "@cf//x", "/@cf/x", "@cf/x/", "@cf/./x", "@cf/x?y=1", "@cf/x#y", "@cf/a b"} {
		rec := httptest.NewRecorder()
		_, err := newWorkersAIAdapter(srv.URL).embeddings(context.Background(), rec, map[string]any{"model": model, "input": "x"})
		if err == nil {
			t.Errorf("model %q: no error", model)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("upstream calls = %d, want 0", n)
	}
}

func TestBuildAdapters_EmbeddingsDialect(t *testing.T) {
	build := func(pc *ProviderConfig) (map[string]providerAdapter, error) {
		return buildAdapters(&Config{Providers: map[string]*ProviderConfig{"p": pc}})
	}

	adapters, err := build(&ProviderConfig{Type: providerTypeOpenAI, BaseURL: "http://upstream", EmbeddingsDialect: embeddingsDialectWorkersAI})
	if err != nil {
		t.Fatalf("workers-ai dialect on an openai provider: %v", err)
	}
	if got := adapters["p"].(*openaiAdapter).embeddingsDialect; got != embeddingsDialectWorkersAI {
		t.Errorf("adapter dialect = %q, want %q", got, embeddingsDialectWorkersAI)
	}

	adapters, err = build(&ProviderConfig{Type: providerTypeOpenAI, BaseURL: "http://upstream"})
	if err != nil {
		t.Fatalf("no dialect: %v", err)
	}
	if got := adapters["p"].(*openaiAdapter).embeddingsDialect; got != "" {
		t.Errorf("adapter dialect = %q, want empty by default", got)
	}

	if _, err := build(&ProviderConfig{Type: providerTypeOpenAI, BaseURL: "http://upstream", EmbeddingsDialect: "cohere"}); err == nil || !strings.Contains(err.Error(), "embeddingsDialect") {
		t.Errorf("unknown dialect: err = %v, want an embeddingsDialect error", err)
	}
	if _, err := build(&ProviderConfig{Type: providerTypeAnthropic, APIKey: "k", EmbeddingsDialect: embeddingsDialectWorkersAI}); err == nil || !strings.Contains(err.Error(), "embeddingsDialect") {
		t.Errorf("dialect on an anthropic provider: err = %v, want an embeddingsDialect error", err)
	}
}
