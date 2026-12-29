package traefikllmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// Provider type identifiers, matched against ProviderConfig.Type.
const (
	providerTypeOpenAI    = "openai"
	providerTypeAnthropic = "anthropic"
	providerTypeGemini    = "gemini"
)

// Default base URLs applied by buildAdapters when a ProviderConfig omits
// BaseURL, keyed by provider type.
const (
	defaultBaseOpenAI    = "https://api.openai.com"
	defaultBaseAnthropic = "https://api.anthropic.com"
	defaultBaseGemini    = "https://generativelanguage.googleapis.com"
)

// defaultBaseURLByType is read-only after package initialization.
var defaultBaseURLByType = map[string]string{
	providerTypeOpenAI:    defaultBaseOpenAI,
	providerTypeAnthropic: defaultBaseAnthropic,
	providerTypeGemini:    defaultBaseGemini,
}

// maxResponseBytes caps a non-streaming upstream body read into memory.
const maxResponseBytes = 32 << 20

// adapterIdleConnsPerHost bounds each adapter's idle connections to its one
// upstream host.
const adapterIdleConnsPerHost = 16

// providerHTTPError is a non-2xx upstream reply. The adapter writes nothing;
// the caller decides what to surface. Return it bare, never wrapped: it is
// matched by type assertion, because errors.As panics under Yaegi.
type providerHTTPError struct {
	body   []byte
	status int
}

// Error omits body on purpose: the caller decides what to expose.
func (e *providerHTTPError) Error() string {
	return fmt.Sprintf("provider returned status %d", e.status)
}

// newProviderHTTPError builds one from resp, reading at most maxResponseBytes
// before the caller closes the body.
func newProviderHTTPError(resp *http.Response) *providerHTTPError {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	return &providerHTTPError{status: resp.StatusCode, body: body}
}

// upstreamAuthRefusal replaces what a provider said with a 401 or 403: it
// describes the gateway's own key and account, not the client's request.
const upstreamAuthRefusal = "the provider refused the gateway's credentials"

func isUpstreamAuthStatus(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}

// readAllHintMax caps the up-front allocation from a declared Content-Length,
// so a peer that declares much and stalls cannot make the gateway hold it.
const readAllHintMax = 1 << 20

// readAllLimited is io.ReadAll(io.LimitReader(r, limit)) with contentLength as
// a capacity hint only, clamped to readAllHintMax. bytes.MinRead keeps
// ReadFrom's last probe from growing the buffer.
func readAllLimited(r io.Reader, contentLength, limit int64) ([]byte, error) {
	if contentLength <= 0 || contentLength > limit {
		return io.ReadAll(io.LimitReader(r, limit))
	}
	hint := contentLength
	if hint > readAllHintMax {
		hint = readAllHintMax
	}
	buf := bytes.NewBuffer(make([]byte, 0, hint+bytes.MinRead))
	_, err := buf.ReadFrom(io.LimitReader(r, limit))
	return buf.Bytes(), err
}

// errUpstream marks an upstream that could not be reached or understood. A
// non-2xx answer is a providerHTTPError instead.
var errUpstream = errors.New("llmgateway: upstream request failed")

// errStreamTruncated marks an upstream event stream that ended with neither a
// finish_reason nor [DONE], as when the model server dies mid-reply.
var errStreamTruncated = errors.New("stream ended without finish_reason or [DONE]")

// errRequestBuildFailed marks a failure before any network I/O, wrapped with
// errUpstream. isTransient does not retry it: it would fail identically.
var errRequestBuildFailed = errors.New("llmgateway: build upstream request failed")

// providerAdapter is the uniform interface over one configured provider.
type providerAdapter interface {
	// name returns the provider's configured name (the key under
	// Config.Providers).
	name() string
	// typeName returns the provider's configured type, e.g. "openai".
	typeName() string
	// base returns the provider's resolved base URL, trailing slash
	// trimmed.
	base() string
	// injectAuth sets the provider's auth headers. An openai-type adapter with
	// an empty key is keyless and sets none; anthropic and gemini require a key
	// at construction.
	injectAuth(r *http.Request)
	// chatCompletion proxies req, whose "model" is already the provider's id,
	// and writes the reply to w. On a non-2xx status it writes nothing and
	// returns a *providerHTTPError.
	chatCompletion(ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error)
	// embeddings mirrors chatCompletion for the provider's embeddings
	// endpoint. It never streams.
	embeddings(ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error)
	// rerank is like embeddings for the rerank endpoint. A provider without one
	// returns a notSupported *translateError (501).
	rerank(ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error)
	// listModels returns the provider's available model ids, for discovery.
	listModels(ctx context.Context) ([]string, error)
	// imagesGeneration proxies an image request. Images are never cached or
	// cost-accounted, so usage is zero. Anthropic returns notSupported.
	imagesGeneration(ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error)
	// audioSpeech sends body, JSON with "model" already rewritten, to
	// text-to-speech and streams the binary reply. Gemini and Anthropic return
	// notSupported.
	audioSpeech(ctx context.Context, w http.ResponseWriter, body []byte, contentType string) (usage, error)
	// audioTranscription replays the client's multipart body to speech-to-text
	// and relays the reply. Gemini and Anthropic return notSupported.
	audioTranscription(ctx context.Context, w http.ResponseWriter, body []byte, contentType string) (usage, error)
	// httpClient returns the adapter's shared client, which native passthrough
	// also uses.
	httpClient() *http.Client
	// requestTimeout returns the resolved per-request timeout, the
	// idle-progress bound on every call. Passthrough applies it too.
	requestTimeout() time.Duration
}

