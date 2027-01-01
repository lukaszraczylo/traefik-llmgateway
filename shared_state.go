package traefikllmgateway

import (
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"
)

const (
	sharedStateRefreshInterval = time.Second
	// sharedStateIdleStop ends the ticker of a gateway that uses no shared state, such as one a config reload replaced.
	sharedStateIdleStop = 10 * time.Minute
	// sharedStateMaxFailures is the count of consecutive failed refreshes after which shared values count as absent.
	sharedStateMaxFailures = 3
	// sharedStateChunk bounds the keys of one getMulti.
	sharedStateChunk = 500
	// sharedStateErrorLogEvery bounds how often the loop logs a store error, as the limiter does.
	sharedStateErrorLogEvery = storeErrorLogEvery

	// Breaker kinds, the {kind} part of a breaker key.
	sharedKindRequest   = "req"
	sharedKindDiscovery = "disc"
	sharedKindDecision  = "dec"

	sharedBreakerPrefix  = "llmgw:brk:"
	sharedInflightPrefix = "llmgw:inf:"

	sharedBreakerOpensTTLFactor = 4
	// sharedDiscoveryFleetThreshold is the fleet count of instance trips that opens the discovery breaker.
	sharedDiscoveryFleetThreshold = 1
	sharedBreakerMaxDoublings     = 30
	// sharedBreakerKeysPerID counts the keys keys() lists per id: open, fails, opens.
	sharedBreakerKeysPerID = 3

	sharedInflightEpochSecs = 300
	sharedInflightEpoch     = 5 * time.Minute
	sharedInflightLimitTTL  = 10 * time.Minute
)

// sharedPrimitive is a state that reads a fixed key set from the store on every refresh.
type sharedPrimitive interface {
	keys(now time.Time) []string
	// apply hands over the values of keys in order; nil means shared values are absent.
	apply(vals []int64)
}

// sharedFlusher is a primitive that accumulates writes locally and sends them from the loop.
type sharedFlusher interface {
	// flush writes the accumulated deltas; on error it keeps them for the next tick.
	flush(l *sharedStateLoop, now time.Time) error
	pending() bool
}

// sharedStateLoop refreshes every registered primitive from the store in the background, so request paths read local copies only.
type sharedStateLoop struct {
	store counterStore
	nowFn func() time.Time
	logf  func(string, ...any)
	// lossy runs best-effort writes and may drop them under pressure.
	lossy   func(func())
	lastUse time.Time
	// lastErrLog is guarded by mu.
	lastErrLog time.Time
	stop       chan struct{}
	done       chan struct{}
	prims      []sharedPrimitive
	flushers   []sharedFlusher
	every      time.Duration
	failures   int
	mu         sync.Mutex
	flushMu    sync.Mutex
	// refreshMu keeps each primitive's keys and apply calls paired.
	refreshMu sync.Mutex
	running   bool
	closed    bool
}

// newSharedStateLoop returns a loop over store; lossy is the droppable write spawn (the limiter's).
func newSharedStateLoop(store counterStore, lossy func(func()), logf func(string, ...any)) *sharedStateLoop {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	l := &sharedStateLoop{store: store, nowFn: time.Now, logf: logf, lossy: lossy, every: sharedStateRefreshInterval}
	if l.lossy == nil {
		l.lossy = func(f func()) {
			go func() { //nolint:gosec // G118: best-effort write; bounded by the caller's request rate
				defer func() {
					if rec := recover(); rec != nil {
						logf("shared state write panicked: %v", rec)
					}
				}()
				f()
			}()
		}
	}
	return l
}

// log forwards to logf; calling the func field directly with two or more variadic args panics under yaegi v0.16.1.
func (l *sharedStateLoop) log(format string, args ...any) {
	l.logf(format, args...)
}

// logErr is log limited to one line per sharedStateErrorLogEvery, so a Redis outage cannot flood the log.
func (l *sharedStateLoop) logErr(format string, args ...any) {
	now := l.nowFn()
	l.mu.Lock()
	ok := now.Sub(l.lastErrLog) >= sharedStateErrorLogEvery
	if ok {
		l.lastErrLog = now
	}
	l.mu.Unlock()
	if ok {
		l.log(format, args...)
	}
}

func (l *sharedStateLoop) registerFlusher(f sharedFlusher) {
	l.mu.Lock()
	l.flushers = append(l.flushers, f)
	l.mu.Unlock()
}

