package traefikllmgateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// This file tracks the health of MCP servers and A2A agents ("targets"), per
// replica in memory. Feeds: passive recording of real traffic, always on, and
// an active probe sweep that Config.TargetHealth.Enabled turns on. GET
// /admin/api/targets and llmgateway_target_healthy read it either way. It is
// observe-only: routing never skips an unhealthy target.

// targetHealthState is the health of one target.
type targetHealthState string

const (
	// targetHealthUnknown: never observed, or never succeeded and still below
	// failureThreshold. targetHealthSnapshot.observed tells the two apart.
	targetHealthUnknown targetHealthState = "unknown"
	// targetHealthHealthy: succeeded at least once and below failureThreshold
	// consecutive failures, also when the latest observation failed.
	targetHealthHealthy targetHealthState = "healthy"
	// targetHealthUnhealthy: at least failureThreshold consecutive failures,
	// with or without any success.
	targetHealthUnhealthy targetHealthState = "unhealthy"
)

// Which mechanism made the last observation.
const (
	targetHealthSourceProbe   = "probe"
	targetHealthSourceTraffic = "traffic"
)

// targetHealthMaxErrorRunes bounds lastError, because targets choose their own
// error text.
const targetHealthMaxErrorRunes = 200

// targetHealthKey is the routing kind (targetKindMCP or targetKindAgent, not
// scopeKindAgent) and the configured name.
type targetHealthKey struct {
	kind string
	name string
}

// targetHealthEntry is one target's state, guarded by the tracker's mu.
type targetHealthEntry struct {
	lastCheck           time.Time
	lastError           string
	source              string
	latency             time.Duration
	consecutiveFailures int
	// everOK is set by the first success and never cleared.
	everOK bool
}

// targetHealthTracker is the per-replica health of all targets. It never gates
// routing. Methods accept a nil receiver (tests that bypass newGateway).
type targetHealthTracker struct {
	entries map[targetHealthKey]*targetHealthEntry
	nowFn   func() time.Time
	// failureThreshold is validated once at construction.
	failureThreshold int
	mu               sync.Mutex
}

// newTargetHealthTracker returns an empty tracker.
func newTargetHealthTracker(threshold int) *targetHealthTracker {
	return &targetHealthTracker{entries: make(map[targetHealthKey]*targetHealthEntry), nowFn: time.Now, failureThreshold: threshold}
}

// record adds one observation. A failure needs a non-nil err. rawURL is the
// dialed URL: its credentials are scrubbed from the error (sanitizeTargetErr)
// before truncation, because a cut URL would not match the scrub.
func (t *targetHealthTracker) record(kind, name, rawURL string, ok bool, err error, latency time.Duration, source string) {
	if t == nil || name == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	key := targetHealthKey{kind: kind, name: name}
	e, exists := t.entries[key]
	if !exists {
		e = &targetHealthEntry{}
		t.entries[key] = e
	}
	e.lastCheck = t.nowFn()
	e.latency = latency
	e.source = source
	if ok {
		e.everOK = true
		e.consecutiveFailures = 0
		e.lastError = ""
		return
	}
	e.consecutiveFailures++
	if err != nil {
		e.lastError = truncateRunes(sanitizeTargetErr(err.Error(), rawURL), targetHealthMaxErrorRunes)
	}
}

// sanitizeTargetErr delegates to sanitizeProviderErr, which also covers
// net/http's password-masked form. Keep one implementation.
func sanitizeTargetErr(msg, rawURL string) string {
	return sanitizeProviderErr(msg, rawURL)
}

// stateForLocked derives the state; the caller holds t.mu. The threshold check
// wins over "never succeeded".
func (t *targetHealthTracker) stateForLocked(e *targetHealthEntry) targetHealthState {
	if e.consecutiveFailures >= t.failureThreshold {
		return targetHealthUnhealthy
	}
	if !e.everOK {
		return targetHealthUnknown
	}
	return targetHealthHealthy
}

