package traefikllmgateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// defaultDiscoveryInterval applies when ProviderConfig.DiscoveryInterval is
// empty.
const defaultDiscoveryInterval = time.Hour

// warmFillTimeout bounds the synchronous first discovery of each provider, so a
// slow upstream cannot stall plugin construction.
const warmFillTimeout = 5 * time.Second

// warmFillRetryDelay is the first wait before a provider with no discovered
// models is listed again. A cold-start blip must not last a whole discoveryInterval.
const warmFillRetryDelay = 10 * time.Second

// warmFillRetryMaxDelay caps the doubling of warmFillRetryDelay.
const warmFillRetryMaxDelay = 5 * time.Minute

// warmFillRetryIdleStop parks the retries of a gateway with no request, such as one a config reload replaced.
const warmFillRetryIdleStop = 10 * time.Minute

// backgroundRefreshTimeout bounds one background refresh goroutine, so a hung
// upstream cannot leak it.
const backgroundRefreshTimeout = 30 * time.Second

// defaultBreakerFailureThreshold is the number of consecutive failed
// discoveries that opens the breaker, so that one bad refresh does not.
const defaultBreakerFailureThreshold = 3

// maxBreakerFailureThreshold is the ceiling of BreakerConfig.FailureThreshold.
const maxBreakerFailureThreshold = 100

// defaultBreakerOpenDuration is the first backoff before a half-open probe.
const defaultBreakerOpenDuration = time.Minute

// defaultBreakerMaxOpenDuration caps the doubling backoff. It must exceed
// defaultDiscoveryInterval: tryBeginRefresh always applies the interval, so a
// shorter cap has no effect. With the defaults, backoffs under 1h are masked; a
// dead provider settles at about 4 probes a day.
const defaultBreakerMaxOpenDuration = 6 * time.Hour

// maxBreakerOpenDuration is the ceiling of BreakerConfig.MaxOpenDuration.
// openBreakerLocked has no overflow guard: without a ceiling, repeated doubling
// wraps negative and disables the backoff.
const maxBreakerOpenDuration = 24 * time.Hour

// errModelUnknown means no provider knows the id (404).
var errModelUnknown = errors.New("llmgateway: unknown model")

// errEmptyDiscovery marks a successful but empty discovery answer over a
// known model set: it is treated as a failure so the set is kept.
var errEmptyDiscovery = errors.New("llmgateway: discovery returned no models, keeping the previous set")

// errModelDenied means the model is known but the group may not use it (403).
var errModelDenied = errors.New("llmgateway: model access denied")

// breakerState is the discovery circuit breaker of one provider. The zero value
// is closed. open skips refreshes until openUntil; halfOpen means one probe is
// in flight.
type breakerState int32

const (
	breakerClosed breakerState = iota
	breakerOpen
	breakerHalfOpen
)

// String renders bs for logs and the admin dashboard.
func (bs breakerState) String() string {
	switch bs {
	case breakerOpen:
		return "open"
	case breakerHalfOpen:
		return "half-open"
	default:
		return "closed"
	}
}

// providerState tracks the model ids and discovery state of one provider.
// explicit is set at construction only; discovered is stale-while-error. mu
// guards the mutable fields. Pointer fields come first (fieldalignment).
type providerState struct {
	lastRefresh time.Time
	// openUntil is the earliest time of the next half-open probe.
	openUntil  time.Time
	explicit   map[string]bool
	discovered map[string]bool
	// discoveredContext holds context lengths captured by discovery, by
	// upstream model id; nil when not captured. A failed capture keeps the old
	// map.
	discoveredContext map[string]int
	// discoveredVision holds discovery-captured vision flags, keyed by
	// upstream model id; same stale-while-error rule as discoveredContext.
	discoveredVision map[string]bool
	// lastErr is the error of the latest finishRefresh, "" on success.
	lastErr string
	// shared layers the fleet discovery breaker over the local one; nil means local only. name is its key.
	shared   *sharedBreaker
	name     string
	interval time.Duration
	mu       sync.Mutex
	// Breaker state, guarded by mu. backoff produced openUntil. The threshold
	// and durations are copied in at construction.
	consecutiveFailures int
	backoff             time.Duration
	breakerThreshold    int
	breakerOpenBase     time.Duration
	breakerOpenMax      time.Duration
	health              breakerState
	discoveryEnabled    bool
	// retried is set by the first background retry, retryParked while the retries wait for a request.
	retried     bool
	retryParked bool
	inFlight    bool
}

// hasModel reports whether id is in this provider's explicit or discovered
// model set.
func (st *providerState) hasModel(id string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.explicit[id] || st.discovered[id]
}

// knownIDsLocked returns the sorted union of explicit and discovered ids. The
// caller holds st.mu.
func (st *providerState) knownIDsLocked() []string {
	set := make(map[string]bool, len(st.explicit)+len(st.discovered))
	for id := range st.explicit {
		set[id] = true
	}
	for id := range st.discovered {
		set[id] = true
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// knownIDs returns the sorted union of this provider's explicit and
// discovered model ids.
func (st *providerState) knownIDs() []string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.knownIDsLocked()
}

// contextFor returns the discovered context length of id.
func (st *providerState) contextFor(id string) (int, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	n, ok := st.discoveredContext[id]
	return n, ok
}

// visionFor returns id's discovery-captured vision flag, or nil when the
// upstream did not report one.
func (st *providerState) visionFor(id string) *bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	v, ok := st.discoveredVision[id]
	if !ok {
		return nil
	}
	return &v
}

func (st *providerState) setDiscoveredVision(m map[string]bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.discoveredVision = m
}

// setDiscoveredContext replaces discoveredContext after a successful capture.
func (st *providerState) setDiscoveredContext(m map[string]int) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.discoveredContext = m
}

// tryBeginRefresh reports whether a refresh may start now, and marks it
// inFlight. Pair a true result with finishRefresh.
//
// The interval gate applies always. An open breaker must also pass openUntil.
// The breaker only reduces the probe rate and never replaces the interval gate.
// Passing both while open moves the state to halfOpen.
func (st *providerState) tryBeginRefresh(now time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.inFlight {
		return false
	}
	if now.Sub(st.lastRefresh) < st.interval {
		return false
	}
	if st.health == breakerOpen {
		if now.Before(st.openUntil) {
			return false
		}
		st.health = breakerHalfOpen
	}
	st.inFlight = true
	return true
}

// tryBeginWarmFillRetry is tryBeginRefresh for a background retry. It shares
// inFlight, so a retry and a request refresh never run together, and a retry
// cannot count as the half-open probe. A refresh recorded after since (the arm
// time) supersedes this turn; tools/yaegi-check needs that to keep its breaker
// hit counts exact. Pair a true result with finishRefresh or noteRetryFailure.
func (st *providerState) tryBeginWarmFillRetry(sinceWarmFill time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.inFlight {
		return false
	}
	if st.lastRefresh.After(sinceWarmFill) {
		return false
	}
	st.inFlight = true
	return true
}

// firstRetry reports whether this is the first background retry, the only one
// whose failure counts towards the breaker and the refresh interval.
func (st *providerState) firstRetry() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	first := !st.retried
	st.retried = true
	return first
}

// noteRetryFailure releases inFlight and leaves lastRefresh and the breaker to the request path.
func (st *providerState) noteRetryFailure(err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.inFlight = false
	st.lastErr = err.Error()
}

func (st *providerState) hasDiscovered() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.discovered) > 0
}

func (st *providerState) parkRetry() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.retryParked = true
}

// resumeRetry reports whether parked retries must be armed again, and unparks them.
func (st *providerState) resumeRetry() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.retryParked {
		return false
	}
	st.retryParked = false
	return len(st.discovered) == 0
}

// upstreamErrLogEvery bounds how often a provider's tolerated upstream failures are logged.
const upstreamErrLogEvery = 10 * time.Minute