// flush sends every flusher's accumulated deltas. A failed flusher keeps its deltas for the next call.
func (l *sharedStateLoop) flush() {
	// One flush at a time: concurrent ones would send the same deltas twice.
	l.flushMu.Lock()
	defer l.flushMu.Unlock()
	l.mu.Lock()
	fl := make([]sharedFlusher, len(l.flushers))
	copy(fl, l.flushers)
	l.mu.Unlock()
	now := l.nowFn()
	for _, f := range fl {
		if err := f.flush(l, now); err != nil {
			l.logErr("shared state flush failed: %v", err)
		}
	}
}

// hasPending reports whether any flusher holds unsent deltas. The caller holds l.mu.
func (l *sharedStateLoop) hasPending() bool {
	for _, f := range l.flushers {
		if f.pending() {
			return true
		}
	}
	return false
}

func (l *sharedStateLoop) register(p sharedPrimitive) {
	l.mu.Lock()
	l.prims = append(l.prims, p)
	l.mu.Unlock()
}

// stale reports whether the last refresh failed and shared values are last-known or absent.
func (l *sharedStateLoop) stale() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.failures > 0
}

// touch notes a use and starts the refresh goroutine if it is not running. A nil loop is a no-op.
func (l *sharedStateLoop) touch() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.lastUse = l.nowFn()
	start := !l.running && !l.closed
	prev := l.done
	if start {
		l.running = true
		l.stop = make(chan struct{})
		l.done = make(chan struct{})
	}
	stop, done := l.stop, l.done
	l.mu.Unlock()
	if start {
		go l.run(prev, stop, done) //nolint:gosec // G118: bounded by close and sharedStateIdleStop, one goroutine per gateway
	}
}

func (l *sharedStateLoop) run(prev, stop, done chan struct{}) {
	// No request goroutine can catch a panic here, and it would end the whole Traefik process.
	defer func() {
		if rec := recover(); rec != nil {
			l.log("shared state refresh panicked: %v", rec)
			l.mu.Lock()
			// A panic in the idle clear can come after a newer run started.
			if l.done == done {
				l.running = false
			}
			l.mu.Unlock()
		}
		close(done)
	}()
	// An idle-stopped run clears the values after it unlocks; publishing before that ends would lose them.
	if prev != nil {
		<-prev
	}
	l.refresh()
	t := time.NewTicker(l.every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			l.mu.Lock()
			idle := l.nowFn().Sub(l.lastUse) > sharedStateIdleStop && !l.hasPending()
			if idle {
				l.running = false
			}
			l.mu.Unlock()
			if idle {
				l.clearAll()
				return
			}
			l.refresh()
		}
	}
}

// close stops the refresh goroutine for good. A nil loop is a no-op.
func (l *sharedStateLoop) close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.closed = true
	if l.running {
		l.running = false
		close(l.stop)
	}
	l.mu.Unlock()
	l.flush()
}

func (l *sharedStateLoop) snapshot() []sharedPrimitive {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]sharedPrimitive, len(l.prims))
	copy(out, l.prims)
	return out
}

func (l *sharedStateLoop) clearAll() {
	var none []int64
	for _, p := range l.snapshot() {
		p.apply(none)
	}
}

// refresh flushes pending deltas, then reads every primitive's keys in chunked getMulti calls and hands each its values.
func (l *sharedStateLoop) refresh() {
	l.refreshMu.Lock()
	defer l.refreshMu.Unlock()
	l.flush()
	prims := l.snapshot()
	now := l.nowFn()
	var all []string
	sizes := make([]int, len(prims))
	for i, p := range prims {
		k := p.keys(now)
		sizes[i] = len(k)
		all = append(all, k...)
	}
	vals := make([]int64, 0, len(all))
	for off := 0; off < len(all); off += sharedStateChunk {
		end := off + sharedStateChunk
		if end > len(all) {
			end = len(all)
		}
		got, err := l.store.getMulti(all[off:end])
		if err != nil || len(got) != end-off {
			l.refreshFailed(prims, err)
			return
		}
		vals = append(vals, got...)
	}
	l.mu.Lock()
	l.failures = 0
	l.mu.Unlock()
	pos := 0
	for i, p := range prims {
		p.apply(vals[pos : pos+sizes[i]])
		pos += sizes[i]
	}
}

