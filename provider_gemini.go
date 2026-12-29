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

// geminiAdapter is the providerAdapter for provider type "gemini".
type geminiAdapter struct {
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
}

// newGeminiAdapter returns a Gemini adapter. An empty apiKey is an error:
// Gemini requires one.
func newGeminiAdapter(name, base, apiKey string) (*geminiAdapter, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("llmgateway: provider %q: gemini requires an API key", name)
	}
	return &geminiAdapter{
		adapterName: name,
		baseURL:     base,
		apiKey:      apiKey,
		client:      newAdapterHTTPClient(defaultRequestTimeout),
		timeout:     defaultRequestTimeout,
	}, nil
}

// name implements providerAdapter.
func (a *geminiAdapter) name() string { return a.adapterName }

// typeName implements providerAdapter.
func (a *geminiAdapter) typeName() string { return providerTypeGemini }

// base implements providerAdapter.
func (a *geminiAdapter) base() string { return a.baseURL }

// httpClient implements providerAdapter.
func (a *geminiAdapter) httpClient() *http.Client { return a.client }

// requestTimeout implements providerAdapter.
func (a *geminiAdapter) requestTimeout() time.Duration { return a.timeout }

// injectAuth sets x-goog-api-key.
func (a *geminiAdapter) injectAuth(r *http.Request) {
	r.Header.Set("x-goog-api-key", a.apiKey)
}

// requestHeaders returns the headers for one upstream request: a
// Content-Type when the request carries a JSON body, plus whatever
// injectAuth adds.
func (a *geminiAdapter) requestHeaders(hasBody bool) http.Header {
	h := http.Header{}
	if hasBody {
		h.Set("Content-Type", "application/json")
	}
	a.injectAuth(&http.Request{Header: h})
	return h
}

// geminiModelFromRequest returns req["model"] without a "models/" prefix, so
// the URL does not double it.
func geminiModelFromRequest(req map[string]any) string {
	raw, _ := req["model"].(string)
	return strings.TrimPrefix(raw, "models/")
}

// chatCompletion translates req to generateContent or streamGenerateContent and
// the reply back. The model goes in the URL. A translation error returns before
// any upstream call.
func (a *geminiAdapter) chatCompletion(ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
	model := geminiModelFromRequest(req)
	// responseModel is the client's alias, echoed in the reply; model, the
	// upstream id, builds the URL. Delete the alias key so it does not go
	// upstream.
	responseModel := model
	if alias, ok := req[gatewayAliasKey].(string); ok && alias != "" {
		responseModel = alias
	}
	delete(req, gatewayAliasKey)
	streaming, _ := req["stream"].(bool)
	// Gemini has no include_usage, so read it before translation, to add the
	// usage chunk later.
	clientAskedUsage := false
	if streaming {
		if so, ok := req["stream_options"].(map[string]any); ok {
			clientAskedUsage = isTruthy(so["include_usage"])
		}
	}

	body, err := geminiRequestFromOpenAI(req)
	if err != nil {
		return usage{}, err
	}
	warnDropped(a.warn, a.adapterName, geminiDroppedFields(req))

	hdr := a.requestHeaders(true)
	// PathEscape stops a model id adding path segments or a query.
	escapedModel := url.PathEscape(model)
	endpoint := a.baseURL + geminiAPIPrefix + escapedModel + ":generateContent"
	if streaming {
		// Ask the upstream for an SSE response. The Content-Type check
		// below still decides which forwarding path runs.
		hdr.Set("Accept", "text/event-stream")
		endpoint = a.baseURL + geminiAPIPrefix + escapedModel + ":streamGenerateContent?alt=sse"
	}

	resp, err := upstreamJSON(ctx, a.client, http.MethodPost, endpoint, hdr, body, a.retry, a.timeout, a.adapterName)
	if err != nil {
		return usage{}, err
	}
	defer resp.Body.Close() //nolint:errcheck // read-side close; nothing actionable on failure

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return usage{}, newProviderHTTPError(resp)
	}

	if streaming && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return a.forwardStream(w, resp.Body, responseModel, clientAskedUsage)
	}
	// Either a non-streaming request, or a streaming one whose upstream
	// ignored stream=true and answered with a normal JSON body.
	return a.forwardJSON(w, resp, responseModel)
}