// targetHealthSnapshot is a copy of one target's state, safe without the lock.
type targetHealthSnapshot struct {
	lastCheck           time.Time
	state               targetHealthState
	lastError           string
	source              string
	latency             time.Duration
	consecutiveFailures int
	// observed is true once record ran for the target. targetHealthView omits
	// fields by it, not by state.
	observed bool
}

// snapshot copies the state of (kind, name); a never observed target is unknown
// and !observed.
func (t *targetHealthTracker) snapshot(kind, name string) targetHealthSnapshot {
	if t == nil {
		return targetHealthSnapshot{state: targetHealthUnknown}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[targetHealthKey{kind: kind, name: name}]
	if !ok {
		return targetHealthSnapshot{state: targetHealthUnknown}
	}
	return targetHealthSnapshot{
		observed:            true,
		state:               t.stateForLocked(e),
		lastCheck:           e.lastCheck,
		lastError:           e.lastError,
		source:              e.source,
		latency:             e.latency,
		consecutiveFailures: e.consecutiveFailures,
	}
}

// truncateRunes cuts s to n runes, never inside a UTF-8 sequence.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// --- config: TargetHealthConfig validation ---

// Bounds and defaults of TargetHealthConfig.
const (
	defaultTargetHealthProbeInterval    = 60 * time.Second
	minTargetHealthProbeInterval        = 10 * time.Second
	maxTargetHealthProbeInterval        = time.Hour
	defaultTargetHealthFailureThreshold = 3
	maxTargetHealthFailureThreshold     = 100
)

// targetHealthConfig is the validated form of TargetHealthConfig.
type targetHealthConfig struct {
	probeInterval    time.Duration
	failureThreshold int
	enabled          bool
}

// validateTargetHealthConfig validates and defaults thc. The zero value sends
// no probes.
func validateTargetHealthConfig(thc TargetHealthConfig) (targetHealthConfig, error) {
	interval := defaultTargetHealthProbeInterval
	if thc.ProbeInterval != "" {
		d, err := time.ParseDuration(thc.ProbeInterval)
		if err != nil {
			return targetHealthConfig{}, fmt.Errorf("llmgateway: targetHealth.probeInterval %q is invalid: %w", thc.ProbeInterval, err)
		}
		if d < minTargetHealthProbeInterval || d > maxTargetHealthProbeInterval {
			return targetHealthConfig{}, fmt.Errorf("llmgateway: targetHealth.probeInterval must be between %s and %s, got %q", minTargetHealthProbeInterval, maxTargetHealthProbeInterval, thc.ProbeInterval)
		}
		interval = d
	}

	threshold := thc.FailureThreshold
	if threshold == 0 {
		threshold = defaultTargetHealthFailureThreshold
	}
	if threshold < 1 || threshold > maxTargetHealthFailureThreshold {
		return targetHealthConfig{}, fmt.Errorf("llmgateway: targetHealth.failureThreshold must be between 1 and %d, got %d", maxTargetHealthFailureThreshold, threshold)
	}

	return targetHealthConfig{enabled: thc.Enabled, probeInterval: interval, failureThreshold: threshold}, nil
}

// --- active probes: opt-in, lazy, single-flight ---

// targetHealthMaxProbeTimeout caps one probe, so that a hung target does not
// hold a goroutine for the 5 minute request timeout.
const targetHealthMaxProbeTimeout = 10 * time.Second

// targetHealthProbeTimeout is requestTimeout capped at
// targetHealthMaxProbeTimeout. Written without the builtin min, for Yaegi.
func targetHealthProbeTimeout(requestTimeout time.Duration) time.Duration {
	if requestTimeout <= 0 || requestTimeout > targetHealthMaxProbeTimeout {
		return targetHealthMaxProbeTimeout
	}
	return requestTimeout
}

// maybeSweepTargetHealth starts a probe sweep when the interval has passed.
// Scrapes and dashboard polls are the heartbeat: there is no Close hook under
// Traefik hot reload, so no timer goroutine. targetHealthSweeping is a CAS
// single-flight gate, so requests never block. The interval is checked again
// after the CAS, because a sweep can start and finish between the first check
// and the CAS.
func (g *Gateway) maybeSweepTargetHealth() {
	if !g.targetHealthCfg.enabled {
		return
	}
	if !targetHealthIntervalElapsed(atomic.LoadInt64(&g.targetHealthLastSweepUnixNano), g.targetHealthCfg.probeInterval) {
		return
	}
	if !atomic.CompareAndSwapInt32(&g.targetHealthSweeping, 0, 1) {
		return
	}
	now := time.Now().UnixNano()
	if !targetHealthIntervalElapsed(atomic.LoadInt64(&g.targetHealthLastSweepUnixNano), g.targetHealthCfg.probeInterval) {
		// Another sweep ran since the first check.
		atomic.StoreInt32(&g.targetHealthSweeping, 0)
		return
	}
	atomic.StoreInt64(&g.targetHealthLastSweepUnixNano, now)
	go g.sweepTargetHealth() //nolint:gosec // G118: self-terminating, bounded by mcpFederatedFanoutConcurrency*targetHealthMaxProbeTimeout worst case, and always clears targetHealthSweeping on return (including on panic) — see maybeRefresh's identical reasoning, registry.go, for why this plugin accepts a bounded, self-terminating background goroutine despite having no Close hook to await it
}

// targetHealthIntervalElapsed: 0 means never swept.
func targetHealthIntervalElapsed(lastSweepUnixNano int64, probeInterval time.Duration) bool {
	return lastSweepUnixNano == 0 || time.Duration(time.Now().UnixNano()-lastSweepUnixNano) >= probeInterval
}

// sweepTargetHealth probes all targets concurrently
// (mcpFederatedFanoutConcurrency). It always clears targetHealthSweeping and
// recovers panics, because no request unwinds into this goroutine.
func (g *Gateway) sweepTargetHealth() {
	defer atomic.StoreInt32(&g.targetHealthSweeping, 0)
	defer func() {
		if rec := recover(); rec != nil {
			g.logf("target health: sweep panicked: %v", rec)
		}
	}()

	timeout := targetHealthProbeTimeout(g.targetTimeout)

	var wg sync.WaitGroup
	sem := make(chan struct{}, mcpFederatedFanoutConcurrency)

	for name, tc := range g.cfg.MCPServers {
		if tc == nil {
			continue
		}
		wg.Add(1)
		go func(name, url string) {
			defer wg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					g.logf("target health: probe for mcp %q panicked: %v", name, rec)
				}
			}()
			sem <- struct{}{}
			defer func() { <-sem }()
			g.probeMCPTarget(name, url, timeout)
		}(name, tc.URL)
	}
	for name, ac := range g.cfg.Agents {
		if ac == nil {
			continue
		}
		wg.Add(1)
		go func(name, url, card string) {
			defer wg.Done()
			defer func() {
				if rec := recover(); rec != nil {
					g.logf("target health: probe for agent %q panicked: %v", name, rec)
				}
			}()
			sem <- struct{}{}
			defer func() { <-sem }()
			g.probeAgentTarget(name, url, card, timeout)
		}(name, ac.URL, ac.Card)
	}
	wg.Wait()
}

