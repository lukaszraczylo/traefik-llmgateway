package traefikllmgateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// openaiAdapter serves type "openai": OpenAI and any compatible upstream, which
// can be keyless.
type openaiAdapter struct {
	// modelBases and pathBases are ProviderConfig.ModelBaseURLs and
	// PathBaseURLs, validated and slash-trimmed by buildAdapters. Both nil
	// (the default) means every request uses baseURL.
	modelBases map[string]string
	pathBases  map[string]string
	client     *http.Client
	// A nil retry means one attempt; buildAdapters sets it from cfg.Retry.
	retry       *retryPolicy
	adapterName string
	baseURL     string
	apiKey      string
	// metadataPath is ProviderConfig.MetadataPath; empty makes
	// fetchModelMetadata a no-op.
	metadataPath string
	// embeddingsDialect is ProviderConfig.EmbeddingsDialect; empty is OpenAI's /v1/embeddings.
	embeddingsDialect string
	// rerankDialect is ProviderConfig.RerankDialect; empty is OpenAI's /v1/rerank.
	rerankDialect string
	// upstreamErrs is the modelBaseUrls failures of the latest listModels call; guarded by upstreamMu.
	upstreamErrs []upstreamFailure
	// metaLast is the last good metadata per upstream base; metaErrs the metadata failures of the latest fetchModelMetadata. Guarded by upstreamMu.
	metaLast map[string]map[string]int
	// visionLast is the last good per-model vision flag per upstream base. Guarded by upstreamMu.
	visionLast map[string]map[string]bool
	// refusedImages is the expiry per model that refused tool_result images. Guarded by upstreamMu.
	refusedImages map[string]time.Time
	metaErrs      []upstreamFailure
	// timeout must not be zero: a zero watchdog fires at once. The constructor
	// sets defaultRequestTimeout and buildAdapters the configured value.
	timeout    time.Duration
	upstreamMu sync.Mutex
}

// newOpenAIAdapter returns an adapter with one shared client. base is already
// defaulted and trimmed; an empty apiKey means keyless.
func newOpenAIAdapter(name, base, apiKey string) *openaiAdapter {
	return &openaiAdapter{
		adapterName: name,
		baseURL:     base,
		apiKey:      apiKey,
		client:      newAdapterHTTPClient(defaultRequestTimeout),
		timeout:     defaultRequestTimeout,
	}
}

// name implements providerAdapter.
func (a *openaiAdapter) name() string { return a.adapterName }

// typeName implements providerAdapter.
func (a *openaiAdapter) typeName() string { return providerTypeOpenAI }

// base implements providerAdapter.
func (a *openaiAdapter) base() string { return a.baseURL }

// httpClient implements providerAdapter.
func (a *openaiAdapter) httpClient() *http.Client { return a.client }

// requestTimeout implements providerAdapter.
func (a *openaiAdapter) requestTimeout() time.Duration { return a.timeout }

// injectAuth sets the bearer token, or nothing for a keyless upstream: no empty
// Authorization header.
func (a *openaiAdapter) injectAuth(r *http.Request) {
	if a.apiKey == "" {
		return
	}
	r.Header.Set("Authorization", "Bearer "+a.apiKey)
}

// requestHeaders builds the upstream headers through injectAuth.
func (a *openaiAdapter) requestHeaders(hasBody bool) http.Header {
	h := http.Header{}
	if hasBody {
		h.Set("Content-Type", "application/json")
	}
	a.injectAuth(&http.Request{Header: h})
	return h
}

// chatStreamUsage is the "usage" object OpenAI's streaming chat completion
// chunks carry: null on every content chunk, populated only on the final,
// choices-empty chunk when the client (or this adapter, see chatCompletion)
// requested it via stream_options.include_usage.
type chatStreamUsage struct {
	PromptTokens     int64              `json:"prompt_tokens"`
	CompletionTokens int64              `json:"completion_tokens"`
	PromptDetails    promptTokenDetails `json:"prompt_tokens_details"`
	// PromptCacheHitTokens is DeepSeek's cache-read count.
	PromptCacheHitTokens int64 `json:"prompt_cache_hit_tokens"`
}