// forwardJSON translates the body to an OpenAI chat.completion with
// gatewayModel and a local "created", and writes it.
func (a *geminiAdapter) forwardJSON(w http.ResponseWriter, resp *http.Response, gatewayModel string) (usage, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return usage{}, fmt.Errorf("%w: read response body: %w", errUpstream, err)
	}

	out, u, err := openAIResponseFromGemini(raw, gatewayModel, time.Now().Unix())
	if err != nil {
		return u, err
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
// after readSSE ends cleanly: Gemini has no terminal event. With
// clientAskedUsage it writes the synthesized usage chunk first.
func (a *geminiAdapter) forwardStream(w http.ResponseWriter, body io.Reader, gatewayModel string, clientAskedUsage bool) (usage, error) {
	st := newGeminiStreamState(gatewayModel, time.Now().Unix())
	sw := newSSEWriter(w)

	err := readSSE(body, func(ev sseEvent) error {
		chunks, terr := st.translate(ev)
		for _, c := range chunks {
			if werr := sw.writeData(c); werr != nil {
				return werr
			}
		}
		return terr
	})
	if err == nil && st.finish == "" {
		err = errStreamTruncated
	}
	if err != nil {
		return st.usage(), fmt.Errorf("%w: stream: %w", errUpstream, err)
	}
	if clientAskedUsage {
		if werr := sw.writeData(st.usageChunk()); werr != nil {
			return st.usage(), fmt.Errorf("%w: stream: %w", errUpstream, werr)
		}
	}
	sw.writeDone()
	return st.usage(), nil
}

// embeddings translates "input" to :embedContent or :batchEmbedContents and the
// reply back.
func (a *geminiAdapter) embeddings(ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
	model := geminiModelFromRequest(req)
	// Alias echo, as in chatCompletion.
	responseModel := model
	if alias, ok := req[gatewayAliasKey].(string); ok && alias != "" {
		responseModel = alias
	}
	delete(req, gatewayAliasKey)

	texts, single, err := geminiEmbeddingInputTexts(req["input"])
	if err != nil {
		return usage{}, err
	}

	var body map[string]any
	var endpoint string
	escapedModel := url.PathEscape(model)
	if single {
		body = geminiEmbedContentRequest(texts[0])
		endpoint = a.baseURL + geminiAPIPrefix + escapedModel + ":embedContent"
	} else {
		// The batch body takes the unescaped model; it is not in a URL.
		body = geminiBatchEmbedContentsRequest(model, texts)
		endpoint = a.baseURL + geminiAPIPrefix + escapedModel + ":batchEmbedContents"
	}

	resp, err := upstreamJSON(ctx, a.client, http.MethodPost, endpoint, a.requestHeaders(true), body, a.retry, a.timeout, a.adapterName)
	if err != nil {
		return usage{}, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return usage{}, newProviderHTTPError(resp)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return usage{}, fmt.Errorf("%w: read response body: %w", errUpstream, err)
	}

	out, u, err := openAIEmbeddingResponseFromGemini(raw, single, responseModel, estimatedEmbeddingTokens(texts))
	if err != nil {
		return usage{}, err
	}

	b, err := json.Marshal(out)
	if err != nil {
		return usage{}, fmt.Errorf("%w: marshal translated embeddings response: %w", errUpstream, err)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
	return u, nil
}

// imagesGeneration translates to Imagen :predict and back. The reply has no
// "model", so no alias is echoed.
func (a *geminiAdapter) imagesGeneration(ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
	model := geminiModelFromRequest(req)
	delete(req, gatewayAliasKey)

	body, err := geminiImagesRequestFromOpenAI(req)
	if err != nil {
		return usage{}, err
	}

	escapedModel := url.PathEscape(model)
	endpoint := a.baseURL + geminiAPIPrefix + escapedModel + ":predict"

	resp, err := upstreamJSON(ctx, a.client, http.MethodPost, endpoint, a.requestHeaders(true), body, a.retry, a.timeout, a.adapterName)
	if err != nil {
		return usage{}, err
	}
	defer resp.Body.Close() //nolint:errcheck // read-side close; nothing actionable on failure

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return usage{}, newProviderHTTPError(resp)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return usage{}, fmt.Errorf("%w: read response body: %w", errUpstream, err)
	}

	out, err := openAIImagesResponseFromGemini(raw, time.Now().Unix())
	if err != nil {
		return usage{}, err
	}

	b, err := json.Marshal(out)
	if err != nil {
		return usage{}, fmt.Errorf("%w: marshal translated images response: %w", errUpstream, err)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
	return usage{}, nil
}

// audioSpeech: Gemini has no compatible API; no upstream request.
func (a *geminiAdapter) audioSpeech(_ context.Context, _ http.ResponseWriter, _ []byte, _ string) (usage, error) {
	return usage{}, &translateError{msg: "audio speech not supported for gemini models", notSupported: true}
}

// audioTranscription: Gemini has no compatible API; no upstream request.
func (a *geminiAdapter) audioTranscription(_ context.Context, _ http.ResponseWriter, _ []byte, _ string) (usage, error) {
	return usage{}, &translateError{msg: "audio transcription not supported for gemini models", notSupported: true}
}

// rerank: Gemini has none; returns a notSupported *translateError (501).
func (a *geminiAdapter) rerank(_ context.Context, _ http.ResponseWriter, _ map[string]any) (usage, error) {
	return usage{}, &translateError{msg: "rerank not supported for gemini models", notSupported: true}
}

// geminiModelsListPayload is the "models": [{"name": "models/..."}, ...]
// shape Gemini's models.list endpoint returns (its "name" field is the
// full "models/{model}" resource name, unlike OpenAI's bare "id"), plus
// the cursor-pagination field (M7 fix) the endpoint adds on top —
// nextPageToken, paired with the pageToken query parameter the next
// page's request carries.
type geminiModelsListPayload struct {
	NextPageToken string `json:"nextPageToken"`
	Models        []struct {
		Name string `json:"name"`
	} `json:"models"`
}

// geminiListModelsPageCap stops an upstream that always returns nextPageToken.
const geminiListModelsPageCap = 20

// geminiListModelsPageSize is the documented maximum, sent on every page
// (Gemini requires the same parameters), so one request normally fits
// warmFillTimeout.
const geminiListModelsPageSize = 1000

// listModels returns bare model ids from /v1beta/models, following
// nextPageToken up to the page cap.
func (a *geminiAdapter) listModels(ctx context.Context) ([]string, error) {
	var ids []string
	pageToken := ""
	for page := 0; page < geminiListModelsPageCap; page++ {
		pageIDs, nextPageToken, err := a.listModelsPage(ctx, pageToken)
		if err != nil {
			return nil, err
		}
		ids = append(ids, pageIDs...)
		if nextPageToken == "" {
			break
		}
		pageToken = nextPageToken
	}
	return ids, nil
}

// listModelsPage fetches one page of Gemini's /v1beta/models, starting
// at pageToken (empty for the first page), and returns that page's bare
// model ids alongside nextPageToken for listModels' own pagination loop
// above.
func (a *geminiAdapter) listModelsPage(ctx context.Context, pageToken string) (ids []string, nextPageToken string, err error) {
	query := url.Values{}
	query.Set("pageSize", strconv.Itoa(geminiListModelsPageSize))
	if pageToken != "" {
		query.Set("pageToken", pageToken)
	}
	endpoint := a.baseURL + "/v1beta/models?" + query.Encode()
	resp, err := upstreamJSON(ctx, a.client, http.MethodGet, endpoint, a.requestHeaders(false), nil, a.retry, a.timeout, a.adapterName)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", newProviderHTTPError(resp)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, "", fmt.Errorf("%w: read response body: %w", errUpstream, err)
	}

	var payload geminiModelsListPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, "", fmt.Errorf("%w: decode models response: %w", errUpstream, err)
	}

	ids = make([]string, len(payload.Models))
	for i, m := range payload.Models {
		ids[i] = strings.TrimPrefix(m.Name, "models/")
	}
	return ids, payload.NextPageToken, nil
}