// probeMCPTarget probes one MCP server and records it. A legacy SSE server gets
// a GET (probeLegacySSE); others get the initialize/close handshake, where a
// JSON-RPC error is a failure.
func (g *Gateway) probeMCPTarget(name, rawURL string, timeout time.Duration) {
	start := time.Now()

	headers, headerErr := g.mcpHeaders(name)
	if headerErr != nil {
		g.targetHealth.record(targetKindMCP, name, rawURL, false, headerErr, time.Since(start), targetHealthSourceProbe)
		return
	}
	base := withMCPHeaders(context.Background(), headers)

	if isLegacySSETransportURL(rawURL) {
		ctx, cancel := context.WithTimeout(base, timeout)
		ok, err := g.probeLegacySSE(ctx, rawURL)
		cancel()
		g.targetHealth.record(targetKindMCP, name, rawURL, ok, err, time.Since(start), targetHealthSourceProbe)
		return
	}

	ctx, cancel := context.WithTimeout(base, timeout)
	sessionID, err := g.mcpBackendHandshake(ctx, rawURL, mcpBackendResponseMaxBytes)
	cancel()
	ok := err == nil
	if ok && sessionID != "" {
		closeCtx, closeCancel := context.WithTimeout(base, mcpSessionCloseTimeout)
		g.mcpBackendCloseSession(closeCtx, rawURL, sessionID)
		closeCancel()
	}
	g.targetHealth.record(targetKindMCP, name, rawURL, ok, err, time.Since(start), targetHealthSourceProbe)
}

