package traefikllmgateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Anthropic endpoints, appended to the base URL.
const (
	anthropicMessagesPath = "/v1/messages"
	anthropicModelsPath   = "/v1/models"
)

// anthropicAdapter is the providerAdapter for provider type "anthropic".
type anthropicAdapter struct {
	client *http.Client
	// A nil retry means one attempt; buildAdapters sets it from cfg.Retry.
	retry *retryPolicy
	// warn logs a request field that translation left out; nil logs nothing.
	warn        func(msg string)
	adapterName string
	baseURL     string
	apiKey      string
	// As openaiAdapter.timeout: never zero, which would fire the watchdog at
	// once.
	timeout time.Duration
	// cacheInject adds cache_control breakpoints to translated requests
	// (promptCache.inject). false (the default) leaves the body unchanged.
	cacheInject bool
}

// newAnthropicAdapter returns an Anthropic adapter. An empty apiKey is an
// error: Anthropic requires one.
func newAnthropicAdapter(name, base, apiKey string) (*anthropicAdapter, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("llmgateway: provider %q: anthropic requires an API key", name)
	}
	return &anthropicAdapter{
		adapterName: name,
		baseURL:     base,
		apiKey:      apiKey,
		client:      newAdapterHTTPClient(defaultRequestTimeout),
		timeout:     defaultRequestTimeout,
	}, nil
}

// name implements providerAdapter.
func (a *anthropicAdapter) name() string { return a.adapterName }

// typeName implements providerAdapter.
func (a *anthropicAdapter) typeName() string { return providerTypeAnthropic }

// base implements providerAdapter.
func (a *anthropicAdapter) base() string { return a.baseURL }

// httpClient implements providerAdapter.
func (a *anthropicAdapter) httpClient() *http.Client { return a.client }

// requestTimeout implements providerAdapter.
func (a *anthropicAdapter) requestTimeout() time.Duration { return a.timeout }

// injectAuth sets x-api-key and anthropic-version.
func (a *anthropicAdapter) injectAuth(r *http.Request) {
	r.Header.Set("x-api-key", a.apiKey)
	r.Header.Set("anthropic-version", anthropicAPIVersion)
}

// requestHeaders returns the headers for one upstream request: a
// Content-Type when the request carries a JSON body, plus whatever
// injectAuth adds.
func (a *anthropicAdapter) requestHeaders(hasBody bool) http.Header {
	h := http.Header{}
	if hasBody {
		h.Set("Content-Type", "application/json")
	}
	a.injectAuth(&http.Request{Header: h})
	return h
}

// warnDropped reports request fields that the upstream request does not carry.
func warnDropped(warn func(string), provider string, fields []string) {
	if warn == nil {
		return
	}
	for _, field := range fields {
		warn(fmt.Sprintf("chat route: request field %q is not supported for provider %q and was dropped in translation", field, provider))
	}
}

