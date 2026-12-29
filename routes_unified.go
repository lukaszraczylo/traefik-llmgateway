package traefikllmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// maxRequestBytes caps a decoded client request body for the media JSON routes,
// the audio.transcriptions multipart cap and the MCP JSON-RPC routes. The
// unified routes use maxUnifiedRequestBytes.
const maxRequestBytes = 10 << 20

// maxUnifiedRequestBytes caps the body that the unified chat, embeddings and
// rerank routes decode into map[string]any. A body of many small values uses
// about an order of magnitude more live heap than its size. It is not lower
// than 4MiB so that an inline base64 image fits (imageContentPart and Gemini's
// data: URL handling).
const maxUnifiedRequestBytes = 4 << 20

// maxExplicitUnifiedRequestBytes is the ceiling for Config.MaxRequestBytes,
// so an explicit value cannot disable the bound.
const maxExplicitUnifiedRequestBytes = 64 << 20

// gatewayAliasKey carries the client's requested model id to the adapter, while
// "model" holds the upstream id, so an operator alias never reaches the
// upstream.
//
// Every adapter must delete it before marshaling the upstream body. anthropic
// and gemini echo it as the response "model". openai-type responses are relayed
// verbatim and keep the upstream id; that asymmetry is accepted.
const gatewayAliasKey = "__alias"