// probeLegacySSE sends a GET and succeeds below status 500. It never reads the
// body: an SSE stream does not end.
func (g *Gateway) probeLegacySSE(ctx context.Context, rawURL string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil) //nolint:gosec // operator-configured target URL, validated at construction (validateTargetURLs, mcp_a2a.go)
	if err != nil {
		return false, err
	}
	resp, err := g.mcpDo(req)
	if err != nil {
		return false, err
	}
	_ = resp.Body.Close() //nolint:errcheck // deliberately unread — see this function's own doc comment
	if resp.StatusCode >= http.StatusInternalServerError {
		return false, fmt.Errorf("legacy sse probe: upstream returned HTTP %d", resp.StatusCode)
	}
	return true, nil
}

// probeAgentTarget GETs the agent card. Any status below 500, also 404, means
// reachable. The body is not read.
func (g *Gateway) probeAgentTarget(name, baseURL, cardPath string, timeout time.Duration) {
	if cardPath == "" {
		cardPath = defaultAgentCardPath
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+cardPath, nil) //nolint:gosec // operator-configured target URL, validated at construction (validateTargetURLs, mcp_a2a.go)
	if err != nil {
		g.targetHealth.record(targetKindAgent, name, baseURL, false, err, time.Since(start), targetHealthSourceProbe)
		return
	}
	resp, err := g.targetClient.Do(req)
	if err != nil {
		g.targetHealth.record(targetKindAgent, name, baseURL, false, err, time.Since(start), targetHealthSourceProbe)
		return
	}
	_ = resp.Body.Close() //nolint:errcheck // read-side close; nothing actionable on failure
	ok := resp.StatusCode < http.StatusInternalServerError
	var probeErr error
	if !ok {
		probeErr = fmt.Errorf("agent probe: upstream returned HTTP %d", resp.StatusCode)
	}
	g.targetHealth.record(targetKindAgent, name, baseURL, ok, probeErr, time.Since(start), targetHealthSourceProbe)
}

// --- passive recording: handleTargetProxy (mcp_a2a.go) ---

// recordTargetProxyHealth records a proxied request: failure on a transport
// error or 5xx, success below 500. Client cancel and clientFault record
// nothing: they say nothing about the target.
func (g *Gateway) recordTargetProxyHealth(kind, name, rawURL string, result proxyResult, ok bool, latency time.Duration) {
	if result.clientCanceled || result.clientFault {
		return
	}
	failed := !ok || result.status >= http.StatusInternalServerError
	var err error
	if failed {
		err = targetProxyHealthError(ok, result.status)
	}
	g.targetHealth.record(kind, name, rawURL, !failed, err, latency, targetHealthSourceTraffic)
}

// targetProxyHealthError is the short error that the admin API shows;
// proxyUpstream logs the real one.
func targetProxyHealthError(ok bool, status int) error {
	if !ok {
		return errors.New("target proxy: upstream request failed")
	}
	return fmt.Errorf("target proxy: upstream returned HTTP %d", status)
}
