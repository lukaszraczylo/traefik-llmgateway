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

// openaiAdapter is the providerAdapter for provider type "openai": OpenAI
// itself, and any OpenAI-compatible upstream (the operator's own gateway
// included — a real deployment target for this adapter is keyless).
type openaiAdapter struct {
	// modelBases and pathBases are ProviderConfig.ModelBaseURLs and
	// PathBaseURLs, validated and slash-trimmed by buildAdapters. Both nil
	// (the default) means every request uses baseURL.
	modelBases map[string]string
	pathBases  map[string]string
	client     *http.Client
	// retry is nil for every adapter built by a bare newOpenAIAdapter call
	// (every v0.1 test, and any caller that never wires one) — nil-safe,
	// per retryPolicy.do's own contract, so leaving it unset is exactly
	// v0.1's one-attempt behavior. buildAdapters (providers.go) sets it
	// from cfg.Retry for production use.
	retry       *retryPolicy
	adapterName string
	baseURL     string
	apiKey      string
	// metadataPath is ProviderConfig.MetadataPath (feature v0.23), set by
	// buildAdapters (providers.go) after construction — empty (the
	// default) makes fetchModelMetadata a no-op, so every existing
	// newOpenAIAdapter call site (every test, and any caller that never
	// sets this) keeps behaving exactly as before this feature existed.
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
	// timeout is this adapter's resolved per-request timeout
	// (resolveProviderTimeout, timeout.go) — UNLIKE retry above, it is NOT
	// left at its zero value by a bare newOpenAIAdapter call: a
	// zero-duration timeout would make watchdogBody's watchdog fire
	// immediately (time.AfterFunc(0, ...) runs at the next scheduler
	// tick), the opposite of "no timeout configured". newOpenAIAdapter
	// sets it to defaultRequestTimeout; buildAdapters (providers.go)
	// overwrites it with the real, config-resolved value for production
	// use, the same way it overwrites retry/metadataPath above.
	timeout    time.Duration
	upstreamMu sync.Mutex
}

// newOpenAIAdapter returns an openaiAdapter for provider name, with base as
// its already-defaulted, trailing-slash-trimmed base URL and apiKey as
// already resolved by resolveSecret (empty means keyless). It builds one
// shared *http.Client, reused for every request this adapter makes, with
// its Transport.ResponseHeaderTimeout set to defaultRequestTimeout — see
// the timeout field's own doc comment for why this constructor cannot
// leave timeout at its zero value the way it leaves retry at nil.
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

// injectAuth implements providerAdapter: OpenAI's bearer-token scheme. A
// no-op when a.apiKey is empty, per the keyless-upstream ruling — a request
// against a keyless upstream must carry no Authorization header at all,
// not one with an empty token.
func (a *openaiAdapter) injectAuth(r *http.Request) {
	if a.apiKey == "" {
		return
	}
	r.Header.Set("Authorization", "Bearer "+a.apiKey)
}

// requestHeaders returns the headers for one upstream request: a
// Content-Type when the request carries a JSON body, plus whatever
// injectAuth adds. Built through injectAuth (rather than setting
// Authorization directly) so this adapter's outgoing requests exercise the
// same auth path the providerAdapter interface exposes to callers.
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