func (l *sharedStateLoop) refreshFailed(prims []sharedPrimitive, err error) {
	l.mu.Lock()
	l.failures++
	absent := l.failures >= sharedStateMaxFailures
	n := l.failures
	l.mu.Unlock()
	l.logErr("shared state refresh failed (%d consecutive): %v", n, err)
	if absent {
		var none []int64
		for _, p := range prims {
			p.apply(none)
		}
	}
}

// chunkedGet reads keys straight from the store in chunks. Unlike the limiter's reads it never latches the chat route's limiter
// on an error. ok is false when any chunk fails.
func (l *sharedStateLoop) chunkedGet(keys []string) ([]int64, bool) {
	out := make([]int64, 0, len(keys))
	for off := 0; off < len(keys); off += sharedStateChunk {
		end := off + sharedStateChunk
		if end > len(keys) {
			end = len(keys)
		}
		got, err := l.store.getMulti(keys[off:end])
		if err != nil || len(got) != end-off {
			l.logErr("shared state read of %d keys failed: %v", end-off, err)
			return nil, false
		}
		out = append(out, got...)
	}
	return out, true
}

func (l *sharedStateLoop) incrAndGet(e counterIncr) (int64, bool) {
	got, _, err := l.store.incrAndGetMulti([]counterIncr{e}, nil)
	if err != nil || len(got) != 1 {
		l.logErr("shared state write %q failed: %v", e.key, err)
		return 0, false
	}
	return got[0], true
}

func (l *sharedStateLoop) write(entries []counterIncr) {
	if _, err := l.store.incrMulti(entries); err != nil {
		l.logErr("shared state write of %d keys failed: %v", len(entries), err)
	}
}

func sharedBreakerKey(kind, id, field string) string {
	return sharedBreakerPrefix + kind + ":" + id + ":" + field
}

func sharedInflightKey(provider, suffix string) string {
	return sharedInflightPrefix + provider + ":" + suffix
}