// Bounds on one provider's discovered model ids.
const (
	maxDiscoveredModels       = 10000
	maxDiscoveredModelIDBytes = 256
)

// finishRefresh records the outcome of a refresh. lastRefresh advances also on
// failure, which throttles a failing provider to one attempt per interval. A
// failure keeps the old discovered set. An empty success over a non-empty set
// is a failure (errEmptyDiscovery), so a flapping upstream cannot erase the
// models. The outcome also drives the breaker.
func (st *providerState) finishRefresh(now time.Time, ids []string, err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.inFlight = false
	st.lastRefresh = now
	if err == nil && len(ids) == 0 && len(st.discovered) > 0 {
		err = errEmptyDiscovery
	}
	if err != nil {
		st.lastErr = err.Error()
	} else {
		st.lastErr = ""
		discovered := make(map[string]bool, len(ids))
		for _, id := range ids {
			discovered[id] = true
		}
		st.discovered = discovered
	}
	st.recordHealthLocked(now, err)
}

// recordHealthLocked updates the breaker from one refresh outcome. The caller
// holds st.mu.
//
// context.Canceled is neutral: it is the caller leaving, not a provider fault.
// As a failure it could trip the breaker at shutdown; as a success it would
// close an open one. A canceled half-open probe returns to open, else
// discoveryHealthy reports a broken provider as healthy.
//
// Every other error is a failure, including DeadlineExceeded. Do not use
// isTransient here: it is false for errRequestBuildFailed, and a malformed
// baseUrl must still trip the breaker.
//
// breakerThreshold consecutive failures open a closed breaker. A threshold <= 0
// (a hand-built providerState, as in tests) disables it. A failed half-open
// probe reopens with doubled backoff.
func (st *providerState) recordHealthLocked(now time.Time, err error) {
	if errors.Is(err, context.Canceled) {
		if st.health == breakerHalfOpen {
			st.health = breakerOpen
		}
		return
	}
	failed := err != nil
	if st.health == breakerHalfOpen {
		st.shareOutcomeLocked(failed)
		if failed {
			st.openBreakerLocked(now, true)
		} else {
			st.closeBreakerLocked()
		}
		return
	}
	if !failed {
		st.shareOutcomeLocked(false)
		st.closeBreakerLocked()
		return
	}
	if st.breakerThreshold <= 0 {
		return
	}
	st.consecutiveFailures++
	if st.consecutiveFailures >= st.breakerThreshold {
		// Only this instance's own trip reaches the fleet: one failed round on every instance must not trip it.
		if st.consecutiveFailures == st.breakerThreshold {
			st.shareOutcomeLocked(true)
		}
		st.openBreakerLocked(now, false)
	}
}

// shareOutcomeLocked feeds one discovery outcome to the fleet breaker. Caller must already hold st.mu.
func (st *providerState) shareOutcomeLocked(failed bool) {
	if st.shared == nil {
		return
	}
	if failed {
		st.shared.recordFailure(st.name)
		return
	}
	st.shared.recordSuccess(st.name)
}

// closeBreakerLocked resets the breaker to closed. The caller holds st.mu.
func (st *providerState) closeBreakerLocked() {
	st.health = breakerClosed
	st.consecutiveFailures = 0
	st.backoff = 0
	st.openUntil = time.Time{}
}

// openBreakerLocked opens the breaker at now. escalate doubles the previous
// backoff, else it starts at breakerOpenBase; both cap at breakerOpenMax. The
// caller holds st.mu.
func (st *providerState) openBreakerLocked(now time.Time, escalate bool) {
	if escalate && st.backoff > 0 {
		st.backoff *= 2
	} else {
		st.backoff = st.breakerOpenBase
	}
	if st.backoff > st.breakerOpenMax {
		st.backoff = st.breakerOpenMax
	}
	st.health = breakerOpen
	st.openUntil = now.Add(st.backoff)
}

// discoveryHealthy reports whether the discovery breaker is not open.
func (st *providerState) discoveryHealthy() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.health == breakerOpen {
		return false
	}
	return st.shared == nil || !st.shared.sharedOpen(st.name)
}

// shareBreaker attaches the fleet discovery breaker to every provider. Call it before the registry serves requests.
func (m *modelRegistry) shareBreaker(b *sharedBreaker) {
	for name, st := range m.states {
		st.mu.Lock()
		st.shared = b
		st.name = name
		st.mu.Unlock()
	}
}

// snapshot returns the dashboard view of st. All values come from one locked
// pass, so models, lastErr and health agree.
//
// While open, openUntil is returned as max(openUntil, lastRefresh+interval),
// the real next probe time.
func (st *providerState) snapshot() (models []string, lastRefresh time.Time, lastErr string, health breakerState, openUntil time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	effectiveOpenUntil := st.openUntil
	if st.health == breakerOpen {
		if floor := st.lastRefresh.Add(st.interval); floor.After(effectiveOpenUntil) {
			effectiveOpenUntil = floor
		}
	}
	return st.knownIDsLocked(), st.lastRefresh, st.lastErr, st.health, effectiveOpenUntil
}

// modelRegistry holds the models of all providers, for resolution and
// /v1/models. adapters, providerNames and states are fixed at construction.
type modelRegistry struct {
	adapters map[string]providerAdapter
	states   map[string]*providerState
	// log is g.errorf, injected.
	//
	// Yaegi: a call to a struct field of variadic func type panics the compiler
	// with 2 or more variadic arguments. Format first, then call m.log("%s",
	// msg). The same applies to warn and info. Methods are not affected.
	log func(string, ...any)
	// warn is g.warnf, for conditions that the registry resolves itself. It is
	// set after construction; nil falls back to log. Call it with one variadic
	// argument (see log).
	warn func(string, ...any)
	// info is g.logf, for the retry recovery message. It is set after
	// construction; nil falls back to log. Call it with one variadic argument
	// (see log).
	info func(string, ...any)
	// aliases is the validated alias to target map, checked before any other
	// resolution rule; nil when none. Never mutated after construction.
	aliases map[string]string
	// routers is the compiled Config.SmartRouters, keyed by router name;
	// nil when none are configured. Never mutated after construction.
	routers map[string]*smartRouter
	// modelMeta is the validated Config.ModelMeta, nil when none. Never mutated
	// after construction.
	modelMeta map[string]*ModelMetaConfig
	nowFn     func() time.Time
	warned    map[string]bool
	// upstreamErrLogAt is each provider's last upstream-failure log time; guarded by warnedMu.
	upstreamErrLogAt map[string]time.Time
	// discoveryDropLogAt is each provider's last discovery-drop log time; guarded by warnedMu.
	discoveryDropLogAt map[string]time.Time
	// routerShadowClean maps a router name to modelsGen+1 of its last collision-free scan; guarded by warnedMu.
	routerShadowClean map[string]int64
	// modelsCache holds one encoded /v1/models body per group.modelsCacheKey(),
	// tagged with modelsGen. Guarded by modelsCacheMu.
	modelsCache   map[string]modelsCacheEntry
	providerNames []string
	// modelsGen counts recorded discovery attempts, also failed ones, because
	// metadata can change then. Accessed via sync/atomic.
	modelsGen int64
	// lastUse is the UnixNano time of the last request, accessed via sync/atomic.
	lastUse int64
	// The warm fill retry timings, fixed at construction; tests shorten them.
	// They drive real timers, so nowFn cannot fake them.
	warmFillRetryDelay    time.Duration
	warmFillRetryMaxDelay time.Duration
	warmFillRetryIdleStop time.Duration
	// warmFillTimeout budgets first discovery and its retries; fixed at
	// construction, tests shorten it.
	warmFillTimeout time.Duration
	warnedMu        sync.Mutex
	// modelsCacheMu guards modelsCache.
	modelsCacheMu sync.Mutex
	// requirePrefix is Config.RequireModelPrefix: resolve and listFor treat
	// a bare id as unaddressable, leaving "provider/model" and aliases.
	requirePrefix        bool
	singleDiscoveryRetry bool
}

