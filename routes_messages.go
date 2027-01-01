package traefikllmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// messagesPath is the inbound route. anthropicMessagesPath
// (provider_anthropic.go) is the same string for the outbound call.
const messagesPath = "/v1/messages"

// cacheEndpointMessages keeps /v1/messages cache entries apart from chat ones:
// the wire shapes differ.
const cacheEndpointMessages = "messages"

// anthropicPassthroughForwardedHeaders is an allowlist of client headers
// forwarded to an anthropic upstream; anthropic-beta selects features. Never
// add credentials, cookies or hop-by-hop headers. injectAuth runs after the
// copy and wins.
var anthropicPassthroughForwardedHeaders = []string{"anthropic-beta"}

// handleMessages implements POST /v1/messages (Anthropic shape). It shares
// runMeteredCall with runUnified and differs in the wire translation and the
// error envelope.
//
// Unlike runUnified it decodes before admitRequestForRoute: Anthropic SDKs
// retry any status >= 500, so a request that fails before reaching a provider
// must not spend rate-limit budget.
func (g *Gateway) handleMessages(w http.ResponseWriter, r *http.Request, u *user, grp *group) {
	sw := &statusTrackingWriter{ResponseWriter: w}

	body, req, ok := g.readAndDecodeUnifiedBody(sw, r, writeAnthropicError)
	if !ok {
		return
	}

	if err := checkGatewayKeys(req); err != nil {
		writeAnthropicError(sw, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	requestedModel, _ := req["model"].(string)
	recordOf(r.Context()).setModel(requestedModel, isStreamingRequested(req))
	if requestedModel == "" {
		writeAnthropicError(sw, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}

	// Normalized so runMeteredCall and the adapters, which read a bool, see
	// every shape isStreamingRequested accepts as streaming.
	if isStreamingRequested(req) {
		req["stream"] = true
		sw.sseError = func(msg string) { writeAnthropicStreamError(sw, msg) }
	}

	scopes, ok := g.admitRequestForRoute(r.Context(), sw, u, grp, writeAnthropicError, routeMessages, int64(len(body)), "")
	if !ok {
		return
	}
	defer g.limiter.releaseReservations(scopes)

	g.runMeteredCall(sw, r, scopes, body, req, requestedModel, grp, cacheEndpointMessages, "messages route", writeAnthropicError, writeAnthropicProviderUpstreamError,
		func(a providerAdapter, ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
			if a.typeName() == providerTypeAnthropic {
				return g.callAnthropicMessagesPassthrough(ctx, w, r.Header, a, req, requestedModel)
			}
			return g.callTranslatedMessages(ctx, w, a, req, requestedModel)
		})
}

// isStreamingRequested treats any "stream" value other than false, null or
// absent as streaming, so "true" or 1 is not silently answered non-streamed.
func isStreamingRequested(req map[string]any) bool {
	v, ok := req["stream"]
	if !ok || v == nil {
		return false
	}
	return v != false
}

// responseTranslationError marks a successful, billed upstream reply that could
// not be translated. The usage still returns to the caller, so inducing this
// cannot give free tokens. It is kept apart from errUpstream so it is not
// logged as a network fault.
type responseTranslationError struct {
	err error
}

// Error implements the error interface.
func (e *responseTranslationError) Error() string { return "translate response: " + e.err.Error() }

// anthropicPassthroughHeader builds the headers of a native Anthropic call.
func (g *Gateway) anthropicPassthroughHeader(clientHeaders http.Header, adapter providerAdapter) http.Header {
	hdr := http.Header{}
	hdr.Set("Content-Type", "application/json")
	for _, name := range anthropicPassthroughForwardedHeaders {
		if g.cfg.StripClientAnthropicBeta && strings.EqualFold(name, "anthropic-beta") {
			continue
		}
		values := clientHeaders.Values(name)
		// The cache key treats a header of empty tokens as absent, so it must not reach the upstream.
		if strings.EqualFold(name, "anthropic-beta") && normalizeBetaSet(values) == "" {
			continue
		}
		for _, v := range values {
			hdr.Add(name, v)
		}
	}
	// injectAuth runs after the allowlist copy and wins.
	adapter.injectAuth(&http.Request{Header: hdr})
	return hdr
}

// callAnthropicMessagesPassthrough forwards an already Anthropic-shaped request
// to an anthropic provider untranslated, except the model rewrite.
// chatCompletion is bypassed: it expects OpenAI shape.
//
// The reply is byte for byte except "model", set back to the client's alias so
// the upstream id does not leak.
func (g *Gateway) callAnthropicMessagesPassthrough(ctx context.Context, w http.ResponseWriter, clientHeaders http.Header, adapter providerAdapter, req map[string]any, requestedModel string) (usage, error) {
	delete(req, gatewayAliasKey) // this route never sets it via req itself, but a client-sent "__alias" field must never reach the real Anthropic API

	// Safe: the caller checked the type. A failed assertion leaves retry nil.
	aa, _ := adapter.(*anthropicAdapter)
	var retry *retryPolicy
	if aa != nil {
		retry = aa.retry
	}

	hdr := g.anthropicPassthroughHeader(clientHeaders, adapter)

	upstreamBody := withStrippedMessages(req, stripAnthropicMessageSignatures)
	if g.providerPromptCache(adapter.name()).Inject {
		injected, _ := injectCacheControl(upstreamBody)
		upstreamBody = injected
	}

	resp, err := upstreamJSON(ctx, adapter.httpClient(), http.MethodPost, adapter.base()+anthropicMessagesPath, hdr, upstreamBody, retry, adapter.requestTimeout(), adapter.name())
	if err != nil {
		return usage{}, err
	}
	defer resp.Body.Close() //nolint:errcheck // read-side close; nothing actionable on failure

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return usage{}, newProviderHTTPError(resp)
	}

	if isStreamingRequested(req) && isEventStreamResponse(resp) {
		return relayAnthropicMessagesStream(w, resp.Body, requestedModel)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		// The upstream already answered 200 and billed, so a read failure is a
		// translation failure. There is nothing to bill or deliver.
		return usage{}, &responseTranslationError{err: fmt.Errorf("read response body: %w", err)}
	}

	// A usage parse failure must not block the reply. billed stays zero and
	// callErr nil, so runMeteredCall bills its estimate.
	var parsed anthropicResponseBody
	var billed usage
	if unmarshalErr := json.Unmarshal(raw, &parsed); unmarshalErr != nil {
		g.warnf("messages route: could not decode usage from an anthropic passthrough response (forwarding the response to the client regardless): %v", unmarshalErr)
	} else {
		// totalInputTokens includes the cache counters.
		billed = withAnswerFlags(usage{prompt: parsed.Usage.totalInputTokens(), completion: parsed.Usage.OutputTokens, cached: parsed.Usage.CacheReadInputTokens, cacheWrite: parsed.Usage.CacheCreationInputTokens, cacheWrite1h: parsed.Usage.CacheCreation.Ephemeral1h}, anthropicFinishReason(parsed.StopReason), anthropicHasOutput(parsed.Content))
	}

	out, err := rewriteModelField(raw, requestedModel)
	if err != nil {
		// Only a complete, valid JSON body passes unrewritten; anything else stays a translation failure.
		if len(raw) > maxResponseBytes || !json.Valid(raw) {
			return billed, &responseTranslationError{err: err}
		}
		g.warnf("messages route: could not rewrite the model field of an anthropic passthrough response (forwarding the response to the client regardless): %v", err)
		out = raw
		billed.noStore = true
	}

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(out)

	return billed, nil
}

// rewriteModelField replaces the top-level "model" of raw, keeping every other
// value's exact bytes and the key order. Do not round-trip through
// map[string]any: float64 corrupts large integers, and Marshal reorders keys
// and HTML-escapes. Whitespace between tokens is not kept.
func rewriteModelField(raw []byte, newModel string) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("response is not a JSON object")
	}

	newModelJSON, err := json.Marshal(newModel)
	if err != nil {
		return nil, fmt.Errorf("marshal model field: %w", err)
	}

	var out bytes.Buffer
	out.WriteByte('{')
	first := true
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("read field key: %w", err)
		}
		var key string
		var ok bool
		key, ok = keyTok.(string)
		if !ok {
			return nil, fmt.Errorf("unexpected non-string object key")
		}

		var val json.RawMessage
		if decodeErr := dec.Decode(&val); decodeErr != nil {
			return nil, fmt.Errorf("read field %q value: %w", key, decodeErr)
		}

		if !first {
			out.WriteByte(',')
		}
		first = false

		keyJSON, err := json.Marshal(key)
		if err != nil {
			return nil, fmt.Errorf("marshal field key %q: %w", key, err)
		}
		out.Write(keyJSON)
		out.WriteByte(':')
		if key == "model" {
			out.Write(newModelJSON)
		} else {
			out.Write(val)
		}
	}
	out.WriteByte('}')

	return out.Bytes(), nil
}

