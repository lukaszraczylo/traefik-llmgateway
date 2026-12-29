package traefikllmgateway

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// storeErrorLogEvery limits store error logs, so that an outage does not log
// one line per request.
const storeErrorLogEvery = 30 * time.Second

// storeDownLatchFor: after a store failure, all store operations skip the
// network and apply the fail policy for this long. Else each of the many
// counters of a request waits for its own timeout. The next call after it
// probes the store.
const storeDownLatchFor = 5 * time.Second

// A store answer later than defaultStoreSlowAfter is slow. storeSlowStreak slow answers one after another,
// with no fast answer between them, open the store-down latch. One pause longer than about three times
// slowAfter can also open it, because calls that start during the pause count again.
const (
	defaultStoreSlowAfter = 500 * time.Millisecond
	storeSlowStreak       = 3
)

// Window ids for counter keys. windowHour is stats only: no limit names it.
const (
	windowHour  = "hour"
	windowMin   = "min"
	windowDay   = "day"
	windowMonth = "month"
)

// Counter metric names. Token usage is stored per direction; a token limit
// applies to the sum.
const (
	metricReq    = "req"
	metricTokIn  = "tokin"
	metricTokOut = "tokout"
	metricCost   = "cost"
	// metricRej counts rejections per scope. It is written in the same batch
	// that compensates a rejection.
	metricRej = "rej"
	// metricExempt counts a user's limit-exempt requests, month-bucketed. No
	// limit reads it.
	metricExempt = "xreq"
)

// Stats counter names. metricProvTimeout counts gateway deadline misses, a
// subset of metricProvFail. metricFover counts failovers away from a provider.
// metricR402 counts refusals of an unpriced model. metricCsave is micro-USD,
// not a count.
const (
	metricProvTimeout = "timeout"
	metricFover       = "fover"
	metricR402        = "r402"
	metricChit        = "chit"
	metricCsave       = "csave"
	metricCmiss       = "cmiss"
)

// kindUserModel is the opt-in per (user, model) scope; kindTargetCaller is per
// (target, caller).
const (
	kindUserModel    = "umodel"
	kindTargetCaller = "tcaller"
)

// userModelScopeID joins user and canonical as "<len(user)>:<user><canonical>".
// The length prefix allows an unambiguous split, whatever characters the user
// name has.
func userModelScopeID(user, canonical string) string {
	return strconv.Itoa(len(user)) + ":" + user + canonical
}

// targetCallerScopeID returns "{mcp|agent}/{target}/{caller}".
func targetCallerScopeID(targetKind, target, caller string) string {
	return targetKind + "/" + target + "/" + caller
}

// latencyDurationMetric and latencyTTFBMetric name the latency bucket counters:
// "ldNN" and "ltNN". idx comes from latencyBucketIndex;
// len(latencyBucketBounds) is the overflow bucket.
func latencyDurationMetric(idx int) string {
	return fmt.Sprintf("ld%02d", idx)
}

func latencyTTFBMetric(idx int) string {
	return fmt.Sprintf("lt%02d", idx)
}

// Counter key TTLs. Each exceeds its window length. Day and month are long,
// because the history charts read old buckets (historyMaxSpan). The memory
// fallback shortens them, see clampTTL.
const (
	minWindowTTL   = 2 * time.Minute
	hourWindowTTL  = 48 * time.Hour
	dayWindowTTL   = 35 * 24 * time.Hour
	monthWindowTTL = 400 * 24 * time.Hour
)

// Minimum TTL per window for enforcement; memoryStore never goes below it.
const (
	enforceTTLMinWindow   = minWindowTTL
	enforceTTLHourWindow  = 2 * time.Hour
	enforceTTLDayWindow   = 25 * time.Hour
	enforceTTLMonthWindow = 32 * 24 * time.Hour
)

// usdToMicroFactor converts USD to micro-USD, the unit of the cost counters.
const usdToMicroFactor = 1_000_000

// usdToMicros rounds, it does not truncate: int64(8.2*1e6) can give 8199999.
func usdToMicros(usd float64) int64 {
	return int64(math.Round(usd * usdToMicroFactor))
}

// validate rejects negative limits and NaN or infinite cost limits. A negative
// limit would mean unlimited, because every check treats limit <= 0 so. A nil
// lc is valid.
func (lc *LimitsConfig) validate() error {
	if lc == nil {
		return nil
	}
	counts := []struct {
		name string
		v    int64
	}{
		{"requestsPerMinute", lc.RequestsPerMinute},
		{"requestsPerDay", lc.RequestsPerDay},
		{"tokensPerMinute", lc.TokensPerMinute},
		{"tokensPerDay", lc.TokensPerDay},
		{"tokensPerMonth", lc.TokensPerMonth},
	}
	for _, c := range counts {
		if c.v < 0 {
			return fmt.Errorf("llmgateway: limits: %s must not be negative, got %d", c.name, c.v)
		}
	}

	if err := lc.Pacing.validate(); err != nil {
		return err
	}
	if lc.Pacing != nil && lc.RequestsPerMinute <= 0 {
		return fmt.Errorf("llmgateway: limits: pacing requires requestsPerMinute above 0 in the same block")
	}

	costs := []struct {
		name string
		v    float64
	}{
		{"costPerDayUSD", lc.CostPerDayUSD},
		{"costPerMonthUSD", lc.CostPerMonthUSD},
	}
	for _, c := range costs {
		if math.IsNaN(c.v) || math.IsInf(c.v, 0) {
			return fmt.Errorf("llmgateway: limits: %s must be a finite number, got %v", c.name, c.v)
		}
		if c.v < 0 {
			return fmt.Errorf("llmgateway: limits: %s must not be negative, got %v", c.name, c.v)
		}
	}
	return nil
}

// counterIncr is one batch entry: add delta to key, and create it with ttl if
// absent.
type counterIncr struct {
	key   string
	delta int64
	ttl   time.Duration
	// enforceTTL is the TTL floor of the window. Only memoryStore uses it:
	// without it, the 48h cap would make a monthly budget a 48h budget.
	// redisStore applies ttl in full.
	enforceTTL time.Duration
	// absolute writes delta as the value (SET), not an increment, for last-seen
	// timestamps.
	absolute bool
}

// counterStore is the backend for windowed counters: redisStore, or memoryStore
// as fallback.
type counterStore interface {
	// getMulti returns one value per key, in order, 0 for a missing key. An
	// error fails the whole batch.
	getMulti(keys []string) ([]int64, error)
	// incrMulti applies all entries in one round trip where possible and
	// returns the new values in order. An error fails the whole batch.
	incrMulti(entries []counterIncr) ([]int64, error)
	// incrAndGetMulti is incrMulti plus getMulti of reads in one round trip. It
	// is used for admission, where reads and entries are disjoint keys (req vs
	// tokin, tokout, cost), so there is no ordering hazard.
	incrAndGetMulti(entries []counterIncr, reads []string) (incrVals, readVals []int64, err error)
}

// memoryEntry is one counter's value and expiry in memoryStore.
type memoryEntry struct {
	expiry time.Time
	value  int64
}

// sweepEvery is the minimum time between expired-entry sweeps. A size threshold
// would scan the whole map on each write when all keys are live.
const sweepEvery = 30 * time.Second

// sweepSlice is how many entries one write examines, so a sweep never holds the lock for the whole map.
const sweepSlice = 1024

// memoryStoreMaxTTL shortens the history retention of the fallback, which keeps
// the map small. The enforceTTL floor always wins over it, so a month counter
// keeps about 32 days.
const memoryStoreMaxTTL = 48 * time.Hour

// clampTTL caps ttl at memoryStoreMaxTTL, but never below enforceTTL. 0 means
// no floor.
func clampTTL(ttl, enforceTTL time.Duration) time.Duration {
	if ttl > memoryStoreMaxTTL {
		ttl = memoryStoreMaxTTL
	}
	if ttl < enforceTTL {
		ttl = enforceTTL
	}
	return ttl
}

// memoryStore is the in-process counterStore. It has no goroutine: a config
// reload rebuilds the middleware, and a ticker would leak. Writes sweep expired
// entries.
type memoryStore struct {
	data      map[string]*memoryEntry
	nowFn     func() time.Time // injected for tests; defaults to time.Now
	lastSweep time.Time        // guarded by mu; zero value sweeps on the first applyIncr
	// keys holds every key of data once, so a sweep pass can resume at cursor.
	keys     []string
	cursor   int
	mu       sync.Mutex
	sweeping bool
}

// newMemoryStore returns an empty memoryStore.
func newMemoryStore() *memoryStore {
	return &memoryStore{data: make(map[string]*memoryEntry), nowFn: time.Now}
}

// now returns m's current time, via nowFn.
func (m *memoryStore) now() time.Time {
	return m.nowFn()
}

// applyIncr adds n to key and creates it with ttl when absent or expired. The
// caller clamps ttl.
func (m *memoryStore) applyIncr(key string, n int64, ttl time.Duration) int64 {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()

	m.sweepLocked(now)

	e, ok := m.data[key]
	if !ok {
		m.keys = append(m.keys, key)
	}
	if !ok || !now.Before(e.expiry) {
		e = &memoryEntry{expiry: now.Add(ttl)}
		m.data[key] = e
	}
	e.value += n
	return e.value
}

// applySet overwrites key and its expiry, like SET with EX.
func (m *memoryStore) applySet(key string, v int64, ttl time.Duration) int64 {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()

	m.sweepLocked(now)

	if _, ok := m.data[key]; !ok {
		m.keys = append(m.keys, key)
	}
	m.data[key] = &memoryEntry{expiry: now.Add(ttl), value: v}
	return v
}

// get implements counterStore.
func (m *memoryStore) get(key string) (int64, error) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()

	e, ok := m.data[key]
	if !ok || !now.Before(e.expiry) {
		return 0, nil
	}
	return e.value, nil
}

// getMulti loops over get.
func (m *memoryStore) getMulti(keys []string) ([]int64, error) {
	out := make([]int64, len(keys))
	for i, k := range keys {
		out[i], _ = m.get(k) // memoryStore.get never errors
	}
	return out, nil
}

