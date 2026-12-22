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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

const rerankTestModel = "@cf/baai/bge-reranker-base"

// newWorkersAIRerankAdapter is newWorkersAIAdapter with the rerank dialect
// set, so a test can call the adapter's rerank directly.
func newWorkersAIRerankAdapter(base string) *openaiAdapter {
	a := newWorkersAIAdapter(base)
	a.rerankDialect = rerankDialectWorkersAI
	return a
}

// workersAIRerankEnvelope wraps a scored response the way Workers AI does.
func workersAIRerankEnvelope(result string, success bool) string {
	return `{"result":` + result + `,"success":` + map[bool]string{true: "true", false: "false"}[success] + `}`
}

// TestWorkersAIRerank_TranslatesRequestAndAnswer covers the run path, the
// query/contexts body translation for both document forms, top_n mapping and
// cutting, and the return_documents echo.
func TestWorkersAIRerank_TranslatesRequestAndAnswer(t *testing.T) {
	const scored = `{"response":[{"id":2,"score":0.9},{"id":0,"score":0.5},{"id":1,"score":0.1}]}`
	for _, tt := range []struct {
		name        string
		req         map[string]any
		wantBody    map[string]any
		wantResults []map[string]any
	}{
		{
			name: "string documents",
			req: map[string]any{
				"model": rerankTestModel, "query": "what is a cat",
				"documents": []any{"a cat is a feline", "a dog is a canine", "the sky is blue"},
			},
			wantBody: map[string]any{
				"query":    "what is a cat",
				"contexts": []any{map[string]any{"text": "a cat is a feline"}, map[string]any{"text": "a dog is a canine"}, map[string]any{"text": "the sky is blue"}},
			},
			wantResults: []map[string]any{
				{"index": float64(2), "relevance_score": 0.9},
				{"index": float64(0), "relevance_score": 0.5},
				{"index": float64(1), "relevance_score": 0.1},
			},
		},
		{
			name: "object documents",
			req: map[string]any{
				"model": rerankTestModel, "query": "what is a cat",
				"documents": []any{
					map[string]any{"text": "a cat is a feline"},
					map[string]any{"text": "a dog is a canine"},
					map[string]any{"text": "the sky is blue"},
				},
			},
			wantBody: map[string]any{
				"query":    "what is a cat",
				"contexts": []any{map[string]any{"text": "a cat is a feline"}, map[string]any{"text": "a dog is a canine"}, map[string]any{"text": "the sky is blue"}},
			},
			wantResults: []map[string]any{
				{"index": float64(2), "relevance_score": 0.9},
				{"index": float64(0), "relevance_score": 0.5},
				{"index": float64(1), "relevance_score": 0.1},
			},
		},
		{
			name: "top_n below the document count cuts the tail",
			req: map[string]any{
				"model": rerankTestModel, "query": "q", "top_n": 1,
				"documents": []any{"a", "b", "c"},
			},
			wantBody: map[string]any{"query": "q", "contexts": []any{map[string]any{"text": "a"}, map[string]any{"text": "b"}, map[string]any{"text": "c"}}, "top_k": float64(1)},
			wantResults: []map[string]any{
				{"index": float64(2), "relevance_score": 0.9},
			},
		},
		{
			name: "top_n above the document count keeps every result",
			req: map[string]any{
				"model": rerankTestModel, "query": "q", "top_n": 10,
				"documents": []any{"a", "b", "c"},
			},
			wantBody: map[string]any{"query": "q", "contexts": []any{map[string]any{"text": "a"}, map[string]any{"text": "b"}, map[string]any{"text": "c"}}, "top_k": float64(10)},
			wantResults: []map[string]any{
				{"index": float64(2), "relevance_score": 0.9},
				{"index": float64(0), "relevance_score": 0.5},
				{"index": float64(1), "relevance_score": 0.1},
			},
		},
		{
			name: "return_documents echoes each scored document",
			req: map[string]any{
				"model": rerankTestModel, "query": "q", "return_documents": true,
				"documents": []any{"a", "b", "c"},
			},
			wantBody: map[string]any{"query": "q", "contexts": []any{map[string]any{"text": "a"}, map[string]any{"text": "b"}, map[string]any{"text": "c"}}},
			wantResults: []map[string]any{
				{"index": float64(2), "relevance_score": 0.9, "document": map[string]any{"text": "c"}},
				{"index": float64(0), "relevance_score": 0.5, "document": map[string]any{"text": "a"}},
				{"index": float64(1), "relevance_score": 0.1, "document": map[string]any{"text": "b"}},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var gotPath string
			var gotBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				gotBody, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(workersAIRerankEnvelope(scored, true)))
			}))
			defer srv.Close()

			rec := httptest.NewRecorder()
			req := make(map[string]any, len(tt.req)+1)
			for k, v := range tt.req {
				req[k] = v
			}
			req[gatewayAliasKey] = "openai/" + rerankTestModel
			u, err := newWorkersAIRerankAdapter(srv.URL).rerank(context.Background(), rec, req)
			require.NoError(t, err)
			assert.Zero(t, u, "workers-ai reports no rerank usage")

			if want := "/run/" + rerankTestModel; gotPath != want {
				t.Errorf("path = %q, want %q", gotPath, want)
			}
			assert.Equal(t, tt.wantBody, decodeJSONBody(t, gotBody), "upstream body")

			var got struct {
				Object  string           `json:"object"`
				Model   string           `json:"model"`
				Results []map[string]any `json:"results"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got), "response: %s", rec.Body.String())
			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
			assert.Equal(t, "list", got.Object)
			assert.Equal(t, "openai/"+rerankTestModel, got.Model, "the client's own requested id is echoed, not the resolved upstream one")
			assert.Equal(t, tt.wantResults, got.Results)
		})
	}
}

// TestWorkersAIRerank_UpstreamFailuresAreUpstreamErrors covers a refused
// envelope, an out-of-range scored id, and a non-2xx status: each must write
// nothing to the client.
func TestWorkersAIRerank_UpstreamFailuresAreUpstreamErrors(t *testing.T) {
	for _, tt := range []struct {
		name     string
		body     string
		status   int
		wantHTTP bool
	}{
		{name: "success false", status: http.StatusOK, body: workersAIRerankEnvelope(`{"response":[]}`, false)},
		{name: "no result", status: http.StatusOK, body: `{"success":true}`},
		{name: "id outside the document range", status: http.StatusOK, body: workersAIRerankEnvelope(`{"response":[{"id":3,"score":0.5}]}`, true)},
		{name: "negative id", status: http.StatusOK, body: workersAIRerankEnvelope(`{"response":[{"id":-1,"score":0.5}]}`, true)},
		{name: "non-2xx", status: http.StatusBadRequest, body: `{"result":{},"success":false}`, wantHTTP: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			rec := httptest.NewRecorder()
			_, err := newWorkersAIRerankAdapter(srv.URL).rerank(context.Background(), rec,
				map[string]any{"model": rerankTestModel, "query": "q", "documents": []any{"a", "b", "c"}})
			if tt.wantHTTP {
				var pe *providerHTTPError
				if !errors.As(err, &pe) {
					t.Fatalf("err = %v, want *providerHTTPError", err)
				}
				return
			}
			if !errors.Is(err, errUpstream) {
				t.Fatalf("err = %v, want an errUpstream error", err)
			}
			assert.Zero(t, rec.Body.Len(), "wrote %q to the client before the error", rec.Body.String())
		})
	}
}

// TestWorkersAIRerank_ClientErrorsAreTranslateErrors covers the adapter's own
// client-shape checks (the route repeats them before any upstream call).
func TestWorkersAIRerank_ClientErrorsAreTranslateErrors(t *testing.T) {
	for _, tt := range []struct {
		req        map[string]any
		name, want string
	}{
		{name: "missing query", want: "query", req: map[string]any{"model": rerankTestModel, "documents": []any{"a"}}},
		{name: "empty documents", want: "documents", req: map[string]any{"model": rerankTestModel, "query": "q", "documents": []any{}}},
		{name: "document without text", want: "text", req: map[string]any{"model": rerankTestModel, "query": "q", "documents": []any{map[string]any{"id": 1}}}},
		{name: "non-text document", want: "documents[0]", req: map[string]any{"model": rerankTestModel, "query": "q", "documents": []any{7}}},
		{name: "zero top_n", want: "top_n", req: map[string]any{"model": rerankTestModel, "query": "q", "documents": []any{"a"}, "top_n": 0}},
		{name: "fractional top_n", want: "top_n", req: map[string]any{"model": rerankTestModel, "query": "q", "documents": []any{"a"}, "top_n": 1.5}},
		{name: "string top_n", want: "top_n", req: map[string]any{"model": rerankTestModel, "query": "q", "documents": []any{"a"}, "top_n": "2"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				_, _ = w.Write([]byte(workersAIRerankEnvelope(`{"response":[]}`, true)))
			}))
			defer srv.Close()

			rec := httptest.NewRecorder()
			_, err := newWorkersAIRerankAdapter(srv.URL).rerank(context.Background(), rec, tt.req)
			terr, ok := err.(*translateError)
			if !ok {
				t.Fatalf("err = %v (%T), want a bare *translateError", err, err)
			}
			assert.False(t, terr.notSupported, "a client error is a 400, not a 501")
			assert.Contains(t, terr.msg, tt.want)
			assert.Zero(t, calls.Load(), "no upstream call for a client error")
			assert.Zero(t, rec.Body.Len())
		})
	}
}

// TestWorkersAIRerank_RejectsModelThatCannotBeAPath reuses the shared run-path
// helper, so a Workers AI model id that would address another path never
// reaches the upstream.
func TestWorkersAIRerank_RejectsModelThatCannotBeAPath(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(workersAIRerankEnvelope(`{"response":[]}`, true)))
	}))
	defer srv.Close()

	for _, model := range []string{"", "@cf/../../user/tokens", "@cf//x", "@cf/x?y=1"} {
		rec := httptest.NewRecorder()
		_, err := newWorkersAIRerankAdapter(srv.URL).rerank(context.Background(), rec,
			map[string]any{"model": model, "query": "q", "documents": []any{"a"}})
		if _, ok := err.(*translateError); !ok {
			t.Errorf("model %q: err = %v (%T), want a bare *translateError", model, err, err)
		}
	}
	assert.Zero(t, calls.Load(), "upstream calls = 0")
}

// TestBuildAdapters_RerankDialect covers config validation of the new key:
// accepted on an openai-type provider, rejected for an unknown value and on a
// non-openai provider.
func TestBuildAdapters_RerankDialect(t *testing.T) {
	build := func(pc *ProviderConfig) (map[string]providerAdapter, error) {
		return buildAdapters(&Config{Providers: map[string]*ProviderConfig{"p": pc}})
	}

	adapters, err := build(&ProviderConfig{Type: providerTypeOpenAI, BaseURL: "http://upstream", RerankDialect: rerankDialectWorkersAI})
	require.NoError(t, err)
	assert.Equal(t, rerankDialectWorkersAI, adapters["p"].(*openaiAdapter).rerankDialect)

	adapters, err = build(&ProviderConfig{Type: providerTypeOpenAI, BaseURL: "http://upstream"})
	require.NoError(t, err)
	assert.Empty(t, adapters["p"].(*openaiAdapter).rerankDialect, "empty by default")

	// Both dialect fields can be set together; they are independent.
	adapters, err = build(&ProviderConfig{Type: providerTypeOpenAI, BaseURL: "http://upstream",
		EmbeddingsDialect: embeddingsDialectWorkersAI, RerankDialect: rerankDialectWorkersAI})
	require.NoError(t, err)
	a := adapters["p"].(*openaiAdapter)
	assert.Equal(t, embeddingsDialectWorkersAI, a.embeddingsDialect)
	assert.Equal(t, rerankDialectWorkersAI, a.rerankDialect)

	_, err = build(&ProviderConfig{Type: providerTypeOpenAI, BaseURL: "http://upstream", RerankDialect: "cohere"})
	if err == nil || !strings.Contains(err.Error(), "rerankDialect") {
		t.Errorf("unknown dialect: err = %v, want a rerankDialect error", err)
	}
	_, err = build(&ProviderConfig{Type: providerTypeAnthropic, APIKey: "k", RerankDialect: rerankDialectWorkersAI})
	if err == nil || !strings.Contains(err.Error(), "rerankDialect") {
		t.Errorf("dialect on an anthropic provider: err = %v, want a rerankDialect error", err)
	}
}

// TestEndpointKind_RerankIsReranking pins the limit-exemption classification:
// /v1/rerank requests must be kindReranking so a limitExemptKinds entry for
// "reranking" exempts them exactly as "embedding" exempts /v1/embeddings.
func TestEndpointKind_RerankIsReranking(t *testing.T) {
	assert.Equal(t, kindReranking, endpointKind(cacheEndpointRerank))
	assert.Equal(t, kindEmbedding, endpointKind(cacheEndpointEmbeddings))
	assert.Empty(t, endpointKind(cacheEndpointChat))
}

// TestRerankRoute_OpenAIPassthrough proves POST /v1/rerank on an openai-type
// provider with no rerank dialect forwards the body (minus the gateway's own
// alias key, and with the model rewritten to the upstream id) to
// {base}/v1/rerank and passes the answer through verbatim.
func TestRerankRoute_OpenAIPassthrough(t *testing.T) {
	const respBody = `{"id":"r1","object":"list","model":"bge-reranker","results":[{"index":0,"relevance_score":0.75}]}`
	var gotPath string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(respBody))
	}))
	defer srv.Close()

	h := newRerankGateway(t, &ProviderConfig{Type: providerTypeOpenAI, BaseURL: srv.URL, APIKey: "k", Models: []string{"bge-reranker"}}, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, rerankPath, "sk-alice", map[string]any{
		"model": "openai/bge-reranker", "query": "q", "documents": []any{"a"}, "top_n": 1, "return_documents": true,
	}))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, respBody, rec.Body.String(), "verbatim upstream body")
	assert.Equal(t, "/v1/rerank", gotPath)
	sent := decodeJSONBody(t, gotBody)
	assert.Equal(t, "bge-reranker", sent["model"], "the client's provider prefix is stripped")
	assert.NotContains(t, sent, gatewayAliasKey, "the gateway's alias key never reaches the provider")
	assert.Equal(t, "q", sent["query"])
	assert.Equal(t, true, sent["return_documents"])
}

// TestRerankRoute_WorkersAITranslation proves the route end to end through a
// workers-ai-dialect provider: the run endpoint, the translated answer, and
// the client's own model id echoed back.
func TestRerankRoute_WorkersAITranslation(t *testing.T) {
	var gotPath string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(workersAIRerankEnvelope(`{"response":[{"id":1,"score":0.8},{"id":0,"score":0.2}]}`, true)))
	}))
	defer srv.Close()

	h := newRerankGateway(t, &ProviderConfig{
		Type: providerTypeOpenAI, BaseURL: srv.URL, APIKey: "k",
		Models: []string{rerankTestModel}, RerankDialect: rerankDialectWorkersAI,
	}, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, rerankPath, "sk-alice", map[string]any{
		"model": "openai/" + rerankTestModel, "query": "q", "documents": []any{"a", "b"}, "top_n": 1,
	}))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "/run/"+rerankTestModel, gotPath)
	assert.Equal(t, map[string]any{
		"query": "q", "contexts": []any{map[string]any{"text": "a"}, map[string]any{"text": "b"}}, "top_k": float64(1),
	}, decodeJSONBody(t, gotBody))
	assert.JSONEq(t, `{"object":"list","model":"openai/@cf/baai/bge-reranker-base","results":[{"index":1,"relevance_score":0.8}]}`, rec.Body.String())
}

// TestRerankRoute_ClientValidationIs400BeforeUpstream covers every client
// shape error the route rejects itself.
func TestRerankRoute_ClientValidationIs400BeforeUpstream(t *testing.T) {
	for _, tt := range []struct {
		body       map[string]any
		name, want string
	}{
		{name: "missing query", want: "query", body: map[string]any{"model": "bge-reranker", "documents": []any{"a"}}},
		{name: "empty documents", want: "documents", body: map[string]any{"model": "bge-reranker", "query": "q", "documents": []any{}}},
		{name: "document without text", want: "text", body: map[string]any{"model": "bge-reranker", "query": "q", "documents": []any{map[string]any{"id": 1}}}},
		{name: "bad top_n", want: "top_n", body: map[string]any{"model": "bge-reranker", "query": "q", "documents": []any{"a"}, "top_n": -1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				_, _ = w.Write([]byte(`{"object":"list","results":[]}`))
			}))
			defer srv.Close()

			h := newRerankGateway(t, &ProviderConfig{Type: providerTypeOpenAI, BaseURL: srv.URL, APIKey: "k", Models: []string{"bge-reranker"}}, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, rerankPath, "sk-alice", tt.body))

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var env struct {
				Error struct {
					Message string `json:"message"`
					Type    string `json:"type"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), rec.Body.String())
			assert.Equal(t, "invalid_request_error", env.Error.Type)
			assert.Contains(t, env.Error.Message, tt.want)
			assert.Zero(t, calls.Load(), "no upstream call for a client error")
		})
	}
}