// sendTranslatedMessages serves /v1/messages from a non-anthropic provider:
// translate the request to OpenAI shape, run chatCompletion into a recorder,
// translate the reply back. The upstream usage is returned even when that last
// step fails, because the provider already charged it.
func (g *Gateway) sendTranslatedMessages(ctx context.Context, w http.ResponseWriter, adapter providerAdapter, req map[string]any, requestedModel string) (usage, error) {
	openaiReq, dropped, err := openAIRequestFromAnthropic(req)
	if err != nil {
		return usage{}, err
	}
	// Gemini 2.5 answers 400 to a response schema together with tools.
	if adapter.typeName() == providerTypeGemini && openaiReq["response_format"] != nil {
		var tools []any
		tools, _ = openaiReq["tools"].([]any)
		if len(tools) > 0 {
			delete(openaiReq, "response_format")
			dropped = append(dropped, "output_config.format")
		}
	}
	// Log fields that were dropped, so an operator sees the request was only
	// partly honored.
	for _, field := range dropped {
		g.warnf("messages route: request field %q has no OpenAI equivalent for provider %q and was dropped in translation", field, adapter.name())
	}

	g.applyTranslatedPromptCacheKey(openaiReq, req, adapter.name())
	applyThinkingFloor(openaiReq, req, g.providerThinkingFloor(adapter.name()))

	if streaming, _ := openaiReq["stream"].(bool); streaming {
		aw := newAnthropicStreamWriter(w, requestedModel)
		aw.pingEvery, _ = g.cfg.Messages.pingInterval() // New already validated the value
		aw.onPingPanic = func(rec any) { g.errorf("messages route: ping write panicked, pings stopped: %v", rec) }
		defer aw.stopPings()
		if probe := outputProbeFromContext(ctx); probe != nil && probe.hold != nil {
			aw.muted = probe.hold.holding
		}
		streamed, serr := adapter.chatCompletion(ctx, aw, openaiReq)
		if serr != nil {
			return streamed, serr
		}
		return streamed, aw.finish(streamed)
	}

	rec := newMessagesResponseRecorder()
	result, err := adapter.chatCompletion(ctx, rec, openaiReq)
	if err != nil {
		return result, err
	}

	out, err := anthropicResponseFromOpenAI(rec.body.Bytes(), requestedModel)
	if err != nil {
		return result, &responseTranslationError{err: err}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return result, &responseTranslationError{err: fmt.Errorf("marshal translated response: %w", err)}
	}

	status := rec.status
	if status == 0 {
		status = http.StatusOK
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)

	return result, nil
}

// messagesResponseRecorder captures the adapter's OpenAI-shaped reply so it can
// be translated before the client sees it. Streaming never reaches it.
type messagesResponseRecorder struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func newMessagesResponseRecorder() *messagesResponseRecorder {
	return &messagesResponseRecorder{header: http.Header{}}
}

func (r *messagesResponseRecorder) Header() http.Header { return r.header }

func (r *messagesResponseRecorder) WriteHeader(status int) { r.status = status }

func (r *messagesResponseRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK // mirrors net/http's implicit-200 default
	}
	return r.body.Write(b)
}

// writeAnthropicError writes {"type":"error","error":{"type","message"}}, with
// the same errType values as writeOAIError.
func writeAnthropicError(w http.ResponseWriter, status int, errType, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": errType, "message": msg},
	})
}

// writeAnthropicProviderUpstreamError is writeProviderUpstreamError in the
// Anthropic envelope.
func writeAnthropicProviderUpstreamError(w http.ResponseWriter, providerName string, perr *providerHTTPError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(perr.status)
	_ = json.NewEncoder(w).Encode(map[string]any{ // headers already committed; nothing useful to do on encode failure
		"type":  "error",
		"error": upstreamErrorFields(providerName, perr),
	})
}