// incrMulti implements counterStore. One lock and one clock read serve the
// whole batch. Each entry's ttl is clamped with its own enforceTTL floor
// (clampTTL), and only when the entry is created; see counterIncr.enforceTTL.
func (m *memoryStore) incrMulti(entries []counterIncr) ([]int64, error) {
	out := make([]int64, len(entries))
	if len(entries) == 0 {
		return out, nil
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()

	m.sweepLocked(now)
	for i := range entries {
		e := &entries[i]
		var cur *memoryEntry
		var ok bool
		cur, ok = m.data[e.key]
		if !ok {
			m.keys = append(m.keys, e.key)
		}
		if !ok || e.absolute || !now.Before(cur.expiry) {
			cur = &memoryEntry{expiry: now.Add(clampTTL(e.ttl, e.enforceTTL))}
			m.data[e.key] = cur
		}
		if e.absolute {
			cur.value = e.delta
		} else {
			cur.value += e.delta
		}
		out[i] = cur.value
	}
	return out, nil
}

// incrAndGetMulti combines incrMulti and getMulti.
func (m *memoryStore) incrAndGetMulti(entries []counterIncr, reads []string) ([]int64, []int64, error) {
	incrVals, _ := m.incrMulti(entries) // memoryStore.incrMulti never errors
	readVals, _ := m.getMulti(reads)    // memoryStore.getMulti never errors
	return incrVals, readVals, nil
}

// sweepLocked starts a pass every sweepEvery and deletes the expired entries of its next sweepSlice keys.
// Callers must hold m.mu.
func (m *memoryStore) sweepLocked(now time.Time) {
	if !m.sweeping {
		if now.Sub(m.lastSweep) < sweepEvery {
			return
		}
		m.sweeping, m.cursor, m.lastSweep = true, 0, now
	}
	for n := 0; n < sweepSlice && m.cursor < len(m.keys); n++ {
		k := m.keys[m.cursor]
		// The pass start, not now: a caller can read its clock before the pass began.
		if m.lastSweep.Before(m.data[k].expiry) {
			m.cursor++
			continue
		}
		delete(m.data, k)
		last := len(m.keys) - 1
		m.keys[m.cursor], m.keys[last] = m.keys[last], ""
		m.keys = m.keys[:last]
	}
	m.sweeping = m.cursor < len(m.keys)
}

// usage holds one request's token counts. estimated marks counts derived
// from a tokenizer estimate rather than the provider's reported usage
// (e.g. for a streaming response cut off before an upstream usage frame
// arrived).
type usage struct {
	prompt, completion int64
	// estimated marks token counts estimated from the request size, not
	// reported by the provider; the log states it.
	estimated bool
	// finishLength and emptyOutput describe the answer, not its cost: the
	// upstream cut it at the output cap, or returned neither text nor a tool
	// call. Smart router outcome counters read them; billing ignores them.
	finishLength, emptyOutput bool
	// noStore keeps a reply the route could not fully re-encode (a valid
	// but non-object JSON body relayed unrewritten) out of the response
	// cache, so it can never be served in place of a live upstream reply.
	noStore bool
	// cached is the part of prompt the provider served from its prompt
	// cache (Anthropic cache reads, OpenAI cached_tokens). The minute token
	// window excludes it; the day and month windows keep the full prompt.
	cached int64
	// cacheWrite is the part of prompt the provider wrote to its prompt
	// cache (Anthropic cache_creation_input_tokens); included in prompt.
	cacheWrite int64
	// cacheWrite1h is the part of cacheWrite with a one-hour lifetime.
	cacheWrite1h int64
}

// uncachedPrompt returns the prompt tokens billed at the full input price.
func (u usage) uncachedPrompt() int64 {
	n := u.prompt - u.cached - u.cacheWrite
	if n < 0 {
		return 0
	}
	return n
}

// cachedPromptTokens returns the cache-read count of an OpenAI-shaped
// usage object. DeepSeek reports prompt_cache_hit_tokens; OpenAI reports
// prompt_tokens_details.cached_tokens. A provider sending both is not
// summed: the larger wins.
func cachedPromptTokens(details, deepSeekHits int64) int64 {
	if deepSeekHits > details {
		return deepSeekHits
	}
	return details
}

// total returns the request's combined prompt and completion tokens.
func (u usage) total() int64 {
	return u.prompt + u.completion
}

// minutePrompt returns the prompt tokens the tokensPerMinute window counts.
func (u usage) minutePrompt() int64 {
	if u.cached <= 0 {
		return u.prompt
	}
	if u.cached >= u.prompt {
		return 0
	}
	return u.prompt - u.cached
}

// limitScope is one entity whose limits apply to a request: user, group or
// total. Each scope is checked and counted.
type limitScope struct {
	limits *LimitsConfig
	// resv is the tokensPerMinute pre-charge made at admission. It is nil
	// when none was made. Copies of the scope share it.
	resv *tpmReservation
	kind string // "user", "group", or "total"
	id   string
	// noCount marks a limit-exempt request's scope: accountWith writes no
	// counter for it.
	noCount bool
}

// tpmReservation is a prompt-token estimate added to a scope's minute window
// at admission. Exactly one of accountWith, settleRejection or
// releaseReservations takes it back out, via claim.
type tpmReservation struct {
	bucket  string
	hold    storeHold // written by admission before the reservation can be settled
	amount  int64
	mu      sync.Mutex
	settled bool
}

// claim reports true to the first caller only.
func (r *tpmReservation) claim() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.settled {
		return false
	}
	r.settled = true
	return true
}

func (r *tpmReservation) refund(sc limitScope, et enforceTTLSet) reservationRefund {
	entry := counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricTokIn, windowMin, r.bucket), delta: -r.amount, ttl: minWindowTTL, enforceTTL: et.min}
	return reservationRefund{entry: entry, hold: r.hold}
}

// storeHold records which places took a write. A refund goes to each of them and to no other,
// because a refund of an amount that a place does not hold drives its counter below zero.
type storeHold struct {
	pending         *storeCall // the store call that was not yet known to succeed; nil when store says it all
	store, fallback bool
}

// inStore reports whether the store took the write. A non-nil call means that it is still on its way.
func (h storeHold) inStore() (bool, *storeCall) {
	if h.pending == nil {
		return h.store, nil
	}
	select {
	case <-h.pending.done:
		return h.pending.reply.err == nil, nil
	default:
		return false, h.pending
	}
}

// reservationRefund takes back what admission added.
type reservationRefund struct {
	hold  storeHold
	entry counterIncr
}

// withRefunds returns entries with each refund netted into the entry of the same key, so that a
// request whose places agree sends no extra command.
func withRefunds(entries, refunds []counterIncr) []counterIncr {
	if len(refunds) == 0 {
		return entries
	}
	out := append(make([]counterIncr, 0, len(entries)+len(refunds)), entries...)
	for _, r := range refunds {
		at := -1
		for i := range out {
			if out[i].key == r.key && !out[i].absolute {
				at = i
				break
			}
		}
		if at < 0 {
			out = append(out, r)
			continue
		}
		out[at].delta += r.delta
		if out[at].delta == 0 {
			out = append(out[:at], out[at+1:]...)
		}
	}
	return out
}

// storeSettle writes entries like storeIncrMulti, and gives each refund to the places that hold its reservation.
// ok has the meaning that storeIncrMulti gives it.
func (l *limiter) storeSettle(entries []counterIncr, refunds []reservationRefund) (ok bool) {
	if len(refunds) == 0 {
		_, ok = l.storeIncrMulti(entries)
		return ok
	}
	var storeRefunds, fallbackRefunds, lateRefunds []counterIncr
	var after *storeCall // the refunds of one request come from one admission call
	for _, r := range refunds {
		held, pending := r.hold.inStore()
		if held {
			storeRefunds = append(storeRefunds, r.entry)
		}
		if pending != nil {
			after = pending
			lateRefunds = append(lateRefunds, r.entry)
		}
		if r.hold.fallback {
			fallbackRefunds = append(fallbackRefunds, r.entry)
		}
	}
	if after != nil {
		l.refundStoreLater(lateRefunds, after)
	}
	if l.store == nil {
		_, _ = l.fallback.incrMulti(withRefunds(entries, fallbackRefunds)) // fallback never errors
		return true
	}
	if len(entries) == 0 && len(storeRefunds) == 0 {
		_, _ = l.fallback.incrMulti(fallbackRefunds)
		return true
	}
	answered, sent := false, false
	if !l.storeLatched() {
		batch := withRefunds(entries, storeRefunds)
		if len(batch) == 0 {
			answered = true
		} else {
			r, c := l.callStore(storeOpIncr, func() *storeReply {
				got, err := l.store.incrMulti(batch)
				return &storeReply{incr: got, err: err}
			})
			answered, sent = r != nil, c != nil
		}
	}
	if answered {
		_, _ = l.fallback.incrMulti(fallbackRefunds)
		return true
	}
	if l.failOpen {
		fallbackRefunds = withRefunds(entries, fallbackRefunds)
	}
	_, _ = l.fallback.incrMulti(fallbackRefunds)
	// A sent call that failed can have been applied, so only an unsent refund
	// is sent again.
	if !sent && len(storeRefunds) > 0 {
		l.refundStoreLater(storeRefunds, nil)
	}
	return l.failOpen
}

// refundStoreLater sends refunds to the store off the request path, after the reservation call when
// one is still pending. It ignores the latch: the store holds these amounts and nothing else returns them.
func (l *limiter) refundStoreLater(entries []counterIncr, after *storeCall) {
	l.spawn(func() {
		if after != nil {
			<-after.done
			if after.reply.err != nil {
				return
			}
		}
		if _, err := l.store.incrMulti(entries); err != nil {
			l.countStoreError(storeOpIncr)
			l.logStoreError(err)
		}
	})
}

// releaseReservations returns every unsettled reservation in scopes.
func (l *limiter) releaseReservations(scopes []limitScope) {
	var refunds []reservationRefund
	et := enforceTTLsFor()
	for _, sc := range scopes {
		if sc.resv != nil && sc.resv.claim() {
			refunds = append(refunds, sc.resv.refund(sc, et))
		}
	}
	if len(refunds) > 0 {
		l.storeSettle(nil, refunds)
	}
}

// The synthetic "total" scope counts all LLM requests of all users. It has no
// limits.
const (
	totalScopeKind = "total"
	totalScopeID   = "all"
)

// limitViolation describes the first limit a request breached.
type limitViolation struct {
	message string
	// limit names the breached limit ("requests-per-minute", ...).
	limit string
	// kind is an eventKindRateLimit, eventKindBudget or eventKindStoreDown
	// value, for the event log.
	kind string
	// retryAfter is the seconds until the violated window ends; 0 for
	// storeDown.
	retryAfter int
	// storeDown means the store is unreachable and failOpen is false; it maps
	// to 503, not 429.
	storeDown bool
}

// lastSeenGateThrottle is the minimum time between two last-seen writes of one
// replica for one scope, to save store writes.
const lastSeenGateThrottle = 60 * time.Second

// lastSeenGateMapCapBase is the start and floor of the rotation capacity.
// Rotation bounds memory, because user names can churn; a rotated-out scope
// only writes a little early.
const lastSeenGateMapCapBase = 4096

// lastSeenGateMapCapMax is the ceiling of the capacity growth.
const lastSeenGateMapCapMax = 65536

// lastSeenGate throttles last-seen writes per (kind, id) and replica. It is
// concurrency-safe (mu).
type lastSeenGate struct {
	current    map[string]int64 // kind+"\x00"+id -> unix seconds of this replica's last write
	previous   map[string]int64
	lastRotate time.Time // zero until the first rotation; read/written under mu, same as the two maps
	capacity   int
	mu         sync.Mutex
}

// due reports whether to write last-seen for (kind, id), and records now if so.
// A full current map rotates to previous. If it refills within one throttle
// window, the capacity doubles instead (up to the maximum), else rotation would
// drop fresh entries and defeat the throttle.
func (g *lastSeenGate) due(kind, id string, now time.Time) bool {
	key := kind + "\x00" + id
	nowUnix := now.Unix()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.current == nil {
		g.current = make(map[string]int64)
		g.capacity = lastSeenGateMapCapBase
	}
	if last, ok := g.current[key]; ok {
		if nowUnix-last < int64(lastSeenGateThrottle/time.Second) {
			return false
		}
	} else if last, ok := g.previous[key]; ok {
		// Look in previous too, else each rotation resets the throttle of every
		// scope. Copy the entry to current.
		if nowUnix-last < int64(lastSeenGateThrottle/time.Second) {
			g.current[key] = last
			return false
		}
	} else if len(g.current) >= g.capacity {
		if g.capacity < lastSeenGateMapCapMax && !g.lastRotate.IsZero() && now.Sub(g.lastRotate) < lastSeenGateThrottle {
			g.capacity *= 2
			if g.capacity > lastSeenGateMapCapMax {
				g.capacity = lastSeenGateMapCapMax
			}
		} else {
			g.previous = g.current
			g.current = make(map[string]int64, g.capacity)
			g.lastRotate = now
		}
	}
	g.current[key] = nowUnix
	return true
}

// lastSeenKey is "llmgw:seen:{kind}:{id}". It has no window bucket.
func lastSeenKey(kind, id string) string {
	return "llmgw:seen:" + kind + ":" + id
}