// chatCompletion translates req to the Messages API and the reply back. A
// translation error returns before any upstream call.
func (a *anthropicAdapter) chatCompletion(ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
	gatewayModel, _ := req["model"].(string)
	// The client's alias is echoed as the reply "model"; delete the key so it
	// does not go upstream.
	if alias, ok := req[gatewayAliasKey].(string); ok && alias != "" {
		gatewayModel = alias
	}
	delete(req, gatewayAliasKey)
	streaming, _ := req["stream"].(bool)
	// Anthropic has no include_usage, so read it before translation, to add the
	// usage chunk later.
	clientAskedUsage := false
	if streaming {
		if so, ok := req["stream_options"].(map[string]any); ok {
			clientAskedUsage = isTruthy(so["include_usage"])
		}
	}

	body, err := anthropicRequestFromOpenAI(req)
	if err != nil {
		return usage{}, err
	}
	warnDropped(a.warn, a.adapterName, anthropicDroppedFields(req))

	if a.cacheInject {
		injected, _ := injectCacheControl(body)
		body = injected
	}

	hdr := a.requestHeaders(true)
	if streaming {
		// Ask the upstream for an SSE response. The Content-Type check
		// below still decides which forwarding path runs.
		hdr.Set("Accept", "text/event-stream")
	}

	resp, err := upstreamJSON(ctx, a.client, http.MethodPost, a.baseURL+anthropicMessagesPath, hdr, body, a.retry, a.timeout, a.adapterName)
	if err != nil {
		return usage{}, err
	}
	// Anthropic takes a subset of JSON Schema. A schema it refuses must not fail a
	// request that was served before the schema was sent, so send it once without.
	if resp.StatusCode == http.StatusBadRequest && body["output_config"] != nil {
		_ = resp.Body.Close()
		delete(body, "output_config")
		resp, err = upstreamJSON(ctx, a.client, http.MethodPost, a.baseURL+anthropicMessagesPath, hdr, body, a.retry, a.timeout, a.adapterName)
		if err != nil {
			return usage{}, err
		}
		if resp.StatusCode < http.StatusMultipleChoices {
			warnDropped(a.warn, a.adapterName, []string{"response_format"})
		}
	}
	defer resp.Body.Close() //nolint:errcheck // read-side close; nothing actionable on failure

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return usage{}, newProviderHTTPError(resp)
	}

	if streaming && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return a.forwardStream(w, resp.Body, gatewayModel, clientAskedUsage)
	}
	// Either a non-streaming request, or a streaming one whose upstream
	// ignored stream=true and answered with a normal JSON body.
	return a.forwardJSON(w, resp, gatewayModel)
}

// forwardJSON translates the body to an OpenAI chat.completion with
// gatewayModel and a local "created", and writes it.
func (a *anthropicAdapter) forwardJSON(w http.ResponseWriter, resp *http.Response, gatewayModel string) (usage, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return usage{}, fmt.Errorf("%w: read response body: %w", errUpstream, err)
	}

	out, u, err := openAIResponseFromAnthropic(raw, gatewayModel, time.Now().Unix())
	if err != nil {
		return usage{}, err
	}

	b, err := json.Marshal(out)
	if err != nil {
		return usage{}, fmt.Errorf("%w: marshal translated response: %w", errUpstream, err)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
	return u, nil
}

// forwardStream translates each event to OpenAI chunks. [DONE] is written only
// when readSSE ends without error. With clientAskedUsage it writes the
// synthesized usage chunk first.
func (a *anthropicAdapter) forwardStream(w http.ResponseWriter, body io.Reader, gatewayModel string, clientAskedUsage bool) (usage, error) {
	st := newAnthropicStreamState(gatewayModel, time.Now().Unix())
	sw := newSSEWriter(w)

	relayed := false
	err := readSSE(body, func(ev sseEvent) error {
		chunks, terr := st.translate(ev)
		for _, c := range chunks {
			if werr := sw.writeData(c); werr != nil {
				return werr
			}
		}
		relayed = ev.event == "error" && len(chunks) > 0
		return terr
	})
	if err == nil && !st.complete {
		err = errStreamTruncated
	}
	if err != nil {
		wrapped := fmt.Errorf("%w: stream: %w", errUpstream, err)
		if relayed {
			wrapped = fmt.Errorf("%w: %w", errStreamErrorRelayed, wrapped)
		}
		return st.usageOnAbort(), wrapped
	}
	if clientAskedUsage {
		if werr := sw.writeData(st.usageChunk()); werr != nil {
			return st.usageOnAbort(), fmt.Errorf("%w: stream: %w", errUpstream, werr)
		}
	}
	sw.writeDone()
	return st.usage(), nil
}

// embeddings: Anthropic has no endpoint; returns a notSupported *translateError
// (501).
func (a *anthropicAdapter) embeddings(_ context.Context, _ http.ResponseWriter, _ map[string]any) (usage, error) {
	return usage{}, &translateError{msg: "embeddings not supported for anthropic models", notSupported: true}
}