// modelsCacheEntry is one cached, encoded GET /v1/models response body
// (modelRegistry.modelsCache) plus the modelsGen it was built from.
type modelsCacheEntry struct {
	body []byte
	gen  int64
}

// breakerConfig is Config.Breaker, validated and defaulted.
type breakerConfig struct {
	failureThreshold int
	openBase         time.Duration
	openMax          time.Duration
}

// validateBreakerConfig validates bc and fills zero fields with the defaults.
func validateBreakerConfig(bc BreakerConfig) (breakerConfig, error) {
	threshold := bc.FailureThreshold
	if threshold == 0 {
		threshold = defaultBreakerFailureThreshold
	}
	if threshold < 1 || threshold > maxBreakerFailureThreshold {
		return breakerConfig{}, fmt.Errorf("llmgateway: breaker.failureThreshold must be between 1 and %d, got %d", maxBreakerFailureThreshold, threshold)
	}

	openBase := defaultBreakerOpenDuration
	if bc.OpenDuration != "" {
		d, err := time.ParseDuration(bc.OpenDuration)
		if err != nil {
			return breakerConfig{}, fmt.Errorf("llmgateway: breaker.openDuration %q is invalid: %w", bc.OpenDuration, err)
		}
		if d <= 0 {
			return breakerConfig{}, fmt.Errorf("llmgateway: breaker.openDuration must be positive, got %q", bc.OpenDuration)
		}
		openBase = d
	}

	openMax := defaultBreakerMaxOpenDuration
	if bc.MaxOpenDuration != "" {
		d, err := time.ParseDuration(bc.MaxOpenDuration)
		if err != nil {
			return breakerConfig{}, fmt.Errorf("llmgateway: breaker.maxOpenDuration %q is invalid: %w", bc.MaxOpenDuration, err)
		}
		if d <= 0 {
			return breakerConfig{}, fmt.Errorf("llmgateway: breaker.maxOpenDuration must be positive, got %q", bc.MaxOpenDuration)
		}
		// The ceiling prevents overflow, see maxBreakerOpenDuration.
		if d > maxBreakerOpenDuration {
			return breakerConfig{}, fmt.Errorf("llmgateway: breaker.maxOpenDuration must be at most %s, got %q", maxBreakerOpenDuration, bc.MaxOpenDuration)
		}
		openMax = d
	}

	if openMax < openBase {
		return breakerConfig{}, fmt.Errorf("llmgateway: breaker.maxOpenDuration (%s) must be >= breaker.openDuration (%s)", openMax, openBase)
	}

	return breakerConfig{failureThreshold: threshold, openBase: openBase, openMax: openMax}, nil
}

// newModelRegistry builds the registry. It does no discovery: the caller runs
// warmFill, and maybeRefresh keeps it fresh.
func newModelRegistry(adapters map[string]providerAdapter, cfg *Config, log func(string, ...any)) (*modelRegistry, error) {
	breaker, err := validateBreakerConfig(cfg.Breaker)
	if err != nil {
		return nil, err
	}

	m := &modelRegistry{
		adapters:              adapters,
		states:                make(map[string]*providerState, len(adapters)),
		log:                   log,
		nowFn:                 time.Now,
		warmFillRetryDelay:    warmFillRetryDelay,
		warmFillRetryMaxDelay: warmFillRetryMaxDelay,
		warmFillRetryIdleStop: warmFillRetryIdleStop,
		singleDiscoveryRetry:  cfg.Breaker.SingleDiscoveryRetry,
		warmFillTimeout:       warmFillTimeout,
		warned:                make(map[string]bool),
		upstreamErrLogAt:      make(map[string]time.Time),
		discoveryDropLogAt:    make(map[string]time.Time),
		routerShadowClean:     make(map[string]int64),
		providerNames:         make([]string, 0, len(adapters)),
		modelsCache:           make(map[string]modelsCacheEntry),
	}
	for name := range adapters {
		m.providerNames = append(m.providerNames, name)
	}
	sort.Strings(m.providerNames)

	// Explicit ids only: discovery has not run yet.
	explicitModels := make(map[string]bool)
	for _, name := range m.providerNames {
		pc := cfg.Providers[name]
		if pc == nil {
			pc = &ProviderConfig{}
		}

		interval := defaultDiscoveryInterval
		if pc.DiscoveryInterval != "" {
			// parseErr avoids a govet shadow warning on err.
			d, parseErr := time.ParseDuration(pc.DiscoveryInterval)
			if parseErr != nil {
				return nil, fmt.Errorf("llmgateway: provider %q: invalid discoveryInterval %q: %w", name, pc.DiscoveryInterval, parseErr)
			}
			// With an interval <= 0 the throttle never applies, and every
			// request would start a new listModels.
			if d <= 0 {
				return nil, fmt.Errorf("llmgateway: provider %q: discoveryInterval must be positive, got %q", name, pc.DiscoveryInterval)
			}
			interval = d
		}

		explicit := make(map[string]bool, len(pc.Models))
		for _, id := range pc.Models {
			explicit[id] = true
			explicitModels[id] = true
		}
		for id := range pc.ModelBaseURLs {
			explicit[id] = true
			explicitModels[id] = true
		}

		m.states[name] = &providerState{
			name:             name,
			explicit:         explicit,
			discovered:       make(map[string]bool),
			discoveryEnabled: pc.Discovery,
			interval:         interval,
			breakerThreshold: breaker.failureThreshold,
			breakerOpenBase:  breaker.openBase,
			breakerOpenMax:   breaker.openMax,
		}
	}

	aliases, err := validateModelAliases(cfg.ModelAliases, m.providerNames, explicitModels, cfg.SmartRouters)
	if err != nil {
		return nil, err
	}
	m.aliases = aliases

	routers, err := validateSmartRouters(cfg.SmartRouters, m.providerNames, explicitModels, cfg.ModelAliases)
	if err != nil {
		return nil, err
	}
	if err = validateRouterFirstByte(routers, cfg); err != nil {
		return nil, err
	}
	if err = validateRouterDecisions(routers, cfg); err != nil {
		return nil, err
	}
	m.routers = routers
	m.requirePrefix = cfg.RequireModelPrefix

	modelMeta, err := validateModelMeta(cfg.ModelMeta)
	if err != nil {
		return nil, err
	}
	m.modelMeta = modelMeta
	if err := validateRouterModelMeta(m.routers, m.modelMeta); err != nil {
		return nil, err
	}

	return m, nil
}

// isValidModelID rejects an empty id and ASCII control characters.
func isValidModelID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// validateModelAliases validates cfg.ModelAliases and returns it, nil when
// empty. An alias must not equal an explicit model id. A collision with a
// discovered id is allowed: the alias wins at request time. Keys are checked in
// sorted order, so the reported error is deterministic.
func validateModelAliases(raw map[string]string, providerNames []string, explicitModels map[string]bool, routers map[string]*SmartRouterConfig) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}

	providerSet := make(map[string]bool, len(providerNames))
	for _, p := range providerNames {
		providerSet[p] = true
	}

	names := make([]string, 0, len(raw))
	for alias := range raw {
		names = append(names, alias)
	}
	sort.Strings(names)

	out := make(map[string]string, len(raw))
	for _, alias := range names {
		target := raw[alias]
		if !isValidModelID(alias) {
			return nil, fmt.Errorf("llmgateway: modelAliases: alias %q is invalid: must be non-empty with no control characters", alias)
		}
		if prefix, _, hasSlash := strings.Cut(alias, "/"); hasSlash && providerSet[prefix] {
			return nil, fmt.Errorf("llmgateway: modelAliases: alias %q is invalid: its prefix %q names a configured provider and would be shadowed by provider-prefix resolution", alias, prefix)
		}
		if explicitModels[alias] {
			return nil, fmt.Errorf("llmgateway: modelAliases: alias %q collides with an explicitly configured model id of the same name", alias)
		}
		if target == "" {
			return nil, fmt.Errorf("llmgateway: modelAliases: alias %q has an empty target", alias)
		}
		if _, targetIsAlias := raw[target]; targetIsAlias {
			return nil, fmt.Errorf("llmgateway: modelAliases: alias %q targets %q, which is itself an alias (alias chains are not allowed)", alias, target)
		}
		if _, targetIsRouter := routers[target]; targetIsRouter {
			return nil, fmt.Errorf("llmgateway: modelAliases: alias %q targets %q, which is a smart router (routers cannot be alias targets)", alias, target)
		}
		out[alias] = target
	}
	return out, nil
}