// sharedStateIDs returns the sorted provider ids shared primitives track: configured providers plus each router's decision provider.
func sharedStateIDs(cfg *Config) []string {
	seen := make(map[string]bool)
	for name := range cfg.Providers {
		seen[name] = true
	}
	for _, r := range cfg.SmartRouters {
		if r != nil && r.Decision != nil && r.Decision.Provider != "" {
			seen[r.Decision.Provider] = true
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// sharedBreaker is the fleet arm of a per-id circuit breaker. Callers keep their own local breaker and layer sharedOpen on top.
// With a nil loop it never touches the store and never reports open.
type sharedBreaker struct {
	loop      *sharedStateLoop
	nowFn     func() time.Time
	fails     map[string]int
	openUntil map[string]int64
	opensSeen map[string]int64
	failsSeen map[string]int64
	failAcc   map[string]int64
	failAccAt map[string]time.Time
	// known and room are set only by allowNewIDs: room is how many more ids the breaker can take.
	known    map[string]bool
	lastFail map[string]time.Time
	kind     string
	ids      []string
	// snap is the ids of the last keys call, which apply's values follow.
	snap       []string
	keyList    []string
	openBase   time.Duration
	openMax    time.Duration
	failWindow time.Duration
	threshold  int
	room       int
	// static counts the ids of construction, which are never evicted.
	static int
	mu     sync.Mutex
}

// newSharedBreaker returns a breaker over ids; loop may be nil for a no-op breaker.
func newSharedBreaker(loop *sharedStateLoop, kind string, ids []string, threshold int, openBase, openMax, failWindow time.Duration) *sharedBreaker {
	b := &sharedBreaker{
		loop: loop, nowFn: time.Now, kind: kind, ids: ids, snap: ids,
		threshold: threshold, openBase: openBase, openMax: openMax, failWindow: failWindow,
		fails: make(map[string]int), openUntil: make(map[string]int64), opensSeen: make(map[string]int64), failsSeen: make(map[string]int64), failAcc: make(map[string]int64), failAccAt: make(map[string]time.Time),
	}
	b.keyList = make([]string, 0, sharedBreakerKeysPerID*len(ids))
	for _, id := range ids {
		b.keyList = append(b.keyList, sharedBreakerKey(kind, id, "open"), sharedBreakerKey(kind, id, "fails"), sharedBreakerKey(kind, id, "opens"))
	}
	if loop != nil {
		b.nowFn = loop.nowFn
		loop.register(b)
		loop.registerFlusher(b)
	}
	return b
}

// allowNewIDs lets the breaker hold up to n more ids, taken on failure and freed when idle. Call it before the breaker is used.
func (b *sharedBreaker) allowNewIDs(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.room = n
	b.known = make(map[string]bool, len(b.ids))
	b.lastFail = make(map[string]time.Time)
	b.static = len(b.ids)
	for _, id := range b.ids {
		b.known[id] = true
	}
	// The caller's slice is shared with other primitives.
	b.ids = append([]string(nil), b.ids...)
	b.snap = b.ids
}

// trackLocked adds a new id to the refreshed set and reports whether the breaker serves id. The caller holds b.mu.
func (b *sharedBreaker) trackLocked(id string) bool {
	if b.known == nil || b.known[id] {
		return true
	}
	if b.room <= 0 {
		return false
	}
	b.room--
	b.known[id] = true
	b.ids = append(b.ids, id)
	b.keyList = append(b.keyList, sharedBreakerKey(b.kind, id, "open"), sharedBreakerKey(b.kind, id, "fails"), sharedBreakerKey(b.kind, id, "opens"))
	return true
}

// evictIdleLocked frees the slots of added ids that hold neither fleet state nor a recent failure.
func (b *sharedBreaker) evictIdleLocked(now time.Time) {
	var keep []string
	for i := b.static; i < len(b.ids); i++ {
		id := b.ids[i]
		recent := b.fails[id] > 0 && now.Sub(b.lastFail[id]) <= b.failWindow
		if recent || b.failAcc[id] > 0 || b.failsSeen[id] > 0 || b.opensSeen[id] > 0 || b.openUntil[id] > now.UnixMilli() {
			keep = append(keep, id)
			continue
		}
		delete(b.known, id)
		delete(b.fails, id)
		delete(b.lastFail, id)
		delete(b.openUntil, id)
		delete(b.failsSeen, id)
		delete(b.opensSeen, id)
		b.room++
	}
	if b.static+len(keep) == len(b.ids) {
		return
	}
	// New slices: earlier keys results and snapshots still point at the old ones.
	ids := append([]string(nil), b.ids[:b.static]...)
	b.ids = append(ids, keep...)
	list := append([]string(nil), b.keyList[:sharedBreakerKeysPerID*b.static]...)
	for _, id := range keep {
		list = append(list, sharedBreakerKey(b.kind, id, "open"), sharedBreakerKey(b.kind, id, "fails"), sharedBreakerKey(b.kind, id, "opens"))
	}
	b.keyList = list
}

// keys lists, per id, the open-until, fail-count and open-count keys. Callers must not modify the list.
func (b *sharedBreaker) keys(_ time.Time) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.known != nil {
		b.evictIdleLocked(b.nowFn())
	}
	b.snap = b.ids
	return b.keyList
}

func (b *sharedBreaker) apply(vals []int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ids := b.snap
	if vals == nil {
		ids = b.ids
	}
	for i, id := range ids {
		if vals == nil {
			delete(b.openUntil, id)
			delete(b.failsSeen, id)
			delete(b.opensSeen, id)
		} else {
			b.openUntil[id] = vals[sharedBreakerKeysPerID*i]
			b.failsSeen[id] = vals[sharedBreakerKeysPerID*i+1]
			b.opensSeen[id] = vals[sharedBreakerKeysPerID*i+2]
		}
	}
}

// sharedOpen reports whether the last-refreshed fleet state says id is open. It never calls the store.
func (b *sharedBreaker) sharedOpen(id string) bool {
	b.loop.touch()
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.openUntil[id] > b.nowFn().UnixMilli()
}

// openIDs returns the ids the last-refreshed fleet state says are open.
func (b *sharedBreaker) openIDs() []string {
	b.loop.touch()
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.nowFn().UnixMilli()
	var ids []string
	for id, until := range b.openUntil {
		if until > now {
			ids = append(ids, id)
		}
	}
	return ids
}

// viewOpen is sharedOpen without the loop touch, for the loop's own goroutine.
func (b *sharedBreaker) viewOpen(id string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.openUntil[id] > now.UnixMilli()
}

// recordFailure counts the failure since the last success and queues it for the loop to flush.
func (b *sharedBreaker) recordFailure(id string) {
	b.mu.Lock()
	if !b.trackLocked(id) {
		b.mu.Unlock()
		return
	}
	b.fails[id]++
	if b.lastFail != nil {
		b.lastFail[id] = b.nowFn()
	}
	if b.loop != nil {
		if b.failAcc[id] == 0 {
			b.failAccAt[id] = b.nowFn()
		}
		b.failAcc[id]++
	}
	b.mu.Unlock()
	b.loop.touch()
}

func (b *sharedBreaker) pending() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pruneStaleLocked(b.nowFn())
	return len(b.failAcc) > 0
}

// pruneStaleLocked drops queued failures older than the fail window: the fleet count they would join has expired,
// and keeping them would stop an idle loop during a Redis outage.
func (b *sharedBreaker) pruneStaleLocked(now time.Time) {
	for id, at := range b.failAccAt {
		if now.Sub(at) > b.failWindow {
			delete(b.failAcc, id)
			delete(b.failAccAt, id)
		}
	}
}

// flush adds the queued failures to the fleet counts. An instance whose flush leaves the count at or above the
// threshold opens the breaker unless its last refresh already shows it open.
func (b *sharedBreaker) flush(l *sharedStateLoop, now time.Time) error {
	b.mu.Lock()
	b.pruneStaleLocked(now)
	ids := make([]string, 0, len(b.failAcc))
	deltas := make([]int64, 0, len(b.failAcc))
	for id, n := range b.failAcc {
		ids = append(ids, id)
		deltas = append(deltas, n)
	}
	b.mu.Unlock()
	if len(ids) == 0 {
		return nil
	}
	entries := make([]counterIncr, len(ids))
	for i, id := range ids {
		entries[i] = counterIncr{key: sharedBreakerKey(b.kind, id, "fails"), delta: deltas[i], ttl: b.failWindow, enforceTTL: b.failWindow}
	}
	post, _, err := l.store.incrAndGetMulti(entries, nil)
	if err != nil {
		return err
	}
	if len(post) != len(ids) {
		return fmt.Errorf("shared breaker: %d counts for %d keys", len(post), len(ids))
	}
	b.mu.Lock()
	for i, id := range ids {
		if left := b.failAcc[id] - deltas[i]; left > 0 {
			b.failAcc[id] = left
			b.failAccAt[id] = now
		} else {
			delete(b.failAcc, id)
			delete(b.failAccAt, id)
		}
	}
	b.mu.Unlock()
	for i, id := range ids {
		// A crossing test (post-delta below, post at or above) would miss an incr that Redis applied while its reply was lost.
		// The last refreshed view says whether a trip already happened; a rare double trip only adds one to opens.
		if post[i] >= int64(b.threshold) && !b.viewOpen(id, l.nowFn()) {
			b.trip(l, id)
		}
	}
	return nil
}

func (b *sharedBreaker) trip(l *sharedStateLoop, id string) {
	opensTTL := b.openMax * sharedBreakerOpensTTLFactor
	opens, ok := l.incrAndGet(counterIncr{key: sharedBreakerKey(b.kind, id, "opens"), delta: 1, ttl: opensTTL, enforceTTL: opensTTL})
	if !ok {
		return
	}
	dur := b.openDuration(opens)
	until := l.nowFn().Add(dur).UnixMilli()
	// Resetting fails lets the next threshold failures trip again after the open window.
	l.write([]counterIncr{
		{key: sharedBreakerKey(b.kind, id, "open"), delta: until, ttl: dur, enforceTTL: dur, absolute: true},
		{key: sharedBreakerKey(b.kind, id, "fails"), delta: 0, ttl: b.failWindow, enforceTTL: b.failWindow, absolute: true},
	})
}

// openDuration is min(openBase << (opens-1), openMax).
func (b *sharedBreaker) openDuration(opens int64) time.Duration {
	d := b.openBase
	for i := int64(1); i < opens && i <= sharedBreakerMaxDoublings; i++ {
		d *= 2
		if d >= b.openMax {
			break
		}
	}
	if d > b.openMax {
		d = b.openMax
	}
	return d
}

// recordSuccess resets the failure count since the last success and clears the fleet failure count, open mark and open count when any may exist.
func (b *sharedBreaker) recordSuccess(id string) {
	b.mu.Lock()
	dirty := b.fails[id] > 0 || b.failsSeen[id] > 0 || b.opensSeen[id] > 0
	// A success closes the fleet breaker too, as it closes the local one.
	wasOpen := b.openUntil[id] > b.nowFn().UnixMilli()
	opensSeen := b.opensSeen[id] > 0
	delete(b.failAcc, id)
	delete(b.failAccAt, id)
	delete(b.fails, id)
	b.mu.Unlock()
	if b.loop == nil || (!dirty && !wasOpen) {
		return
	}
	b.loop.touch()
	b.loop.lossy(func() {
		entries := []counterIncr{{key: sharedBreakerKey(b.kind, id, "fails"), delta: 0, ttl: b.failWindow, enforceTTL: b.failWindow, absolute: true}}
		if wasOpen {
			entries = append(entries, counterIncr{key: sharedBreakerKey(b.kind, id, "open"), delta: 0, ttl: b.openBase, enforceTTL: b.openBase, absolute: true})
		}
		if opensSeen {
			opensTTL := b.openMax * sharedBreakerOpensTTLFactor
			entries = append(entries, counterIncr{key: sharedBreakerKey(b.kind, id, "opens"), delta: 0, ttl: opensTTL, enforceTTL: opensTTL, absolute: true})
		}
		b.loop.write(entries)
	})
	b.mu.Lock()
	b.failsSeen[id] = 0
	b.opensSeen[id] = 0
	if wasOpen {
		delete(b.openUntil, id)
	}
	b.mu.Unlock()
}

// infDelta is one counter's unflushed increment.
type infDelta struct {
	key   string
	epoch int64
	n     int64
	// tried is the oldest part of n that an earlier flush sent and may have landed.
	tried int64
}

// sharedInflight counts in-flight requests per provider fleet-wide with epoch-bucketed started/finished counters, so a crashed pod's leak ages out.
type sharedInflight struct {
	loop   *sharedStateLoop
	nowFn  func() time.Time
	counts map[string]int
	limits map[string]int
	acc    map[string]*infDelta
	ids    []string
	// keyList is keys() for keyEpoch; keyEpoch is only valid once keyList is non-nil.
	keyList  []string
	epochs   int
	keyEpoch int64
	mu       sync.Mutex
}

// newSharedInflight returns the tracker over ids; loop may be nil for a no-op tracker.
func newSharedInflight(loop *sharedStateLoop, ids []string, maxRequestTimeout time.Duration) *sharedInflight {
	m := int((maxRequestTimeout+sharedInflightEpoch-1)/sharedInflightEpoch) + 1
	if m < 1 {
		m = 1
	}
	s := &sharedInflight{loop: loop, nowFn: time.Now, ids: ids, epochs: m, counts: make(map[string]int), limits: make(map[string]int), acc: make(map[string]*infDelta)}
	if loop != nil {
		s.nowFn = loop.nowFn
		loop.register(s)
		loop.registerFlusher(s)
	}
	return s
}

func (s *sharedInflight) epochOf(t time.Time) int64 {
	return t.Unix() / sharedInflightEpochSecs
}

func (s *sharedInflight) ttl() time.Duration {
	return time.Duration(s.epochs+1) * sharedInflightEpoch
}

func (s *sharedInflight) epochKey(provider string, epoch int64, kind string) string {
	return sharedInflightKey(provider, strconv.FormatInt(epoch, 10)+":"+kind)
}

// keys lists, per provider, the started and finished keys of the last M epochs, then the learned limit. The list is cached per epoch; callers must not modify it.
func (s *sharedInflight) keys(now time.Time) []string {
	e := s.epochOf(now)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.keyList != nil && s.keyEpoch == e {
		return s.keyList
	}
	out := make([]string, 0, len(s.ids)*(2*s.epochs+1))
	for _, id := range s.ids {
		for i := 0; i < s.epochs; i++ {
			out = append(out, s.epochKey(id, e-int64(i), "s"), s.epochKey(id, e-int64(i), "f"))
		}
		out = append(out, sharedInflightKey(id, "limit"))
	}
	s.keyList, s.keyEpoch = out, e
	return out
}

func (s *sharedInflight) apply(vals []int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	per := 2*s.epochs + 1
	for i, id := range s.ids {
		if vals == nil {
			delete(s.counts, id)
			delete(s.limits, id)
		} else {
			base := i * per
			total := 0
			for j := 0; j < s.epochs; j++ {
				if d := vals[base+2*j] - vals[base+2*j+1]; d > 0 {
					total += int(d)
				}
			}
			s.counts[id] = total
			s.limits[id] = int(vals[base+2*s.epochs])
		}
	}
}

// begin records a started request and returns the func that records its end, once.
// It only adds to a local accumulator; the loop flushes it.
func (s *sharedInflight) begin(provider string) func() {
	if s.loop == nil {
		return func() {}
	}
	s.loop.touch()
	epoch := s.epochOf(s.nowFn())
	s.add(provider, epoch, "s")
	var once sync.Once
	return func() {
		once.Do(func() {
			s.add(provider, epoch, "f")
			// An idle-stopped loop must restart, or this delta is never flushed.
			s.loop.touch()
		})
	}
}

func (s *sharedInflight) add(provider string, epoch int64, kind string) {
	key := s.epochKey(provider, epoch, kind)
	s.mu.Lock()
	d, ok := s.acc[key]
	if !ok {
		d = &infDelta{key: key, epoch: epoch}
		s.acc[key] = d
	}
	d.n++
	s.mu.Unlock()
}

func (s *sharedInflight) pending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.acc) > 0
}

