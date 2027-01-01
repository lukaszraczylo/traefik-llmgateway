package traefikllmgateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// This file is cross-provider failover: a bare model id that several providers
// serve (registry.go's bareWinner) is tried on the next provider when one
// fails, from runMeteredCall (chat, messages, embeddings and rerank). Off by default. A cost guard
// that cannot be turned off stops failover to a pricier provider. The media
// routes (images, speech, transcriptions) have no failover.

// FailoverConfig configures cross-provider failover. Enabled nil or false means
// off: failover changes who serves and bills a request and can hide a broken
// provider key.
type FailoverConfig struct {
	Enabled *bool `json:"enabled,omitempty"`
	// BreakerProbeLease is how long one attempt holds the probe of a half-open breaker; empty
	// means 30s, "0s" lets every request probe.
	BreakerProbeLease string `json:"breakerProbeLease,omitempty"`
	// MaxAttempts caps the providers tried per request, primary included
	// (RetryConfig.Attempts retries one provider). 0 means the default.
	MaxAttempts int `json:"maxAttempts,omitempty"`
}

// Default and ceiling of MaxAttempts.
const (
	defaultFailoverMaxAttempts = 3
	maxFailoverMaxAttempts     = 10

	// warnComposedOutboundCalls: newGateway warns when maxAttempts * (retry
	// attempts+1) exceeds this. Both are bounded separately but multiply (up to
	// 40). 12 is twice the product of both defaults.
	warnComposedOutboundCalls = 12
)

// failoverConfig is the validated FailoverConfig.
type failoverConfig struct {
	probeLease  time.Duration
	maxAttempts int
	enabled     bool
}

// validateFailoverConfig validates and defaults fc.
func validateFailoverConfig(fc FailoverConfig) (failoverConfig, error) {
	enabled := false
	if fc.Enabled != nil {
		enabled = *fc.Enabled
	}

	maxAttempts := fc.MaxAttempts
	if maxAttempts == 0 {
		maxAttempts = defaultFailoverMaxAttempts
	}
	if maxAttempts < 1 || maxAttempts > maxFailoverMaxAttempts {
		return failoverConfig{}, fmt.Errorf("llmgateway: failover.maxAttempts must be between 1 and %d, got %d", maxFailoverMaxAttempts, maxAttempts)
	}

	probeLease, err := optionalDuration("failover.breakerProbeLease", fc.BreakerProbeLease, requestBreakerProbeLease)
	if err != nil {
		return failoverConfig{}, err
	}

	return failoverConfig{enabled: enabled, maxAttempts: maxAttempts, probeLease: probeLease}, nil
}

// resolveCandidate is one provider that can serve a model id. providerName lets
// cache key, recorder and logs name the provider actually tried.
type resolveCandidate struct {
	adapter       providerAdapter
	providerName  string
	upstreamModel string
	canonical     string
}

// resolveWithCandidates returns resolve's own result (same winner and error)
// plus the other providers that serve the same bare model id and are authorized
// for grp, in providerNames order. There are no extras for an explicit
// "provider/model" id or alias target: that choice is exact.
func (m *modelRegistry) resolveWithCandidates(id string, grp *group) (resolveCandidate, []resolveCandidate, error) {
	adapter, upstreamModel, canonical, err := m.resolve(id, grp)
	if err != nil {
		return resolveCandidate{}, nil, err
	}
	primary := resolveCandidate{adapter: adapter, providerName: adapter.name(), upstreamModel: upstreamModel, canonical: canonical}

	bareID := id
	// extraID is the alias name, if id is an alias: a grant that names only the
	// alias must also authorize the extra candidates.
	extraID := ""
	if target, isAlias := m.aliases[id]; isAlias {
		if _, _, ok := m.splitConfiguredProvider(target); ok {
			return primary, nil, nil
		}
		bareID = target
		extraID = id
	} else if _, _, ok := m.splitConfiguredProvider(id); ok {
		return primary, nil, nil
	}

	return primary, m.failoverCandidates(bareID, extraID, primary.providerName, grp), nil
}

