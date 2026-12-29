package traefikllmgateway

import (
	"fmt"
	"time"
)

// Test-only forms of limiter operations. They live in a test file, so deadcode reports them in neither
// build.

// enforceTTLFor is the per-window form of enforceTTLsFor. The tests pin the four values of
// enforceTTLsFor against it.
func enforceTTLFor(window string) time.Duration {
	switch window {
	case windowMin:
		return enforceTTLMinWindow
	case windowHour:
		return enforceTTLHourWindow
	case windowDay:
		return enforceTTLDayWindow
	case windowMonth:
		return enforceTTLMonthWindow
	default:
		panic(fmt.Sprintf("llmgateway: enforceTTLFor: unknown window %q", window))
	}
}

// account is accountWith without the extra counter families.
func (l *limiter) account(scopes []limitScope, u usage, costMicros int64) {
	l.accountWith(scopes, u, costMicros, accountExtras{})
}

// countTargetRequests is countTargetRequestsBy without a caller.
func (l *limiter) countTargetRequests(scopes []limitScope) {
	l.countTargetRequestsBy("", scopes)
}

func (l *limiter) countTargetRequest(kind, id string) {
	l.countTargetRequests([]limitScope{{kind: kind, id: id}})
}

// modelSpanTotals reads one metric through spanTotalsMulti, result[i] for ids[i].
func (l *limiter) modelSpanTotals(ids []string, metric, window string, now time.Time, span int) ([]int64, bool) {
	out, ok := l.spanTotalsMulti(kindModel, ids, []string{metric}, window, now, span, 0)
	if !ok {
		return nil, false
	}
	return out[0], true
}

// modelTotals is modelSpanTotals for the current bucket only.
func (l *limiter) modelTotals(ids []string, metric, window string) ([]int64, bool) {
	return l.modelSpanTotals(ids, metric, window, l.now(), 1)
}

// incrBy is a single-key memoryStore increment with no enforcement floor.
func (m *memoryStore) incrBy(key string, n int64, ttl time.Duration) (int64, error) {
	return m.applyIncr(key, n, clampTTL(ttl, 0)), nil
}

func (l *limiter) failPolicyGet(key string) (int64, bool) {
	v, ok := l.failPolicyGetMulti([]string{key})
	if !ok || len(v) == 0 {
		return 0, false
	}
	return v[0], true
}

func (l *limiter) failPolicyIncrBy(key string, delta int64, ttl time.Duration) (int64, bool) {
	v, ok := l.failPolicyIncrMulti([]counterIncr{{key: key, delta: delta, ttl: ttl}})
	if !ok || len(v) == 0 {
		return 0, false
	}
	return v[0], true
}

// storeIncrBy is storeIncrMulti for one entry, with no TTL floor and the same store-failure policy.
func (l *limiter) storeIncrBy(key string, delta int64, ttl time.Duration) (int64, bool) {
	v, ok := l.storeIncrMulti([]counterIncr{{key: key, delta: delta, ttl: ttl}})
	if !ok || len(v) == 0 {
		return 0, false
	}
	return v[0], true
}

func (l *limiter) storeGet(key string) (int64, bool) {
	v, ok := l.storeGetMulti([]string{key})
	if !ok || len(v) == 0 {
		return 0, false
	}
	return v[0], true
}

// incrCounter seeds one counter at now's window. It drops the store result: callers use a store that
// cannot fail.
func (l *limiter) incrCounter(kind, id, metric, window string, now time.Time, n int64, ttl time.Duration) {
	key := windowKey(kind, id, metric, window, now)
	_, _ = l.storeIncrBy(key, n, ttl)
}

// getCounter reads one counter. ok is false only when the store fails closed.
func (l *limiter) getCounter(kind, id, metric, window string, now time.Time) (int64, bool) {
	key := windowKey(kind, id, metric, window, now)
	return l.storeGet(key)
}

// needsExpire is the one-key form of needsExpireBatch.
func (s *redisStore) needsExpire(key string) bool {
	s.expireMu.Lock()
	defer s.expireMu.Unlock()
	_, ok := s.expireSeen[key]
	return !ok
}