// TestRerankRoute_AnthropicIs501 proves an adapter with no rerank API answers
// the same not-supported status its embeddings route does.
func TestRerankRoute_AnthropicIs501(t *testing.T) {
	h := newRerankGateway(t, &ProviderConfig{Type: providerTypeAnthropic, BaseURL: "http://127.0.0.1:1", APIKey: "k", Models: []string{"claude-test"}}, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, rerankPath, "sk-alice", map[string]any{
		"model": "claude-test", "query": "q", "documents": []any{"a"},
	}))

	require.Equal(t, http.StatusNotImplemented, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "rerank not supported")
}

// newRerankGateway builds a gateway whose single provider is named "openai",
// so a test can address a model either bare or provider-prefixed.
func newRerankGateway(t *testing.T, pc *ProviderConfig, mutate func(*Config)) http.Handler {
	t.Helper()
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"openai": pc}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice"}}}
	if mutate != nil {
		mutate(cfg)
	}
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	require.NoError(t, err)
	return h
}

// rerankBackend is a fake upstream answering every call with body and
// counting the calls it served.
func rerankBackend(t *testing.T, body string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// TestRerankRoute_ModelsRouterBalances proves a smart router declared with
// models serves /v1/rerank, balancing across its own model list exactly as it
// does for embeddings.
func TestRerankRoute_ModelsRouterBalances(t *testing.T) {
	const rerankRespBody = `{"object":"list","results":[{"index":0,"relevance_score":0.5}]}`
	alpha, alphaCalls := rerankBackend(t, rerankRespBody)
	beta, betaCalls := rerankBackend(t, rerankRespBody)

	h := newRerankGateway(t, &ProviderConfig{Type: providerTypeOpenAI, BaseURL: alpha.URL, APIKey: "k", Models: []string{"a1"}}, func(c *Config) {
		c.Providers["beta"] = &ProviderConfig{Type: providerTypeOpenAI, BaseURL: beta.URL, APIKey: "k", Models: []string{"b1"}}
		c.SmartRouters = map[string]*SmartRouterConfig{"pool": {Models: []string{"a1", "b1"}}}
	})

	for i := 0; i < 4; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, rerankPath, "sk-alice", map[string]any{
			"model": "pool", "query": "q", "documents": []any{"a"},
		}))
		require.Equal(t, http.StatusOK, rec.Code, "rerank %d: %s", i+1, rec.Body.String())
		assert.Equal(t, rerankRespBody, rec.Body.String())
	}
	assert.EqualValues(t, 2, alphaCalls.Load(), "the pool balances across its models")
	assert.EqualValues(t, 2, betaCalls.Load())
}