// resolvePrimaryOnly is resolveWithCandidates without the candidate scan, used
// when failover is off.
func (m *modelRegistry) resolvePrimaryOnly(id string, grp *group) (resolveCandidate, error) {
	adapter, upstreamModel, canonical, err := m.resolve(id, grp)
	if err != nil {
		return resolveCandidate{}, err
	}
	return resolveCandidate{adapter: adapter, providerName: adapter.name(), upstreamModel: upstreamModel, canonical: canonical}, nil
}

// failoverCandidates returns the other providers that serve bareID and are
// authorized for grp. With one grant, allowsProvider is enough, because the
// model glob already matched the primary. With several grants, allowsProvider
// is a union, so each candidate needs allowsProviderModel; else one grant's
// model rule would apply to another grant's provider.
func (m *modelRegistry) failoverCandidates(bareID, extraID, primaryProvider string, grp *group) []resolveCandidate {
	var extra []resolveCandidate
	multiGrant := grp.grantCount() > 1
	for _, name := range m.providerNames {
		if name == primaryProvider {
			continue
		}
		if !m.states[name].hasModel(bareID) {
			continue
		}
		if multiGrant {
			ids := []string{bareID, name + "/" + bareID}
			if extraID != "" {
				ids = append(ids, extraID)
			}
			if !grp.allowsProviderModel(name, ids...) {
				continue
			}
		} else if !grp.allowsProvider(name) {
			continue
		}
		// Assign canonical before the literal, as a precaution against a Yaegi
		// trap.
		canonical := name + "/" + bareID
		extra = append(extra, resolveCandidate{
			adapter:       m.adapters[name],
			providerName:  name,
			upstreamModel: bareID,
			canonical:     canonical,
		})
	}
	return extra
}

// orderedFailoverCandidates builds the try list. It is [primary] when failover
// is off or there are no extras. Otherwise:
//   - Request health of the provider and of its model (failoverHealth) is a hard skip, unless it would remove
//     all candidates: then all are tried (fail open).
//   - Discovery health only orders: unhealthy ones move to the end, stably, and
//     are never dropped.
//
// The cost guard runs here only when health moves primary from the front; else
// callers run filterCandidatesByCost against candidates[0]. The maxAttempts cap
// runs last, after cost filtering.
func (g *Gateway) orderedFailoverCandidates(primary resolveCandidate, extra []resolveCandidate) []resolveCandidate {
	if !g.failover.enabled || len(extra) == 0 {
		return []resolveCandidate{primary}
	}

	all := make([]resolveCandidate, 0, len(extra)+1)
	all = append(all, primary)
	all = append(all, extra...)
	// When health moves the resolve winner, filter against it here, so that a
	// pricier provider does not become the cost baseline.
	moved := !g.failoverHealth.candidateHealthy(primary.providerName, primary.upstreamModel) || !g.registry.discoveryHealthy(primary.providerName)
	if moved && g.cfg != nil { // no config means no prices to compare
		all = g.filterCandidatesByCost(all, primary.upstreamModel)
	}

	healthy := make([]resolveCandidate, 0, len(all))
	for _, c := range all {
		if g.failoverHealth.candidateHealthy(c.providerName, c.upstreamModel) {
			healthy = append(healthy, c)
		}
	}
	if len(healthy) == 0 {
		healthy = all
	}

	ordered := make([]resolveCandidate, 0, len(healthy))
	var deprioritized []resolveCandidate
	for _, c := range healthy {
		if g.registry.discoveryHealthy(c.providerName) {
			ordered = append(ordered, c)
		} else {
			deprioritized = append(deprioritized, c)
		}
	}
	return append(ordered, deprioritized...)
}