// promptTokenDetails is OpenAI's prompt_tokens_details object.
type promptTokenDetails struct {
	CachedTokens int64 `json:"cached_tokens"`
}

// chatStreamChunk is the subset of one SSE chunk's JSON payload
// chatCompletion's streaming path needs: whether it carries content
// (Choices non-empty) and, on the final chunk, its usage totals.
type chatStreamChunk struct {
	Usage   *chatStreamUsage `json:"usage"`
	Choices json.RawMessage  `json:"choices"`
}

// decodeChatStreamChunk decodes usage independently of choices, so a
// malformed choices value cannot lose the chunk's usage. choices holds each
// choice's raw JSON; hasChoices is false only for an absent, null or empty
// array, and true when choices is present but not an array.
func decodeChatStreamChunk(data []byte) (*chatStreamUsage, []json.RawMessage, bool) {
	var c chatStreamChunk
	if json.Unmarshal(data, &c) != nil && c.Usage == nil {
		var u struct {
			Usage *chatStreamUsage `json:"usage"`
		}
		if json.Unmarshal(data, &u) == nil {
			c.Usage = u.Usage
		}
	}
	if len(c.Choices) == 0 || string(c.Choices) == "null" {
		return c.Usage, nil, false
	}
	var choices []json.RawMessage
	if json.Unmarshal(c.Choices, &choices) != nil {
		return c.Usage, nil, true
	}
	return c.Usage, choices, len(choices) > 0
}

// deltaMetaKeys are delta keys whose string values are identifiers or binary
// payloads, not output text.
var deltaMetaKeys = map[string]bool{"role": true, "id": true, "type": true, "name": true, "data": true}

// maxDeltaDepth bounds the walk so a hostile upstream cannot drive deep
// interpreted recursion.
const maxDeltaDepth = 8

// deltaTextBytes sums the byte length of every string leaf under v except
// those under deltaMetaKeys.
func deltaTextBytes(v any, depth int) int64 {
	if depth > maxDeltaDepth {
		return 0
	}
	var n int64
	switch t := v.(type) {
	case string:
		n = int64(len(t))
	case []any:
		for i := range t {
			n += deltaTextBytes(t[i], depth+1)
		}
	case map[string]any:
		for k, e := range t {
			if deltaMetaKeys[k] {
				continue
			}
			n += deltaTextBytes(e, depth+1)
		}
	}
	return n
}

// dropMirroredReasoning removes the copies of reasoning text that some
// upstreams repeat under reasoning_details or a second reasoning key, so
// each distinct text counts once.
func dropMirroredReasoning(delta map[string]any) {
	rc, _ := delta["reasoning_content"].(string)
	r, _ := delta["reasoning"].(string)
	if rc != "" && rc == r {
		delete(delta, "reasoning")
		r = ""
	}
	if rc != "" || r != "" {
		delete(delta, "reasoning_details")
	}
}

// chunkOutputBytes sums the forwarded output text of every choice and
// reports whether any delta carried a non-null key other than role; a choice
// that does not decode contributes nothing.
func chunkOutputBytes(choices []json.RawMessage) (int64, bool) {
	var n int64
	has := false
	for i := range choices {
		var ch struct {
			Delta map[string]any `json:"delta"`
		}
		if json.Unmarshal(choices[i], &ch) != nil {
			continue
		}
		for k, v := range ch.Delta {
			if k != "role" && v != nil {
				has = true
			}
		}
		dropMirroredReasoning(ch.Delta)
		n += deltaTextBytes(ch.Delta, 0)
	}
	return n, has
}