// limiter enforces per-minute/day/month request, token, and cost limits
// using fixed windows keyed by windowKey.
type limiter struct {
	modelCosts modelCostCounter
	// Pointer fields come first (fieldalignment).
	lastStoreFailure time.Time    // guarded by logMu; zero means the store-down latch is not open (see storeLatched)
	lastLogAt        time.Time    // guarded by logMu; last time a store error was logged
	lastSlowAt       time.Time    // guarded by logMu; real time of the last counted slow answer
	store            counterStore // configured backend; nil means always use fallback (see newLimiter)
	// lastSeen is never nil (newLimiter).
	lastSeen *lastSeenGate
	// pacedSlots bounds each user's concurrent paced requests.
	pacedSlots *pacedSlotGate
	fallback   *memoryStore     // in-process counter store, always available
	nowFn      func() time.Time // injected for tests; defaults to time.Now
	// logf is g.errorf. Yaegi: a struct field of variadic func type panics the
	// compiler with 2 or more variadic arguments, so pass exactly one.
	logf func(format string, args ...any)
	// spawn runs telemetry writes off the request path, so they do not delay
	// the first byte of a stream. In production it is a bounded goroutine
	// (spawnTokens); tests run it synchronously. A write in flight at shutdown
	// is lost.
	spawn func(func())
	// spawnTokens bounds the concurrent spawned writes. With no free token the
	// write is dropped, never queued, so a slow store cannot pile up
	// goroutines. Each limiter has its own, so that tests do not starve each
	// other.
	spawnTokens chan struct{}
	// rejections counts limit rejections per scope for /metrics, in process
	// memory: no store counter holds this number. With a store down and
	// failOpen false, every request increments it.
	rejections rejectionCounter
	// lastErrMsg is the last store error, guarded by logMu. It is never
	// cleared: the dashboard shows it with its time.
	lastErrMsg string
	// slowAfter bounds the wait for one store call when failOpen is true; 0
	// waits for the client deadline and counts no slow answer.
	slowAfter time.Duration
	// slowStreak is guarded by logMu.
	slowStreak int
	// failures is guarded by logMu.
	failures storeFailureCounts
	logMu    sync.Mutex
	failOpen bool // store-error policy: true falls back to fallback, false refuses the request
	// These gate the stats counters. statsAdmin is adminEnabled. statsUserModel
	// and statsLatency are opt-in and already include statsAdmin. A limiter
	// from newLimiter has all false.
	statsAdmin     bool
	statsUserModel bool
	statsLatency   bool
	// slowProbing marks the one call that tests a slow store; guarded by logMu.
	slowProbing bool
}

// rejectionScope is the (kind, id) key of rejectionCounter, without the limits
// pointer.
type rejectionScope struct {
	kind string
	id   string
}

// rejectionCounterMapCap bounds the scopes per generation: hot reload can churn
// user names, and each one is a Prometheus series.
const rejectionCounterMapCap = 2000

// rejectionCounter counts rejections per scope for the life of the process.
// current and previous rotate to bound memory. A rotated-out scope restarts at
// 1, a counter reset that Prometheus tolerates.
type rejectionCounter struct {
	current  map[rejectionScope]int64
	previous map[rejectionScope]int64
	mu       sync.Mutex
}

// increment records one rejection. The zero value of rejectionCounter is ready
// to use.
func (c *rejectionCounter) increment(kind, id string) {
	key := rejectionScope{kind: kind, id: id}
	c.mu.Lock()
	if c.current == nil {
		c.current = make(map[rejectionScope]int64)
	}
	if _, ok := c.current[key]; !ok && len(c.current) >= rejectionCounterMapCap {
		c.previous = c.current
		c.current = make(map[rejectionScope]int64, rejectionCounterMapCap)
	}
	c.current[key]++
	c.mu.Unlock()
}

// rejectionSnapshot is one (kind, id) scope's rate-limit-rejection count
// — rejectionCounter.snapshot's own output, metrics.go's read of it.
type rejectionSnapshot struct {
	kind  string
	id    string
	count int64
}

// snapshot returns the scopes of current only; previous is stale.
func (c *rejectionCounter) snapshot() []rejectionSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]rejectionSnapshot, 0, len(c.current))
	for scope, n := range c.current {
		out = append(out, rejectionSnapshot{kind: scope.kind, id: scope.id, count: n})
	}
	return out
}

// pruneUserScopes deletes the "user" entries whose id is not in keep, from both
// generations.
func (c *rejectionCounter) pruneUserScopes(keep map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for scope := range c.current {
		if scope.kind == "user" && !keep[scope.id] {
			delete(c.current, scope)
		}
	}
	for scope := range c.previous {
		if scope.kind == "user" && !keep[scope.id] {
			delete(c.previous, scope)
		}
	}
}

// rejectionScopeStoreDown is the scope id of a rejection caused by an
// unreachable store.
const rejectionScopeStoreDown = "store_down"

// rejectionSnapshot (method) reads l.rejections — metrics.go's own entry
// point, named to match l's other read accessors (redisStatus,
// currentUsage, providerUsage) rather than exposing the rejections field
// itself.
func (l *limiter) rejectionSnapshot() []rejectionSnapshot {
	return l.rejections.snapshot()
}

// pruneRejections drops the rejection series of removed users. Call it only
// after a real users-file reload. Other scope kinds are never hot-reloaded.
func (l *limiter) pruneRejections(keep map[string]bool) {
	l.rejections.pruneUserScopes(keep)
}

// providerAttemptSpawnCap is the maximum of concurrent spawned telemetry writes
// per limiter.
const providerAttemptSpawnCap = 64

// newLimiter returns a limiter. A nil store uses the in-process fallback.
// failOpen true falls back to it on a store error, false refuses the request.
//
// Known limit: during a store outage each instance enforces against its own
// fallback, so limits are under-enforced until the store recovers. The counts
// are not merged back.
func newLimiter(store counterStore, failOpen bool) *limiter {
	l := &limiter{
		store:       store,
		fallback:    newMemoryStore(),
		nowFn:       time.Now,
		logf:        func(string, ...any) {},
		failOpen:    failOpen,
		slowAfter:   defaultStoreSlowAfter,
		spawnTokens: make(chan struct{}, providerAttemptSpawnCap),
		lastSeen:    &lastSeenGate{},
		pacedSlots:  &pacedSlotGate{},
	}
	l.spawn = func(f func()) {
		select {
		case l.spawnTokens <- struct{}{}:
			go func() {
				// The recover is needed: a panic on this goroutine would crash
				// Traefik.
				defer func() {
					if rec := recover(); rec != nil {
						l.logf("limit telemetry write panicked: %v", rec)
					}
					<-l.spawnTokens
				}()
				f()
			}()
		default:
			// spawnTokens is full. Log the drop, so that a stressed store
			// differs from a healthy provider.
			l.logSpawnDrop()
		}
	}
	return l
}

// now returns the limiter's current time, via nowFn.
func (l *limiter) now() time.Time {
	return l.nowFn()
}

// logSpawnDrop logs a dropped write, rate-limited together with store errors.
func (l *limiter) logSpawnDrop() {
	now := l.now()
	l.logMu.Lock()
	shouldLog := now.Sub(l.lastLogAt) >= storeErrorLogEvery
	if shouldLog {
		l.lastLogAt = now
	}
	l.logMu.Unlock()
	if shouldLog {
		l.logf("limit telemetry write dropped: %d concurrent writes in flight (bounded, lossy under pressure by design)", providerAttemptSpawnCap)
	}
}

// logStoreError logs err via l.logf, rate-limited to once per
// storeErrorLogEvery regardless of how many store operations fail in
// between.
func (l *limiter) logStoreError(err error) {
	now := l.now()
	l.logMu.Lock()
	shouldLog := now.Sub(l.lastLogAt) >= storeErrorLogEvery
	if shouldLog {
		l.lastLogAt = now
	}
	l.logMu.Unlock()
	if shouldLog {
		l.logf("limit store error: %v", err)
	}
}

// storeLatched reports whether the last store failure is within
// storeDownLatchFor.
func (l *limiter) storeLatched() bool {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	return !l.lastStoreFailure.IsZero() && l.now().Sub(l.lastStoreFailure) < storeDownLatchFor
}

// configuredStoreDown reports whether a configured store is latched. A read
// then comes from the empty fallback although storeGetMulti returns ok=true
// (failOpen is the default), so check this before showing values as real.
func (l *limiter) configuredStoreDown() bool {
	return l.store != nil && l.storeLatched()
}

// recordStoreFailure logs err and opens the store-down latch.
func (l *limiter) recordStoreFailure(err error) {
	l.logStoreError(err)
	l.logMu.Lock()
	l.lastStoreFailure = l.now()
	l.lastErrMsg = err.Error()
	l.logMu.Unlock()
}

// Values of the op label on llmgateway_limit_store_errors_total.
const (
	storeOpGet     = "get"
	storeOpIncr    = "incr"
	storeOpIncrGet = "incr_get"
)

// storeFailureCounts are the process-lifetime limit store failure counters.
type storeFailureCounts struct {
	failOpen, get, incr, incrGet int64
}

func (l *limiter) storeFailureCounts() storeFailureCounts {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	return l.failures
}

func (l *limiter) countStoreError(op string) {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	switch op {
	case storeOpGet:
		l.failures.get++
	case storeOpIncr:
		l.failures.incr++
	default:
		l.failures.incrGet++
	}
}

// countFailOpen counts one request admitted without the configured store.
func (l *limiter) countFailOpen() {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	l.failures.failOpen++
}

// redisStatus returns whether a store is configured, its last error and the
// error time.
func (l *limiter) redisStatus() (configured bool, lastErr string, lastErrAt time.Time) {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	return l.store != nil, l.lastErrMsg, l.lastStoreFailure
}

// storeGetMulti reads a batch under the fail-open, fail-closed and latch
// policy. When ok is false (fail closed), do not use the values.
func (l *limiter) storeGetMulti(keys []string) (v []int64, ok bool) {
	if l.store == nil {
		v, _ = l.fallback.getMulti(keys) // fallback never errors
		return v, true
	}
	if l.storeLatched() {
		return l.failPolicyGetMulti(keys)
	}
	v, err := l.store.getMulti(keys)
	if err == nil {
		return v, true
	}
	l.countStoreError(storeOpGet)
	l.recordStoreFailure(err)
	return l.failPolicyGetMulti(keys)
}

// failPolicyGetMulti applies the policy without a store call.
func (l *limiter) failPolicyGetMulti(keys []string) ([]int64, bool) {
	if !l.failOpen {
		return nil, false
	}
	v, _ := l.fallback.getMulti(keys)
	return v, true
}

// storeIncrMulti writes a batch under the same policy. When ok is false, drop
// the sample.
func (l *limiter) storeIncrMulti(entries []counterIncr) (v []int64, ok bool) {
	if l.store == nil {
		v, _ = l.fallback.incrMulti(entries) // fallback never errors
		return v, true
	}
	if l.storeLatched() {
		return l.failPolicyIncrMulti(entries)
	}
	r, _ := l.callStore(storeOpIncr, func() *storeReply {
		got, err := l.store.incrMulti(entries)
		return &storeReply{incr: got, err: err}
	})
	if r != nil {
		return r.incr, true
	}
	return l.failPolicyIncrMulti(entries)
}

// storeReply is the outcome of one limit store call.
type storeReply struct {
	err        error
	incr, read []int64
}

// storeCall is one sent store call. reply is valid after done is closed.
type storeCall struct {
	done  chan struct{}
	reply *storeReply
}

var errStoreSlow = errors.New("limit store answers too slowly")