// resolveUnifiedPricing resolves a price as unifiedCostMicros does: canonical,
// then bare. ok=false means unknown price, which is not zero.
func resolveUnifiedPricing(canonical, bare string, overrides map[string]*ModelPricing) (ModelPricing, bool) {
	if p, ok := lookupPricing(canonical, overrides); ok {
		return p, true
	}
	return lookupPricing(bare, overrides)
}

// candidateCostAllowed reports whether candidate may take over from primary.
// Money rule, not configurable:
//   - both known: input and output price both <= primary's;
//   - only primary known: refuse;
//   - only candidate known: allow only if both its prices are 0;
//   - both unknown: allow.
func candidateCostAllowed(primary ModelPricing, primaryKnown bool, candidate ModelPricing, candidateKnown bool) bool {
	switch {
	case primaryKnown && candidateKnown:
		return candidate.InputPerM <= primary.InputPerM && candidate.OutputPerM <= primary.OutputPerM
	case primaryKnown && !candidateKnown:
		return false
	case !primaryKnown && candidateKnown:
		return candidate.InputPerM == 0 && candidate.OutputPerM == 0
	default: // both unknown
		return true
	}
}

// filterCandidatesByCost drops candidates that candidateCostAllowed rejects
// against candidates[0], the first one attempted. Each skip is warned, so that
// it does not look like missing redundancy.
func (g *Gateway) filterCandidatesByCost(candidates []resolveCandidate, requestedModel string) []resolveCandidate {
	if len(candidates) < 2 {
		return candidates
	}
	primary := candidates[0]
	primaryPrice, primaryKnown := resolveUnifiedPricing(primary.canonical, primary.upstreamModel, g.cfg.Pricing)

	out := make([]resolveCandidate, 1, len(candidates))
	out[0] = primary
	for _, cand := range candidates[1:] {
		candPrice, candKnown := resolveUnifiedPricing(cand.canonical, cand.upstreamModel, g.cfg.Pricing)
		if candidateCostAllowed(primaryPrice, primaryKnown, candPrice, candKnown) {
			out = append(out, cand)
			continue
		}
		g.warnf("failover: skipping candidate provider %q for model %q: would cost more than primary provider %q (primary input=%.4f/M output=%.4f/M usd known=%v; candidate input=%.4f/M output=%.4f/M usd known=%v)",
			cand.providerName, requestedModel, primary.providerName,
			primaryPrice.InputPerM, primaryPrice.OutputPerM, primaryKnown,
			candPrice.InputPerM, candPrice.OutputPerM, candKnown)
	}
	return out
}

// capFailoverCandidates truncates to max. Run it after health ordering and cost
// filtering.
func capFailoverCandidates(candidates []resolveCandidate, max int) []resolveCandidate {
	if max > 0 && len(candidates) > max {
		return candidates[:max]
	}
	return candidates
}

// failoverEligible reports whether callErr should try the next candidate;
// callers ask only while nothing has reached the client. Every failure except
// HTTP 400 does (also 401, 403, 404, 429, 5xx, timeouts). context.Canceled,
// errRequestBuildFailed, *translateError and *responseTranslationError do not:
// another provider changes nothing.
func failoverEligible(callErr error) bool {
	if callErr == nil {
		return false
	}
	if errors.Is(callErr, context.Canceled) || errors.Is(callErr, errRequestBuildFailed) {
		return false
	}
	// Type assertions, not errors.As (Yaegi).
	if perr, ok := callErr.(*providerHTTPError); ok {
		return perr.status != http.StatusBadRequest
	}
	if _, ok := callErr.(*translateError); ok {
		return false
	}
	if _, ok := callErr.(*responseTranslationError); ok {
		return false
	}
	return true
}