// chatCompletion implements providerAdapter. For a stream it forces
// stream_options.include_usage on a copy of the client's options, so
// include_usage=false cannot escape budgets. The usage chunk is relayed only if
// the client asked for it.
func (a *openaiAdapter) chatCompletion(ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
	// The alias key must not reach the provider. This adapter relays replies
	// verbatim, so it echoes no alias.
	delete(req, gatewayAliasKey)
	streaming, _ := req["stream"].(bool)
	clientAskedUsage := false
	if streaming {
		merged := map[string]any{}
		if existing, ok := req["stream_options"].(map[string]any); ok {
			for k, v := range existing {
				merged[k] = v
			}
			clientAskedUsage = isTruthy(existing["include_usage"])
		}
		merged["include_usage"] = true
		req["stream_options"] = merged
	}

	hdr := a.requestHeaders(true)
	if streaming {
		// Ask the upstream for an SSE response. The Content-Type check below
		// still decides which forwarding path runs — an upstream that
		// ignores stream=true may answer with JSON regardless of this
		// header.
		hdr.Set("Accept", "text/event-stream")
	}

	resp, err := upstreamJSON(ctx, a.client, http.MethodPost, a.baseForCtx(ctx)+"/v1/chat/completions", hdr, withStrippedMessages(req, stripOpenAIMessageSignatures), a.retry, a.timeout, a.adapterName)
	if err != nil {
		return usage{}, err
	}
	defer resp.Body.Close() //nolint:errcheck // read-side close; nothing actionable on failure

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return usage{}, newProviderHTTPError(resp)
	}

	if streaming && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return a.forwardStream(w, resp.Body, clientAskedUsage)
	}
	// Either a non-streaming request, or a streaming one whose upstream
	// ignored stream=true and answered with a normal JSON body: forward it
	// through the same verbatim passthrough non-streaming responses use,
	// instead of emitting an empty SSE stream for a body that was never SSE.
	return a.forwardJSON(w, resp)
}

// embeddings implements providerAdapter. Embeddings responses never
// stream, so it is forwardJSON end to end, same as chatCompletion's
// non-streaming path.
func (a *openaiAdapter) embeddings(ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
	delete(req, gatewayAliasKey)
	if a.embeddingsDialect == embeddingsDialectWorkersAI {
		return a.workersAIEmbeddings(ctx, w, req)
	}
	resp, err := upstreamJSON(ctx, a.client, http.MethodPost, a.baseForCtx(ctx)+"/v1/embeddings", a.requestHeaders(true), req, a.retry, a.timeout, a.adapterName)
	if err != nil {
		return usage{}, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return usage{}, newProviderHTTPError(resp)
	}
	return a.forwardJSON(w, resp)
}

// rerank implements providerAdapter. A rerank response never streams, so it
// is forwardJSON end to end, same as embeddings.
func (a *openaiAdapter) rerank(ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
	// The workers-ai dialect rebuilds the reply and echoes the alias, so read
	// it before the delete.
	alias, _ := req[gatewayAliasKey].(string)
	delete(req, gatewayAliasKey)
	if a.rerankDialect == rerankDialectWorkersAI {
		return a.workersAIRerank(ctx, w, req, alias)
	}
	resp, err := upstreamJSON(ctx, a.client, http.MethodPost, a.baseForCtx(ctx)+"/v1/rerank", a.requestHeaders(true), req, a.retry, a.timeout, a.adapterName)
	if err != nil {
		return usage{}, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return usage{}, newProviderHTTPError(resp)
	}
	return a.forwardJSON(w, resp)
}

// chatUsagePayload extracts the fields forwardJSON needs from a
// non-streaming response body: OpenAI's chat completion and embeddings
// responses both carry a top-level "usage" object, embeddings' simply
// omitting completion_tokens (it decodes as its zero value).
type chatUsagePayload struct {
	Choices []chatChoice    `json:"choices"`
	Usage   chatStreamUsage `json:"usage"`
}

// chatChoice is the part of a non-streaming choice the router outcome counters read.
type chatChoice struct {
	FinishReason string `json:"finish_reason"`
	Message      struct {
		Content      json.RawMessage `json:"content"`
		ToolCalls    json.RawMessage `json:"tool_calls"`
		FunctionCall json.RawMessage `json:"function_call"`
		Refusal      json.RawMessage `json:"refusal"`
	} `json:"message"`
}

func (c chatChoice) hasOutput() bool {
	m := c.Message
	return !smartJSONEmpty(m.Content) || !smartJSONEmpty(m.ToolCalls) || !smartJSONEmpty(m.FunctionCall) || !smartJSONEmpty(m.Refusal)
}

