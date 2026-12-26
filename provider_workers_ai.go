package traefikllmgateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// workersAIDialect is the value both ProviderConfig.EmbeddingsDialect and
// ProviderConfig.RerankDialect take to address Cloudflare Workers AI's
// native run endpoint, POST {baseUrl}/run/{model}. The two config keys stay
// separate fields, so each keeps its own named constant for the same value.
const workersAIDialect = "workers-ai"

// embeddingsDialectWorkersAI is the ProviderConfig.EmbeddingsDialect value
// for the native run endpoint of Cloudflare Workers AI.
const embeddingsDialectWorkersAI = workersAIDialect

// rerankDialectWorkersAI is the ProviderConfig.RerankDialect value for the
// native run endpoint of Cloudflare Workers AI.
const rerankDialectWorkersAI = workersAIDialect

// validateDialect rejects an unknown dialect, and any dialect on a provider
// that is not openai-type. field names the config key in the error, so the
// two dialect fields share one validator without either one's error text
// claiming to be about the other.
func validateDialect(field, name, providerType, dialect string) error {
	if dialect == "" {
		return nil
	}
	if providerType != providerTypeOpenAI {
		return fmt.Errorf("llmgateway: provider %q: %s is supported for type %q only", name, field, providerTypeOpenAI)
	}
	if dialect != workersAIDialect {
		return fmt.Errorf("llmgateway: provider %q: %s %q is not supported, want %q", name, field, dialect, workersAIDialect)
	}
	return nil
}

// validateEmbeddingsDialect rejects an unknown embeddings dialect, and any
// embeddings dialect on a provider that is not openai-type.
func validateEmbeddingsDialect(name, providerType, dialect string) error {
	return validateDialect("embeddingsDialect", name, providerType, dialect)
}

// validateRerankDialect rejects an unknown rerank dialect, and any rerank
// dialect on a provider that is not openai-type.
func validateRerankDialect(name, providerType, dialect string) error {
	return validateDialect("rerankDialect", name, providerType, dialect)
}

// workersAIEnvelope is the wrapper the Workers AI REST API puts around every
// result.
type workersAIEnvelope struct {
	Result  json.RawMessage `json:"result"`
	Success bool            `json:"success"`
}

// workersAIRunPath returns "/run/<model>". A Workers AI model id is itself a
// path ("@cf/google/embeddinggemma-2"), so an id that would address another
// path is refused.
func workersAIRunPath(model string) (string, error) {
	for _, seg := range strings.Split(model, "/") {
		if seg == "" || seg == "." || seg == ".." || url.PathEscape(seg) != seg {
			return "", &translateError{msg: fmt.Sprintf("model %q is not a valid workers-ai model id", model)}
		}
	}
	return "/run/" + model, nil
}

// workersAIEmbeddings serves embeddings from POST {base}/run/{model}. The
// model goes in the path, and the OpenAI-shaped answer arrives inside the
// "result" field of the Workers AI envelope.
func (a *openaiAdapter) workersAIEmbeddings(ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
	model, _ := req["model"].(string)
	path, err := workersAIRunPath(model)
	if err != nil {
		return usage{}, err
	}
	delete(req, "model")

	resp, err := upstreamJSON(ctx, a.client, http.MethodPost, a.baseForCtx(ctx)+path, a.requestHeaders(true), req, a.retry, a.timeout, a.adapterName)
	if err != nil {
		return usage{}, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return usage{}, newProviderHTTPError(resp)
	}
	body, err := readAllLimited(resp.Body, resp.ContentLength, maxResponseBytes)
	if err != nil {
		return usage{}, fmt.Errorf("%w: read response body: %w", errUpstream, err)
	}
	var env workersAIEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return usage{}, fmt.Errorf("%w: decode workers-ai response: %w", errUpstream, err)
	}
	if !env.Success || len(env.Result) == 0 || string(env.Result) == "null" {
		return usage{}, fmt.Errorf("%w: workers-ai response carries no result", errUpstream)
	}
	return a.writeJSON(w, resp.StatusCode, "application/json", env.Result), nil
}

// workersAIRerankResult is one scored document of the Workers AI reranker's
// "result.response" array: "id" indexes the request's "contexts" array.
type workersAIRerankResult struct {
	ID    int     `json:"id"`
	Score float64 `json:"score"`
}

// workersAIRerankResponse is the "result" object the reranker model answers
// with. It is decoded separately from the envelope because the result is
// rebuilt into OpenAI's rerank shape rather than forwarded verbatim.
type workersAIRerankResponse struct {
	Response []workersAIRerankResult `json:"response"`
}

// rerankDocumentTexts flattens a client "documents" array — strings, or
// objects carrying a "text" field, per the llama.cpp/vLLM/Jina/Cohere
// convention — into the plain texts Workers AI's "contexts" array takes. A
// document that is neither, or an object without a string "text", is a
// client error, so it is reported as a *translateError (HTTP 400) rather
// than reaching the upstream.
func rerankDocumentTexts(docs []any) ([]string, error) {
	out := make([]string, len(docs))
	for i, d := range docs {
		switch v := d.(type) {
		case string:
			out[i] = v
		case map[string]any:
			var text string
			var ok bool
			text, ok = v["text"].(string)
			if !ok {
				return nil, &translateError{msg: fmt.Sprintf("documents[%d] has no text field", i)}
			}
			out[i] = text
		default:
			return nil, &translateError{msg: fmt.Sprintf("documents[%d] must be a string or an object with a text field", i)}
		}
	}
	return out, nil
}