// flush writes every non-zero delta in one incrMulti. Epochs outside the read window are discarded.
// A failure that never wrote keeps every delta. A failure that may have landed (written, reply lost or timed out)
// resends each batch once and then drops it, which equals the leak a crashed pod leaves and the epoch scheme bounds.
func (s *sharedInflight) flush(l *sharedStateLoop, now time.Time) error {
	oldest := s.epochOf(now) - int64(s.epochs)
	s.mu.Lock()
	entries := make([]counterIncr, 0, len(s.acc))
	for k, d := range s.acc {
		if d.epoch <= oldest {
			delete(s.acc, k)
		} else if d.n > 0 {
			entries = append(entries, counterIncr{key: d.key, delta: d.n, ttl: s.ttl(), enforceTTL: s.ttl()})
		}
	}
	s.mu.Unlock()
	if len(entries) == 0 {
		return nil
	}
	if _, err := l.store.incrMulti(entries); err != nil {
		if !respNotApplied(err) {
			s.markAmbiguous(entries)
		}
		return err
	}
	s.mu.Lock()
	for _, e := range entries {
		var d *infDelta
		var ok bool
		d, ok = s.acc[e.key]
		if ok {
			d.n -= e.delta
			d.tried -= e.delta
			if d.tried < 0 {
				d.tried = 0
			}
			if d.n <= 0 {
				delete(s.acc, e.key)
			}
		}
	}
	s.mu.Unlock()
	return nil
}