// forwardJSON reads the body (capped at maxResponseBytes), extracts usage, and
// writes Content-Type, status and body verbatim. An undecodable body still
// passes; only a read error fails.
func (a *openaiAdapter) forwardJSON(w http.ResponseWriter, resp *http.Response) (usage, error) {
	body, err := readAllLimited(resp.Body, resp.ContentLength, maxResponseBytes)
	if err != nil {
		return usage{}, fmt.Errorf("%w: read response body: %w", errUpstream, err)
	}

	return a.writeJSON(w, resp.StatusCode, resp.Header.Get("Content-Type"), body), nil
}

// writeJSON writes body to w verbatim and returns the usage it reports.
func (a *openaiAdapter) writeJSON(w http.ResponseWriter, status int, contentType string, body []byte) usage {
	var payload chatUsagePayload
	_ = json.Unmarshal(body, &payload) // best-effort usage extraction; body still forwards verbatim below

	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)

	u := usage{prompt: payload.Usage.PromptTokens, completion: payload.Usage.CompletionTokens, cached: cachedPromptTokens(payload.Usage.PromptDetails.CachedTokens, payload.Usage.PromptCacheHitTokens)}
	if len(payload.Choices) > 0 {
		c := payload.Choices[0]
		u = withAnswerFlags(u, c.FinishReason, c.hasOutput())
	}
	return u
}

// sseDoneMarker is the exact data payload readSSE hands forwardStream for
// the OpenAI streaming convention's terminal event.
const sseDoneMarker = "[DONE]"

// forwardStream relays the upstream SSE stream, flushing per event, captures
// the usage-only chunk (relayed only if clientAskedUsage) and always forwards
// [DONE]. On a read error it returns the usage captured so far, so it is still
// billed.
func (a *openaiAdapter) forwardStream(w http.ResponseWriter, body io.Reader, clientAskedUsage bool) (usage, error) {
	sw := newSSEWriter(w)
	var u usage
	finish := ""
	hasOutput := false
	var outBytes, outChunks int64

	sawDone := false

	err := readSSE(body, func(ev sseEvent) error {
		if string(ev.data) == sseDoneMarker {
			sawDone = true
			sw.writeDone()
			return nil
		}
		if f := chunkFinishReason(ev.data); f != "" {
			finish = f
		}
		if !hasOutput {
			hasOutput = chunkHasOutput(ev.data)
		}

		chunkUsage, choices, hasChoices := decodeChatStreamChunk(ev.data)
		hasUsage := chunkUsage != nil
		chunkBytes, chunkOut := chunkOutputBytes(choices)
		outBytes += chunkBytes
		if chunkOut {
			outChunks++
		}
		if hasUsage {
			u.prompt = chunkUsage.PromptTokens
			u.completion = chunkUsage.CompletionTokens
			u.cached = cachedPromptTokens(chunkUsage.PromptDetails.CachedTokens, chunkUsage.PromptCacheHitTokens)
		}

		isUsageOnlyChunk := hasUsage && !hasChoices
		if isUsageOnlyChunk && !clientAskedUsage {
			return nil
		}
		return sw.writeData(ev.data)
	})
	if err == nil && !sawDone && finish == "" {
		err = errStreamTruncated
	}
	if err != nil {
		// Estimate when the stream broke before reporting completion usage.
		if u.completion == 0 && outBytes > 0 {
			u.completion = estimateCompletionTokens(outBytes)
			u.estimated = true
		} else if u.completion == 0 && outChunks > 0 {
			// Non-text deltas still cost output: floor at one token per chunk.
			u.completion = outChunks
			if u.completion > maxEstimatedPromptTokens {
				u.completion = maxEstimatedPromptTokens
			}
			u.estimated = true
		}
		return u, fmt.Errorf("%w: stream: %w", errUpstream, err)
	}
	return withAnswerFlags(u, finish, hasOutput), nil
}

// imagesGeneration forwards to /v1/images/generations. Images are never
// cost-accounted.
func (a *openaiAdapter) imagesGeneration(ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
	// A client can send "__alias" itself; do not forward it.
	delete(req, gatewayAliasKey)
	resp, err := upstreamJSON(ctx, a.client, http.MethodPost, a.baseForCtx(ctx)+"/v1/images/generations", a.requestHeaders(true), req, a.retry, a.timeout, a.adapterName)
	if err != nil {
		return usage{}, err
	}
	defer resp.Body.Close() //nolint:errcheck // read-side close; nothing actionable on failure

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return usage{}, newProviderHTTPError(resp)
	}
	return usage{}, a.forwardMediaBody(w, resp)
}