// maxRerankTopN bounds top_n so converting it to int is always safe.
const maxRerankTopN = 1 << 20

// rerankTopN reads a client "top_n": absent means "no cut". A present value
// must be a positive whole number, since top_n is a result count and a zero,
// negative or fractional one can only be a client mistake.
func rerankTopN(v any) (int, bool, error) {
	if v == nil {
		return 0, false, nil
	}
	n, ok := toInt64(v)
	if !ok || n <= 0 || n > maxRerankTopN {
		return 0, false, &translateError{msg: "top_n must be a positive integer"}
	}
	if f, _ := toFloat64(v); f != float64(n) {
		return 0, false, &translateError{msg: "top_n must be a positive integer"}
	}
	return int(n), true, nil
}

// workersAIRerank serves rerank from POST {base}/run/{model}. The model goes
// in the path, the query and documents become Workers AI's own "query"/
// "contexts" body, and the scored "result.response" array is rebuilt into
// OpenAI's rerank envelope. alias is the client's own requested model id
// (gatewayAliasKey), echoed in the answer when set; model is the resolved
// upstream id the run path takes. Scores pass through as the upstream sent
// them: the gateway applies no sigmoid or other rescaling.
func (a *openaiAdapter) workersAIRerank(ctx context.Context, w http.ResponseWriter, req map[string]any, alias string) (usage, error) {
	model, _ := req["model"].(string)
	path, err := workersAIRunPath(model)
	if err != nil {
		return usage{}, err
	}
	responseModel := model
	if alias != "" {
		responseModel = alias
	}

	query, _ := req["query"].(string)
	if query == "" {
		return usage{}, &translateError{msg: "query is required"}
	}
	docs, _ := req["documents"].([]any)
	if len(docs) == 0 {
		return usage{}, &translateError{msg: "documents must not be empty"}
	}
	texts, err := rerankDocumentTexts(docs)
	if err != nil {
		return usage{}, err
	}
	topN, hasTopN, err := rerankTopN(req["top_n"])
	if err != nil {
		return usage{}, err
	}
	returnDocuments, _ := req["return_documents"].(bool)

	contexts := make([]map[string]any, len(texts))
	for i, text := range texts {
		contexts[i] = map[string]any{"text": text}
	}
	body := map[string]any{"query": query, "contexts": contexts}
	if hasTopN {
		body["top_k"] = topN
	}

	resp, err := upstreamJSON(ctx, a.client, http.MethodPost, a.baseForCtx(ctx)+path, a.requestHeaders(true), body, a.retry, a.timeout, a.adapterName)
	if err != nil {
		return usage{}, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return usage{}, newProviderHTTPError(resp)
	}
	raw, err := readAllLimited(resp.Body, resp.ContentLength, maxResponseBytes)
	if err != nil {
		return usage{}, fmt.Errorf("%w: read response body: %w", errUpstream, err)
	}
	var env workersAIEnvelope
	if err = json.Unmarshal(raw, &env); err != nil {
		return usage{}, fmt.Errorf("%w: decode workers-ai response: %w", errUpstream, err)
	}
	if !env.Success || len(env.Result) == 0 || string(env.Result) == "null" {
		return usage{}, fmt.Errorf("%w: workers-ai response carries no result", errUpstream)
	}
	var result workersAIRerankResponse
	if err = json.Unmarshal(env.Result, &result); err != nil {
		return usage{}, fmt.Errorf("%w: decode workers-ai rerank result: %w", errUpstream, err)
	}
	ranked, err := rankRerankResults(result.Response, texts, topN, hasTopN, returnDocuments)
	if err != nil {
		return usage{}, err
	}

	out := map[string]any{"object": "list", "model": responseModel, "results": ranked}
	b, err := json.Marshal(out)
	if err != nil {
		return usage{}, fmt.Errorf("%w: marshal translated rerank response: %w", errUpstream, err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
	// Workers AI reports no token usage for rerank, so the zero value is the
	// honest answer rather than an estimate the caller would bill.
	return usage{}, nil
}

// rankRerankResults sorts the upstream's scored documents by score
// descending, cuts them to top_n when the client asked for one, and returns
// them in the OpenAI rerank result shape. An id outside the request's own
// document range is an upstream error: it names a document the client never
// sent, so there is no text to attach and no way to report it meaningfully.
func rankRerankResults(results []workersAIRerankResult, texts []string, topN int, hasTopN, returnDocuments bool) ([]map[string]any, error) {
	for _, r := range results {
		if r.ID < 0 || r.ID >= len(texts) {
			return nil, fmt.Errorf("%w: workers-ai rerank scored document id %d, out of range for %d documents", errUpstream, r.ID, len(texts))
		}
	}
	// A stable sort keeps the upstream's own order for equal scores, so a
	// client sees a deterministic answer rather than a shuffled one.
	sorted := make([]workersAIRerankResult, len(results))
	copy(sorted, results)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Score > sorted[j].Score })
	if hasTopN && len(sorted) > topN {
		sorted = sorted[:topN]
	}
	out := make([]map[string]any, len(sorted))
	for i, r := range sorted {
		entry := map[string]any{"index": r.ID, "relevance_score": r.Score}
		if returnDocuments {
			entry["document"] = map[string]any{"text": texts[r.ID]}
		}
		out[i] = entry
	}
	return out, nil
}