// markAmbiguous drops the part of each sent batch that an earlier flush already sent, and marks the rest as sent once.
func (s *sharedInflight) markAmbiguous(sent []counterIncr) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range sent {
		var d *infDelta
		var ok bool
		d, ok = s.acc[e.key]
		if !ok {
			continue
		}
		old := d.tried
		if old > e.delta {
			old = e.delta
		}
		d.n -= old
		d.tried = e.delta - old
		if d.n <= 0 {
			delete(s.acc, e.key)
		}
	}
}

// shared returns the fleet-wide in-flight count from the last refresh.
func (s *sharedInflight) shared(provider string) int {
	s.loop.touch()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[provider]
}

// merged returns max(local, shared) in-flight for provider.
func (s *sharedInflight) merged(provider string, local int) int {
	if sh := s.shared(provider); sh > local {
		return sh
	}
	return local
}

// setLearnedLimit shares a 429-learned limit; the last writer wins.
func (s *sharedInflight) setLearnedLimit(provider string, limit int) {
	if s.loop == nil || limit <= 0 {
		return
	}
	s.loop.touch()
	s.loop.lossy(func() {
		s.loop.write([]counterIncr{{key: sharedInflightKey(provider, "limit"), delta: int64(limit), ttl: sharedInflightLimitTTL, enforceTTL: sharedInflightLimitTTL, absolute: true}})
	})
}

// learnedLimit returns the shared learned limit when present, else local.
func (s *sharedInflight) learnedLimit(provider string, local int) int {
	s.loop.touch()
	s.mu.Lock()
	defer s.mu.Unlock()
	if v := s.limits[provider]; v > 0 {
		return v
	}
	return local
}