// rerank: Anthropic has no endpoint; returns a notSupported *translateError
// (501).
func (a *anthropicAdapter) rerank(_ context.Context, _ http.ResponseWriter, _ map[string]any) (usage, error) {
	return usage{}, &translateError{msg: "rerank not supported for anthropic models", notSupported: true}
}

// imagesGeneration: Anthropic has no images API; no upstream request.
func (a *anthropicAdapter) imagesGeneration(_ context.Context, _ http.ResponseWriter, _ map[string]any) (usage, error) {
	return usage{}, &translateError{msg: "image generation not supported for anthropic models", notSupported: true}
}

// audioSpeech: Anthropic has no compatible API; no upstream request.
func (a *anthropicAdapter) audioSpeech(_ context.Context, _ http.ResponseWriter, _ []byte, _ string) (usage, error) {
	return usage{}, &translateError{msg: "audio speech not supported for anthropic models", notSupported: true}
}

// audioTranscription: Anthropic has no compatible API; no upstream request.
func (a *anthropicAdapter) audioTranscription(_ context.Context, _ http.ResponseWriter, _ []byte, _ string) (usage, error) {
	return usage{}, &translateError{msg: "audio transcription not supported for anthropic models", notSupported: true}
}

// anthropicModelsPayload is Anthropic's /v1/models response shape: the
// same {"data":[{"id"}]} list modelsPayload (provider_openai.go) reads,
// plus the cursor-pagination fields (M7 fix) Anthropic's Models API adds
// on top of it — has_more/last_id, paired with the after_id query
// parameter the next page's request carries.
type anthropicModelsPayload struct {
	LastID string `json:"last_id"`
	Data   []struct {
		ID string `json:"id"`
	} `json:"data"`
	HasMore bool `json:"has_more"`
}

// anthropicListModelsPageCap stops an upstream that never reports
// has_more:false or never advances last_id.
const anthropicListModelsPageCap = 20

// anthropicListModelsPageSize is the documented maximum limit, so one request
// normally fits warmFillTimeout.
const anthropicListModelsPageSize = 1000

// listModels follows has_more/last_id up to the page cap. A non-2xx page
// returns a *providerHTTPError; the registry then falls back to the configured
// models.
func (a *anthropicAdapter) listModels(ctx context.Context) ([]string, error) {
	var ids []string
	afterID := ""
	for page := 0; page < anthropicListModelsPageCap; page++ {
		pageIDs, hasMore, lastID, err := a.listModelsPage(ctx, afterID)
		if err != nil {
			return nil, err
		}
		ids = append(ids, pageIDs...)
		if !hasMore || lastID == "" {
			break
		}
		afterID = lastID
	}
	return ids, nil
}

// listModelsPage fetches one page of Anthropic's /v1/models, starting
// after afterID (empty for the first page), and returns that page's
// model ids alongside has_more/last_id for listModels' own pagination
// loop above.
func (a *anthropicAdapter) listModelsPage(ctx context.Context, afterID string) (ids []string, hasMore bool, lastID string, err error) {
	query := url.Values{}
	query.Set("limit", strconv.Itoa(anthropicListModelsPageSize))
	if afterID != "" {
		query.Set("after_id", afterID)
	}
	endpoint := a.baseURL + anthropicModelsPath + "?" + query.Encode()
	resp, err := upstreamJSON(ctx, a.client, http.MethodGet, endpoint, a.requestHeaders(false), nil, a.retry, a.timeout, a.adapterName)
	if err != nil {
		return nil, false, "", err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false, "", newProviderHTTPError(resp)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, false, "", fmt.Errorf("%w: read response body: %w", errUpstream, err)
	}

	var payload anthropicModelsPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, false, "", fmt.Errorf("%w: decode models response: %w", errUpstream, err)
	}

	ids = make([]string, len(payload.Data))
	for i, d := range payload.Data {
		ids[i] = d.ID
	}
	return ids, payload.HasMore, payload.LastID, nil
}