// callStore runs one write against the configured store and returns a nil reply when the fail policy must decide
// instead. The storeCall is nil when nothing was sent.
// With failOpen it waits slowAfter at most: the call still completes, so the store keeps its counts.
// With failOpen false slowness is ignored, because giving up would refuse a request the store can still admit.
func (l *limiter) callStore(op string, call func() *storeReply) (*storeReply, *storeCall) {
	c := &storeCall{done: make(chan struct{})}
	if l.slowAfter <= 0 || !l.failOpen {
		c.reply = call()
		close(c.done)
		if c.reply.err != nil {
			l.countStoreError(op)
			l.recordStoreFailure(c.reply.err)
			return nil, c
		}
		return c.reply, c
	}

	probe, ok := l.claimStoreCall()
	if !ok {
		return nil, nil
	}
	started := time.Now()
	go func() {
		r := &storeReply{err: errStoreSlow}
		defer func() {
			if rec := recover(); rec != nil {
				l.logf("limit store call panicked: %v", rec)
			}
			if r.err != nil {
				l.countStoreError(op)
				l.recordStoreFailure(r.err)
			}
			// The client's own call deadline bounds how long a probe holds the slot.
			if probe {
				l.releaseStoreProbe()
			}
			c.reply = r
			close(c.done)
		}()
		r = call()
	}()

	t := time.NewTimer(l.slowAfter)
	defer t.Stop()
	select {
	case <-c.done:
		if c.reply.err != nil {
			return nil, c
		}
		l.judgeStoreAnswer(started, false)
		return c.reply, c
	case <-t.C:
		l.judgeStoreAnswer(started, true)
		return nil, c
	}
}

// claimStoreCall lets one call at a time test a store that has been answering slowly.
func (l *limiter) claimStoreCall() (probe, ok bool) {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	if l.slowStreak < storeSlowStreak {
		return false, true
	}
	if l.slowProbing {
		return false, false
	}
	l.slowProbing = true
	return true, true
}

func (l *limiter) releaseStoreProbe() {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	l.slowProbing = false
}

// judgeStoreAnswer counts slow answers in a row. A call that started before the last counted one shares
// its stall, so calls that wait together count once.
func (l *limiter) judgeStoreAnswer(started time.Time, slow bool) {
	l.logMu.Lock()
	if !slow {
		l.slowStreak = 0
		l.logMu.Unlock()
		return
	}
	if !started.After(l.lastSlowAt) {
		l.logMu.Unlock()
		return
	}
	l.lastSlowAt = time.Now()
	l.slowStreak++
	trip := l.slowStreak >= storeSlowStreak
	l.logMu.Unlock()
	if trip {
		l.recordStoreFailure(errStoreSlow)
	}
}

// failPolicyIncrMulti mirrors failPolicyGetMulti for a batch increment.
func (l *limiter) failPolicyIncrMulti(entries []counterIncr) ([]int64, bool) {
	if !l.failOpen {
		return nil, false
	}
	v, _ := l.fallback.incrMulti(entries)
	return v, true
}

// storeIncrAndGetMulti is the admission round trip under the same policy. When
// ok is false the caller must refuse the request. degraded means the fallback
// answered; held says which places took entries.
func (l *limiter) storeIncrAndGetMulti(entries []counterIncr, reads []string) (incrVals, readVals []int64, ok, degraded bool, held storeHold) {
	if l.store == nil {
		incrVals, readVals, _ = l.fallback.incrAndGetMulti(entries, reads) // fallback never errors
		return incrVals, readVals, true, false, storeHold{fallback: true}
	}
	var sent *storeCall
	if !l.storeLatched() {
		r, c := l.callStore(storeOpIncrGet, func() *storeReply {
			incr, read, err := l.store.incrAndGetMulti(entries, reads)
			return &storeReply{incr: incr, read: read, err: err}
		})
		if r != nil {
			return r.incr, r.read, true, false, storeHold{store: true}
		}
		sent = c
	}
	incrVals, readVals, ok = l.failPolicyIncrAndGetMulti(entries, reads)
	return incrVals, readVals, ok, ok, storeHold{pending: sent, fallback: ok}
}

// failPolicyIncrAndGetMulti mirrors failPolicyIncrMulti for the fused
// admission round trip.
func (l *limiter) failPolicyIncrAndGetMulti(entries []counterIncr, reads []string) ([]int64, []int64, bool) {
	if !l.failOpen {
		return nil, nil, false
	}
	incrVals, readVals, _ := l.fallback.incrAndGetMulti(entries, reads)
	return incrVals, readVals, true
}

// countAsync writes entries through spawn, off the request path.
func (l *limiter) countAsync(entries []counterIncr) {
	if len(entries) == 0 {
		return
	}
	l.spawn(func() {
		l.storeIncrMulti(entries)
	})
}

// storeDownViolation refuses a request when the store is down and failOpen is
// false, so that a fleet does not run unenforced.
func storeDownViolation() *limitViolation {
	return &limitViolation{message: "limit store unavailable", storeDown: true, kind: eventKindStoreDown}
}

// bucketFor formats t (UTC) at the granularity of window. It is the last key
// component and the "bucket" of history points.
func bucketFor(t time.Time, window string) string {
	u := t.UTC()
	switch window {
	case windowHour:
		return u.Format("2006010215")
	case windowMin:
		return u.Format("200601021504")
	case windowDay:
		return u.Format("20060102")
	case windowMonth:
		return u.Format("200601")
	default:
		// window comes from constants only, so an unknown value is a
		// programming error.
		panic(fmt.Sprintf("llmgateway: bucketFor: unknown window %q", window))
	}
}

// windowBuckets holds the four bucket strings of one instant, computed once per
// call.
type windowBuckets struct {
	min, hour, day, month string
}

// bucketsFor computes t's four window buckets via bucketFor, once each,
// for a caller that needs several of them together.
func bucketsFor(t time.Time) windowBuckets {
	return windowBuckets{
		min:   bucketFor(t, windowMin),
		hour:  bucketFor(t, windowHour),
		day:   bucketFor(t, windowDay),
		month: bucketFor(t, windowMonth),
	}
}

// enforceTTLSet holds the TTL floor of each window.
type enforceTTLSet struct {
	min, hour, day, month time.Duration
}

// enforceTTLsFor returns the TTL floors of all four windows.
func enforceTTLsFor() enforceTTLSet {
	return enforceTTLSet{min: enforceTTLMinWindow, hour: enforceTTLHourWindow, day: enforceTTLDayWindow, month: enforceTTLMonthWindow}
}

// windowKeyForBucket builds llmgw:{kind}:{id}:{metric}:{window}:{bucket}.
func windowKeyForBucket(kind, id, metric, window, bucket string) string {
	return strings.Join([]string{"llmgw", kind, id, metric, window, bucket}, ":")
}

// windowKey is windowKeyForBucket for the bucket of t.
func windowKey(kind, id, metric, window string, t time.Time) string {
	return windowKeyForBucket(kind, id, metric, window, bucketFor(t, window))
}

// windowEnd returns the UTC end of the window bucket that contains t.
func windowEnd(t time.Time, window string) time.Time {
	u := t.UTC()
	switch window {
	case windowHour:
		return time.Date(u.Year(), u.Month(), u.Day(), u.Hour(), 0, 0, 0, time.UTC).Add(time.Hour)
	case windowMin:
		return time.Date(u.Year(), u.Month(), u.Day(), u.Hour(), u.Minute(), 0, 0, time.UTC).Add(time.Minute)
	case windowDay:
		return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
	case windowMonth:
		return time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0)
	default:
		panic(fmt.Sprintf("llmgateway: windowEnd: unknown window %q", window))
	}
}

// retryAfterSeconds rounds up, so that a client does not retry too early.
func retryAfterSeconds(t time.Time, window string) int {
	return int(math.Ceil(windowEnd(t, window).Sub(t.UTC()).Seconds()))
}

// checkAndCountKeysPerScope is the number of increments per scope (req min,
// day, hour), and the stride of incrVals.
const checkAndCountKeysPerScope = 3

// budgetProbe is one token or cost budget to evaluate from the reads of the
// admission round trip.
type budgetProbe struct {
	name     string // e.g. "tokens-per-day" — echoed into the violation message verbatim
	window   string // windowDay or windowMonth; retryAfterSeconds is computed against this
	scopeIdx int    // index into the scopes slice checkAndCount was given
	limit    int64  // already micro-USD for a cost probe (usdToMicros); always > 0
	keyStart int    // index into buildBudgetProbes' own reads slice
	tokens   bool   // true: keyStart/keyStart+1 are tokin/tokout, summed; false: keyStart alone is cost
}

// buildBudgetProbes returns a probe for every set token or cost limit, and the
// keys to read. A limit <= 0 is unlimited and reads nothing. The probe order
// sets the violation precedence: per scope tokens day, tokens month, cost day,
// cost month.
func buildBudgetProbes(scopes []limitScope, now time.Time) ([]budgetProbe, []string) {
	var probes []budgetProbe
	var reads []string
	for i, sc := range scopes {
		if sc.limits == nil {
			continue
		}
		lim := sc.limits
		// Yaegi shares one loop variable between closures, so the closure reads copies.
		idx, kind, id := i, sc.kind, sc.id
		add := func(name, window string, limit int64, tokens bool) {
			if limit <= 0 {
				return
			}
			probes = append(probes, budgetProbe{scopeIdx: idx, name: name, window: window, limit: limit, tokens: tokens, keyStart: len(reads)})
			if tokens {
				reads = append(reads,
					windowKey(kind, id, metricTokIn, window, now),
					windowKey(kind, id, metricTokOut, window, now))
			} else {
				reads = append(reads, windowKey(kind, id, metricCost, window, now))
			}
		}
		add("tokens-per-minute", windowMin, lim.TokensPerMinute, true)
		add("tokens-per-day", windowDay, lim.TokensPerDay, true)
		add("tokens-per-month", windowMonth, lim.TokensPerMonth, true)
		add("cost-per-day", windowDay, usdToMicros(lim.CostPerDayUSD), false)
		add("cost-per-month", windowMonth, usdToMicros(lim.CostPerMonthUSD), false)
	}
	return probes, reads
}

// checkAndCount counts the request in every scope, then returns the first
// violated limit, or nil. It uses one round trip.
//
// Precedence: scopes in the given order; per scope requests per minute,
// requests per day, then the budgets. A fail-closed store gives
// storeDownViolation.
//
// Request limits include this request. Token and cost limits read what
// accountWith recorded before, so one request can pass a budget by its own
// usage: usage is known only after the upstream answers.
//
// On a violation, settleRejection takes the counts back from the other scopes,
// else one user over their limit would lock out the whole group.
func (l *limiter) checkAndCount(scopes []limitScope) *limitViolation {
	v, _ := l.checkAndCountInfo(scopes, 0)
	return v
}

// requestCountEntries returns the request increments of all scopes, in the
// order of checkAndCountKeysPerScope.
func requestCountEntries(scopes []limitScope, wb windowBuckets, et enforceTTLSet) []counterIncr {
	entries := make([]counterIncr, 0, len(scopes)*checkAndCountKeysPerScope)
	for _, sc := range scopes {
		entries = append(entries,
			counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricReq, windowMin, wb.min), delta: 1, ttl: minWindowTTL, enforceTTL: et.min},
			counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricReq, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
			counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricReq, windowHour, wb.hour), delta: 1, ttl: hourWindowTTL, enforceTTL: et.hour},
		)
	}
	return entries
}

// countExempt counts a limit-exempt request in the user's exempt counter and
// in no limit window. It evaluates no limit, so it never refuses, and it
// reserves nothing.
func (l *limiter) countExempt(scopes []limitScope) {
	for _, sc := range scopes {
		if sc.kind != "user" {
			continue
		}
		wb := bucketsFor(l.now())
		l.storeIncrMulti([]counterIncr{{key: windowKeyForBucket(sc.kind, sc.id, metricExempt, windowMonth, wb.month), delta: 1, ttl: monthWindowTTL, enforceTTL: enforceTTLsFor().month}})
		return
	}
}