// chatCompletion implements providerAdapter.
//
// When req["stream"] is true, chatCompletion always forces
// stream_options.include_usage=true on the outgoing request — a client
// sending include_usage=false must not be able to suppress upstream usage
// reporting and escape token/cost budgets (controller ruling C1). It merges
// that into a copy of the client's own stream_options map when present, so
// the caller's map is never mutated in place. clientAskedUsage records
// whether the client itself asked for usage (via isTruthy on the client's
// own include_usage value, never the forced upstream one), so the
// streaming response can still suppress the resulting usage-only chunk
// from a client that never asked for it, while always capturing the usage
// for accounting.
func (a *openaiAdapter) chatCompletion(ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
	// gatewayAliasKey must never reach the real provider: an openai-type
	// adapter forwards req verbatim as the upstream wire body, so a
	// leftover alias entry would arrive as an unrecognized request field.
	// This adapter's own response is a verbatim passthrough of whatever
	// the upstream returns, so — unlike anthropic/gemini — there is no
	// alias to echo back into it (documented in gatewayAliasKey's doc
	// comment, routes_unified.go).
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
	delete(req, gatewayAliasKey) // see chatCompletion's identical delete for why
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
	// The client's own model id, echoed back by the workers-ai dialect's
	// rebuilt response (a verbatim forward cannot echo it at all). Read
	// before the unconditional delete below, matching anthropic/gemini's
	// ALIAS ECHO convention.
	alias, _ := req[gatewayAliasKey].(string)
	delete(req, gatewayAliasKey) // see chatCompletion's identical delete for why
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

// forwardJSON reads resp's full body (capped at maxResponseBytes),
// extracts its usage for accounting, and writes resp's Content-Type (chosen
// by the upstream, stored and replayed by the response cache),
// status code, and body verbatim to w — the non-streaming passthrough both
// chatCompletion and embeddings use. A body that fails to decode as JSON
// still passes through unchanged; forwardJSON only fails on a read error,
// since a malformed-but-readable body is the upstream's problem to answer
// for, not a reason to swallow the response.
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

// forwardStream reads body as an upstream text/event-stream and forwards
// each event to w via a fresh sseWriter, flushing per event. The final
// usage-only chunk (empty "choices", non-null "usage") is captured into
// the returned usage either way, but only forwarded to the client when
// clientAskedUsage is true — otherwise it is dropped, since the client
// never asked for it and chatCompletion only requested it upstream for
// accounting. The "[DONE]" sentinel is always forwarded. On a mid-stream
// read error (upstream drops the connection, client context is canceled),
// forwardStream still returns whatever usage it had already captured
// alongside the error — a usage chunk that arrived before the break must
// not be discarded and billed as zero.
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
		// u carries whatever usage was already captured before the stream
		// broke — a usage chunk that arrived, then a dropped connection,
		// must not report as zero and get treated as an unbilled request.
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

// imagesGeneration implements providerAdapter: a native forward to
// {base}/v1/images/generations. req has already had its "model" field
// rewritten to the provider's own model id by the caller (routes_media.go),
// matching chatCompletion/embeddings' contract. Images are never
// cost-accounted (spec §3, v0.2), so this always returns a zero usage,
// regardless of what the upstream response reports.
func (a *openaiAdapter) imagesGeneration(ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
	// gatewayAliasKey must never reach the real provider, mirroring
	// chatCompletion's identical delete above: routes_media.go never sets
	// this key itself for a media route (its doc comment), but this
	// adapter forwards req verbatim as the upstream wire body, so a
	// client independently sending a literal "__alias" field of its own
	// would otherwise leak straight through as an unrecognized request
	// field. Unconditional, not conditional on whether the gateway set
	// it — the same defensive posture chatCompletion/embeddings already
	// take.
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

// audioSpeech implements providerAdapter: a native forward to
// {base}/v1/audio/speech. body is the caller's already re-marshaled JSON
// request (routes_media.go rewrites "model" to the provider's own model id
// before calling in). The response is binary audio, streamed to w via a
// flushWriter as it arrives rather than buffered in full: once this loop
// starts copying bytes, the response has already committed to the client
// and can no longer be retried — matching spec §1's "retry only while ZERO
// response bytes have reached the client" (the retry itself lives entirely
// inside upstreamRawBytes, above this point).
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

// audioTranscription implements providerAdapter: a native forward to
// {base}/v1/audio/transcriptions. body is the multipart request
// routes_media.go hands in — the client's original bytes when its "model"
// field already named the resolved upstream model id, or a rewritten
// body (a fresh boundary, every other part copied verbatim) when it did
// not, per rewriteMultipartModel's controller ruling — and contentType
// matches whichever body this call received, so the upstream always sees
// a Content-Type whose boundary parameter is consistent with what
// actually follows it. The response (JSON or plain text, depending on the
// client's requested response_format) is copied through unchanged, the
// same non-streaming path images.generations uses.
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

// forwardMediaBody reads resp's full body (capped at maxResponseBytes) and
// writes resp's Content-Type, status code, and body verbatim to w — the
// copy-through path images.generations and audio-transcriptions share.
// Unlike forwardJSON, it never extracts usage: images/audio are never
// cost-accounted (spec §3, v0.2), so there is nothing to parse the body
// for.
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

// listModels implements providerAdapter. It queries baseURL and every
// distinct modelBaseUrls upstream; an id counts only when the upstream
// that lists it is the one requests for that id are routed to. A baseURL
// failure fails the listing, so a refresh never drops the models of a
// down baseURL. A failing modelBaseUrls upstream is recorded (see
// upstreamErrors) and skipped: its configured models stay served, and the
// other upstreams' ids still merge.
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

// modelMetadataPayload is the wire shape read from
// ProviderConfig.MetadataPath. It carries two upstream dialects, because
// the runtimes that report per-model context do not agree on a field
// name:
//
//   - LM Studio's own native endpoint (a real deployment sets
//     MetadataPath to "/api/v0/models"), verified live against a running
//     instance (2026-08): {"data":[{"id":...,"max_context_length":262144,
//     "loaded_context_length":4096}, ...]}.
//   - vLLM's OpenAI-compatible /v1/models, verified live against vLLM
//     0.28 (2026-09): {"data":[{"id":...,"max_model_len":8192, ...}]}.
//     vLLM reports neither LM Studio field, so before max_model_len was
//     read here a vLLM-backed provider had to have every model's context
//     pinned by hand in modelMeta, and any model rename or window change
//     silently served a stale number.
//
// Distinct from modelsPayload above, which is the same /v1/models
// endpoint decoded for ids alone.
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

// fetchModelMetadata implements modelMetadataFetcher (feature v0.23,
// registry.go): when a.metadataPath is configured, fetches it and
// returns each reported model id's discovery-captured context length.
// It prefers loaded_context_length when the upstream reports one greater
// than zero — the context actually usable right now, which a runtime can
// configure smaller than the model's own maximum under VRAM-constrained
// settings — and otherwise takes the widest declared window, which is
// max_context_length on LM Studio and max_model_len on vLLM. a.
// metadataPath left empty (the default; every provider except an
// operator's opt-in) is a fast no-op: (nil, nil), never an error, so
// registry.go's captureModelMetadata can invoke this unconditionally on
// every openai-type adapter without a config check of its own. A
// non-2xx response or a decode failure returns an error — the caller
// treats it as non-fatal, per this feature's own "absent/failed = no
// metadata captured" ruling.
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
		// Widest declared window first, by dialect: LM Studio's
		// max_context_length, else vLLM's max_model_len. An upstream
		// reports one or the other, never both.
		ctxLen := d.MaxContextLength
		if ctxLen == 0 {
			ctxLen = d.MaxModelLen
		}
		// loaded_context_length still wins where it is reported: it is the
		// context actually usable right now, which a runtime can configure
		// smaller than the model's own maximum.
		if d.LoadedContextLength > 0 {
			ctxLen = d.LoadedContextLength
		}
		if ctxLen > 0 {
			out[d.ID] = ctxLen
		}
	}
	return out, vision, nil
}