// audioSpeech forwards to /v1/audio/speech and streams the binary reply. Once
// copying starts it cannot be retried.
func (a *openaiAdapter) audioSpeech(ctx context.Context, w http.ResponseWriter, body []byte, contentType string) (usage, error) {
	hdr := a.requestHeaders(false)
	if contentType != "" {
		hdr.Set("Content-Type", contentType)
	}
	resp, err := upstreamRawBytes(ctx, a.client, http.MethodPost, a.baseForCtx(ctx)+"/v1/audio/speech", hdr, body, a.retry, a.timeout, a.adapterName)
	if err != nil {
		return usage{}, err
	}
	defer resp.Body.Close() //nolint:errcheck // read-side close; nothing actionable on failure

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return usage{}, newProviderHTTPError(resp)
	}

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	fw := newFlushWriter(w)
	if _, err := io.Copy(fw, io.LimitReader(resp.Body, maxResponseBytes)); err != nil {
		return usage{}, fmt.Errorf("%w: stream audio response: %w", errUpstream, err)
	}
	return usage{}, nil
}

// audioTranscription forwards the multipart body to /v1/audio/transcriptions.
// contentType must carry that body's boundary (rewriteMultipartModel can change
// it).
func (a *openaiAdapter) audioTranscription(ctx context.Context, w http.ResponseWriter, body []byte, contentType string) (usage, error) {
	hdr := a.requestHeaders(false)
	if contentType != "" {
		hdr.Set("Content-Type", contentType)
	}
	resp, err := upstreamRawBytes(ctx, a.client, http.MethodPost, a.baseForCtx(ctx)+"/v1/audio/transcriptions", hdr, body, a.retry, a.timeout, a.adapterName)
	if err != nil {
		return usage{}, err
	}
	defer resp.Body.Close() //nolint:errcheck // read-side close; nothing actionable on failure

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return usage{}, newProviderHTTPError(resp)
	}
	return usage{}, a.forwardMediaBody(w, resp)
}

// forwardMediaBody copies a media reply verbatim, with no usage extraction.
func (a *openaiAdapter) forwardMediaBody(w http.ResponseWriter, resp *http.Response) error {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("%w: read response body: %w", errUpstream, err)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
	return nil
}

// modelsPayload is the "data": [{"id": ...}, ...] shape OpenAI's
// /v1/models endpoint returns.
type modelsPayload struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

// upstreamFailure is one modelBaseUrls upstream that failed discovery.
type upstreamFailure struct {
	Upstream string
	Err      string
}

// upstreamErrorReporter is implemented by adapters whose discovery tolerates
// a failing secondary upstream and reports it out of band.
type upstreamErrorReporter interface {
	upstreamErrors() []upstreamFailure
}

// upstreamErrors returns the modelBaseUrls failures of the latest listModels
// call, followed by those of the latest metadata fetch.
func (a *openaiAdapter) upstreamErrors() []upstreamFailure {
	a.upstreamMu.Lock()
	defer a.upstreamMu.Unlock()
	out := make([]upstreamFailure, 0, len(a.upstreamErrs)+len(a.metaErrs))
	out = append(out, a.upstreamErrs...)
	return append(out, a.metaErrs...)
}

func (a *openaiAdapter) setUpstreamErrors(errs []upstreamFailure) {
	a.upstreamMu.Lock()
	a.upstreamErrs = errs
	a.upstreamMu.Unlock()
}