// now returns nowFn(), which tests override.
func (m *modelRegistry) now() time.Time {
	return m.nowFn()
}

// discoveryHealthy reports whether the discovery breaker of name is not open.
// Unknown providers and disabled discovery report true. A half-open provider
// stays routable.
//
// It reflects the discovery endpoint only. A provider can fail model listing
// and still serve requests, so failover must not refuse routing on this alone.
// Request health is separate (limiter.recordProviderAttempt). The state is per
// pod.
func (m *modelRegistry) discoveryHealthy(name string) bool {
	st, ok := m.states[name]
	if !ok {
		return true
	}
	return st.discoveryHealthy()
}

// finishRefresh records the outcome and bumps modelsGen to invalidate the
// /v1/models cache. It bumps also on failure, because metadata capture can
// change the output.
func (m *modelRegistry) finishRefresh(st *providerState, now time.Time, ids []string, err error) {
	if err == nil {
		var dropped int
		ids, dropped = boundDiscoveredIDs(ids, st.explicit)
		if dropped > 0 {
			m.logDiscoveryDrop(st.name, now, dropped)
		}
	}
	st.finishRefresh(now, ids, err)
	atomic.AddInt64(&m.modelsGen, 1)
	if err == nil {
		m.logUpstreamErrors(st.name, now)
	}
}

// boundDiscoveredIDs drops invalid ids and ids over maxDiscoveredModelIDBytes,
// then caps at maxDiscoveredModels. Explicit ids are always kept. The cap keeps
// the lexicographically first ids, independent of upstream order. A repeat
// counts once, else copies of an explicit id pass the cap. It returns the kept
// ids and the drop count.
func boundDiscoveredIDs(ids []string, explicit map[string]bool) ([]string, int) {
	var valid []string
	seen := map[string]bool{}
	repeats := 0
	for i := 0; i < len(ids); i++ {
		id := ids[i]
		if len(id) > maxDiscoveredModelIDBytes || !isValidModelID(id) {
			continue
		}
		if seen[id] {
			repeats++
			continue
		}
		seen[id] = true
		valid = append(valid, id)
	}
	if len(valid) <= maxDiscoveredModels {
		return valid, len(ids) - repeats - len(valid)
	}
	kept := make([]string, 0, maxDiscoveredModels)
	surplus := make([]string, 0, len(valid))
	for _, id := range valid {
		if explicit[id] {
			kept = append(kept, id)
		} else {
			surplus = append(surplus, id)
		}
	}
	sort.Strings(surplus)
	room := maxDiscoveredModels - len(kept)
	if room < 0 {
		room = 0
	}
	if len(surplus) > room {
		surplus = surplus[:room]
	}
	kept = append(kept, surplus...)
	return kept, len(ids) - repeats - len(kept)
}

// logDiscoveryDrop logs, at most once per upstreamErrLogEvery per provider, how many discovered ids were dropped. Never logs id text.
func (m *modelRegistry) logDiscoveryDrop(name string, now time.Time, dropped int) {
	m.warnedMu.Lock()
	due := now.Sub(m.discoveryDropLogAt[name]) >= upstreamErrLogEvery
	if due {
		m.discoveryDropLogAt[name] = now
	}
	m.warnedMu.Unlock()
	if due {
		m.log("%s", fmt.Sprintf("model registry: provider %q discovery dropped %d model ids (empty, control characters, over %d bytes, or past the %d id cap)",
			name, dropped, maxDiscoveredModelIDBytes, maxDiscoveredModels))
	}
}

// logUpstreamErrors logs name's tolerated modelBaseUrls failures, at most once per upstreamErrLogEvery per provider.
func (m *modelRegistry) logUpstreamErrors(name string, now time.Time) {
	adapter := m.adapters[name]
	if adapter == nil {
		return
	}
	rep, ok := adapter.(upstreamErrorReporter)
	if !ok {
		return
	}
	errs := rep.upstreamErrors()
	if len(errs) == 0 {
		return
	}
	m.warnedMu.Lock()
	due := now.Sub(m.upstreamErrLogAt[name]) >= upstreamErrLogEvery
	if due {
		m.upstreamErrLogAt[name] = now
	}
	m.warnedMu.Unlock()
	if !due {
		return
	}
	base := adapter.base()
	for _, f := range errs {
		m.log("%s", fmt.Sprintf("model registry: discovery of provider %q upstream %s failed: %v",
			name, sanitizeBaseURL(f.Upstream), sanitizeProviderErr(sanitizeProviderErr(f.Err, f.Upstream), base)))
	}
}

// warmFillFailure is a provider to retry. at is the finishRefresh time of the
// failed attempt; a later refresh supersedes the retry.
type warmFillFailure struct {
	at   time.Time
	name string
}

// warmFill runs the first discovery of each provider, bounded by
// warmFillTimeout. An error is logged, not fatal. Each provider left with no
// discovered model gets background retries, unless ctx was canceled (shutdown):
// the retries have no shutdown signal.
func (m *modelRegistry) warmFill(ctx context.Context) {
	atomic.StoreInt64(&m.lastUse, m.now().UnixNano())
	var failed []warmFillFailure
	for _, name := range m.providerNames {
		st := m.states[name]
		if !st.discoveryEnabled {
			continue
		}
		fctx, cancel := context.WithTimeout(ctx, m.warmFillTimeout)
		ids, err := m.adapters[name].listModels(fctx)
		cancel()
		now := m.now()
		m.finishRefresh(st, now, ids, err)
		if err != nil {
			// Sanitize the error: it quotes the dialed URL, which can embed a
			// credential.
			m.log("%s", fmt.Sprintf("model registry: initial discovery for provider %q failed: %v",
				name, sanitizeProviderErr(err.Error(), m.adapters[name].base())))
		}
		// A canceled parent ctx means shutdown: no retry.
		// A single retry covers an error only, not an empty list.
		if !errors.Is(err, context.Canceled) && !st.hasDiscovered() && (err != nil || !m.singleDiscoveryRetry) {
			failed = append(failed, warmFillFailure{name: name, at: now})
		}
		// A new context: listModels can have used up fctx.
		mctx, mcancel := context.WithTimeout(ctx, m.warmFillTimeout)
		m.captureModelMetadata(mctx, name, m.adapters[name], st)
		mcancel()
	}
	if len(failed) > 0 {
		m.scheduleWarmFillRetry(failed)
	}
}

// modelMetadataFetcher is an optional adapter capability: per-model discovery
// metadata. Only openai-type adapters implement it.
//
// Yaegi: the comma-ok assertion is safe because both the adapter type and this
// interface are interpreted. Asserting a compiled value to an interpreted
// interface silently returns false.
type modelMetadataFetcher interface {
	// fetchModelMetadata returns context lengths by upstream model id; nil, nil
	// when there is nothing to report.
	fetchModelMetadata(ctx context.Context) (map[string]int, error)
}

// modelVisionReporter is an optional capability of a modelMetadataFetcher:
// the vision flags its latest fetchModelMetadata call captured.
type modelVisionReporter interface {
	discoveredVision() map[string]bool
}