// newAdapterHTTPClient returns a client with no Client.Timeout, which would
// kill long streams. timeout sets ResponseHeaderTimeout, which covers only the
// headers; watchdogBody (timeout.go) bounds idle time inside the body.
func newAdapterHTTPClient(timeout time.Duration) *http.Client {
	tr, ok := http.DefaultTransport.(*http.Transport)
	if ok {
		tr = tr.Clone()
	} else {
		// Another plugin in the shared Traefik process may have replaced
		// http.DefaultTransport: do not panic.
		tr = &http.Transport{}
	}
	tr.MaxIdleConnsPerHost = adapterIdleConnsPerHost
	tr.ResponseHeaderTimeout = timeout
	// Redirects are not followed: the client re-sends provider API key
	// headers, and a hijacked redirect target would receive them.
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// attemptRecorder is called once per upstream HTTP attempt, for per-provider
// success accounting. It must not touch resp.Body or keep resp or err.
type attemptRecorder func(resp *http.Response, err error)

// attemptRecorderCtxKey keys the recorder in a context. The array field keeps
// it distinct from other key types under Yaegi.
type attemptRecorderCtxKey struct{ _ [4]byte }

// withAttemptRecorder returns ctx carrying rec; a nil rec returns ctx
// unchanged. Discovery and the MCP/A2A proxy set none, so they are not counted.
func withAttemptRecorder(ctx context.Context, rec attemptRecorder) context.Context {
	if rec == nil {
		return ctx
	}
	return context.WithValue(ctx, attemptRecorderCtxKey{}, rec)
}

// attemptRecorderFromContext returns the recorder, or nil. It uses a comma-ok
// assertion, not errors.As (Yaegi).
func attemptRecorderFromContext(ctx context.Context) attemptRecorder {
	rec, _ := ctx.Value(attemptRecorderCtxKey{}).(attemptRecorder)
	return rec
}

// latencyRecorder is called once per completed upstream body, from
// watchdogBody.Close. It only observes. It travels in the context like
// attemptRecorder, with the same exclusions.
type latencyRecorder func(sample latencySample)

// latencyRecorderCtxKey must differ in size from attemptRecorderCtxKey. Under
// Yaegi two different zero-sized key types compare equal, which silently hid
// the attempt recorder; compiled tests cannot see it.
type latencyRecorderCtxKey struct{ _ byte }

// withLatencyRecorder returns ctx carrying rec; nil returns ctx unchanged.
func withLatencyRecorder(ctx context.Context, rec latencyRecorder) context.Context {
	if rec == nil {
		return ctx
	}
	return context.WithValue(ctx, latencyRecorderCtxKey{}, rec)
}

// latencyRecorderFromContext returns the recorder, or nil.
func latencyRecorderFromContext(ctx context.Context) latencyRecorder {
	rec, _ := ctx.Value(latencyRecorderCtxKey{}).(latencyRecorder)
	return rec
}

// upstreamJSON sends body as JSON (when non-nil) with hdr. The caller closes
// resp.Body and checks the status: a non-2xx is not an error here. Encode,
// build and network failures wrap errUpstream.
//
// timeout and providerName arm the idle-progress watchdog on the body. policy
// retries the exchange (nil or disabled: one attempt). Retries happen only
// here, before any byte reaches the client; a stream that fails later is never
// retried.
func upstreamJSON(ctx context.Context, client *http.Client, method, url string, hdr http.Header, body any, policy *retryPolicy, timeout time.Duration, providerName string) (*http.Response, error) {
	var bodyBytes []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("%w: encode request body: %w", errUpstream, err)
		}
		bodyBytes = b
	}
	return upstreamBytes(ctx, client, method, url, hdr, bodyBytes, policy, timeout, providerName)
}

// upstreamRawBytes is upstreamJSON for an already encoded body, such as a raw
// multipart upload that json.Marshal would corrupt.
func upstreamRawBytes(ctx context.Context, client *http.Client, method, url string, hdr http.Header, body []byte, policy *retryPolicy, timeout time.Duration, providerName string) (*http.Response, error) {
	return upstreamBytes(ctx, client, method, url, hdr, body, policy, timeout, providerName)
}