// checkAndCountInfo is checkAndCount plus the minute-window view of the user
// scope.
//
// A positive reserve adds that many prompt tokens to each tokensPerMinute
// window in the same round trip. The limit compares the value before the
// addition, so concurrent requests cannot all pass on one stale reading. The
// reservation goes into scopes[i].resv of the caller's slice; accountWith, a
// rejection or releaseReservations takes it back. A scope without
// tokensPerMinute reserves nothing.
func (l *limiter) checkAndCountInfo(scopes []limitScope, reserve int64) (*limitViolation, *rateInfo) {
	now := l.now()
	wb := bucketsFor(now)
	et := enforceTTLsFor()

	entries := requestCountEntries(scopes, wb, et)
	// Last-seen is not in this batch, so that a rejected request does not move
	// it (recordLastSeen).
	probes, reads := buildBudgetProbes(scopes, now)

	var resvIdx []int
	if reserve > 0 {
		for i := range scopes {
			if scopes[i].limits == nil || scopes[i].limits.TokensPerMinute <= 0 {
				continue
			}
			if resvIdx == nil {
				resvIdx = make([]int, len(scopes))
				for j := range resvIdx {
					resvIdx[j] = -1
				}
			}
			sc := scopes[i]
			scopes[i].resv = &tpmReservation{bucket: wb.min, amount: reserve}
			resvIdx[i] = len(entries)
			entries = append(entries, counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricTokIn, windowMin, wb.min), delta: reserve, ttl: minWindowTTL, enforceTTL: et.min})
		}
	}

	incrVals, readVals, ok, degraded, held := l.storeIncrAndGetMulti(entries, reads)
	if !ok || len(incrVals) != len(entries) || len(readVals) != len(reads) {
		for i := range scopes {
			scopes[i].resv = nil
		}
		l.rejections.increment(rejectionScopeStoreDown, rejectionScopeStoreDown)
		return storeDownViolation(), nil
	}

	for i := range scopes {
		if scopes[i].resv != nil {
			scopes[i].resv.hold = held
		}
	}

	// probeUsed returns a budget probe's usage including this request's own
	// reservation.
	probeUsed := func(p budgetProbe) int64 {
		used := readVals[p.keyStart]
		if p.tokens {
			used += readVals[p.keyStart+1]
		}
		if p.window == windowMin && resvIdx != nil && resvIdx[p.scopeIdx] >= 0 {
			used = incrVals[resvIdx[p.scopeIdx]] + readVals[p.keyStart+1]
		}
		return used
	}

	userIdx := -1
	for i, sc := range scopes {
		if sc.limits != nil && sc.kind == "user" {
			userIdx = i
			break
		}
	}
	infoFor := func(v *limitViolation, violatedIdx int) *rateInfo {
		if userIdx < 0 {
			return nil
		}
		minCount := incrVals[userIdx*checkAndCountKeysPerScope]
		if v != nil && violatedIdx != userIdx {
			// settleRejection rolled this request's count back off the user scope.
			minCount--
		}
		var tokUsed int64
		for _, p := range probes {
			if p.scopeIdx == userIdx && p.window == windowMin {
				tokUsed = probeUsed(p)
			}
		}
		if v != nil && scopes[userIdx].resv != nil {
			tokUsed -= scopes[userIdx].resv.amount
			if tokUsed < 0 {
				tokUsed = 0
			}
		}
		info := buildRateInfo(scopes[userIdx], minCount, tokUsed, now)
		if v != nil {
			info.refuse(v, now)
		}
		return info
	}
	for i, sc := range scopes {
		if sc.limits == nil {
			continue
		}
		minCount := incrVals[i*checkAndCountKeysPerScope]
		dayCount := incrVals[i*checkAndCountKeysPerScope+1]
		// The third value, req:hour, is stats only.
		if v := requestLimitViolation(sc, "requests-per-minute", sc.limits.RequestsPerMinute, minCount, windowMin, now); v != nil {
			l.rejections.increment(sc.kind, sc.id)
			l.settleRejection(entries, held, i, scopes, wb, et)
			return v, infoFor(v, i)
		}
		if v := requestLimitViolation(sc, "requests-per-day", sc.limits.RequestsPerDay, dayCount, windowDay, now); v != nil {
			l.rejections.increment(sc.kind, sc.id)
			l.settleRejection(entries, held, i, scopes, wb, et)
			return v, infoFor(v, i)
		}
		for _, p := range probes {
			if p.scopeIdx != i {
				continue
			}
			used := probeUsed(p)
			if p.window == windowMin && resvIdx != nil && resvIdx[i] >= 0 {
				used -= scopes[i].resv.amount
			}
			if used < p.limit {
				continue
			}
			l.rejections.increment(sc.kind, sc.id)
			l.settleRejection(entries, held, i, scopes, wb, et)
			v := &limitViolation{
				limit:      p.name,
				message:    fmt.Sprintf("%s %q exceeded %s budget", sc.kind, sc.id, p.name),
				retryAfter: retryAfterSeconds(now, p.window),
				kind:       eventKindBudget,
			}
			return v, infoFor(v, i)
		}
	}
	if degraded {
		l.countFailOpen()
	}
	return nil, infoFor(nil, -1)
}

// recordLastSeen writes last-seen asynchronously. Call it only for an admitted
// request.
func (l *limiter) recordLastSeen(scopes []limitScope, now time.Time) {
	l.countAsync(l.lastSeenEntries(scopes, now))
}

// lastSeenEntries returns the last-seen writes of the user and group scopes,
// throttled per replica; nil when admin stats are off. It has no TTL floor: the
// fallback may expire it early.
func (l *limiter) lastSeenEntries(scopes []limitScope, now time.Time) []counterIncr {
	if !l.statsAdmin {
		return nil
	}
	var out []counterIncr
	for _, sc := range scopes {
		if sc.kind != "user" && sc.kind != "group" {
			continue
		}
		if !l.lastSeen.due(sc.kind, sc.id, now) {
			continue
		}
		out = append(out, counterIncr{key: lastSeenKey(sc.kind, sc.id), delta: now.Unix(), ttl: monthWindowTTL, absolute: true})
	}
	return out
}

// settleRejection takes back the request increments of every scope except
// violatedIdx, returns token reservations, and counts the rejection for the
// violated scope and total, all in one write. A refund goes only to the places
// that hold the amount.
func (l *limiter) settleRejection(entries []counterIncr, held storeHold, violatedIdx int, scopes []limitScope, wb windowBuckets, et enforceTTLSet) {
	refunds := make([]reservationRefund, 0, len(scopes)*(checkAndCountKeysPerScope+1))
	totalPresent := false
	for i, sc := range scopes {
		if i == violatedIdx {
			continue
		}
		for k := 0; k < checkAndCountKeysPerScope; k++ {
			e := entries[i*checkAndCountKeysPerScope+k]
			refunds = append(refunds, reservationRefund{hold: held, entry: counterIncr{key: e.key, delta: -e.delta, ttl: e.ttl, enforceTTL: e.enforceTTL}})
		}
		if sc.kind == totalScopeKind && sc.id == totalScopeID {
			totalPresent = true
		}
	}
	// A refused request returns its reservations on every scope, also the
	// violated one.
	for _, sc := range scopes {
		if sc.resv != nil && sc.resv.claim() {
			refunds = append(refunds, sc.resv.refund(sc, et))
		}
	}
	comp := make([]counterIncr, 0, 5)
	violated := scopes[violatedIdx]
	comp = append(comp, rejectionCounterIncr(violated.kind, violated.id, windowDay, wb.day, et.day))
	if totalPresent {
		comp = append(comp, rejectionCounterIncr(totalScopeKind, totalScopeID, windowDay, wb.day, et.day))
	}
	if l.store != nil {
		comp = append(comp, rejectionCounterIncr(violated.kind, violated.id, windowMonth, wb.month, et.month))
	}
	// Hourly rejections go in the same batch.
	if l.statsAdmin {
		comp = append(comp, rejectionCounterIncr(violated.kind, violated.id, windowHour, wb.hour, et.hour))
		if totalPresent {
			comp = append(comp, rejectionCounterIncr(totalScopeKind, totalScopeID, windowHour, wb.hour, et.hour))
		}
	}
	if !l.storeSettle(comp, refunds) {
		l.logf("limits: the store did not take the rollback/rejection-accounting batch after a rejection; other scopes' req:min/day/hour counters may be over-counted by 1, and rejectionsPerDay may undercount, for the current window")
	}
}

// rejectionCounterIncr builds one rej increment for window: day always, hour
// with admin stats, month only with a store (read by /metrics).
func rejectionCounterIncr(kind, id, window, bucket string, enforceTTL time.Duration) counterIncr {
	ttl := dayWindowTTL
	switch window {
	case windowHour:
		ttl = hourWindowTTL
	case windowMonth:
		ttl = monthWindowTTL
	}
	return counterIncr{key: windowKeyForBucket(kind, id, metricRej, window, bucket), delta: 1, ttl: ttl, enforceTTL: enforceTTL}
}

// requestLimitViolation reports a violation when count (already
// incremented for this request) exceeds limit. limit<=0 means unlimited.
func requestLimitViolation(sc limitScope, name string, limit, count int64, window string, now time.Time) *limitViolation {
	if limit <= 0 || count <= limit {
		return nil
	}
	return &limitViolation{
		limit:      name,
		message:    fmt.Sprintf("%s %q exceeded %s limit (%d)", sc.kind, sc.id, name, limit),
		retryAfter: retryAfterSeconds(now, window),
		kind:       eventKindRateLimit,
	}
}

// accountExtras holds the facts of one call that are not scopes: what
// accountWith records beside the usage. Nothing is admitted or budgeted against
// them.
type accountExtras struct {
	// provider is the serving provider, for latency buckets.
	provider string
	// failoverFrom is the provider that failed before this candidate.
	failoverFrom string
	// cachedModel is the canonical id of a replay, which has no model scope.
	cachedModel string
	// provenance is a completed candidate's usage provenance (empty for none);
	// with a store, accountWith mirrors it, and provenanceTokens, into the
	// shared month counters.
	provenance string
	// calibration is the shared token-calibrator counters of this call; accountWith adds them only with a store.
	calibration []counterIncr
	// promptCacheSaved is the micro-USD the provider prompt cache saved this call.
	promptCacheSaved int64
	provenanceTokens int64
	// lat and hasLat hold the latency sample of the upstream body; hasLat false
	// means none.
	lat    latencySample
	hasLat bool
	// cacheMiss means a cache lookup for this candidate missed. A hit uses
	// recordCacheHit.
	cacheMiss bool
	// responseCacheHit marks a gateway-cache replay: no provider prompt cache was involved.
	responseCacheHit bool
	// noModelHistograms skips the latency and user x model counters.
	// Passthrough sets it: its model id comes from the upstream reply, not from
	// a configured catalogue, and nothing reads those keys.
	noModelHistograms bool
}