// requestHealthOutcome classifies callErr for requestHealthTracker.record.
// record=false for context.Canceled, translation errors and
// errRequestBuildFailed: they say nothing about the provider, and counting them
// as success could close an open breaker.
func requestHealthOutcome(callErr error) (success, record bool) {
	if callErr == nil {
		return true, true
	}
	if errors.Is(callErr, context.Canceled) || errors.Is(callErr, errRequestBuildFailed) {
		return false, false
	}
	if _, ok := callErr.(*translateError); ok {
		return false, false
	}
	if _, ok := callErr.(*responseTranslationError); ok {
		return false, false
	}
	return !failoverEligible(callErr), true
}

// isProviderNotFoundError reports a 404. A failover after it logs loudly,
// because it usually means a config mistake.
func isProviderNotFoundError(err error) bool {
	perr, ok := err.(*providerHTTPError)
	return ok && perr.status == http.StatusNotFound
}

// Request-path breaker settings. They are separate from the discovery breaker:
// request outages must be seen in seconds.
const (
	requestBreakerFailureThreshold = 3
	requestBreakerOpenDuration     = 30 * time.Second
	requestBreakerMaxOpenDuration  = 5 * time.Minute

	// requestBreakerStaleAfter is how long past its cooldown an open model breaker with no new failure counts as closed.
	requestBreakerStaleAfter = requestBreakerMaxOpenDuration

	// requestBreakerMaxModels bounds the model breakers, here and in the shared store.
	requestBreakerMaxModels = 1024
)

// modelBreakerID is the breaker id of one upstream model. A provider's own id is its name, with no "/".
// Pass only resolved candidates, never client text: each new id takes one of requestBreakerMaxModels places.
func modelBreakerID(provider, upstreamModel string) string {
	return provider + "/" + upstreamModel
}

func isModelBreakerID(id string) bool {
	return strings.Contains(id, "/")
}

// isProviderAuthFailure reports a failure of the provider's credentials or account, which every model of it shares.
func isProviderAuthFailure(err error) bool {
	perr, ok := err.(*providerHTTPError)
	if !ok {
		return false
	}
	return perr.status == http.StatusUnauthorized || perr.status == http.StatusPaymentRequired || perr.status == http.StatusForbidden
}

// requestHealthState is one request-path breaker, guarded by mu. The zero value
// is closed. Field order is for fieldalignment.
type requestHealthState struct {
	openUntil time.Time
	// probeUntil is when the current probe lease ends; zero means no request holds it.
	probeUntil          time.Time
	backoff             time.Duration
	consecutiveFailures int
	mu                  sync.Mutex
	open                bool
}

// expireLocked closes an open breaker that no request came back to. The caller holds st.mu.
func (st *requestHealthState) expireLocked(now time.Time) {
	if !st.open || now.Sub(st.openUntil) < requestBreakerStaleAfter {
		return
	}
	st.open = false
	st.consecutiveFailures = 0
	st.backoff = 0
	st.openUntil = time.Time{}
}

// requestHealthTracker is the per-replica request-path breaker, separate from
// the discovery breaker (discoveryHealthy). It holds one breaker per provider
// (auth failures) and one per upstream model (every other failure). Methods
// accept a nil receiver.
type requestHealthTracker struct {
	states map[string]*requestHealthState
	nowFn  func() time.Time
	// shared layers the fleet view over the local breaker; nil means local only.
	shared *sharedBreaker
	// probeLease bounds the probes of a half-open breaker to one at a time; 0 admits every request.
	probeLease time.Duration
	// models counts the model breakers in states.
	models int
	mu     sync.Mutex
}

// share attaches the fleet breaker. Call it before the tracker serves requests.
func (t *requestHealthTracker) share(b *sharedBreaker) {
	t.shared = b
}

// newRequestHealthTracker returns an empty tracker — every provider and model
// reads healthy until its first recorded failure.
func newRequestHealthTracker() *requestHealthTracker {
	return &requestHealthTracker{states: make(map[string]*requestHealthState), nowFn: time.Now, probeLease: requestBreakerProbeLease}
}