// upstreamBytes is the shared build-and-send core. Content-Type defaults to
// application/json only when there is a body and hdr set none.
func upstreamBytes(ctx context.Context, client *http.Client, method, url string, hdr http.Header, bodyBytes []byte, policy *retryPolicy, timeout time.Duration, providerName string) (*http.Response, error) {
	// One recorder for all attempts. The watchdog also gets it, so a mid-body
	// stall counts against provider health after the header-time record.
	rec := attemptRecorderFromContext(ctx)
	// One recorder for all attempts; each attempt is measured separately.
	latRec := latencyRecorderFromContext(ctx)
	fb := firstByteGuardFromContext(ctx)
	probe := outputProbeFromContext(ctx)

	call := func() (*http.Response, error) {
		var r io.Reader
		if bodyBytes != nil {
			r = bytes.NewReader(bodyBytes)
		}

		// A fresh timeout window per attempt. watchdogBody releases cancel, or
		// it is released below when no body exists.
		reqCtx, cancel := context.WithCancel(ctx)

		// gosec G704: url is an operator-configured base plus a fixed path
		// (Gemini adds a PathEscaped model id), so no request data can change
		// scheme or host.
		// #nosec G704 -- operator-configured base plus a fixed path, see above
		req, err := http.NewRequestWithContext(reqCtx, method, url, r) //nolint:gosec // see above
		if err != nil {
			cancel()
			return nil, fmt.Errorf("%w: %w: build request: %w", errUpstream, errRequestBuildFailed, err)
		}
		for k, vs := range hdr {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		if bodyBytes != nil && req.Header.Get("Content-Type") == "" {
			req.Header.Set("Content-Type", "application/json")
		}

		// Latency is measured from just before the request is sent.
		start := time.Now()
		// #nosec G704 -- same operator-configured URL as above
		resp, err := client.Do(req) //nolint:bodyclose,gosec // caller closes resp.Body; upstreamBytes hands the response, not its lifecycle, back
		if err != nil {
			cancel()
			return nil, fmt.Errorf("%w: %w", errUpstream, err)
		}
		wb := newWatchdogBody(resp.Body, cancel, timeout, fmt.Sprintf("provider %q", providerName), rec)
		// Draining a retried error response must not count as the first byte.
		if fb != nil && resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			wb.fb = fb
			wb.streaming = isEventStreamResponse(resp)
		}
		// With a probe deadline, first output satisfies it, not the first data event.
		if probe != nil && resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices && isEventStreamResponse(resp) {
			probe.begin(start)
			wb.probe = probe
			if probe.fb != nil {
				wb.fb = nil
			}
		}
		if latRec != nil {
			// streaming comes from the Content-Type, as in forwardStream and
			// forwardJSON.
			wb.armLatency(start, isEventStreamResponse(resp), latRec)
		}
		resp.Body = wb
		return resp, nil
	}

	return policy.do(ctx, call)
}

// configNamePattern limits provider, mcpServers and agents names to characters
// safe in a route path segment.
var configNamePattern = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// reservedConfigNames would shadow the gateway's own routes (/v1, /mcp, /a2a,
// /admin), which ServeHTTP matches first. "admin" is reserved even with the
// dashboard off, so enabling it later cannot hide a provider.
var reservedConfigNames = map[string]bool{"v1": true, "mcp": true, "a2a": true, "admin": true}

// "." and ".." match configNamePattern but read as path traversal in a route.
var dotOnlyConfigNames = map[string]bool{".": true, "..": true}

// validateConfigName checks name against the pattern and both reserved sets;
// kind labels the config section in the error.
func validateConfigName(kind, name string) error {
	if !configNamePattern.MatchString(name) {
		return fmt.Errorf("llmgateway: %s name %q is invalid: must match %s", kind, name, configNamePattern.String())
	}
	if dotOnlyConfigNames[name] {
		return fmt.Errorf("llmgateway: %s name %q is invalid: must not be \".\" or \"..\"", kind, name)
	}
	if reservedConfigNames[name] {
		return fmt.Errorf("llmgateway: %s name %q is reserved and would shadow a gateway route", kind, name)
	}
	return nil
}

// validateMetadataPath requires a non-empty MetadataPath to start with "/",
// because the fetch URL is baseURL+path.
func validateMetadataPath(providerName, metadataPath string) error {
	if metadataPath == "" {
		return nil
	}
	if !strings.HasPrefix(metadataPath, "/") {
		return fmt.Errorf("llmgateway: provider %q: metadataPath %q must start with \"/\"", providerName, metadataPath)
	}
	return nil
}

