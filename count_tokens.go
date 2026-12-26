package traefikllmgateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// countTokensPath is both the inbound route and the Anthropic upstream path.
const countTokensPath = "/v1/messages/count_tokens" // #nosec G101 -- a URL path, not a credential

// handleCountTokens implements POST /v1/messages/count_tokens. It charges no
// budget, token window or request quota, and writes no routing state.
func (g *Gateway) handleCountTokens(w http.ResponseWriter, r *http.Request, u *user, grp *group) {
	sw := &statusTrackingWriter{ResponseWriter: w}

	_, req, ok := g.readAndDecodeUnifiedBody(sw, r, writeAnthropicError)
	if !ok {
		return
	}
	if err := checkGatewayKeys(req); err != nil {
		writeAnthropicError(sw, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	requestedModel, _ := req["model"].(string)
	if requestedModel == "" {
		writeAnthropicError(sw, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	rec := recordOf(r.Context())
	rec.setModel(requestedModel, false)
	if v := g.countAllowance.take(buildLimitScopes(u, grp), g.limiter.now()); v != nil {
		writeLimitViolationEnvelope(sw, v, writeAnthropicError)
		return
	}

	// A router picks its model per request, and planning one writes a session,
	// statistics and learning state, so a router name gets the estimate.
	if rt := g.registry.routers[requestedModel]; rt != nil {
		if !grp.allowsModelName(rt.name) {
			writeModelResolveErrorEnvelope(sw, errModelDenied, writeAnthropicError)
			return
		}
		writeTokenEstimate(sw, req)
		return
	}

	cand, err := g.registry.resolvePrimaryOnly(requestedModel, grp)
	if err != nil {
		writeModelResolveErrorEnvelope(sw, err, writeAnthropicError)
		return
	}
	if selectorField(req) != "" && refusesSelectors(grp, cand.providerName, withTotalScope(buildLimitScopes(u, grp))) {
		writeAnthropicError(sw, http.StatusBadRequest, "invalid_request_error", selectorRefusal)
		return
	}
	if cand.adapter.typeName() != providerTypeAnthropic {
		rec.setServed(cand.providerName, cand.upstreamModel)
		writeTokenEstimate(sw, req)
		return
	}
	req["model"] = cand.upstreamModel
	rec.setAttempt(cand.providerName, cand.upstreamModel)
	g.forwardCountTokens(sw, r, cand.adapter, req)
}

func (g *Gateway) forwardCountTokens(w http.ResponseWriter, r *http.Request, adapter providerAdapter, req map[string]any) {
	aa, _ := adapter.(*anthropicAdapter)
	var retry *retryPolicy
	if aa != nil {
		retry = aa.retry
	}
	delete(req, gatewayAliasKey)
	hdr := g.anthropicPassthroughHeader(r.Header, adapter)

	resp, err := upstreamJSON(r.Context(), adapter.httpClient(), http.MethodPost, adapter.base()+countTokensPath, hdr,
		withStrippedMessages(req, stripAnthropicMessageSignatures), retry, adapter.requestTimeout(), adapter.name())
	if err != nil {
		g.countTokensFailed(w, adapter, recordOf(r.Context()).nameDeadline(err))
		return
	}
	defer resp.Body.Close() //nolint:errcheck // read-side close; nothing actionable on failure
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		writeAnthropicProviderUpstreamError(w, adapter.name(), newProviderHTTPError(resp))
		return
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(raw) > maxResponseBytes {
		g.countTokensFailed(w, adapter, recordOf(r.Context()).nameDeadline(fmt.Errorf("read response body: %w", err)))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw) // #nosec G104 -- headers are committed, nothing to do on a write error
}

func (g *Gateway) countTokensFailed(w http.ResponseWriter, adapter providerAdapter, err error) {
	msg := sanitizeProviderErr(err.Error(), adapter.base())
	if errors.Is(err, context.Canceled) {
		g.logf("count_tokens: provider %q: client canceled request: %v", adapter.name(), msg)
		return
	}
	g.errorf("count_tokens: provider %q: %v", adapter.name(), msg)
	writeAnthropicError(w, http.StatusBadGateway, "api_error", "upstream connection error")
}

// writeTokenEstimate answers with one token per four text bytes of system,
// messages and tools, plus a flat cost per image.
func writeTokenEstimate(w http.ResponseWriter, req map[string]any) {
	textBytes, imageTokens := smartPromptBytes(req, cacheEndpointMessages)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"input_tokens": (textBytes+3)/4 + imageTokens}) // headers committed
}

// countAllowance limits count_tokens calls to requestsPerMinute, in this
// replica's memory, so that they consume no quota of real requests.
type countAllowance struct {
	used   map[string]int64
	minute int64
	mu     sync.Mutex
}

// take counts one call against every scope, or returns the first full scope.
func (a *countAllowance) take(scopes []limitScope, now time.Time) *limitViolation {
	a.mu.Lock()
	defer a.mu.Unlock()
	if minute := now.Unix() / 60; a.used == nil || minute != a.minute {
		a.used, a.minute = map[string]int64{}, minute
	}
	for _, sc := range scopes {
		if sc.limits == nil || sc.limits.RequestsPerMinute <= 0 {
			continue
		}
		if a.used[sc.kind+"/"+sc.id] >= sc.limits.RequestsPerMinute {
			return &limitViolation{
				limit:      "requests-per-minute",
				message:    fmt.Sprintf("%s %q exceeded the count_tokens requests-per-minute limit", sc.kind, sc.id),
				retryAfter: retryAfterSeconds(now, windowMin),
				kind:       eventKindRateLimit,
			}
		}
	}
	for _, sc := range scopes {
		a.used[sc.kind+"/"+sc.id]++
	}
	return nil
}