// peek returns id's state, or nil.
func (t *requestHealthTracker) peek(id string) *requestHealthState {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.states[id]
}

// stateFor returns id's state and creates it on first use. With no room for a
// model breaker it returns a state that is not stored, so the model stays healthy.
func (t *requestHealthTracker) stateFor(id string) *requestHealthState {
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.states[id]
	if ok {
		return st
	}
	st = &requestHealthState{}
	if isModelBreakerID(id) {
		if t.models >= requestBreakerMaxModels && !t.evictIdleModelLocked() {
			return st
		}
		t.models++
	}
	t.states[id] = st
	return st
}

// evictIdleModelLocked drops one model breaker that holds no failure. The caller holds t.mu.
func (t *requestHealthTracker) evictIdleModelLocked() bool {
	now := t.nowFn()
	for id, st := range t.states {
		if !isModelBreakerID(id) {
			continue
		}
		st.mu.Lock()
		st.expireLocked(now)
		idle := !st.open && st.consecutiveFailures == 0 && !now.Before(st.probeUntil)
		st.mu.Unlock()
		if idle {
			delete(t.states, id)
			t.models--
			return true
		}
	}
	return false
}

// recordOutcome takes one outcome per candidate per client request, after
// retries, never per attempt: the threshold counts requests. A 401, 402 or 403
// counts against the provider, any other failure against the model. A success
// closes both.
func (t *requestHealthTracker) recordOutcome(provider, upstreamModel string, callErr error) {
	if t == nil {
		return
	}
	success, ok := requestHealthOutcome(callErr)
	if !ok {
		return
	}
	model := modelBreakerID(provider, upstreamModel)
	switch {
	case success:
		t.record(provider, true)
		t.record(model, true)
	case isProviderAuthFailure(callErr):
		t.record(provider, false)
	default:
		t.record(model, false)
	}
}

// record applies one outcome to the breaker id. requestBreakerFailureThreshold
// consecutive failures open it. After the cooldown, the next outcome is the
// probe: success closes it, failure doubles the backoff (capped). A failure
// during the cooldown changes nothing. gateProbes limits probes after a
// cooldown.
func (t *requestHealthTracker) record(id string, success bool) {
	if t == nil || id == "" {
		return
	}
	sb := t.shared
	// A success needs no new model breaker: the fleet one can still hold failures.
	if success && isModelBreakerID(id) && t.peek(id) == nil {
		if sb != nil {
			sb.recordSuccess(id)
		}
		return
	}
	st := t.stateFor(id)
	st.mu.Lock()
	defer st.mu.Unlock()
	now := t.nowFn()

	if success {
		// A failure can come from an older request, so only its holder ends a lease then.
		st.probeUntil = time.Time{}
		st.open = false
		st.consecutiveFailures = 0
		st.backoff = 0
		st.openUntil = time.Time{}
		if sb != nil {
			sb.recordSuccess(id)
		}
		return
	}

	if isModelBreakerID(id) {
		st.expireLocked(now)
	}
	// Still cooling down: change nothing.
	if st.open && now.Before(st.openUntil) {
		return
	}
	if sb != nil {
		sb.recordFailure(id)
	}

	if st.open {
		// The cooldown has passed: this failure is the probe result.
		if st.backoff <= 0 {
			st.backoff = requestBreakerOpenDuration
		} else {
			st.backoff *= 2
		}
		if st.backoff > requestBreakerMaxOpenDuration {
			st.backoff = requestBreakerMaxOpenDuration
		}
		st.openUntil = now.Add(st.backoff)
		return
	}

	st.consecutiveFailures++
	if st.consecutiveFailures >= requestBreakerFailureThreshold {
		st.open = true
		st.backoff = requestBreakerOpenDuration
		st.openUntil = now.Add(st.backoff)
	}
}