// captureModelMetadata records the metadata of adapter on st, if it can fetch
// any. A failure is logged only and never fails discovery. It has its own
// recover: else a panic reaches the recover of refreshProvider, which would
// discard a good model list.
func (m *modelRegistry) captureModelMetadata(ctx context.Context, name string, adapter providerAdapter, st *providerState) {
	defer func() {
		if rec := recover(); rec != nil {
			m.log("%s", fmt.Sprintf("model registry: metadata capture for provider %q panicked: %v", name, rec))
		}
	}()

	mf, ok := adapter.(modelMetadataFetcher)
	if !ok {
		return
	}
	meta, err := mf.fetchModelMetadata(ctx)
	if err != nil {
		// Sanitized, as in warmFill.
		m.log("%s", fmt.Sprintf("model registry: metadata capture for provider %q failed: %v",
			name, sanitizeProviderErr(err.Error(), adapter.base())))
		return
	}
	if meta == nil {
		return
	}
	st.setDiscoveredContext(meta)
	if vr, ok := adapter.(modelVisionReporter); ok {
		st.setDiscoveredVision(vr.discoveredVision())
	}
}

// infof calls info, or log when info is nil, with one variadic argument
// (Yaegi).
func (m *modelRegistry) infof(msg string) {
	if m.info != nil {
		m.info("%s", msg)
		return
	}
	m.log("%s", msg)
}

// scheduleWarmFillRetry starts a retry chain for each failed provider: list
// again with a doubling, capped delay until it has a model. It ignores the
// interval and breaker gates, which would stretch the delay to hours. The
// plugin has no shutdown hook, so an idle gateway parks its chains.
//
// Call scheduleOneWarmFillRetry, not a closure over the range variable: Yaegi
// binds that closure to the last element for every timer.
func (m *modelRegistry) scheduleWarmFillRetry(failed []warmFillFailure) {
	for _, f := range failed {
		m.scheduleOneWarmFillRetry(f.name, f.at, 0)
	}
}

// scheduleOneWarmFillRetry arms name's next retry. The arguments are function
// parameters, so the closure captures fresh bindings under Yaegi too.
func (m *modelRegistry) scheduleOneWarmFillRetry(name string, at time.Time, attempt int) {
	time.AfterFunc(m.retryDelay(attempt), func() {
		m.warmFillRetryTurn(name, at, attempt)
	})
}

// retryDelay doubles warmFillRetryDelay for each attempt, up to warmFillRetryMaxDelay.
func (m *modelRegistry) retryDelay(attempt int) time.Duration {
	d := m.warmFillRetryDelay
	for i := 0; i < attempt && d < m.warmFillRetryMaxDelay; i++ {
		d *= 2
	}
	if d > m.warmFillRetryMaxDelay {
		return m.warmFillRetryMaxDelay
	}
	return d
}

// warmFillRetryTurn runs one timer of a chain and arms the next one, also after a refused attempt.
func (m *modelRegistry) warmFillRetryTurn(name string, at time.Time, attempt int) {
	st := m.states[name]
	if st.hasDiscovered() {
		return
	}
	if m.now().UnixNano()-atomic.LoadInt64(&m.lastUse) > int64(m.warmFillRetryIdleStop) {
		st.parkRetry()
		return
	}
	m.retryWarmFill(name, st, m.adapters[name], at)
	if !st.hasDiscovered() && !m.singleDiscoveryRetry {
		m.scheduleOneWarmFillRetry(name, m.now(), attempt+1)
	}
}

// retryWarmFill runs one retry attempt, budgeted by warmFillTimeout. Only the
// failure of the first attempt reaches finishRefresh. The recover is needed: a
// panic on a timer goroutine would crash Traefik.
func (m *modelRegistry) retryWarmFill(name string, st *providerState, adapter providerAdapter, sinceWarmFill time.Time) {
	// tryBeginWarmFillRetry refuses when a refresh runs or has completed since
	// the arm time. Then nothing was attempted, so return before finishRefresh
	// is deferred.
	if !st.tryBeginWarmFillRetry(sinceWarmFill) {
		return
	}

	first := st.firstRetry()
	var ids []string
	var err error
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("panic: %v", rec)
		}
		if err == nil || first {
			m.finishRefresh(st, m.now(), ids, err)
		} else {
			st.noteRetryFailure(err)
		}
		if err != nil {
			// Sanitized, as in warmFill.
			m.log("%s", fmt.Sprintf("model registry: warm-fill retry for provider %q failed: %v",
				name, sanitizeProviderErr(err.Error(), adapter.base())))
			return
		}
		if len(ids) > 0 {
			m.infof(fmt.Sprintf("model registry: initial discovery for provider %q recovered after retry", name))
		}
	}()

	// Deferred cancel: a recovered panic would skip an inline call.
	fctx, cancel := context.WithTimeout(context.Background(), m.warmFillTimeout)
	defer cancel()
	ids, err = adapter.listModels(fctx)
	if err != nil {
		return
	}

	// A new context, as in warmFill.
	mctx, mcancel := context.WithTimeout(context.Background(), m.warmFillTimeout)
	defer mcancel()
	m.captureModelMetadata(mctx, name, adapter, st)
}

// maybeRefresh runs on each request. It starts one background refresh per
// provider that is due. The refresh does not use ctx, which is canceled when
// ServeHTTP returns. A done ctx starts nothing.
func (m *modelRegistry) maybeRefresh(ctx context.Context) {
	if err := ctx.Err(); err != nil {
		return
	}
	now := m.now()
	atomic.StoreInt64(&m.lastUse, now.UnixNano())
	for _, name := range m.providerNames {
		st := m.states[name]
		if !st.discoveryEnabled {
			continue
		}
		if st.resumeRetry() {
			m.scheduleOneWarmFillRetry(name, now, 1)
		}
		if !st.tryBeginRefresh(now) {
			continue
		}
		adapter := m.adapters[name]
		go m.refreshProvider(name, st, adapter) // #nosec G118 -- refreshProvider intentionally uses its own context.Background()-derived timeout, not r.Context(), per this function's doc comment above — the request context is canceled once ServeHTTP returns and would abort the background fetch moments after it starts
	}
}

// refreshProvider runs one background discovery for a provider marked inFlight.
// Parameters, not loop variables, carry the values.
//
// The goroutine is a deliberate exception to the no-background-goroutine rule:
// it ends by itself, at most one per provider, within 30s, so a config reload
// leaks it only briefly. The recover is needed: a panic here would crash
// Traefik. finishRefresh runs also then, to release inFlight.
func (m *modelRegistry) refreshProvider(name string, st *providerState, adapter providerAdapter) {
	var ids []string
	var err error
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("panic: %v", rec)
		}
		m.finishRefresh(st, m.now(), ids, err)
		if err != nil {
			// Sanitized: this line repeats each interval, and the URL can embed
			// a credential.
			m.log("%s", fmt.Sprintf("model registry: discovery refresh for provider %q failed: %v",
				name, sanitizeProviderErr(err.Error(), adapter.base())))
		}
	}()

	// Deferred cancel: a recovered panic would skip an inline call.
	fctx, cancel := context.WithTimeout(context.Background(), backgroundRefreshTimeout)
	defer cancel()
	ids, err = adapter.listModels(fctx)

	// A new context, as in warmFill.
	mctx, mcancel := context.WithTimeout(context.Background(), backgroundRefreshTimeout)
	defer mcancel()
	m.captureModelMetadata(mctx, name, adapter, st)
}

// splitConfiguredProvider splits "prefix/rest" only when prefix is a configured
// provider. Else the whole id is a bare model id, which may contain a slash.
func (m *modelRegistry) splitConfiguredProvider(id string) (providerName, rest string, ok bool) {
	for i := 0; i < len(id); i++ {
		if id[i] != '/' {
			continue
		}
		prefix, tail := id[:i], id[i+1:]
		if _, known := m.adapters[prefix]; known {
			return prefix, tail, true
		}
		return "", "", false
	}
	return "", "", false
}