// listModels queries baseURL and every distinct modelBaseUrls upstream. An id
// counts only when its requests are routed to the upstream that lists it. A
// baseURL failure fails the listing, so a refresh cannot drop its models. A
// failing modelBaseUrls upstream is recorded and skipped.
func (a *openaiAdapter) listModels(ctx context.Context) ([]string, error) {
	bases := a.upstreamBases()
	listed := make([][]string, len(bases))
	errs := a.queryUpstreams(ctx, bases, func(uctx context.Context, i int) error {
		var err error
		listed[i], err = a.listModelsFrom(uctx, bases[i])
		return err
	})
	var ids []string
	var failures []upstreamFailure
	seen := make(map[string]bool)
	for i, base := range bases {
		if err := errs[i]; err != nil {
			if i == 0 || ctx.Err() != nil {
				a.setUpstreamErrors(nil)
				return nil, err
			}
			failures = append(failures, upstreamFailure{Upstream: base, Err: err.Error()})
			continue
		}
		for _, id := range listed[i] {
			if a.baseForModel(id) != base || seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
	}
	a.setUpstreamErrors(failures)
	return ids, nil
}

// upstreamFallbackTimeout caps a modelBaseUrls request when the parent
// context has no deadline.
const upstreamFallbackTimeout = 30 * time.Second

// queryUpstreams runs fn for every base concurrently and returns one error
// per base. baseURL (index 0) runs on ctx; each other upstream gets its own
// child context, so a hanging upstream cannot use up the budget of the rest.
func (a *openaiAdapter) queryUpstreams(ctx context.Context, bases []string, fn func(ctx context.Context, i int) error) []error {
	errs := make([]error, len(bases))
	var wg sync.WaitGroup
	for i := range bases {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			uctx := ctx
			if i > 0 {
				var cancel context.CancelFunc
				uctx, cancel = context.WithTimeout(ctx, childUpstreamTimeout(ctx))
				defer cancel()
			}
			errs[i] = fn(uctx, i)
		}(i)
	}
	wg.Wait()
	return errs
}

// childUpstreamTimeout is 3/4 of the time left on ctx, leaving headroom for
// the caller to finish inside the parent deadline.
func childUpstreamTimeout(ctx context.Context) time.Duration {
	if dl, ok := ctx.Deadline(); ok {
		return time.Until(dl) * 3 / 4
	}
	return upstreamFallbackTimeout
}

// upstreamBases returns baseURL followed by the other distinct modelBaseUrls
// values in sorted order.
func (a *openaiAdapter) upstreamBases() []string {
	bases := []string{a.baseURL}
	var extra []string
	seen := map[string]bool{a.baseURL: true}
	for _, b := range a.modelBases {
		if !seen[b] {
			seen[b] = true
			extra = append(extra, b)
		}
	}
	sort.Strings(extra)
	return append(bases, extra...)
}

func (a *openaiAdapter) listModelsFrom(ctx context.Context, base string) ([]string, error) {
	resp, err := upstreamJSON(ctx, a.client, http.MethodGet, base+"/v1/models", a.requestHeaders(false), nil, a.retry, a.timeout, a.adapterName)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, newProviderHTTPError(resp)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("%w: read response body: %w", errUpstream, err)
	}

	var payload modelsPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("%w: decode models response: %w", errUpstream, err)
	}

	ids := make([]string, len(payload.Data))
	for i, d := range payload.Data {
		ids[i] = d.ID
	}
	return ids, nil
}

// modelMetadataPayload reads ProviderConfig.MetadataPath in two dialects: LM
// Studio's /api/v0/models (max_context_length, loaded_context_length) and
// vLLM's /v1/models (max_model_len).
type modelMetadataPayload struct {
	Data []modelMetadataEntry `json:"data"`
}

// modelMetadataEntry is one model in a metadata response. Architecture and
// Info stay raw: their shape varies between engines, and a field this gateway
// cannot read must not fail the whole payload.
type modelMetadataEntry struct {
	ID                  string          `json:"id"`
	Architecture        json.RawMessage `json:"architecture"`
	Info                json.RawMessage `json:"info"`
	MaxContextLength    int             `json:"max_context_length"`
	LoadedContextLength int             `json:"loaded_context_length"`
	MaxModelLen         int             `json:"max_model_len"`
}

// imageModality names image input in architecture.input_modalities
// (OpenRouter and llama.cpp).
const imageModality = "image"