// handleModels implements GET /v1/models with the models the caller's group can
// see. modelRegistry.modelsJSON caches the encoded body.
func (g *Gateway) handleModels(w http.ResponseWriter, r *http.Request) {
	_, grp, ok := g.requireAuth(w, r, false)
	if !ok {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(g.registry.modelsJSON(grp)) // headers already committed; nothing useful to do on write failure
}

// adapterCall is one providerAdapter operation; runMeteredCall runs the rest of
// the pipeline, for the unified and /v1/messages routes alike.
type adapterCall func(a providerAdapter, ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error)

// envelopeWriter writes a client-facing error in the route's envelope shape
// (writeOAIError or writeAnthropicError).
type envelopeWriter func(w http.ResponseWriter, status int, errType, msg string)

// providerUpstreamErrorWriter writes a *providerHTTPError in the route's
// envelope shape.
type providerUpstreamErrorWriter func(w http.ResponseWriter, providerName string, perr *providerHTTPError)

// handleChat implements POST /v1/chat/completions.
func (g *Gateway) handleChat(w http.ResponseWriter, r *http.Request, u *user, grp *group) {
	g.runUnified(w, r, u, grp, cacheEndpointChat, nil, func(a providerAdapter, ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
		return a.chatCompletion(ctx, w, req)
	})
}

// handleEmbeddings implements POST /v1/embeddings.
func (g *Gateway) handleEmbeddings(w http.ResponseWriter, r *http.Request, u *user, grp *group) {
	g.runUnified(w, r, u, grp, cacheEndpointEmbeddings, nil, func(a providerAdapter, ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
		return a.embeddings(ctx, w, req)
	})
}

// runUnified is the chat, embeddings and rerank pipeline: admission
// (request-rate limits), body-admission slot and decode, then runMeteredCall.
// statusTrackingWriter tells a mid-stream error from one before any write.
// endpoint is part of the cache key.
//
// The rate limit runs before the body is read, so a caller over budget does not
// pay the decode. So such a caller gets 429, not 400 or 404, and a malformed
// request still consumes request budget.
//
// handleMessages shares only runMeteredCall, because it must know whether the
// request streams before it admits it.
//
// validate, when non-nil, checks the decoded body before model resolution and
// its error is a 400, so a client mistake costs no provider request.
func (g *Gateway) runUnified(w http.ResponseWriter, r *http.Request, u *user, grp *group, endpoint string, validate func(map[string]any) error, call adapterCall) {
	sw := &statusTrackingWriter{ResponseWriter: w}

	scopes, ok := g.admitRequestForRoute(r.Context(), sw, u, grp, writeOAIError, eventRouteForEndpoint(endpoint), r.ContentLength, endpointKind(endpoint))
	if !ok {
		return
	}
	defer g.limiter.releaseReservations(scopes)

	body, req, ok := g.readAndDecodeUnifiedBody(sw, r, writeOAIError)
	if !ok {
		return
	}

	if err := checkGatewayKeys(req); err != nil {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	// A lenient upstream streams on "true" or 1, which the gateway would bill as not streamed.
	if v := req["stream"]; endpoint == cacheEndpointChat && v != nil {
		if _, isBool := v.(bool); !isBool {
			writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", `"stream" must be a boolean`)
			return
		}
	}

	requestedModel, _ := req["model"].(string)
	if requestedModel == "" {
		writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	if validate != nil {
		if err := validate(req); err != nil {
			writeOAIError(sw, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
	}

	g.runMeteredCall(sw, r, scopes, body, req, requestedModel, grp, endpoint, "unified route", writeOAIError, writeProviderUpstreamError, call)
}

// checkGatewayKeys refuses a case variant of a key the gateway reads: a
// case-folding upstream would act on a value the gateway never saw.
func checkGatewayKeys(req map[string]any) error {
	for key := range req {
		for _, want := range []string{"model", "stream", "stream_options"} {
			if key != want && strings.EqualFold(key, want) {
				return fmt.Errorf("top-level field %q must be spelled exactly", want)
			}
		}
	}
	return nil
}

// isSelectorKey reports a field with which an upstream picks a model other
// than "model".
func isSelectorKey(key string) bool {
	return strings.EqualFold(key, "models") || strings.EqualFold(key, "fallbacks") ||
		strings.EqualFold(key, "context_window_fallbacks") || strings.EqualFold(key, "content_policy_fallbacks")
}

func selectorField(req map[string]any) string {
	for key, v := range req {
		if v != nil && isSelectorKey(key) {
			return key
		}
	}
	return ""
}

// restrictsModels reports whether no grant of grp allows every model of
// provider.
func (grp *group) restrictsModels(provider string) bool {
	if grp.grants == nil {
		return grp.hasModelRestriction()
	}
	for _, gr := range grp.grants {
		if len(gr.models) == 0 && matchesGlob(gr.providers, provider) {
			return false
		}
	}
	return true
}

// refusesSelectors reports a caller whose model restriction or cost budget a
// selector field would slip past on provider.
func refusesSelectors(grp *group, providerName string, scopes []limitScope) bool {
	return scopesHaveCostBudget(scopes) || grp.restrictsModels(providerName)
}

// toolModels lists the models that "tools" entries name, such as an advisor or
// image generation tool.
func toolModels(req map[string]any) []string {
	var models []string
	for key, v := range req {
		if !strings.EqualFold(key, "tools") {
			continue
		}
		var tools []any
		tools, _ = v.([]any)
		for _, tool := range tools {
			var entry map[string]any
			entry, _ = tool.(map[string]any)
			for k, val := range entry {
				var m string
				var ok bool
				m, ok = val.(string)
				if ok && strings.EqualFold(k, "model") {
					models = append(models, m)
				}
			}
		}
	}
	return models
}

// toolModelRefusal returns the status and message that refuse a tool's model.
// granted is false when the caller may not use it. A tool's usage is billed at
// the request's model, so a cost budget cannot price it.
func (g *Gateway) toolModelRefusal(granted bool, scopes []limitScope) (int, string) {
	if !granted {
		return http.StatusForbidden, `model access denied for a "model" inside "tools"`
	}
	if !g.cfg.AllowUnpricedWithCostBudget && scopesHaveCostBudget(scopes) {
		return http.StatusBadRequest, `a "model" inside "tools" is not accepted: a cost budget applies to this caller and the gateway cannot price that model's usage`
	}
	return 0, ""
}

// forwardsToolModel reports whether the request that a candidate of
// providerType receives keeps a tool's "model". A translation rebuilds each
// tool without it.
func forwardsToolModel(providerType, endpoint string) bool {
	if endpoint == cacheEndpointMessages {
		return providerType == providerTypeAnthropic
	}
	return providerType != providerTypeAnthropic && providerType != providerTypeGemini
}

// candidatesRefusal returns the status and message that refuse req for one of
// candidates, or 0.
func (g *Gateway) candidatesRefusal(req map[string]any, candidates []resolveCandidate, grp *group, scopes []limitScope, endpoint string) (int, string) {
	if selectorField(req) != "" {
		refused := scopesHaveCostBudget(scopes)
		for _, c := range candidates {
			refused = refused || grp.restrictsModels(c.providerName)
		}
		if refused {
			return http.StatusBadRequest, selectorRefusal
		}
	}
	for _, m := range toolModels(req) {
		forwarded := false
		granted := true
		for _, c := range candidates {
			if forwardsToolModel(c.adapter.typeName(), endpoint) {
				forwarded = true
				granted = granted && g.allowsPassthroughModel(grp, c.providerName, m)
			}
		}
		if !forwarded {
			continue
		}
		status, msg := g.toolModelRefusal(granted, scopes)
		if status != 0 {
			return status, msg
		}
	}
	return 0, ""
}

const selectorRefusal = `"models", "fallbacks", "context_window_fallbacks" and "content_policy_fallbacks" are not accepted: a model restriction or cost budget applies to this caller`

// runMeteredCall runs model resolution, response caching, the upstream call
// with failover, accounting and error handling. The caller has already admitted
// the request and decoded req.
//
// call writes straight to the client through sw, so a candidate is retried only
// while sw.wroteHeader is false. Everything per candidate (cache key, attempt
// recorder, billed id) is computed inside the loop.
func (g *Gateway) runMeteredCall(sw *statusTrackingWriter, r *http.Request, scopes []limitScope, body []byte, req map[string]any, requestedModel string, grp *group, endpoint, logPrefix string, envelope envelopeWriter, writeUpstream providerUpstreamErrorWriter, call adapterCall) {
	// With failover off, resolvePrimaryOnly skips the candidate scan.
	rec := recordOf(r.Context())
	// Set before resolution, so that a refused or unknown model is in the log line.
	// Vector routes never stream: a client "stream" flag must not change how they are billed.
	vectorLike := endpoint == cacheEndpointEmbeddings || endpoint == cacheEndpointRerank
	asksStream, _ := req["stream"].(bool)
	asksStream = asksStream && !vectorLike
	rec.setModel(requestedModel, asksStream)
	var plan *routerPlan
	var candidates []resolveCandidate
	if rt := g.registry.routers[requestedModel]; rt != nil {
		var planErr error
		plan, planErr = g.planSmartRouter(r.Context(), rt, req, endpoint, r.Header, grp, scopes)
		if planErr != nil {
			writeModelResolveErrorEnvelope(sw, planErr, envelope)
			return
		}
		candidates = plan.candidates()
		g.logRouterDetail(rec, plan)
	} else {
		var primary resolveCandidate
		var extra []resolveCandidate
		var err error
		if g.failover.enabled {
			primary, extra, err = g.registry.resolveWithCandidates(requestedModel, grp)
		} else {
			primary, err = g.registry.resolvePrimaryOnly(requestedModel, grp)
		}
		if err != nil {
			writeModelResolveErrorEnvelope(sw, err, envelope)
			return
		}
		// Order matters: health first, so candidates[0] is the first one tried
		// and the cost guard compares against it; then the cost filter; the
		// maxAttempts cap last, so it cannot re-admit a removed candidate.
		candidates = g.orderedFailoverCandidates(primary, extra)
		candidates = g.filterCandidatesByCost(candidates, requestedModel)
		candidates = capFailoverCandidates(candidates, g.failover.maxAttempts)
		// Gated last: the probe changes the order, never which candidates are tried.
		candidates = g.failoverHealth.gateProbes(candidates)
	}

	// Caching applies to non-streaming requests of a group that has not opted
	// out, with a working cache.
	streaming := asksStream
	// Embeddings and rerank share the cacheEmbeddings opt-in: a vector or score
	// list repeats far more often than a completion.
	cacheable := !streaming && g.cache != nil && groupCacheEnabled(grp) &&
		(!vectorLike || g.cache.embeddings)

	vary := ""
	if cacheable && endpoint == cacheEndpointMessages && !g.cfg.StripClientAnthropicBeta {
		vary = normalizeBetaSet(r.Header.Values("anthropic-beta"))
	}

	// Each attempt gets a fresh copy of pristineReq: openai-type adapters
	// modify req (they force stream_options.include_usage), and a shared map
	// would make a later candidate think the client asked for usage and leak
	// the usage chunk.
	pristineReq := make(map[string]any, len(req)+1)
	for k, v := range req {
		pristineReq[k] = v
	}

	// Computed from the client body before any attempt sets the key.
	pck := ""
	if endpoint == cacheEndpointChat || endpoint == cacheEndpointMessages {
		pck = g.promptCacheKeyForRequest(pristineReq, r.Header, scopes, candidates)
	}

	// Headers set before this loop by earlier Traefik middleware (CORS, HSTS,
	// request id). A failover attempt restores this copy instead of deleting
	// every header.
	preFailoverHeaders := sw.Header().Clone()

	if status, msg := g.candidatesRefusal(req, candidates, grp, scopes, endpoint); status != 0 {
		envelope(sw, status, "invalid_request_error", msg)
		return
	}

	var lastErr error
	// One budget for the whole request: a proxy in front counts the wait from its start.
	holdUntil := time.Now().Add(g.holdMax)
	var lastProviderName string
	for i := 0; i < len(candidates); i++ {
		cand := candidates[i]
		if i > 0 {
			// All candidates share r's context, so after it expires, stop with
			// the last real error: a further attempt would fail at once and
			// mark a healthy provider unhealthy.
			if r.Context().Err() != nil {
				if plan != nil {
					g.recordRouterOutcome(plan, i-1, false, false)
				}
				g.recordUpstreamEvent(scopes, candidates[i-1].canonical, lastProviderName, eventRouteForEndpoint(endpoint), lastErr, rec.requestID())
				g.handleAdapterErrorEnvelope(sw, rec.nameDeadline(lastErr), lastProviderName, logPrefix, envelope, writeUpstream)
				return
			}

			// The request was counted once at admission; a failover attempt is
			// not a new request. Per-provider attempt counters are still
			// recorded. This log line is rate-limited, because an outage would
			// otherwise write it per request on a shared ingress. The 404 line
			// must always log.
			if log, suppressed := g.failoverLogGate.shouldLog(time.Now()); log {
				suffix := ""
				if suppressed > 0 {
					suffix = fmt.Sprintf(" (%d more failovers suppressed since last log)", suppressed)
				}
				g.warnf("%s: failing over from provider %q to %q for model %q%s", logPrefix, candidates[i-1].providerName, cand.providerName, requestedModel, suffix)
			}

			// A failed streaming candidate has already staged SSE headers
			// (newSSEWriter), so restore the pre-loop header set. Only i > 0
			// needs this; nothing is committed yet.
			hdr := sw.Header()
			for k := range hdr {
				delete(hdr, k)
			}
			for k, v := range preFailoverHeaders {
				hdr[k] = v
			}
		}

		// gatewayAliasKey is injected on each copy, because every adapter
		// deletes it.
		attemptReq := make(map[string]any, len(pristineReq)+1)
		for k, v := range pristineReq {
			attemptReq[k] = v
		}
		attemptReq["model"] = cand.upstreamModel
		// Hashed before gatewayAliasKey is injected: cacheKey does not strip it.
		var cacheKeyStr string
		if cacheable {
			cacheKeyStr = cacheKey(cand.providerName, cand.upstreamModel, requestedModel, endpoint, attemptReq)
			if vary != "" {
				cacheKeyStr = cacheKeyWithVary(cacheKeyStr, vary)
			}
		}
		g.applyPromptCacheKey(attemptReq, endpoint, cand.providerName, pck)
		if endpoint == cacheEndpointChat {
			applyThinkingFloor(attemptReq, attemptReq, g.providerThinkingFloor(cand.providerName))
		}
		attemptReq[gatewayAliasKey] = requestedModel
		if plan != nil {
			setRouterHeaders(sw.Header(), plan, i)
			rec.setRoute(plan.entries[i].tier, plan.reason)
			g.recordRouterAttempt(plan, i, endpoint, scopes)
		}

		// Cache lookup just before this candidate's own attempt, never for all
		// candidates up front: that would serve another provider's cached body
		// while the primary is healthy. A dead primary is excluded by health
		// (orderedFailoverCandidates).
		if cacheable {
			if cached, hit := g.cache.lookup(cacheKeyStr); hit {
				sw.Header().Set("X-Llmgw-Cache", "hit")
				if cached.ContentType != "" {
					sw.Header().Set("Content-Type", cached.ContentType)
				}
				sw.WriteHeader(cached.Status)
				_, _ = sw.Write(cached.Body)
				// cachedUsage unmarshals the whole cached body, so only run it
				// when stats are on. The no-op warn sink avoids a second
				// unknown-model warning.
				rec.setServed(cand.providerName, cand.upstreamModel)
				rec.markCacheHit()
				// One parse serves both: a large body is costly to decode.
				if g.cfg.Cache.AccountHits || g.limiter.statsAdmin {
					hitUsage := g.cachedHitUsage(cached.Body)
					if g.cfg.Cache.AccountHits {
						cost := unifiedCostMicros(cand.canonical, cand.upstreamModel, hitUsage, g.cfg.Pricing, g.cfg.ModelMeta, g.pricingWarn)
						rec.addUsage(hitUsage, cost)
						g.limiter.accountWith(scopes, hitUsage, cost, accountExtras{provider: cand.providerName, responseCacheHit: true, cachedModel: cand.canonical})
					}
					if g.limiter.statsAdmin {
						saved := unifiedCostMicros(cand.canonical, cand.upstreamModel, hitUsage, g.cfg.Pricing, g.cfg.ModelMeta, func(string) {})
						g.limiter.recordCacheHit(cand.canonical, saved)
					}
				}
				if plan != nil {
					plan.cacheHit = true
					g.recordRouterOutcome(plan, i, true, false)
				}
				return
			}
			// Set before call writes: headers must precede the body.
			sw.Header().Set("X-Llmgw-Cache", "miss")
		}

		// A fresh capture per candidate, so a failed one leaves no stale
		// buffer.
		var respWriter http.ResponseWriter = sw
		var capture *cacheCaptureWriter
		if cacheable {
			capture = newCacheCaptureWriter(sw, g.cache.maxBodyBytes)
			respWriter = capture
		}

		// The attempt recorder is bound to this candidate. Request health is
		// recorded once per candidate, not per raw attempt
		// (requestHealthTracker.record).
		providerName := cand.providerName
		upstreamModel := cand.upstreamModel

		// An unpriced model bills 0, so a cost budget would never accrue or
		// fire. Refuse it here, the first point where the serving model is
		// known and before any write. Only fires when a scope has a money
		// budget; priceKnown also counts a modelMeta entry marked Free.
		if !g.cfg.AllowUnpricedWithCostBudget &&
			!priceKnown(cand.canonical, cand.upstreamModel, g.cfg.Pricing, g.cfg.ModelMeta) &&
			scopesHaveCostBudget(scopes) {
			g.logf("%s: refusing model %q: it has no configured price, and a cost budget applies to this caller that cannot be enforced without one", logPrefix, cand.canonical)
			g.recordUnpricedRefusalEvent(scopes, cand.canonical, cand.providerName, eventRouteForEndpoint(endpoint), rec.requestID())
			envelope(sw, http.StatusPaymentRequired, "invalid_request_error",
				fmt.Sprintf("model %q has no configured price, so the cost budget that applies to this request cannot be enforced; add a \"pricing\" entry for it, or set allowUnpricedWithCostBudget to serve it unbounded", cand.canonical))
			if plan != nil {
				g.recordRouterOutcome(plan, i, false, false)
			}
			return
		}

		ctx, endUpstream := g.trackUpstream(r.Context(), respWriter, providerName, upstreamModel)
		// Latency is recorded when metrics or admin.stats.latency is on.
		// latSample is per candidate and assigned in two separate statements: a
		// tuple assignment with a call misbehaves under Yaegi.
		var latSample latencySample
		var hasLat bool
		if metricsEnabled(g.cfg) || g.limiter.statsLatency || (plan != nil && plan.bandit != nil) {
			ctx = withLatencyRecorder(ctx, func(sample latencySample) {
				latSample = sample
				hasLat = true
				if metricsEnabled(g.cfg) {
					g.recordLatency(providerName, upstreamModel, sample)
				}
			})
		}
		var fbGuard *firstByteGuard
		var fbCancel context.CancelFunc
		if plan != nil && plan.firstByte > 0 {
			ctx, fbCancel = context.WithCancel(ctx)
			fbGuard = newFirstByteGuard(fbCancel, plan.firstByte)
			ctx = withFirstByteGuard(ctx, fbGuard)
		}
		var probe *outputProbe
		measure := streaming && (plan == nil || plan.firstOutput)
		await := streaming && plan != nil && plan.outputDeadline && fbGuard != nil
		var hold *holdWriter
		if measure || await {
			probe = &outputProbe{}
			if await {
				probe.fb = fbGuard
				if budget := time.Until(holdUntil); budget > 0 {
					hold = newHoldWriter(respWriter, budget, func(rec any) { g.errorf("%s: held response write panicked: %v", logPrefix, rec) }, rec.holdDeadline)
					probe.hold = hold
					respWriter = hold
				}
			}
			ctx = withOutputProbe(ctx, probe)
		}
		// Claimed here, not when the candidates are ordered: only this attempt is certain to reach the provider.
		var lease time.Time
		if g.failover.enabled {
			lease = g.failoverHealth.claimProbe(providerName)
		}
		rec.setAttempt(providerName, upstreamModel)
		ctx, sent := trackSent(ctx)
		timers := attemptTimers{hold: hold, guard: fbGuard, cancel: fbCancel, end: endUpstream}
		result, callErr := timers.run(call, cand.adapter, ctx, respWriter, attemptReq)
		if fbGuard != nil {
			callErr = g.finishFirstByteAttempt(fbGuard, await, fbCancel, ctx, r, sw, plan, i, endpoint, scopes, cand, callErr)
		}
		// Any failure another model could answer drops an attempt that sent nothing, and it costs nothing.
		dropped := await && !sw.wroteHeader && failoverEligible(callErr)
		if hold != nil {
			hold.finish(dropped)
		}
		if dropped {
			rec.resumeDeadline()
		}
		if measure && probe.seen {
			latSample.firstOutput, latSample.hasFirstOutput = probe.after, true
			rec.setFirstOutput(probe.at)
			if metricsEnabled(g.cfg) {
				g.recordFirstOutput(providerName, upstreamModel, probe.after)
			}
		}
		callErr = sw.clientError(callErr)
		// A client that leaves after the finish reason has its answer. billErr keeps the accounting as it was.
		billErr := callErr
		if streaming && sw.finish != "" && !errors.Is(rec.nameDeadline(callErr), errTotalDeadline) {
			rec.markAnswered()
			if errors.Is(callErr, context.Canceled) {
				callErr = nil
				result = withAnswerFlags(result, chatFinishReason(sw.finish), probe == nil || probe.seen)
			}
		}
		rec.setUpstreamError(providerName, callErr)
		bad := plan != nil && plan.badResult(result, callErr, sw.wroteHeader)
		if plan != nil {
			plan.clientEnded = callErr != nil && !routerEscalatable(callErr, true)
			plan.capCut = callErr == nil && plan.clientCapCut(result)
		}

		// Request health is recorded once per candidate per request, using
		// failoverEligible's classification (all but HTTP 400 is a failure), so
		// a provider answering 401/403/404 to everything is routed around. A
		// client cancel or a gateway translation error records neither success
		// nor failure (requestHealthOutcome). Only with failover on: nothing
		// else reads it.
		if g.failover.enabled {
			if success, ok := requestHealthOutcome(billErr); ok {
				g.failoverHealth.record(providerName, success)
			}
			// After record, so that the breaker is up to date before the next probe can start.
			g.failoverHealth.releaseProbe(providerName, lease)
		}

		// Account before the error branch: a stream that fails can still carry
		// usage, and it must be billed. A non-streaming failure carries zero
		// usage, so accounting it is a no-op. A streaming failure without usage
		// is estimated from the body size.
		if dropped {
			result = usage{}
		}
		completionEstimated := result.estimated && result.completion > 0
		promptEstimated := false
		inputEstimated := result.estimated && result.completion == 0 && result.prompt > 0
		if streaming && billErr != nil && sw.wroteHeader && result.prompt == 0 && result.total() != 0 {
			// An estimated completion must not suppress the prompt estimate.
			result.prompt = estimatePromptTokens(int64(len(body)))
			result.estimated = true
			promptEstimated = true
		}
		if result.total() == 0 {
			switch {
			case dropped:
			case !sw.wroteHeader && sent.owed() && clientLeft(r.Context(), rec, billErr):
				// The provider has the request and bills the prompt, so leaving early is not free.
				result.prompt = estimatePromptTokens(int64(len(body)))
				result.estimated = true
				promptEstimated = true
			case streaming && billErr != nil && sw.wroteHeader:
				// A stream that fails or is cancelled before its usage chunk
				// must still be billed, or a client dodges budgets by hanging
				// up early. Only when bytes reached the client: a candidate
				// that failed before writing must cost zero, or a failover pair
				// is billed twice.
				result.prompt = estimatePromptTokens(int64(len(body)))
				result.estimated = true
				promptEstimated = true
				g.logf("%s: streaming response from model %q failed or was canceled after starting to write to the client with zero usage reported; accounting an estimate derived from request body size", logPrefix, cand.canonical)
			case streaming:
				g.logf("%s: zero usage reported for a streaming response from model %q; accounting the request only", logPrefix, cand.canonical)
			case billErr == nil || sw.writeErr != nil:
				// A client that stops reading is still billed.
				result.prompt = estimatePromptTokens(int64(len(body)))
				result.estimated = true
				promptEstimated = true
			}
		}
		// Add the model scope only when this candidate served something or
		// reported usage, so a failed failover candidate does not count as a
		// request for its model.
		acctScopes := scopes
		if billErr == nil || result.total() > 0 {
			acctScopes = withModelScope(scopes, cand.canonical)
		}
		// Only the served or billed candidate reports a cache miss, or a
		// failover chain would count several misses for one request.
		extras := accountExtras{provider: providerName, cacheMiss: cacheable && (billErr == nil || result.total() > 0)}
		if i > 0 {
			extras.failoverFrom = candidates[i-1].providerName
		}
		if hasLat {
			extras.lat = latSample
			extras.hasLat = true
		}
		// Provenance is derived here, before accounting, so the shared-store
		// mirror rides accountWith's own batch; the in-memory record below
		// stays after it.
		var provenance string
		if billErr == nil && metricsEnabled(g.cfg) {
			provenance = provenanceReported
			switch {
			case result.estimated:
				provenance = provenanceEstimated
			case streaming && result.total() == 0:
				provenance = provenanceUnbilled
			}
			extras.provenance = provenance
			extras.provenanceTokens = result.total()
		}
		calibrate := plan != nil && billErr == nil && !plan.hasImage && !result.estimated
		if calibrate {
			extras.calibration = g.tokenCalib.fleetEntries(providerName, cand.upstreamModel, plan.promptBytes, result.prompt)
		}
		extras.promptCacheSaved = unifiedPromptCacheSaved(cand.canonical, cand.upstreamModel, result, g.cfg.Pricing, g.cfg.ModelMeta)
		g.recordPromptCache(providerName, cand.upstreamModel, result)
		cost := unifiedCostMicros(cand.canonical, cand.upstreamModel, result, g.cfg.Pricing, g.cfg.ModelMeta, g.pricingWarn)
		rec.addUsage(result, cost)
		g.limiter.accountWith(acctScopes, result, cost, extras)
		if result.estimated {
			detail := estimatedUsageDetail(promptEstimated, completionEstimated, inputEstimated)
			g.logf("%s: usage for model %q logged as estimated (%s, not the provider's reported usage)", logPrefix, cand.canonical, detail)
		}

		if calibrate {
			g.tokenCalib.observe(providerName, cand.upstreamModel, plan.promptBytes, result.prompt)
		}
		if plan != nil && plan.bandit != nil {
			latSample.tokens = result.completion
			g.observeBandit(plan, i, callErr, bad, latSample, hasLat)
		}

		// Usage provenance is recorded only for a completed candidate: failed
		// ones would drown the signal of providers that serve without billing.
		// "unbilled" means streaming with no usage.
		if provenance != "" {
			g.recordUsageProvenance(providerName, provenance, result.total())
		}

		// Store only after accounting, and only a 200 non-stream reply that was
		// captured whole. noStore marks a relayed, not re-encoded /v1/messages
		// reply that is not valid for this cache key.
		if cacheable && billErr == nil && capture.status == http.StatusOK && !capture.oversize && !result.noStore && !bad {
			g.cache.store(cacheKeyStr, capture.status, capture.contentType, capture.buf.Bytes(), effectiveTTL(g.cache, grp))
		}

		if callErr == nil {
			if plan != nil {
				g.recordRouterOutcome(plan, i, true, bad)
			}
			if billErr != nil {
				g.logf("%s: the client left after the finish reason of model %q", logPrefix, cand.canonical)
			}
			return
		}

		// Once sw has written, status and body are committed: never retry.
		if sw.wroteHeader {
			if sw.writeErr == nil && !errors.Is(callErr, context.Canceled) {
				rec.markStreamCut()
			}
			if plan != nil {
				g.recordRouterOutcome(plan, i, false, bad)
			}
			g.recordUpstreamEvent(scopes, cand.canonical, providerName, eventRouteForEndpoint(endpoint), callErr, rec.requestID())
			g.handleAdapterErrorEnvelope(sw, rec.nameDeadline(callErr), providerName, logPrefix, envelope, writeUpstream)
			return
		}

		lastErr = callErr
		lastProviderName = providerName

		// Past the sw.wroteHeader return above: a router's context-overflow 400 escalates only before any byte is written.
		hasNext := i < len(candidates)-1 && routerEscalatable(callErr, plan != nil)
		if hasNext && isProviderNotFoundError(callErr) {
			// Always logged, never rate-limited: a 404 usually means a
			// configuration mistake that a successful failover would hide.
			g.errorf("%s: provider %q returned 404 for model %q; failing over to %q — this usually means a real provider/model configuration mistake, not a transient outage", logPrefix, providerName, requestedModel, candidates[i+1].providerName)
		}
		if !hasNext && plan != nil && i == len(candidates)-1 && g.addTimeoutFallback(plan, r, i, endpoint, scopes, callErr) {
			// The added candidate passes the same checks as the first ones.
			extended := plan.candidates()
			status, _ := g.candidatesRefusal(req, extended[len(candidates):], grp, scopes, endpoint)
			if status == 0 {
				candidates = extended
				continue
			}
			g.logf("%s: not falling back to %q: this caller's request is not accepted there", logPrefix, extended[len(candidates)].canonical)
		}
		if !hasNext {
			if plan != nil {
				g.recordRouterOutcome(plan, i, false, bad)
			}
			if plan != nil && i == len(candidates)-1 && routerEscalatable(callErr, true) {
				g.recordRouterExhausted(plan, i, endpoint, scopes)
			}
			g.recordUpstreamEvent(scopes, cand.canonical, providerName, eventRouteForEndpoint(endpoint), callErr, rec.requestID())
			g.handleAdapterErrorEnvelope(sw, rec.nameDeadline(callErr), providerName, logPrefix, envelope, writeUpstream)
			return
		}
		// Falls through to the next candidate.
	}
}

// sentState tracks whether the upstream holds a request it has not rejected,
// which is what a client that leaves early still costs.
type sentState struct{ state int32 }

func (s *sentState) owed() bool { return atomic.LoadInt32(&s.state) == 1 }

func trackSent(ctx context.Context) (context.Context, *sentState) {
	s := &sentState{}
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		if info.Err == nil {
			atomic.StoreInt32(&s.state, 1)
		}
	}})
	next := attemptRecorderFromContext(ctx)
	ctx = withAttemptRecorder(ctx, func(resp *http.Response, err error) {
		// A rejected attempt costs nothing, also when the client leaves during the retry backoff.
		if resp != nil && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
			atomic.StoreInt32(&s.state, 0)
		}
		if next != nil {
			next(resp, err)
		}
	})
	return ctx, s
}

// clientLeft reports that err comes from the client ending its own request,
// not from a gateway deadline.
func clientLeft(ctx context.Context, rec *requestRecord, err error) bool {
	return errors.Is(ctx.Err(), context.Canceled) && errors.Is(rec.nameDeadline(err), context.Canceled)
}

// attemptTimers is what one upstream attempt must end on every way out, a panic included.
type attemptTimers struct {
	hold   *holdWriter
	guard  *firstByteGuard
	cancel context.CancelFunc
	end    func()
}

// run calls the adapter. A panic drops what is held, so that no timer writes after the handler.
func (t attemptTimers) run(call adapterCall, adapter providerAdapter, ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
	returned := false
	defer func() {
		t.end()
		if returned {
			if t.hold != nil {
				t.hold.stopTimer()
			}
			return
		}
		if t.hold != nil {
			t.hold.abandon()
		}
		if t.guard != nil {
			t.guard.stop()
			t.cancel()
		}
	}()
	result, err := call(adapter, ctx, w, req)
	returned = true
	return result, err
}

// buildLimitScopes returns the user scope, then one group scope per member
// group, so a user violation is reported ahead of a group one. Every scope is
// included even with nil limits: usage counting must not depend on a configured
// limit, or unlimited users never get counters.
//
// Metered callers wrap the result in withTotalScope. handleAdminAPI calls
// neither: admin traffic never moves usage statistics.
func buildLimitScopes(u *user, grp *group) []limitScope {
	members := grp.memberScopeGroups()
	scopes := make([]limitScope, 0, 1+len(members))
	scopes = append(scopes, limitScope{limits: u.limits, kind: "user", id: u.name})
	for _, mg := range members {
		scopes = append(scopes, limitScope{limits: mg.limits, kind: "group", id: mg.name})
	}
	return scopes
}

// withTotalScope appends the synthetic total scope. Every metered route must
// apply it.
func withTotalScope(scopes []limitScope) []limitScope {
	return append(scopes, limitScope{kind: totalScopeKind, id: totalScopeID, limits: nil})
}

// admitRequestForRoute enforces the request-rate limits using only u and grp,
// so callers run it before reading the body. It returns the scopes so later
// accounting uses the same list. On a violation it writes the response through
// envelope, records an event for route and returns ok=false.
func (g *Gateway) admitRequestForRoute(ctx context.Context, sw *statusTrackingWriter, u *user, grp *group, envelope envelopeWriter, route string, bodyBytes int64, kind string) (scopes []limitScope, ok bool) {
	reserve := reserveTokensFor(bodyBytes)
	scopes = withTotalScope(buildLimitScopes(u, grp))
	exempt := g.kindExempt(kind)
	violation, gone := g.admitCounted(ctx, sw, scopes, reserve, exempt)
	if exempt {
		scopes = exemptScopes(scopes)
	}
	if gone {
		return scopes, false
	}
	if violation != nil {
		g.recordLimitEvent(scopes, route, violation, recordOf(ctx).requestID())
		writeLimitViolationEnvelope(sw, violation, envelope)
		return scopes, false
	}
	// Last-seen is recorded only for an admitted request.
	g.limiter.recordLastSeen(scopes, g.limiter.now())
	return scopes, true
}

// bodyAdmissionRetryAfterSeconds is the Retry-After of the capacity 503. Slots
// normally drain within seconds. A stalled request body keeps its slot, and the
// binary sets no read timeout (see cmd/gateway/main.go).
const bodyAdmissionRetryAfterSeconds = 2

const (
	// bodyAdmissionWait bounds how long a request waits for a slot. A slot is normally held for
	// milliseconds, so a burst passes and only stalled uploads make a request wait this long.
	bodyAdmissionWait = time.Second
	// maxBodyWaiters bounds the goroutines that wait. A waiting request has read no body yet.
	maxBodyWaiters = 256
)

// serverFullReason is the answer and the log reason when no body-admission slot is free.
const serverFullReason = "server is at capacity"

// acquireBodyAdmission claims a body-admission slot, which bounds how many
// request bodies are read and decoded at once: the decode can use about 12x the
// body size in live heap, and this runs inside the shared Traefik process.
//
// Hold the slot for read and decode only, never for the upstream call or the
// response: otherwise the cap becomes a limit on concurrent LLM requests. Defer
// release immediately, before checking ok; on the 503 path release is a no-op.
// When no slot is free it waits at most bodyAdmissionWait (at most
// maxBodyWaiters waiters), then writes a 503 with Retry-After in envelope's
// shape. handlePassthrough takes no slot for streaming; it only needs one when
// it decodes a whole body.
func (g *Gateway) acquireBodyAdmission(ctx context.Context, sw *statusTrackingWriter, envelope envelopeWriter) (release func(), ok bool) {
	if g.claimBodySlot(ctx) {
		return func() { <-g.bodyAdmission }, true
	}
	sw.Header().Set("Retry-After", strconv.Itoa(bodyAdmissionRetryAfterSeconds))
	envelope(sw, http.StatusServiceUnavailable, "server_error", "server is at capacity; try again shortly")
	// A client that left during the wait says nothing about capacity.
	if ctx.Err() == nil {
		// The slot is shared by all callers and fires before caller context
		// exists, so the event has no user, group or route.
		g.recordEvent(gatewayEvent{Route: routeCapacity, Kind: eventKindCapacity, Message: "server is at capacity; try again shortly", Status: http.StatusServiceUnavailable})
	}
	return func() {}, false
}

// claimBodySlot takes a body-admission slot, after a bounded wait if none is free.
func (g *Gateway) claimBodySlot(ctx context.Context) bool {
	select {
	case g.bodyAdmission <- struct{}{}:
		return true
	default:
	}
	select {
	case g.bodyWaiting <- struct{}{}:
	default:
		return false
	}
	defer func() { <-g.bodyWaiting }()
	t := time.NewTimer(bodyAdmissionWait)
	defer t.Stop()
	select {
	case g.bodyAdmission <- struct{}{}:
		return true
	case <-t.C:
		return false
	case <-ctx.Done():
		return false
	}
}

// readAndDecodeUnifiedBody reads at most maxUnifiedRequestBytes and decodes a
// JSON object while holding a body slot, and releases it before returning. On
// failure it has written the error through envelope and ok is false. readCapped
// tells an oversized body (413) from invalid JSON (400); io.LimitReader alone
// cannot.
func (g *Gateway) readAndDecodeUnifiedBody(sw *statusTrackingWriter, r *http.Request, envelope envelopeWriter) (body []byte, req map[string]any, ok bool) {
	release, admitted := g.acquireBodyAdmission(r.Context(), sw, envelope)
	defer release()
	if !admitted {
		recordOf(r.Context()).deny(serverFullReason)
		return nil, nil, false
	}

	body, oversize, err := readCapped(r.Body, g.unifiedRequestBytes)
	if err != nil {
		envelope(sw, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
		return nil, nil, false
	}
	if oversize {
		envelope(sw, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body too large")
		return nil, nil, false
	}

	if err = decodeJSONKeepNumbers(body, &req); err != nil {
		envelope(sw, http.StatusBadRequest, "invalid_request_error", "invalid JSON body")
		return nil, nil, false
	}
	return body, req, true
}

// unifiedCostMicros prices usage by canonical "provider/model", and by the bare
// upstream id only when canonical has no price. modelMetaFree is checked first,
// as priceKnown does, so a model declared free bills 0 even if the built-in
// table prices its bare id. Other modelMeta fields never affect cost. warn
// receives the unknown-model warning.
func unifiedCostMicros(canonical, bare string, u usage, overrides map[string]*ModelPricing, meta map[string]*ModelMetaConfig, warn func(string)) int64 {
	if modelMetaFree(canonical, bare, meta) {
		return 0
	}
	if _, ok := lookupPricing(canonical, overrides); ok {
		cost, _ := costMicrosKnownFor(canonical, u, overrides, warn)
		return cost
	}
	cost, _ := costMicrosKnownFor(bare, u, overrides, warn)
	return cost
}

// writeModelResolveErrorEnvelope writes a resolve error: unknown model or
// unresolved alias target is 404, denied is 403, anything else 500.
// *aliasTargetError is matched by type assertion, not errors.As, which panics
// under Yaegi.
func writeModelResolveErrorEnvelope(w http.ResponseWriter, err error, envelope envelopeWriter) {
	if rerr, ok := err.(*routerTargetError); ok {
		envelope(w, rerr.status, "invalid_request_error", rerr.message)
		return
	}
	if aerr, ok := err.(*aliasTargetError); ok {
		envelope(w, http.StatusNotFound, "invalid_request_error", aerr.Error())
		return
	}
	switch {
	case errors.Is(err, errModelUnknown):
		envelope(w, http.StatusNotFound, "invalid_request_error", "unknown model")
	case errors.Is(err, errModelDenied):
		envelope(w, http.StatusForbidden, "invalid_request_error", "model access denied")
	default:
		envelope(w, http.StatusInternalServerError, "server_error", "internal error")
	}
}

// writeModelResolveError is writeModelResolveErrorEnvelope with the OpenAI
// shape.
func writeModelResolveError(w http.ResponseWriter, err error) {
	writeModelResolveErrorEnvelope(w, err, writeOAIError)
}

// writeLimitViolationEnvelope maps a violation: storeDown (limit store
// unreachable and failOpen false) is 503, everything else 429 with Retry-After
// when the window is known.
func writeLimitViolationEnvelope(w http.ResponseWriter, v *limitViolation, envelope envelopeWriter) {
	if v.storeDown {
		envelope(w, http.StatusServiceUnavailable, "server_error", v.message)
		return
	}
	if v.retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(v.retryAfter))
	}
	envelope(w, http.StatusTooManyRequests, "rate_limit_error", v.message)
}

// writeLimitViolation is writeLimitViolationEnvelope with the OpenAI shape.
func writeLimitViolation(w http.ResponseWriter, v *limitViolation) {
	writeLimitViolationEnvelope(w, v, writeOAIError)
}

// midStreamErrorMessage returns the client-safe message and type for an SSE
// error event after headers were sent. ok is false for context.Canceled.
func midStreamErrorMessage(err error, providerName string) (msg, errType string, ok bool) {
	if errors.Is(err, context.Canceled) {
		return "", "", false
	}
	if _, isPerr := err.(*providerHTTPError); isPerr {
		return providerName + " upstream error", "upstream_error", true
	}
	if terr, isTerr := err.(*translateError); isTerr {
		return terr.msg, "invalid_request_error", true
	}
	if _, isRTerr := err.(*responseTranslationError); isRTerr {
		return "failed to translate provider response", "server_error", true
	}
	if isFirstByteTimeout(err) {
		return routerSlowMessage, "timeout_error", true
	}
	if errors.Is(err, errStreamTruncated) {
		return "upstream stream ended before the response finished", "server_error", true
	}
	return "upstream connection error", "server_error", true
}

// handleAdapterErrorEnvelope classifies an adapter error for every metered
// route. sw.wroteHeader is checked first: a started response must not get a
// second status and envelope. A started SSE stream gets one `data:
// {"error":...}` event and no [DONE], so a client does not take a truncated
// completion for a success. A partial non-streaming body gets nothing.
func (g *Gateway) handleAdapterErrorEnvelope(sw *statusTrackingWriter, err error, providerName, logPrefix string, envelope envelopeWriter, writeUpstream providerUpstreamErrorWriter) {
	// A failed request must not carry the X-Llmgw-Cache: miss header set before
	// the call.
	sw.Header().Del("X-Llmgw-Cache")

	if sw.writeErr != nil {
		g.logf("%s: client went away during the response from provider %q: %v", logPrefix, providerName, sw.writeErr)
		return
	}

	baseURL := g.providerBaseURL(providerName)
	errText := sanitizeProviderErr(fmt.Sprint(err), baseURL)

	if sw.wroteHeader {
		g.errorf("%s: adapter error after response started (provider %q): %v", logPrefix, providerName, errText)
		if errors.Is(err, errStreamErrorRelayed) {
			return
		}
		if msg, errType, ok := midStreamErrorMessage(err, providerName); ok &&
			strings.Contains(strings.ToLower(sw.Header().Get("Content-Type")), "text/event-stream") {
			if sw.sseError != nil {
				sw.sseError(msg)
				return
			}
			errBody, _ := json.Marshal(map[string]any{ // json.Marshal on a literal map[string]any of strings never fails
				"error": map[string]any{"message": msg, "type": errType},
			})
			_ = newSSEWriter(sw).writeData(errBody) // best-effort: the connection may already be gone
		}
		return
	}

	// Plain type assertions, not errors.As: these errors are returned
	// unwrapped, and Yaegi panics in errors.As with an interpreted pointer type
	// as target.
	if perr, ok := err.(*providerHTTPError); ok {
		writeUpstream(sw, providerName, perr)
		return
	}

	if terr, ok := err.(*translateError); ok {
		status := http.StatusBadRequest
		if terr.notSupported {
			status = http.StatusNotImplemented
		}
		envelope(sw, status, "invalid_request_error", terr.msg)
		return
	}

	// responseTranslationError comes from /v1/messages only: the upstream call
	// succeeded and was billed, but its reply could not be translated.
	if terr, ok := err.(*responseTranslationError); ok {
		g.errorf("%s: response translation failed after a billed upstream call (provider %q): %v", logPrefix, providerName, sanitizeProviderErr(fmt.Sprint(terr.err), baseURL))
		envelope(sw, http.StatusBadGateway, "server_error", "failed to translate provider response")
		return
	}

	if _, ok := err.(*firstByteTimeoutError); ok {
		g.errorf("%s: %v", logPrefix, errText)
		envelope(sw, http.StatusGatewayTimeout, "timeout_error", routerSlowMessage)
		return
	}

	// The 504 is written after this handler returns.
	if errors.Is(err, errTotalDeadline) {
		g.logf("%s: %v, stopped the request to provider %q", logPrefix, err, providerName)
		return
	}

	if errors.Is(err, context.Canceled) {
		g.logf("%s: client canceled request to provider %q: %v", logPrefix, providerName, errText)
		return
	}

	g.errorf("%s: upstream connection error (provider %q): %v", logPrefix, providerName, errText)
	envelope(sw, http.StatusBadGateway, "server_error", "upstream connection error")
}

// handleAdapterError is handleAdapterErrorEnvelope with the OpenAI shape.
func (g *Gateway) handleAdapterError(sw *statusTrackingWriter, err error, providerName string) {
	g.handleAdapterErrorEnvelope(sw, err, providerName, "unified route", writeOAIError, writeProviderUpstreamError)
}

// decodeUpstreamErrorBody returns perr.body as decoded JSON when it parses,
// else as a string.
func decodeUpstreamErrorBody(perr *providerHTTPError) any {
	var upstream any = string(perr.body)
	var parsed any
	if json.Unmarshal(perr.body, &parsed) == nil {
		upstream = parsed
	}
	return upstream
}

// writeProviderUpstreamError passes the upstream status through in the gateway
// envelope, with the upstream body under error.upstream.
func writeProviderUpstreamError(w http.ResponseWriter, providerName string, perr *providerHTTPError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(perr.status)
	_ = json.NewEncoder(w).Encode(map[string]any{ // headers already committed; nothing useful to do on encode failure
		"error": upstreamErrorFields(providerName, perr),
	})
}

// upstreamErrorFields is the "error" object for perr, without the provider's
// body on a 401 or 403.
func upstreamErrorFields(providerName string, perr *providerHTTPError) map[string]any {
	fields := map[string]any{
		"message": providerName + " upstream error",
		"type":    "upstream_error",
		"code":    strconv.Itoa(perr.status),
	}
	if isUpstreamAuthStatus(perr.status) {
		fields["message"] = providerName + " upstream error: " + upstreamAuthRefusal
	} else {
		fields["upstream"] = decodeUpstreamErrorBody(perr)
	}
	return fields
}

// cacheCaptureWriter copies a cacheable response into a buffer of at most
// maxBodyBytes while writing it through. The cap matters: forwardJSON writes a
// non-streaming body in one call, up to maxResponseBytes (32MiB). It embeds
// *statusTrackingWriter so Flush and wroteHeader stay shared with the outer
// writer.
type cacheCaptureWriter struct {
	*statusTrackingWriter
	contentType  string
	buf          bytes.Buffer
	maxBodyBytes int
	status       int
	// oversize means buf hit the cap: the client still gets everything, and the
	// reply is not cached.
	oversize bool
}

// newCacheCaptureWriter returns a cacheCaptureWriter teeing into sw,
// capturing at most maxBodyBytes of the response body.
func newCacheCaptureWriter(sw *statusTrackingWriter, maxBodyBytes int) *cacheCaptureWriter {
	return &cacheCaptureWriter{statusTrackingWriter: sw, maxBodyBytes: maxBodyBytes}
}

// WriteHeader records the status and Content-Type, then delegates.
func (w *cacheCaptureWriter) WriteHeader(status int) {
	w.status = status
	w.contentType = w.Header().Get("Content-Type")
	w.statusTrackingWriter.WriteHeader(status)
}

// Write captures up to maxBodyBytes, applies the implicit 200, and always
// writes all of b through.
func (w *cacheCaptureWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
		w.contentType = w.Header().Get("Content-Type")
	}
	if !w.oversize {
		if remaining := w.maxBodyBytes - w.buf.Len(); remaining <= 0 {
			w.oversize = true
		} else if len(b) > remaining {
			_, _ = w.buf.Write(b[:remaining]) // bytes.Buffer.Write never returns an error
			w.oversize = true
		} else {
			_, _ = w.buf.Write(b)
		}
	}
	return w.statusTrackingWriter.Write(b)
}