// bareEntryWinner picks the owner of bare id among owners (sorted,
// provider-allowed for grp). bareWinner and listFor share it, so they agree.
//
// One grant: owners[0]; the caller checks the model. Several grants: the first
// owner for which one grant covers both provider and id or an extraID, else
// false.
func bareEntryWinner(owners []string, grp *group, id string, extraIDs ...string) (string, bool) {
	if len(owners) == 0 {
		return "", false
	}
	if grp.grantCount() <= 1 {
		return owners[0], true
	}
	ids := append([]string{id}, extraIDs...)
	for _, name := range owners {
		if grp.allowsProviderModel(name, ids...) {
			return name, true
		}
	}
	return "", false
}

// bareWinner returns the owning provider of bare id: the first, by name order,
// that grp may use. For several grants, one grant must cover provider and model
// (extraIDs are further candidates).
//
// If grp may use no owner, it still returns a provider with ok true, so the
// caller reports errModelDenied, not errModelUnknown.
func (m *modelRegistry) bareWinner(id string, grp *group, extraIDs ...string) (string, bool) {
	var owners, visible []string
	for _, name := range m.providerNames {
		if !m.states[name].hasModel(id) {
			continue
		}
		owners = append(owners, name)
		if grp.allowsProvider(name) {
			visible = append(visible, name)
		}
	}
	if len(owners) == 0 {
		return "", false
	}
	if len(visible) == 0 {
		return owners[0], true
	}
	if winner, ok := bareEntryWinner(visible, grp, id, extraIDs...); ok {
		return winner, true
	}
	return visible[0], true
}

// providerHasModel reports whether provider's explicit or discovered model
// set contains id.
func (m *modelRegistry) providerHasModel(provider, id string) bool {
	st, ok := m.states[provider]
	return ok && st.hasModel(id)
}

// resolve maps a model id to (adapter, upstream id, canonical
// "provider/model").
//
// An exact alias wins first. Else "provider/model" with a configured provider
// goes to that provider. Else the id is bare and bareWinner picks the provider.
// grp.allowsProviderModel must allow the result, else errModelDenied.
func (m *modelRegistry) resolve(id string, grp *group) (providerAdapter, string, string, error) {
	if target, isAlias := m.aliases[id]; isAlias {
		// Check the warned set first: bareWinner scans all providers. Its ok
		// result does not depend on grp, so it is a collision test here.
		if !m.aliasShadowWarned(id) {
			if _, discoveredCollision := m.bareWinner(id, grp); discoveredCollision {
				m.warnAliasShadowsDiscoveredOnce(id)
			}
		}
		return m.resolveAliasTarget(id, target, grp)
	}
	if providerName, rest, ok := m.splitConfiguredProvider(id); ok {
		return m.resolveAgainst(providerName, rest, id, "", grp, errModelUnknown)
	}
	if m.requirePrefix {
		return nil, "", "", errModelUnknown
	}
	providerName, ok := m.bareWinner(id, grp)
	if !ok {
		return nil, "", "", errModelUnknown
	}
	return m.resolveAgainst(providerName, id, id, "", grp, errModelUnknown)
}

// aliasTargetError means an alias target does not resolve; the 404 names both.
// Callers must use a type assertion, not errors.As, which panics under Yaegi
// for interpreted error types.
type aliasTargetError struct {
	alias, target string
}

// Error names both the alias and its unresolved target, per spec §5.
func (e *aliasTargetError) Error() string {
	return fmt.Sprintf("llmgateway: alias %q targets %q, which is not a known model", e.alias, e.target)
}

// resolveAliasTarget resolves the target of alias like any id. The group may be
// granted by the alias name or by the target. An unknown target returns
// *aliasTargetError.
func (m *modelRegistry) resolveAliasTarget(alias, target string, grp *group) (providerAdapter, string, string, error) {
	notFound := &aliasTargetError{alias: alias, target: target}
	if providerName, rest, ok := m.splitConfiguredProvider(target); ok {
		return m.resolveAgainst(providerName, rest, target, alias, grp, notFound)
	}
	// Pass alias: a grant can cover the owner through the alias name only.
	providerName, ok := m.bareWinner(target, grp, alias)
	if !ok {
		return nil, "", "", notFound
	}
	return m.resolveAgainst(providerName, target, target, alias, grp, notFound)
}

// aliasShadowWarnKey is the m.warned key; the prefix avoids collision with
// plain id keys.
func aliasShadowWarnKey(alias string) string {
	return "alias-shadow:" + alias
}

// aliasShadowWarned reports whether the warning was logged.
func (m *modelRegistry) aliasShadowWarned(alias string) bool {
	m.warnedMu.Lock()
	defer m.warnedMu.Unlock()
	return m.warned[aliasShadowWarnKey(alias)]
}

// warnAliasShadowsDiscoveredOnce logs once that alias also names a discovered
// model. The alias wins.
func (m *modelRegistry) warnAliasShadowsDiscoveredOnce(alias string) {
	m.warnedMu.Lock()
	defer m.warnedMu.Unlock()
	key := aliasShadowWarnKey(alias)
	if m.warned[key] {
		return
	}
	m.warned[key] = true
	m.log("%s", fmt.Sprintf("model registry: alias %q also names a discovered model; the alias takes precedence", alias))
}

// noteRouterShadow warns once when a router name also names a discovered
// model; the router always wins.
func (m *modelRegistry) noteRouterShadow(name string, grp *group) {
	key := "router-shadow:" + name
	gen := atomic.LoadInt64(&m.modelsGen) + 1
	m.warnedMu.Lock()
	skip := m.warned[key] || m.routerShadowClean[name] == gen
	m.warnedMu.Unlock()
	if skip {
		return
	}
	if _, collides := m.bareWinner(name, grp); !collides {
		// gen was read before the scan, so a refresh racing it only forces a rescan.
		m.warnedMu.Lock()
		m.routerShadowClean[name] = gen
		m.warnedMu.Unlock()
		return
	}
	m.warnRouterOnce(key, fmt.Sprintf("model registry: smart router %q also names a discovered model; the router takes precedence", name))
}

// warnRouterTargetOnce warns once per router target that does not resolve.
func (m *modelRegistry) warnRouterTargetOnce(router, target string) {
	m.warnRouterOnce("router-target:"+router+":"+target, fmt.Sprintf("model registry: smart router %q target %q does not resolve to a known model; skipping it", router, target))
}

func (m *modelRegistry) warnRouterOnce(key, msg string) {
	m.warnedMu.Lock()
	defer m.warnedMu.Unlock()
	if m.warned[key] {
		return
	}
	m.warned[key] = true
	m.log("%s", msg)
}

// routerEntriesFor lists every router grp may use: the router name must be
// allowed and at least one target must resolve for grp.
func (m *modelRegistry) routerEntriesFor(grp *group) map[string]map[string]any {
	if len(m.routers) == 0 {
		return nil
	}
	entries := make(map[string]map[string]any, len(m.routers))
	for name, rt := range m.routers {
		if !grp.allowsModelName(name) {
			continue
		}
		if m.routerHasAllowedTarget(rt, grp) {
			entries[name] = modelObject(name, routerOwnedBy, m.routerMeta(name, rt))
		}
	}
	return entries
}

// routerMeta advertises the largest known target context window when
// context escalation is on (the plan routes around smaller targets), else the
// smallest so no tier can be handed an oversized prompt. A modelMeta entry
// keyed by the router name overrides it.
func (m *modelRegistry) routerMeta(name string, rt *smartRouter) resolvedModelMeta {
	var smallest, largest int
	known := false
	for _, tier := range rt.tiers {
		for _, target := range tier.models {
			meta := m.routerTargetMeta(target)
			if !meta.ContextKnown {
				continue
			}
			if !known || meta.ContextTokens < smallest {
				smallest = meta.ContextTokens
			}
			if !known || meta.ContextTokens > largest {
				largest = meta.ContextTokens
			}
			known = true
		}
	}
	out := resolvedModelMeta{ContextKnown: known, ContextTokens: smallest}
	if rt.contextEscalation {
		out.ContextTokens = largest
	}
	if override, ok := m.modelMeta[name]; ok && override != nil && override.ContextTokens > 0 {
		if known && override.ContextTokens > largest {
			m.warnRouterOnce("router-override:"+name, fmt.Sprintf("model registry: smart router %q modelMeta contextTokens %d exceeds the largest known target window %d", name, override.ContextTokens, largest))
		}
		out.ContextTokens, out.ContextKnown = override.ContextTokens, true
	}
	return out
}