// accountWith adds the usage and cost to every scope in one batch, and the
// extra counters of x. Zero values are not written. A fail-closed store drops
// the whole sample, so that it is not counted twice after recovery.
func (l *limiter) accountWith(scopes []limitScope, u usage, costMicros int64, x accountExtras) {
	now := l.now()
	wb := bucketsFor(now)
	et := enforceTTLsFor()

	// Security: usage comes verbatim from the upstream body and is written as
	// an increment. A negative value would lower a counter and disable the
	// budgets. An absurd value would block them until the window expires (400
	// days). Drop each out-of-range figure separately, and log it.
	if u.prompt > maxUsageTokensPerRequest || u.completion > maxUsageTokensPerRequest || costMicros > maxCostMicrosPerRequest {
		l.logf("%s", fmt.Sprintf("limits: dropping implausible usage reported by an upstream (prompt=%d completion=%d costMicros=%d)", u.prompt, u.completion, costMicros))
		if u.prompt > maxUsageTokensPerRequest {
			u.prompt = 0
		}
		if u.completion > maxUsageTokensPerRequest {
			u.completion = 0
		}
		if costMicros > maxCostMicrosPerRequest {
			costMicros = 0
		}
	}
	if u.prompt < 0 || u.completion < 0 || costMicros < 0 {
		l.logf("%s", fmt.Sprintf("limits: dropping negative usage reported by an upstream (prompt=%d completion=%d costMicros=%d); these counters are increment-only", u.prompt, u.completion, costMicros))
		if u.prompt < 0 {
			u.prompt = 0
		}
		if u.completion < 0 {
			u.completion = 0
		}
		if costMicros < 0 {
			costMicros = 0
		}
	}

	l.modelCosts.add(x.provider, scopes, x.cachedModel, u, costMicros)

	var pcRead, pcWrite, pcSave int64
	if !x.responseCacheHit {
		pcRead, pcWrite, _ = splitPromptTokens(u)
		pcSave = x.promptCacheSaved
		if pcSave < 0 || pcSave > maxCostMicrosPerRequest {
			pcSave = 0
		}
	}
	entries := make([]counterIncr, 0, len(scopes)*12+16)
	var refunds []reservationRefund
	userScopeCount := 0
	var userScopeID string
	hasModelScope := false
	var modelCanonical string
	for _, sc := range scopes {
		if sc.kind == "user" {
			userScopeCount++
			userScopeID = sc.id
		}
		if sc.kind == kindModel {
			hasModelScope = true
			modelCanonical = sc.id
		}
		if sc.noCount {
			continue
		}
		// The model scope is resolved after the response (failover can change
		// the server), so its request count is written here, also with zero
		// usage. Admission never writes it.
		if sc.kind == kindModel {
			entries = append(entries,
				counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricReq, windowHour, wb.hour), delta: 1, ttl: hourWindowTTL, enforceTTL: et.hour},
				counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricReq, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
				counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricReq, windowMonth, wb.month), delta: 1, ttl: monthWindowTTL, enforceTTL: et.month},
			)
		}
		// The per-minute token window is read only by a tokensPerMinute
		// limit, so it is written only for scopes that set one.
		if sc.limits != nil && sc.limits.TokensPerMinute > 0 {
			mp := u.minutePrompt()
			if sc.resv != nil && sc.resv.claim() {
				refunds = append(refunds, sc.resv.refund(sc, et))
			}
			if mp != 0 {
				entries = append(entries, counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricTokIn, windowMin, wb.min), delta: mp, ttl: minWindowTTL, enforceTTL: et.min})
			}
			if u.completion != 0 {
				entries = append(entries, counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricTokOut, windowMin, wb.min), delta: u.completion, ttl: minWindowTTL, enforceTTL: et.min})
			}
		}
		if u.prompt != 0 {
			entries = append(entries,
				counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricTokIn, windowHour, wb.hour), delta: u.prompt, ttl: hourWindowTTL, enforceTTL: et.hour},
				counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricTokIn, windowDay, wb.day), delta: u.prompt, ttl: dayWindowTTL, enforceTTL: et.day},
				counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricTokIn, windowMonth, wb.month), delta: u.prompt, ttl: monthWindowTTL, enforceTTL: et.month},
			)
		}
		// Only the model scope is ever read (admin usage/models).
		if sc.kind == kindModel {
			entries = appendPromptCacheEntries(entries, sc, pcRead, pcWrite, pcSave, wb, et)
		}
		if u.completion != 0 {
			entries = append(entries,
				counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricTokOut, windowHour, wb.hour), delta: u.completion, ttl: hourWindowTTL, enforceTTL: et.hour},
				counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricTokOut, windowDay, wb.day), delta: u.completion, ttl: dayWindowTTL, enforceTTL: et.day},
				counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricTokOut, windowMonth, wb.month), delta: u.completion, ttl: monthWindowTTL, enforceTTL: et.month},
			)
		}
		if costMicros != 0 {
			entries = append(entries,
				counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricCost, windowHour, wb.hour), delta: costMicros, ttl: hourWindowTTL, enforceTTL: et.hour},
				counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricCost, windowDay, wb.day), delta: costMicros, ttl: dayWindowTTL, enforceTTL: et.day},
				counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricCost, windowMonth, wb.month), delta: costMicros, ttl: monthWindowTTL, enforceTTL: et.month},
			)
		}
	}

	// User x model (opt-in): only with exactly one user scope and a known
	// model. Day and month only; req is written also with zero usage.
	if l.statsUserModel && userScopeCount == 1 && hasModelScope && !x.noModelHistograms {
		id := userModelScopeID(userScopeID, modelCanonical)
		entries = append(entries,
			counterIncr{key: windowKeyForBucket(kindUserModel, id, metricReq, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
			counterIncr{key: windowKeyForBucket(kindUserModel, id, metricReq, windowMonth, wb.month), delta: 1, ttl: monthWindowTTL, enforceTTL: et.month},
		)
		if u.prompt != 0 {
			entries = append(entries,
				counterIncr{key: windowKeyForBucket(kindUserModel, id, metricTokIn, windowDay, wb.day), delta: u.prompt, ttl: dayWindowTTL, enforceTTL: et.day},
				counterIncr{key: windowKeyForBucket(kindUserModel, id, metricTokIn, windowMonth, wb.month), delta: u.prompt, ttl: monthWindowTTL, enforceTTL: et.month},
			)
		}
		if u.completion != 0 {
			entries = append(entries,
				counterIncr{key: windowKeyForBucket(kindUserModel, id, metricTokOut, windowDay, wb.day), delta: u.completion, ttl: dayWindowTTL, enforceTTL: et.day},
				counterIncr{key: windowKeyForBucket(kindUserModel, id, metricTokOut, windowMonth, wb.month), delta: u.completion, ttl: monthWindowTTL, enforceTTL: et.month},
			)
		}
		if costMicros != 0 {
			entries = append(entries,
				counterIncr{key: windowKeyForBucket(kindUserModel, id, metricCost, windowDay, wb.day), delta: costMicros, ttl: dayWindowTTL, enforceTTL: et.day},
				counterIncr{key: windowKeyForBucket(kindUserModel, id, metricCost, windowMonth, wb.month), delta: costMicros, ttl: monthWindowTTL, enforceTTL: et.month},
			)
		}
	}

	// Count the failover against the previous provider.
	if x.failoverFrom != "" && l.statsAdmin {
		entries = append(entries,
			counterIncr{key: windowKeyForBucket(kindProvider, x.failoverFrom, metricFover, windowHour, wb.hour), delta: 1, ttl: hourWindowTTL, enforceTTL: et.hour},
			counterIncr{key: windowKeyForBucket(kindProvider, x.failoverFrom, metricFover, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
		)
	}

	// Latency (opt-in): buckets of the provider and of the model; TTFB only
	// when the sample has it.
	if x.provenance != "" && l.store != nil {
		entries = append(entries, provenanceEntries(x.provider, x.provenance, x.provenanceTokens, wb.month)...)
	}

	if l.store != nil && len(x.calibration) > 0 {
		entries = append(entries, x.calibration...)
	}

	if x.hasLat && l.statsLatency {
		if x.provider != "" {
			entries = append(entries, latencyCounterEntries(kindProvider, x.provider, x.lat, wb, et, l.store != nil)...)
		}
		if hasModelScope && !x.noModelHistograms {
			entries = append(entries, latencyCounterEntries(kindModel, modelCanonical, x.lat, wb, et, l.store != nil)...)
		}
	}

	// Cache miss: total by hour and day, model by day.
	if x.cacheMiss && l.statsAdmin {
		entries = append(entries,
			counterIncr{key: windowKeyForBucket(totalScopeKind, totalScopeID, metricCmiss, windowHour, wb.hour), delta: 1, ttl: hourWindowTTL, enforceTTL: et.hour},
			counterIncr{key: windowKeyForBucket(totalScopeKind, totalScopeID, metricCmiss, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
		)
		if hasModelScope {
			entries = append(entries, counterIncr{key: windowKeyForBucket(kindModel, modelCanonical, metricCmiss, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day})
		}
	}

	if len(entries) == 0 && len(refunds) == 0 {
		return // every metric was zero for every scope, and no extra was set — nothing to write
	}
	l.storeSettle(entries, refunds) // accountWith has no error return
}

// latencyCounterEntries returns the hour and day latency bucket increments of
// (kind, id), with TTFB when present. fleet adds the sum counters, which only a
// shared store reads.
func latencyCounterEntries(kind, id string, lat latencySample, wb windowBuckets, et enforceTTLSet, fleet bool) []counterIncr {
	durIdx, _ := latencyBucketIndex(lat.duration)
	durMetric := latencyDurationMetric(durIdx)
	out := []counterIncr{
		{key: windowKeyForBucket(kind, id, durMetric, windowHour, wb.hour), delta: 1, ttl: hourWindowTTL, enforceTTL: et.hour},
		{key: windowKeyForBucket(kind, id, durMetric, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
	}
	if lat.hasTTFB {
		ttfbIdx, _ := latencyBucketIndex(lat.ttfb)
		ttfbMetric := latencyTTFBMetric(ttfbIdx)
		out = append(out,
			counterIncr{key: windowKeyForBucket(kind, id, ttfbMetric, windowHour, wb.hour), delta: 1, ttl: hourWindowTTL, enforceTTL: et.hour},
			counterIncr{key: windowKeyForBucket(kind, id, ttfbMetric, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
		)
	}
	if !fleet {
		return out
	}
	return append(out, fleetLatencyEntries(kind, id, lat, wb, et)...)
}

// recordCacheHit counts a cache hit and the cost it saved: total by hour and
// day, model by day. It runs asynchronously, after the response.
func (l *limiter) recordCacheHit(canonical string, savedMicros int64) {
	if !l.statsAdmin {
		return
	}
	now := l.now()
	wb := bucketsFor(now)
	et := enforceTTLsFor()
	entries := []counterIncr{
		{key: windowKeyForBucket(totalScopeKind, totalScopeID, metricChit, windowHour, wb.hour), delta: 1, ttl: hourWindowTTL, enforceTTL: et.hour},
		{key: windowKeyForBucket(totalScopeKind, totalScopeID, metricChit, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
	}
	if savedMicros != 0 {
		entries = append(entries,
			counterIncr{key: windowKeyForBucket(totalScopeKind, totalScopeID, metricCsave, windowHour, wb.hour), delta: savedMicros, ttl: hourWindowTTL, enforceTTL: et.hour},
			counterIncr{key: windowKeyForBucket(totalScopeKind, totalScopeID, metricCsave, windowDay, wb.day), delta: savedMicros, ttl: dayWindowTTL, enforceTTL: et.day},
		)
	}
	if canonical != "" {
		entries = append(entries, counterIncr{key: windowKeyForBucket(kindModel, canonical, metricChit, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day})
		if savedMicros != 0 {
			entries = append(entries, counterIncr{key: windowKeyForBucket(kindModel, canonical, metricCsave, windowDay, wb.day), delta: savedMicros, ttl: dayWindowTTL, enforceTTL: et.day})
		}
	}
	l.countAsync(entries)
}

// recordUnpriced402 counts a refusal of an unpriced model under a cost budget,
// total and per model, asynchronously.
func (l *limiter) recordUnpriced402(canonical string) {
	if !l.statsAdmin {
		return
	}
	now := l.now()
	wb := bucketsFor(now)
	et := enforceTTLsFor()
	entries := []counterIncr{
		{key: windowKeyForBucket(totalScopeKind, totalScopeID, metricR402, windowHour, wb.hour), delta: 1, ttl: hourWindowTTL, enforceTTL: et.hour},
		{key: windowKeyForBucket(totalScopeKind, totalScopeID, metricR402, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
	}
	if canonical != "" {
		entries = append(entries,
			counterIncr{key: windowKeyForBucket(kindModel, canonical, metricR402, windowHour, wb.hour), delta: 1, ttl: hourWindowTTL, enforceTTL: et.hour},
			counterIncr{key: windowKeyForBucket(kindModel, canonical, metricR402, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
		)
	}
	l.countAsync(entries)
}

// countTargetRequestsBy counts one request on each MCP or agent target scope
// (min, hour, day, month) in one batch. kind is in the key, so a target never
// shares a counter with a user. Targets have no limits, so this is accounting
// only, after admission. With admin stats on and a caller, it also counts
// target x caller (day, month). The federated tools/list counts every server it
// attempts.
func (l *limiter) countTargetRequestsBy(caller string, scopes []limitScope) {
	if len(scopes) == 0 {
		return
	}
	now := l.now()
	wb := bucketsFor(now)
	et := enforceTTLsFor()
	entries := make([]counterIncr, 0, len(scopes)*6)
	for _, sc := range scopes {
		entries = append(entries,
			counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricReq, windowMin, wb.min), delta: 1, ttl: minWindowTTL, enforceTTL: et.min},
			counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricReq, windowHour, wb.hour), delta: 1, ttl: hourWindowTTL, enforceTTL: et.hour},
			counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricReq, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
			counterIncr{key: windowKeyForBucket(sc.kind, sc.id, metricReq, windowMonth, wb.month), delta: 1, ttl: monthWindowTTL, enforceTTL: et.month},
		)
		if caller != "" && l.statsAdmin {
			id := targetCallerScopeID(sc.kind, sc.id, caller)
			entries = append(entries,
				counterIncr{key: windowKeyForBucket(kindTargetCaller, id, metricReq, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
				counterIncr{key: windowKeyForBucket(kindTargetCaller, id, metricReq, windowMonth, wb.month), delta: 1, ttl: monthWindowTTL, enforceTTL: et.month},
			)
		}
	}
	l.storeIncrMulti(entries)
}

// countTargetRequestBy is countTargetRequestsBy for one target.
func (l *limiter) countTargetRequestBy(caller, kind, id string) {
	l.countTargetRequestsBy(caller, []limitScope{{kind: kind, id: id}})
}

// targetCounterKeysPerScope is the number of keys per target, and the stride of
// targetUsage.
const targetCounterKeysPerScope = 3

// targetUsageKeys returns the minute, day and month request keys, in the field
// order of targetCounters.
func targetUsageKeys(kind, id string, now time.Time) []string {
	return []string{
		windowKey(kind, id, metricReq, windowMin, now),
		windowKey(kind, id, metricReq, windowDay, now),
		windowKey(kind, id, metricReq, windowMonth, now),
	}
}

// targetCounters are the request counts of one MCP server or agent.
type targetCounters struct {
	requestsPerMinute int64
	requestsPerDay    int64
	requestsPerMonth  int64
}

// targetUsage reads all targets in one round trip, in order. A fail-closed or
// latched store gives zeros, which is acceptable because targets have no
// limits.
func (l *limiter) targetUsage(scopes []limitScope) []targetCounters {
	out := make([]targetCounters, len(scopes))
	if len(scopes) == 0 {
		return out
	}

	now := l.now()
	allKeys := make([]string, 0, len(scopes)*targetCounterKeysPerScope)
	for _, sc := range scopes {
		allKeys = append(allKeys, targetUsageKeys(sc.kind, sc.id, now)...)
	}

	vals, ok := l.storeGetMulti(allKeys)
	if !ok || len(vals) != len(allKeys) || l.configuredStoreDown() {
		return out // zero-value counters; see doc comment above
	}

	for i := range scopes {
		v := vals[i*targetCounterKeysPerScope : i*targetCounterKeysPerScope+targetCounterKeysPerScope]
		out[i] = targetCounters{requestsPerMinute: v[0], requestsPerDay: v[1], requestsPerMonth: v[2]}
	}
	return out
}

// kindProvider and kindProviderModel are the scope kinds of the upstream
// outcome counters. The kind is in the key, so a provider never shares a
// counter with a user or target of the same name.
const (
	kindProvider      = "prov"
	kindProviderModel = "provmodel"
)

// kindModel is the usage scope of the serving model, with id "provider/model",
// because two providers can serve one id at different prices. kindProviderModel
// counts attempts; kindModel counts delivered usage.
const kindModel = "model"

// Maximum that one upstream reply may add to a token or cost counter: 2^30
// tokens, 2^40 micro-USD (about 1.1 million USD).
const (
	maxUsageTokensPerRequest = 1 << 30
	maxCostMicrosPerRequest  = 1 << 40
)

// maxModelScopeIDLen bounds the id that withModelScope accepts. Security: the
// upstream body can put up to 4MiB there.
const maxModelScopeIDLen = 256

// withModelScope returns a copy of scopes plus the model scope of canonical
// ("provider/model"). It copies, because the caller's slice is shared. An empty
// id or "provider/" adds nothing.
func withModelScope(scopes []limitScope, canonical string) []limitScope {
	if canonical == "" || canonical[len(canonical)-1] == '/' {
		return scopes
	}
	// Security: on passthrough the model id is read verbatim from the upstream
	// body, and each distinct id creates counter keys, some kept 400 days.
	// Bound its length and characters here, the one path of all model scopes. A
	// bad id drops the model scope only.
	if len(canonical) > maxModelScopeIDLen {
		return scopes
	}
	for i := 0; i < len(canonical); i++ {
		if canonical[i] < 0x20 || canonical[i] == 0x7f {
			return scopes
		}
	}
	out := make([]limitScope, len(scopes), len(scopes)+1)
	copy(out, scopes)
	return append(out, limitScope{kind: kindModel, id: canonical})
}

// scopesHaveCostBudget reports whether any scope has a cost limit. Security: an
// unpriced model never writes cost, so such a budget would never fire. Token
// and request limits still work.
func scopesHaveCostBudget(scopes []limitScope) bool {
	for _, sc := range scopes {
		if sc.limits == nil {
			continue
		}
		if usdToMicros(sc.limits.CostPerDayUSD) > 0 || usdToMicros(sc.limits.CostPerMonthUSD) > 0 {
			return true
		}
	}
	return false
}

// Upstream attempt counters; fail counts provider faults only.
const (
	metricProvAttempt = "attempt"
	metricProvFail    = "fail"
)

// providerModelScopeID returns "provider/model". It is unambiguous although
// model can contain "/": a provider name cannot.
func providerModelScopeID(provider, model string) string {
	return provider + "/" + model
}

// matchesSentinel reports whether err is or wraps sentinel, with errors.Is.
//
// Yaegi: do not walk the chain with locally declared Unwrap interfaces. A
// comma-ok assertion of a compiled value (*fmt.wrapErrors, *url.Error) to an
// interpreted interface silently returns false. Compiled tests do not see it.
//
// errors.Is is safe only while every err here is compiled: never wrap an
// upstream error in a plugin-declared type before it gets here. The timeout
// probe in tools/yaegi-check is the only test that sees this failure.
func matchesSentinel(err, sentinel error) bool {
	return errors.Is(err, sentinel)
}

// isDeadlineExceeded reports whether err is or wraps context.DeadlineExceeded.
// isTransient does not retry it, but it is a provider fault for health
// accounting. context.Canceled is the client leaving and does not match.
func isDeadlineExceeded(err error) bool {
	return matchesSentinel(err, context.DeadlineExceeded)
}

// recordProviderAttempt counts one upstream HTTP attempt for provider, and for
// (provider, model) when model is not empty; passthrough passes "". Each retry
// is one attempt.
//
// A failure is isTransient (connection error, 429, 5xx) or a gateway deadline.
// Other 4xx and a client cancel count as attempts only.
//
// The provider scope is written by minute and day, the model scope by day. The
// write is asynchronous (spawn).
func (l *limiter) recordProviderAttempt(provider, model string, resp *http.Response, err error) {
	if provider == "" {
		return
	}
	now := l.now()
	wb := bucketsFor(now)
	et := enforceTTLsFor()
	fail := isTransient(resp, err) || isDeadlineExceeded(err)
	// timeout is a subset of fail: gateway deadline or stalled stream. Classify
	// as recordUpstreamEvent does.
	timeout := matchesSentinel(err, errProviderTimeout) || isDeadlineExceeded(err)

	entries := make([]counterIncr, 0, 14)
	entries = append(entries,
		counterIncr{key: windowKeyForBucket(kindProvider, provider, metricProvAttempt, windowMin, wb.min), delta: 1, ttl: minWindowTTL, enforceTTL: et.min},
		counterIncr{key: windowKeyForBucket(kindProvider, provider, metricProvAttempt, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
	)
	if fail {
		entries = append(entries,
			counterIncr{key: windowKeyForBucket(kindProvider, provider, metricProvFail, windowMin, wb.min), delta: 1, ttl: minWindowTTL, enforceTTL: et.min},
			counterIncr{key: windowKeyForBucket(kindProvider, provider, metricProvFail, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
		)
	}
	if model != "" {
		// Day only: no reader of the minute keys of a model scope exists.
		id := providerModelScopeID(provider, model)
		entries = append(entries,
			counterIncr{key: windowKeyForBucket(kindProviderModel, id, metricProvAttempt, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
		)
		if fail {
			entries = append(entries,
				counterIncr{key: windowKeyForBucket(kindProviderModel, id, metricProvFail, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
			)
		}
	}

	// With admin stats: hourly attempt and fail, plus provider timeouts, in the
	// same batch.
	if l.statsAdmin {
		entries = append(entries,
			counterIncr{key: windowKeyForBucket(kindProvider, provider, metricProvAttempt, windowHour, wb.hour), delta: 1, ttl: hourWindowTTL, enforceTTL: et.hour},
		)
		if fail {
			entries = append(entries,
				counterIncr{key: windowKeyForBucket(kindProvider, provider, metricProvFail, windowHour, wb.hour), delta: 1, ttl: hourWindowTTL, enforceTTL: et.hour},
			)
		}
		if model != "" {
			id := providerModelScopeID(provider, model)
			entries = append(entries,
				counterIncr{key: windowKeyForBucket(kindProviderModel, id, metricProvAttempt, windowHour, wb.hour), delta: 1, ttl: hourWindowTTL, enforceTTL: et.hour},
			)
			if fail {
				entries = append(entries,
					counterIncr{key: windowKeyForBucket(kindProviderModel, id, metricProvFail, windowHour, wb.hour), delta: 1, ttl: hourWindowTTL, enforceTTL: et.hour},
				)
			}
		}
		if timeout {
			entries = append(entries,
				counterIncr{key: windowKeyForBucket(kindProvider, provider, metricProvTimeout, windowHour, wb.hour), delta: 1, ttl: hourWindowTTL, enforceTTL: et.hour},
				counterIncr{key: windowKeyForBucket(kindProvider, provider, metricProvTimeout, windowDay, wb.day), delta: 1, ttl: dayWindowTTL, enforceTTL: et.day},
			)
		}
	}
	l.countAsync(entries)
}

// Keys per scope: provider has attempt and fail by minute and day; (provider,
// model) by day only, to save reads on each dashboard poll.
const (
	providerCounterKeysPerScope      = 4
	providerModelCounterKeysPerScope = 2
)

// providerCounterKeys returns the keys of one scope, in the field order of
// providerCounters.
func providerCounterKeys(kind, id string, now time.Time) []string {
	if kind == kindProviderModel {
		return []string{
			windowKey(kind, id, metricProvAttempt, windowDay, now),
			windowKey(kind, id, metricProvFail, windowDay, now),
		}
	}
	return []string{
		windowKey(kind, id, metricProvAttempt, windowMin, now),
		windowKey(kind, id, metricProvFail, windowMin, now),
		windowKey(kind, id, metricProvAttempt, windowDay, now),
		windowKey(kind, id, metricProvFail, windowDay, now),
	}
}

// providerCounters are the attempt and failure counts of a provider or
// (provider, model). The minute fields of a model scope are always 0 and mean
// nothing.
type providerCounters struct {
	attemptsMinute int64
	failuresMinute int64
	attemptsDay    int64
	failuresDay    int64
	// storeDown means the read failed; the zeros are not real. Callers must
	// skip the entry, else Prometheus reads a counter reset and then a false
	// spike.
	storeDown bool
}

// providerUsage reads all scopes in one round trip, in order. It slices by
// running offset, because the two kinds have different key counts.
func (l *limiter) providerUsage(scopes []limitScope) []providerCounters {
	out := make([]providerCounters, len(scopes))
	if len(scopes) == 0 {
		return out
	}

	now := l.now()
	allKeys := make([]string, 0, len(scopes)*providerCounterKeysPerScope)
	offsets := make([]int, len(scopes))
	for i, sc := range scopes {
		offsets[i] = len(allKeys)
		allKeys = append(allKeys, providerCounterKeys(sc.kind, sc.id, now)...)
	}

	vals, ok := l.storeGetMulti(allKeys)
	// configuredStoreDown covers the fail-open case, where ok stays true.
	if !ok || len(vals) != len(allKeys) || l.configuredStoreDown() {
		for i := range out {
			out[i] = providerCounters{storeDown: true}
		}
		return out
	}

	for i, sc := range scopes {
		start := offsets[i]
		if sc.kind == kindProviderModel {
			out[i] = providerCounters{attemptsDay: vals[start], failuresDay: vals[start+1]}
			continue
		}
		out[i] = providerCounters{
			attemptsMinute: vals[start],
			failuresMinute: vals[start+1],
			attemptsDay:    vals[start+2],
			failuresDay:    vals[start+3],
		}
	}
	return out
}

// usageKeysPerScope is the number of keys of usageWindowKeys; keep them in
// step.
const usageKeysPerScope = 13

// scopeUsage holds the current counters of one user, group or total scope. A
// token limit applies to input plus output.
type scopeUsage struct {
	kind               string // "user", "group", or "total", mirroring limitScope.kind
	id                 string
	requestsPerMinute  int64
	requestsPerDay     int64
	tokensInPerDay     int64
	tokensInPerMonth   int64
	tokensOutPerDay    int64
	tokensOutPerMonth  int64
	costPerDayMicros   int64
	costPerMonthMicros int64
	// rejectionsPerDay counts refused requests; the other fields count admitted
	// ones.
	rejectionsPerDay int64
	// lastSeen is in unix seconds; 0 means never or unknown.
	lastSeen int64
	// exemptPerMonth is the scope's limit-exempt request count this month.
	exemptPerMonth int64
	// tokensPerMinute is the minute-window uncached input plus output; 0 for scopes with no tokensPerMinute limit (nothing is written).
	tokensPerMinute int64
	// storeDown means a read failed; the zero values are not real.
	storeDown bool
}

// usageWindowKeys returns the keys of sc in the field order of scopeUsage. The
// last-seen key has no window.
func usageWindowKeys(sc limitScope, now time.Time) []string {
	return []string{
		windowKey(sc.kind, sc.id, metricReq, windowMin, now),
		windowKey(sc.kind, sc.id, metricReq, windowDay, now),
		windowKey(sc.kind, sc.id, metricTokIn, windowDay, now),
		windowKey(sc.kind, sc.id, metricTokIn, windowMonth, now),
		windowKey(sc.kind, sc.id, metricTokOut, windowDay, now),
		windowKey(sc.kind, sc.id, metricTokOut, windowMonth, now),
		windowKey(sc.kind, sc.id, metricCost, windowDay, now),
		windowKey(sc.kind, sc.id, metricCost, windowMonth, now),
		windowKey(sc.kind, sc.id, metricRej, windowDay, now),
		lastSeenKey(sc.kind, sc.id),
		windowKey(sc.kind, sc.id, metricExempt, windowMonth, now),
		windowKey(sc.kind, sc.id, metricTokIn, windowMin, now),
		windowKey(sc.kind, sc.id, metricTokOut, windowMin, now),
	}
}

// currentUsage reads the counters of all scopes in one round trip, in order,
// and increments nothing. storeDown is set for all scopes when the read fails
// or the store is latched (fail-open reads the empty fallback).
func (l *limiter) currentUsage(scopes []limitScope) []scopeUsage {
	out := make([]scopeUsage, len(scopes))
	if len(scopes) == 0 {
		return out
	}

	now := l.now()
	allKeys := make([]string, 0, len(scopes)*usageKeysPerScope)
	for _, sc := range scopes {
		allKeys = append(allKeys, usageWindowKeys(sc, now)...)
	}

	vals, ok := l.storeGetMulti(allKeys)
	// A short result comes only from a bad counterStore; guard it.
	if !ok || len(vals) != len(allKeys) || l.configuredStoreDown() {
		for i, sc := range scopes {
			out[i] = scopeUsage{kind: sc.kind, id: sc.id, storeDown: true}
		}
		return out
	}

	for i, sc := range scopes {
		v := vals[i*usageKeysPerScope : i*usageKeysPerScope+usageKeysPerScope]
		out[i] = scopeUsage{
			kind: sc.kind, id: sc.id,
			requestsPerMinute: v[0], requestsPerDay: v[1],
			tokensInPerDay: v[2], tokensInPerMonth: v[3],
			tokensOutPerDay: v[4], tokensOutPerMonth: v[5],
			costPerDayMicros: v[6], costPerMonthMicros: v[7],
			rejectionsPerDay: v[8], lastSeen: v[9], exemptPerMonth: v[10],
			tokensPerMinute: v[11] + v[12],
		}
	}
	return out
}

// historyPoint is one bucket's counter value in a limiter.history result:
// bucket is the same string bucketFor produces for that instant (e.g.
// "2026082114" for an hour bucket), value is the counter's reading — 0
// for a bucket that was never written, matching get/getMulti's existing
// "0 for a missing key" contract.
type historyPoint struct {
	bucket string
	value  int64
}

// historyStepBack returns the time of the bucket i windows before now. Months
// step from day 1, because AddDate overflows (Mar 31 minus one month is Mar 3).
func historyStepBack(now time.Time, window string, i int) time.Time {
	u := now.UTC()
	switch window {
	case windowHour:
		return u.Add(-time.Duration(i) * time.Hour)
	case windowDay:
		return u.AddDate(0, 0, -i)
	case windowMonth:
		anchor := time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
		return anchor.AddDate(0, -i, 0)
	default:
		panic(fmt.Sprintf("llmgateway: historyStepBack: unknown window %q", window))
	}
}

// historyBucketKeysAt is historyBucketKeys with the span ending offset windows
// before now, for period comparison.
func historyBucketKeysAt(kind, id, metric, window string, now time.Time, span, offset int) ([]string, []string) {
	base := now
	if offset > 0 {
		base = historyStepBack(now, window, offset)
	}
	keys := make([]string, span)
	buckets := make([]string, span)
	for i := 0; i < span; i++ {
		t := historyStepBack(base, window, span-1-i)
		keys[i] = windowKey(kind, id, metric, window, t)
		buckets[i] = bucketFor(t, window)
	}
	return keys, buckets
}

// monthsTouched returns the month span and offset that cover every month of the
// given window span.
func monthsTouched(window string, now time.Time, span, offset int) (monthSpan, monthOffset int) {
	newest := now
	if offset > 0 {
		newest = historyStepBack(now, window, offset)
	}
	oldest := historyStepBack(newest, window, span-1)
	monthIndex := func(t time.Time) int {
		u := t.UTC()
		return u.Year()*12 + int(u.Month())
	}
	return monthIndex(newest) - monthIndex(oldest) + 1, monthIndex(now) - monthIndex(newest)
}

// historyBucketKeys returns span keys and bucket labels, oldest first,
// including the current bucket.
func historyBucketKeys(kind, id, metric, window string, now time.Time, span int) (keys, buckets []string) {
	return historyBucketKeysAt(kind, id, metric, window, now, span, 0)
}

// chunkedGetMulti reads keys in chunks of chunkSize, so that one large pipeline
// does not hold the shared Redis connection while request traffic waits. Any
// failed chunk fails the call: no partial series.
func (l *limiter) chunkedGetMulti(keys []string, chunkSize int) ([]int64, bool) {
	if chunkSize < 1 {
		chunkSize = len(keys)
	}
	out := make([]int64, 0, len(keys))
	for len(keys) > 0 {
		n := chunkSize
		if n > len(keys) {
			n = len(keys)
		}
		vals, ok := l.storeGetMulti(keys[:n])
		if !ok || len(vals) != n || l.configuredStoreDown() {
			return nil, false
		}
		out = append(out, vals...)
		keys = keys[n:]
	}
	return out, true
}

// spanTotalsMulti returns, per metric and id, the sum over a span of window
// buckets. All ids end at the same now. It reads in chunks of at most
// usageModelsChunkKeys keys; a failed chunk fails the call. Empty ids or
// metrics, or span < 1, read nothing and return ok.
func (l *limiter) spanTotalsMulti(kind string, ids, metrics []string, window string, now time.Time, span, offset int) ([][]int64, bool) {
	out := make([][]int64, len(metrics))
	if len(ids) == 0 || len(metrics) == 0 || span < 1 {
		return out, true
	}
	perChunk := usageModelsChunkKeys / (span * len(metrics))
	if perChunk < 1 {
		perChunk = 1
	}
	for m := range out {
		out[m] = make([]int64, 0, len(ids))
	}
	remaining := ids
	for len(remaining) > 0 {
		n := perChunk
		if n > len(remaining) {
			n = len(remaining)
		}
		chunk := remaining[:n]
		allKeys := make([]string, 0, len(chunk)*len(metrics)*span)
		for _, id := range chunk {
			for _, metric := range metrics {
				keys, _ := historyBucketKeysAt(kind, id, metric, window, now, span, offset)
				allKeys = append(allKeys, keys...)
			}
		}
		vals, ok := l.chunkedGetMulti(allKeys, usageModelsChunkKeys)
		if !ok || len(vals) != len(allKeys) {
			return nil, false
		}
		stride := len(metrics) * span
		for i := range chunk {
			base := i * stride
			for m := range metrics {
				mBase := base + m*span
				var sum int64
				for _, v := range vals[mBase : mBase+span] {
					sum += v
				}
				out[m] = append(out[m], sum)
			}
		}
		remaining = remaining[n:]
	}
	return out, true
}

// history returns span values of one counter, oldest first, in one round trip.
// ok is false when the read fails or the store is latched; then do not show the
// points.
func (l *limiter) history(kind, id, metric, window string, now time.Time, span int) ([]historyPoint, bool) {
	keys, buckets := historyBucketKeys(kind, id, metric, window, now, span)
	vals, ok := l.storeGetMulti(keys)
	if !ok || len(vals) != len(keys) || l.configuredStoreDown() {
		return nil, false
	}
	points := make([]historyPoint, span)
	for i := range points {
		points[i] = historyPoint{bucket: buckets[i], value: vals[i]}
	}
	return points, true
}