// healthy reports whether the breaker id admits traffic. Unknown ids are healthy.
func (t *requestHealthTracker) healthy(id string) bool {
	if t == nil || id == "" {
		return true
	}
	var st *requestHealthState
	if isModelBreakerID(id) {
		st = t.peek(id)
	} else {
		st = t.stateFor(id)
	}
	if st != nil {
		st.mu.Lock()
		local := !st.open || !t.nowFn().Before(st.openUntil)
		st.mu.Unlock()
		if !local {
			return false
		}
	}
	sb := t.shared
	return sb == nil || !sb.sharedOpen(id)
}

// candidateHealthy reports whether request-path routing to this model of provider is allowed.
func (t *requestHealthTracker) candidateHealthy(provider, upstreamModel string) bool {
	return t.healthy(provider) && t.healthy(modelBreakerID(provider, upstreamModel))
}

// breakerState reads one breaker, local or shared; healthy is also true after
// the cooldown while the breaker is still open. known is false until the request
// path created it and no fleet trip exists. A stale model breaker reads closed.
func (t *requestHealthTracker) breakerState(id string) (open, known bool) {
	if t == nil || id == "" {
		return false, false
	}
	st := t.peek(id)
	if st != nil {
		st.mu.Lock()
		if isModelBreakerID(id) {
			st.expireLocked(t.nowFn())
		}
		open, known = st.open, true
		st.mu.Unlock()
	}
	if t.shared != nil && t.shared.sharedOpen(id) {
		return true, true
	}
	return open, known
}

// candidateOpen reports whether the provider's or the model's breaker is open or half-open.
func (t *requestHealthTracker) candidateOpen(provider, upstreamModel string) bool {
	open, _ := t.breakerState(provider)
	if open {
		return true
	}
	open, _ = t.breakerState(modelBreakerID(provider, upstreamModel))
	return open
}

// openModelBreakers returns the sorted ids of the model breakers that are open, local or shared.
func (t *requestHealthTracker) openModelBreakers() []string {
	if t == nil {
		return nil
	}
	seen := make(map[string]bool)
	t.mu.Lock()
	for id, st := range t.states {
		if !isModelBreakerID(id) {
			continue
		}
		st.mu.Lock()
		st.expireLocked(t.nowFn())
		if st.open {
			seen[id] = true
		}
		st.mu.Unlock()
	}
	t.mu.Unlock()
	if t.shared != nil {
		for _, id := range t.shared.openIDs() {
			if isModelBreakerID(id) {
				seen[id] = true
			}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// contextOverflowScanBytes bounds how much of an upstream 400 body is scanned.
const contextOverflowScanBytes = 4096

// contextOverflowSignatures are lowercase fragments providers put in a 400
// when the prompt does not fit: OpenAI code and message, Anthropic, vLLM.
var contextOverflowSignatures = []string{
	"context_length_exceeded",
	"maximum context length",
	"prompt is too long",
	"context window",
	"is longer than the model's",
	"too many tokens",
	"exceed_context_size",
}

// isContextOverflowBody reports whether an upstream error body names a
// context-window overflow, scanning only a bounded prefix.
func isContextOverflowBody(body []byte) bool {
	if len(body) > contextOverflowScanBytes {
		body = body[:contextOverflowScanBytes]
	}
	lower := strings.ToLower(string(body))
	for i := 0; i < len(contextOverflowSignatures); i++ {
		if strings.Contains(lower, contextOverflowSignatures[i]) {
			return true
		}
	}
	return false
}

// routerEscalatable is failoverEligible plus, for smart router plans, a 400
// that names a context overflow: a higher tier can have a larger window.
// Callers use it only while sw.wroteHeader is false.
func routerEscalatable(callErr error, isRouter bool) bool {
	if failoverEligible(callErr) {
		return true
	}
	if !isRouter {
		return false
	}
	perr, ok := callErr.(*providerHTTPError)
	return ok && perr.status == http.StatusBadRequest && isContextOverflowBody(perr.body)
}