// routerTargetMeta resolves a target without group restriction: the
// advertised window must not change with the caller's grants.
func (m *modelRegistry) routerTargetMeta(target string) resolvedModelMeta {
	if _, isAlias := m.aliases[target]; isAlias {
		return m.resolveMetaForAliasName(target)
	}
	_, _, canonical, err := m.resolve(target, &group{})
	if err != nil {
		return resolvedModelMeta{}
	}
	providerName, bareModel, _ := strings.Cut(canonical, "/")
	return m.resolveMetaFor(providerName, bareModel)
}

func (m *modelRegistry) routerHasAllowedTarget(rt *smartRouter, grp *group) bool {
	for _, tier := range rt.tiers {
		for _, target := range tier.models {
			if _, _, _, err := m.resolve(target, grp); err == nil {
				return true
			}
		}
	}
	return false
}

// resolveAgainst checks that providerName knows upstreamModel, then authorizes,
// in that order, so a forbidden model reports errModelDenied.
//
// Globs are matched exactly, with no prefix stripping: requestedID and
// upstreamModel are both candidates, so "gpt-*" reaches "openai/gpt-x". For a
// bare request both are the same string, so no suffix is invented for a bare id
// with a slash. extraModelName is the alias id, or "".
//
// notFoundErr is returned unmodified: tests compare errModelUnknown with ==.
func (m *modelRegistry) resolveAgainst(providerName, upstreamModel, requestedID, extraModelName string, grp *group, notFoundErr error) (providerAdapter, string, string, error) {
	if !m.states[providerName].hasModel(upstreamModel) {
		return nil, "", "", notFoundErr
	}
	// One grant must cover both provider and model: no cross-grant access.
	ids := []string{requestedID, upstreamModel}
	if extraModelName != "" {
		ids = append(ids, extraModelName)
	}
	if !grp.allowsProviderModel(providerName, ids...) {
		return nil, "", "", errModelDenied
	}
	// Yaegi: assign canonical first. An inline concatenation in a multi-value
	// return panics ("reflect.Set ... interp.valueInterface is not
	// assignable").
	canonical := providerName + "/" + upstreamModel
	return m.adapters[providerName], upstreamModel, canonical, nil
}

// warnCollisionOnce logs once that provs all provide id. It reports the global
// sorted-first winner, not the view of a group: the collision is a fact of the
// configuration.
func (m *modelRegistry) warnCollisionOnce(id, winner string, provs []string) {
	m.warnedMu.Lock()
	defer m.warnedMu.Unlock()
	if m.warned[id] {
		return
	}
	m.warned[id] = true
	m.warnf(fmt.Sprintf("model registry: model id %q is provided by multiple providers %v; %q is the global bare-id winner (a caller's group may instead be routed to whichever of these providers it is authorized to use)", id, provs, winner))
}

// warnf takes a formatted string, so each call has one variadic argument
// (Yaegi).
func (m *modelRegistry) warnf(msg string) {
	if m.warn != nil {
		m.warn("%s", msg)
		return
	}
	m.log("%s", msg)
}

// modelsJSON returns the encoded /v1/models body of grp, cached until modelsGen
// changes. An uncached build is costly for a large catalogue.
//
// The key is grp.modelsCacheKey(), not the pointer: effectiveGroup allocates a
// new *group on each call, so a pointer key grows the cache on each users-file
// reload.
func (m *modelRegistry) modelsJSON(grp *group) []byte {
	gen := atomic.LoadInt64(&m.modelsGen)
	key := grp.modelsCacheKey()

	m.modelsCacheMu.Lock()
	if entry, ok := m.modelsCache[key]; ok && entry.gen == gen {
		m.modelsCacheMu.Unlock()
		return entry.body
	}
	m.modelsCacheMu.Unlock()

	body, err := json.Marshal(map[string]any{
		"object": "list",
		"data":   m.listFor(grp),
	})
	if err != nil {
		// Marshal cannot fail on these values; do not cache a failure.
		m.log("%s", fmt.Sprintf("model registry: encoding /v1/models response for group %q failed: %v", grp.name, err))
		return nil
	}
	// Keep the trailing newline that json.Encoder would write.
	body = append(body, '\n')

	m.modelsCacheMu.Lock()
	m.modelsCache[key] = modelsCacheEntry{gen: gen, body: body}
	m.modelsCacheMu.Unlock()
	return body
}

// listFor returns the model objects that grp may see, sorted by id. A bare id
// is listed once, under the winner among visible owners. With two or more
// visible owners, each also gets a "provider/id" entry. Each entry must pass
// grp.allowsProviderModel.
func (m *modelRegistry) listFor(grp *group) []map[string]any {
	owners := make(map[string][]string)
	for _, name := range m.providerNames {
		for _, id := range m.states[name].knownIDs() {
			owners[id] = append(owners[id], name) // m.providerNames is sorted, so owners[id] accumulates in sorted order
		}
	}

	out := make([]map[string]any, 0, len(owners))
	// Resolve aliases first: the loop needs to know which bare ids they shadow.
	// An alias that does not resolve or is not allowed shadows nothing.
	aliasEntries := m.aliasEntriesFor(grp)
	routerEntries := m.routerEntriesFor(grp)
	visible := make([]string, 0, 4) // reused per id; provs is at most len(m.providerNames) long
	for id, provs := range owners {
		// The collision warning uses all owners, not the view of grp.
		if len(provs) >= 2 {
			m.warnCollisionOnce(id, provs[0], provs)
		}

		visible = visible[:0]
		for _, p := range provs {
			if grp.allowsProvider(p) {
				visible = append(visible, p) // provs is sorted, so visible stays sorted too
			}
		}
		if len(visible) == 0 {
			continue // grp cannot reach any provider serving id at all
		}

		// A usable alias shadows the bare entry of a discovered model, as in
		// resolve. The "provider/id" entry stays.
		_, shadowed := aliasEntries[id]
		// resolve routes every request naming a router to it, listed for this caller or not.
		if _, routed := m.routers[id]; routed {
			shadowed = true
		}

		// An id of the form "configuredProvider/rest" is never listed bare:
		// resolve would route it to that provider, not to its owner.
		_, _, ambiguousBareID := m.splitConfiguredProvider(id)

		groupWinner, gwOK := bareEntryWinner(visible, grp, id)
		// Check against groupWinner only: a grant for another provider must not
		// authorize this entry. The single-grant path needs this check.
		if gwOK && grp.allowsProviderModel(groupWinner, id) && !shadowed && !ambiguousBareID && !m.requirePrefix {
			out = append(out, modelObject(id, groupWinner, m.resolveMetaFor(groupWinner, id)))
		}
		if len(visible) < 2 && !shadowed && !ambiguousBareID && !m.requirePrefix {
			continue // only one provider serving id is visible to grp: no disambiguating prefix to add
		}
		for _, p := range visible {
			pid := p + "/" + id
			// Check the prefixed and the bare form, as resolveAgainst does.
			if grp.allowsProviderModel(p, pid, id) {
				out = append(out, modelObject(pid, p, m.resolveMetaFor(p, id)))
			}
		}
	}

	// Aliases come last. They cannot duplicate an entry above.
	for _, entry := range aliasEntries {
		out = append(out, entry)
	}
	for _, entry := range routerEntries {
		out = append(out, entry)
	}

	sort.Slice(out, func(i, j int) bool {
		return out[i]["id"].(string) < out[j]["id"].(string) //nolint:forcetypeassert // modelObject always sets id to a string
	})
	return out
}