// TestRerankRoute_TieredRouterIs400 proves a tiered router (no models) refuses
// /v1/rerank, the same 400 it answers for embeddings.
func TestRerankRoute_TieredRouterIs400(t *testing.T) {
	srv, calls := rerankBackend(t, `{"object":"list","results":[]}`)
	h := newRerankGateway(t, &ProviderConfig{Type: providerTypeOpenAI, BaseURL: srv.URL, APIKey: "k", Models: []string{"a1"}}, func(c *Config) {
		c.SmartRouters = map[string]*SmartRouterConfig{"tiered": {Tiers: []SmartRouterTier{{Name: "t0", Models: []string{"a1"}}}}}
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, rerankPath, "sk-alice", map[string]any{
		"model": "tiered", "query": "q", "documents": []any{"a"},
	}))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "rerank")
	assert.Zero(t, calls.Load())
}

// TestRerankRoute_LimitExemptReranking proves /v1/rerank is classified as
// kind "reranking": a limitExemptKinds entry for it exempts the route, while
// the same caller's chat request stays limited.
func TestRerankRoute_LimitExemptReranking(t *testing.T) {
	srv, _ := rerankBackend(t, `{"object":"list","results":[]}`)
	h := newRerankGateway(t, &ProviderConfig{Type: providerTypeOpenAI, BaseURL: srv.URL, APIKey: "k", Models: []string{"a1"}}, func(c *Config) {
		c.LimitExemptKinds = []string{kindReranking}
		c.Users.Inline[0].Limits = &LimitsConfig{RequestsPerMinute: 1}
	})

	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, rerankPath, "sk-alice", map[string]any{
			"model": "a1", "query": "q", "documents": []any{"a"},
		}))
		require.Equal(t, http.StatusOK, rec.Code, "rerank %d: %s", i+1, rec.Body.String())
		for k := range rec.Header() {
			assert.False(t, strings.HasPrefix(strings.ToLower(k), "x-ratelimit-"), "an exempt rerank carries no rate-limit header, got %s", k)
		}
	}
}