// endpointKind is the request kind a unified endpoint serves, or "" for a
// chat-style endpoint with no kind of its own. Rerank is kindReranking, so a
// limitExemptKinds entry for it exempts /v1/rerank exactly as "embedding"
// exempts /v1/embeddings.
func endpointKind(endpoint string) string {
	switch endpoint {
	case cacheEndpointEmbeddings:
		return kindEmbedding
	case cacheEndpointRerank:
		return kindReranking
	}
	return ""
}

// reserveTokensFor is the tokensPerMinute pre-charge for a request body; 0 for
// an unknown or empty size.
func reserveTokensFor(bodyBytes int64) int64 {
	if bodyBytes <= 0 {
		return 0
	}
	return estimatePromptTokens(bodyBytes)
}

// maxEstimatedPromptTokens caps a body-size estimate, so a padded request
// cannot bill, or overshoot a budget by, more than a very large context
// window would legitimately hold.
const maxEstimatedPromptTokens = 1 << 20

// estimateCompletionTokens estimates completion tokens from forwarded output
// bytes, with the same rule and cap as estimatePromptTokens.
func estimateCompletionTokens(outBytes int64) int64 {
	return estimatePromptTokens(outBytes)
}

// estimatePromptTokens estimates prompt tokens as one per four body bytes,
// rounded up and capped at maxEstimatedPromptTokens.
func estimatePromptTokens(bodyBytes int64) int64 {
	est := (bodyBytes + 3) / 4
	if est > maxEstimatedPromptTokens {
		return maxEstimatedPromptTokens
	}
	return est
}

// estimatedUsageDetail says which usage counts were estimated and from what.
func estimatedUsageDetail(prompt, completion, input bool) string {
	switch {
	case input && !prompt && !completion:
		return "prompt tokens estimated by the adapter from the input text size"
	case prompt && completion:
		return "prompt tokens derived from request body size, completion tokens from streamed output size"
	case completion:
		return "completion tokens derived from streamed output size"
	case prompt:
		return "prompt tokens derived from request body size"
	}
	return "token counts derived from sizes"
}