// aliasEntriesFor returns the listing entry of each alias that resolves now and
// that grp may use, by alias id. It uses resolveAliasTarget, so the listing
// never promises access that resolve denies. owned_by is the text before the
// first "/" of the canonical id.
func (m *modelRegistry) aliasEntriesFor(grp *group) map[string]map[string]any {
	if len(m.aliases) == 0 {
		return nil // the v0.1 no-aliases case allocates nothing
	}
	entries := make(map[string]map[string]any, len(m.aliases))
	for alias, target := range m.aliases {
		_, _, canonical, err := m.resolveAliasTarget(alias, target, grp)
		if err != nil {
			continue
		}
		providerName, bareTarget, _ := strings.Cut(canonical, "/")
		entries[alias] = modelObject(alias, providerName, m.resolveMetaForAlias(alias, providerName, bareTarget))
	}
	return entries
}

// modelObject builds one OpenAI-style model entry. Unknown context and pricing
// are omitted, never zero; a known free model shows zero pricing. The context
// window appears under four key dialects, because OpenAI defines no field and
// clients guess a default otherwise.
func modelObject(id, ownedBy string, meta resolvedModelMeta) map[string]any {
	obj := map[string]any{"id": id, "object": "model", "owned_by": ownedBy}
	if meta.ContextKnown {
		obj["context_window"] = meta.ContextTokens
		obj["context_length"] = meta.ContextTokens
		obj["max_model_len"] = meta.ContextTokens
		obj["max_context_length"] = meta.ContextTokens
	}
	if meta.CostKnown {
		obj["pricing"] = map[string]any{
			"input_per_mtok_usd":  microUSDPerMTokToUSD(meta.InputCostPerMTokMicroUSD),
			"output_per_mtok_usd": microUSDPerMTokToUSD(meta.OutputCostPerMTokMicroUSD),
		}
	}
	if meta.Vision != nil {
		// Two dialects: architecture for OpenRouter-style clients and a
		// downstream gateway, info for Open WebUI, which spreads the entry
		// into its own model record.
		modalities := []string{"text"}
		if *meta.Vision {
			modalities = append(modalities, imageModality)
		}
		obj["architecture"] = map[string]any{"input_modalities": modalities}
		obj["info"] = map[string]any{"meta": map[string]any{"capabilities": map[string]any{"vision": *meta.Vision}}}
	}
	return obj
}

// resolveMetaFor resolves the metadata of (provider, bareModel) from the config
// override and discovery.
func (m *modelRegistry) resolveMetaFor(provider, bareModel string) resolvedModelMeta {
	var ctxVal int
	var ctxKnown bool
	st, ok := m.states[provider]
	if ok {
		ctxVal, ctxKnown = st.contextFor(bareModel)
	}
	out := resolveModelMeta(provider, bareModel, m.modelMeta, ctxVal, ctxKnown)
	if out.Vision == nil && ok {
		out.Vision = st.visionFor(bareModel)
	}
	return out
}

// resolveMetaForAliasName resolves alias metadata for the admin view, without
// group restriction. It returns unknown when the alias or its target does not
// resolve.
func (m *modelRegistry) resolveMetaForAliasName(alias string) resolvedModelMeta {
	target, ok := m.aliases[alias]
	if !ok {
		return resolvedModelMeta{}
	}
	_, _, canonical, err := m.resolveAliasTarget(alias, target, &group{})
	if err != nil {
		return resolvedModelMeta{}
	}
	providerName, bareTarget, _ := strings.Cut(canonical, "/")
	return m.resolveMetaForAlias(alias, providerName, bareTarget)
}

// candidateMeta resolves a router candidate's metadata as /v1/models shows
// the target: through the alias when target is one.
func (m *modelRegistry) candidateMeta(target, providerName, model string) resolvedModelMeta {
	if _, isAlias := m.aliases[target]; isAlias {
		return m.resolveMetaForAlias(target, providerName, model)
	}
	return m.resolveMetaFor(providerName, model)
}

// resolveMetaForAlias resolves alias metadata: that of the target, unless the
// alias has its own modelMeta entry.
func (m *modelRegistry) resolveMetaForAlias(alias, targetProvider, targetModel string) resolvedModelMeta {
	var ctxVal int
	var ctxKnown bool
	st, ok := m.states[targetProvider]
	if ok {
		ctxVal, ctxKnown = st.contextFor(targetModel)
	}
	out := resolveAliasModelMeta(alias, targetProvider, targetModel, m.modelMeta, ctxVal, ctxKnown)
	if out.Vision == nil && ok {
		out.Vision = st.visionFor(targetModel)
	}
	return out
}

// providerSnapshot is the dashboard view of one provider. baseURL and model ids
// are not secrets. Pointer fields come first (fieldalignment).
type providerSnapshot struct {
	lastRefresh time.Time
	// openUntil: see providerState.snapshot.
	openUntil time.Time
	name      string
	typeName  string
	baseURL   string
	lastErr   string
	models    []string
	// upstreamErrs lists modelBaseUrls upstreams that failed the latest discovery without failing the provider.
	upstreamErrs []upstreamFailure
	modelCount   int
	// health is the discovery breaker state.
	health breakerState
	// discoveryEnabled is read without the lock: it is set at construction
	// only. It separates "discovery off" from "not refreshed yet".
	discoveryEnabled bool
}

// aliasSnapshotEntry is one configured alias pair, as written.
type aliasSnapshotEntry struct {
	Alias  string
	Target string
}

// aliasSnapshot returns all alias pairs, sorted by alias.
func (m *modelRegistry) aliasSnapshot() []aliasSnapshotEntry {
	names := make([]string, 0, len(m.aliases))
	for alias := range m.aliases {
		names = append(names, alias)
	}
	sort.Strings(names)

	out := make([]aliasSnapshotEntry, len(names))
	for i, alias := range names {
		out[i] = aliasSnapshotEntry{Alias: alias, Target: m.aliases[alias]}
	}
	return out
}

// aliasTargetCanonical returns the canonical id of a target, ignoring group
// authorization. ok is false when no provider knows it.
func (m *modelRegistry) aliasTargetCanonical(target string) (string, bool) {
	providerName, model, prefixed := m.splitConfiguredProvider(target)
	if !prefixed {
		model = target
		for _, name := range m.providerNames {
			if m.states[name].hasModel(model) {
				providerName = name
				break
			}
		}
	}
	if providerName == "" || !m.states[providerName].hasModel(model) {
		return "", false
	}
	canonical := providerModelScopeID(providerName, model)
	return canonical, true
}

// snapshot returns the view of every provider, sorted by name.
func (m *modelRegistry) snapshot() []providerSnapshot {
	out := make([]providerSnapshot, 0, len(m.providerNames))
	for _, name := range m.providerNames {
		adapter := m.adapters[name]
		// Fresh locals each iteration avoid Yaegi multi-assign problems.
		models, lastRefresh, lastErr, health, openUntil := m.states[name].snapshot()
		out = append(out, providerSnapshot{
			name:             adapter.name(),
			typeName:         adapter.typeName(),
			baseURL:          adapter.base(),
			models:           models,
			modelCount:       len(models),
			lastRefresh:      lastRefresh,
			lastErr:          lastErr,
			discoveryEnabled: m.states[name].discoveryEnabled,
			health:           health,
			openUntil:        openUntil,
			upstreamErrs:     upstreamErrorsOf(adapter),
		})
	}
	return out
}

func upstreamErrorsOf(adapter providerAdapter) []upstreamFailure {
	if rep, ok := adapter.(upstreamErrorReporter); ok {
		return rep.upstreamErrors()
	}
	return nil
}