// providerPassthroughEnabled is true unless ProviderConfig.Passthrough is
// explicitly false; a missing provider also defaults to true.
func providerPassthroughEnabled(cfg *Config, providerName string) bool {
	pc, ok := cfg.Providers[providerName]
	if !ok || pc.Passthrough == nil {
		return true
	}
	return *pc.Passthrough
}

// buildAdapters builds one adapter per provider. It rejects a bad name, a nil
// config value and an unknown type, resolves APIKey, defaults BaseURL by type
// and trims its trailing slash. An empty key is valid for openai-type (keyless)
// but not for anthropic or gemini. All adapters share one retry policy from
// cfg.Retry.
func buildAdapters(cfg *Config) (map[string]providerAdapter, error) {
	policy, err := newRetryPolicy(cfg.Retry)
	if err != nil {
		return nil, err
	}

	// The global timeout is resolved first, so a bad value fails even when
	// every provider overrides it.
	globalTimeout, timeoutErr := resolveRequestTimeout(cfg.RequestTimeout, "requestTimeout")
	if timeoutErr != nil {
		return nil, timeoutErr
	}

	adapters := make(map[string]providerAdapter, len(cfg.Providers))
	for name, pc := range cfg.Providers {
		if pc == nil {
			return nil, fmt.Errorf("llmgateway: provider %q: config must not be nil", name)
		}
		if err := validateConfigName("provider", name); err != nil {
			return nil, err
		}
		apiKey, err := resolveSecret(pc.APIKey)
		if err != nil {
			return nil, fmt.Errorf("llmgateway: provider %q: %w", name, err)
		}

		base := strings.TrimSuffix(pc.BaseURL, "/")
		if base == "" {
			base = defaultBaseURLByType[pc.Type]
		}

		if err := validateMetadataPath(name, pc.MetadataPath); err != nil {
			return nil, err
		}

		timeout, timeoutErr := resolveProviderTimeout(name, pc.RequestTimeout, globalTimeout)
		if timeoutErr != nil {
			return nil, timeoutErr
		}

		modelBases, baseErr := validateUpstreamBases(name, "modelBaseUrls", pc.ModelBaseURLs, false)
		if baseErr != nil {
			return nil, baseErr
		}
		pathBases, baseErr := validateUpstreamBases(name, "pathBaseUrls", pc.PathBaseURLs, true)
		if baseErr != nil {
			return nil, baseErr
		}
		for key, kind := range pc.Kinds {
			if !isValidModelID(key) || !isValidModelID(kind) {
				return nil, fmt.Errorf("llmgateway: provider %q: kinds[%q] needs a non-empty key and kind without control characters", name, key)
			}
		}
		if pc.Type != providerTypeOpenAI && (len(modelBases) > 0 || len(pathBases) > 0) {
			return nil, fmt.Errorf("llmgateway: provider %q: modelBaseUrls and pathBaseUrls are supported for type %q only", name, providerTypeOpenAI)
		}

		if err := validatePromptCache(name, pc.Type, pc.PromptCache); err != nil {
			return nil, err
		}
		if err := validateThinking(name, pc.Type, pc.Thinking); err != nil {
			return nil, err
		}
		if err := validateEmbeddingsDialect(name, pc.Type, pc.EmbeddingsDialect); err != nil {
			return nil, err
		}
		if err := validateRerankDialect(name, pc.Type, pc.RerankDialect); err != nil {
			return nil, err
		}

		switch pc.Type {
		case providerTypeOpenAI:
			a := newOpenAIAdapter(name, base, apiKey)
			a.modelBases = modelBases
			a.pathBases = pathBases
			a.retry = policy
			a.metadataPath = pc.MetadataPath
			a.embeddingsDialect = pc.EmbeddingsDialect
			a.rerankDialect = pc.RerankDialect
			// The client is rebuilt, not mutated: ResponseHeaderTimeout is set
			// at construction.
			a.timeout = timeout
			a.client = newAdapterHTTPClient(timeout)
			adapters[name] = a
		case providerTypeAnthropic:
			a, err := newAnthropicAdapter(name, base, apiKey)
			if err != nil {
				return nil, err
			}
			a.retry = policy
			a.timeout = timeout
			a.client = newAdapterHTTPClient(timeout)
			a.cacheInject = pc.PromptCache != nil && pc.PromptCache.Inject
			adapters[name] = a
		case providerTypeGemini:
			g, err := newGeminiAdapter(name, base, apiKey)
			if err != nil {
				return nil, err
			}
			g.retry = policy
			g.timeout = timeout
			g.client = newAdapterHTTPClient(timeout)
			adapters[name] = g
		default:
			return nil, fmt.Errorf("llmgateway: provider %q: unknown type %q", name, pc.Type)
		}
	}
	return adapters, nil
}