// discoveredVisionOf reads a model's vision flag from the two dialects an
// upstream can send: Open WebUI's info.meta.capabilities.vision, which wins,
// then architecture.input_modalities. It returns nil when neither says.
func discoveredVisionOf(architecture, info json.RawMessage) *bool {
	if len(info) > 0 {
		var i struct {
			Meta struct {
				Capabilities struct {
					Vision *bool `json:"vision"`
				} `json:"capabilities"`
			} `json:"meta"`
		}
		if json.Unmarshal(info, &i) == nil && i.Meta.Capabilities.Vision != nil {
			v := *i.Meta.Capabilities.Vision
			return &v
		}
	}
	if len(architecture) == 0 {
		return nil
	}
	var a struct {
		InputModalities []string `json:"input_modalities"`
	}
	if json.Unmarshal(architecture, &a) != nil || len(a.InputModalities) == 0 {
		return nil
	}
	v := false
	for _, m := range a.InputModalities {
		if m == imageModality {
			v = true
			break
		}
	}
	return &v
}

// fetchModelMetadata returns each model's context length from metadataPath, or
// (nil, nil) when unset. loaded_context_length wins when positive: it is what
// is usable now, and can be smaller than the model maximum. A failure is
// non-fatal to the caller.
func (a *openaiAdapter) fetchModelMetadata(ctx context.Context) (map[string]int, error) {
	if a.metadataPath == "" {
		return nil, nil
	}

	bases := a.upstreamBases()
	got := make([]map[string]int, len(bases))
	vis := make([]map[string]bool, len(bases))
	errs := a.queryUpstreams(ctx, bases, func(uctx context.Context, i int) error {
		var err error
		got[i], vis[i], err = a.fetchModelMetadataFrom(uctx, bases[i])
		return err
	})
	out := make(map[string]int)
	var firstErr error
	var failures []upstreamFailure
	ok := false
	a.upstreamMu.Lock()
	if a.metaLast == nil {
		a.metaLast = make(map[string]map[string]int)
	}
	if a.visionLast == nil {
		a.visionLast = make(map[string]map[string]bool)
	}
	for i, base := range bases {
		src := got[i]
		if errs[i] != nil {
			if firstErr == nil {
				firstErr = errs[i]
			}
			failures = append(failures, upstreamFailure{Upstream: base, Err: "metadata: " + errs[i].Error()})
			src = a.metaLast[base]
		} else {
			ok = true
			a.metaLast[base] = got[i]
			a.visionLast[base] = vis[i]
		}
		for id, n := range src {
			if a.baseForModel(id) == base {
				out[id] = n
			}
		}
	}
	if ok && ctx.Err() == nil {
		a.metaErrs = failures
	}
	a.upstreamMu.Unlock()
	if !ok {
		return nil, firstErr
	}
	return out, nil
}

// discoveredVision returns each model's vision flag from the latest good
// metadata of the upstream that serves it. Models whose upstream said
// nothing are absent.
func (a *openaiAdapter) discoveredVision() map[string]bool {
	a.upstreamMu.Lock()
	defer a.upstreamMu.Unlock()
	out := make(map[string]bool)
	for base, m := range a.visionLast {
		for id, v := range m {
			if a.baseForModel(id) == base {
				out[id] = v
			}
		}
	}
	return out
}

func (a *openaiAdapter) fetchModelMetadataFrom(ctx context.Context, base string) (map[string]int, map[string]bool, error) {
	resp, err := upstreamJSON(ctx, a.client, http.MethodGet, base+a.metadataPath, a.requestHeaders(false), nil, a.retry, a.timeout, a.adapterName)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, newProviderHTTPError(resp)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: read metadata response body: %w", errUpstream, err)
	}

	var payload modelMetadataPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, nil, fmt.Errorf("%w: decode metadata response: %w", errUpstream, err)
	}

	out := make(map[string]int, len(payload.Data))
	vision := make(map[string]bool)
	for _, d := range payload.Data {
		if v := discoveredVisionOf(d.Architecture, d.Info); v != nil {
			vision[d.ID] = *v
		}
		// LM Studio or vLLM field; an upstream reports only one.
		ctxLen := d.MaxContextLength
		if ctxLen == 0 {
			ctxLen = d.MaxModelLen
		}
		// The loaded context wins.
		if d.LoadedContextLength > 0 {
			ctxLen = d.LoadedContextLength
		}
		if ctxLen > 0 {
			out[d.ID] = ctxLen
		}
	}
	return out, vision, nil
}
