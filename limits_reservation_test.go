package traefikllmgateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	resvAmount = int64(60)
	resvActual = int64(10)
)

var resvNow = time.Unix(1_800_000_000, 0)

func resvScopes() []limitScope {
	return []limitScope{{kind: "user", id: "u", limits: &LimitsConfig{TokensPerMinute: 100}}}
}

func resvKey() string {
	return windowKeyForBucket("user", "u", metricTokIn, windowMin, bucketFor(resvNow, windowMin))
}

func newResvLimiter(store counterStore, after time.Duration) *limiter {
	l := newSlowLimiter(store, true, after)
	l.nowFn = func() time.Time { return resvNow }
	return l
}

func latchStore(l *limiter, latched bool) {
	l.logMu.Lock()
	defer l.logMu.Unlock()
	l.lastStoreFailure = time.Time{}
	if latched {
		l.lastStoreFailure = l.now()
	}
}

func counterOf(m *memoryStore) int64 {
	v, _ := m.getMulti([]string{resvKey()})
	return v[0]
}

func admit(t *testing.T, l *limiter) []limitScope {
	t.Helper()
	scopes := resvScopes()
	if v, _ := l.checkAndCountInfo(scopes, resvAmount); v != nil {
		t.Fatalf("refused: %s", v.message)
	}
	return scopes
}

func serve(l *limiter, scopes []limitScope) {
	l.accountWith(scopes, usage{prompt: resvActual}, 0, accountExtras{})
}

// failingStore holds a write until release is closed, then rejects it.
type failingStore struct {
	release chan struct{}
	*memoryStore
	writes atomic.Int64
}

func (s *failingStore) incrAndGetMulti([]counterIncr, []string) ([]int64, []int64, error) {
	<-s.release
	return nil, nil, errors.New("rejected")
}

func (s *failingStore) incrMulti(entries []counterIncr) ([]int64, error) {
	s.writes.Add(1)
	return s.memoryStore.incrMulti(entries)
}

func TestReservationRefund(t *testing.T) {
	t.Parallel()

	t.Run("a slow admission leaves nothing in the fallback", func(t *testing.T) {
		t.Parallel()
		s := newGatedStore()
		l := newResvLimiter(s, 20*time.Millisecond)
		for round := int64(1); round <= 2; round++ {
			s.held.Store(true)
			s.release = make(chan struct{})
			scopes := admit(t, l)
			s.held.Store(false)
			close(s.release)
			waitFor(t, func() bool { return counterOf(s.memoryStore) == (round-1)*resvActual+resvAmount })
			serve(l, scopes)
			waitFor(t, func() bool { return counterOf(s.memoryStore) == round*resvActual })
			if got := counterOf(l.fallback); got != 0 {
				t.Fatalf("round %d: fallback holds %d", round, got)
			}
		}
	})

	t.Run("a latched settle still refunds the store", func(t *testing.T) {
		t.Parallel()
		s := newMemoryStore()
		l := newResvLimiter(s, time.Minute)
		scopes := admit(t, l)
		latchStore(l, true)
		serve(l, scopes)
		waitFor(t, func() bool { return counterOf(s) == 0 })
		if got := counterOf(l.fallback); got != resvActual {
			t.Fatalf("fallback holds %d, want the usage %d", got, resvActual)
		}
	})

	t.Run("a latched release refunds the store", func(t *testing.T) {
		t.Parallel()
		s := newMemoryStore()
		l := newResvLimiter(s, time.Minute)
		scopes := admit(t, l)
		latchStore(l, true)
		l.releaseReservations(scopes)
		waitFor(t, func() bool { return counterOf(s) == 0 })
		if got := counterOf(l.fallback); got != 0 {
			t.Fatalf("fallback holds %d", got)
		}
	})

	t.Run("a latched admission never takes from the store", func(t *testing.T) {
		t.Parallel()
		s := newGatedStore()
		l := newResvLimiter(s, time.Minute)
		latchStore(l, true)
		scopes := admit(t, l)
		latchStore(l, false)
		serve(l, scopes)
		if got := counterOf(s.memoryStore); got != resvActual {
			t.Fatalf("store holds %d, want %d", got, resvActual)
		}
		if got := counterOf(l.fallback); got != 0 {
			t.Fatalf("fallback holds %d", got)
		}
	})

	t.Run("a refund waits for the abandoned reservation", func(t *testing.T) {
		t.Parallel()
		s := newGatedStore()
		s.held.Store(true)
		l := newResvLimiter(s, 20*time.Millisecond)
		scopes := admit(t, l)
		l.releaseReservations(scopes)
		if got := s.calls.Load(); got != 1 {
			t.Fatalf("%d store calls before the reservation returned", got)
		}
		if got := counterOf(l.fallback); got != 0 {
			t.Fatalf("fallback holds %d", got)
		}
		close(s.release)
		waitFor(t, func() bool { return s.calls.Load() == 2 && counterOf(s.memoryStore) == 0 })
	})

	t.Run("an abandoned reservation that fails gets no refund", func(t *testing.T) {
		t.Parallel()
		s := &failingStore{memoryStore: newMemoryStore(), release: make(chan struct{})}
		l := newResvLimiter(s, 20*time.Millisecond)
		scopes := admit(t, l)
		l.releaseReservations(scopes)
		close(s.release)
		waitFor(t, func() bool { return l.storeFailureCounts().incrGet == 1 })
		time.Sleep(20 * time.Millisecond)
		if s.writes.Load() != 0 || counterOf(l.fallback) != 0 {
			t.Fatalf("store writes %d, fallback %d", s.writes.Load(), counterOf(l.fallback))
		}
	})

	t.Run("a fast request adds no store traffic", func(t *testing.T) {
		t.Parallel()
		s := newGatedStore()
		l := newResvLimiter(s, time.Minute)
		serve(l, admit(t, l))
		if got := s.calls.Load(); got != 2 {
			t.Fatalf("%d store calls, want 2", got)
		}
		if counterOf(s.memoryStore) != resvActual || counterOf(l.fallback) != 0 {
			t.Fatalf("store %d fallback %d", counterOf(s.memoryStore), counterOf(l.fallback))
		}
	})
}

// faultStore records each write and can hold, reject or follow up an admission.
type faultStore struct {
	release chan struct{} // nil: admission answers at once
	after   func()        // runs after an applied admission
	*memoryStore
	batches [][]counterIncr
	mu      sync.Mutex
	reject  bool
}

func (s *faultStore) incrAndGetMulti(entries []counterIncr, reads []string) ([]int64, []int64, error) {
	if s.release != nil {
		<-s.release
	}
	if s.reject {
		return nil, nil, errors.New("rejected")
	}
	incr, read, err := s.memoryStore.incrAndGetMulti(entries, reads)
	if s.after != nil {
		s.after()
	}
	return incr, read, err
}

func (s *faultStore) incrMulti(entries []counterIncr) ([]int64, error) {
	s.mu.Lock()
	s.batches = append(s.batches, append([]counterIncr(nil), entries...))
	s.mu.Unlock()
	return s.memoryStore.incrMulti(entries)
}

func (s *faultStore) writes() [][]counterIncr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.batches
}

// The user scope is over its limit, so the group and total counts are rolled back.
func refusalScopes() []limitScope {
	return []limitScope{
		{kind: "user", id: "u", limits: &LimitsConfig{RequestsPerMinute: 1}},
		{kind: "group", id: "g", limits: &LimitsConfig{RequestsPerMinute: 100}},
		{kind: totalScopeKind, id: totalScopeID},
	}
}

func reqKey(kind, id, window string) string {
	return windowKeyForBucket(kind, id, metricReq, window, bucketFor(resvNow, window))
}

func refuse(t *testing.T, l *limiter, stores ...*memoryStore) {
	t.Helper()
	for _, m := range stores {
		_, _ = m.incrMulti([]counterIncr{{key: reqKey("user", "u", windowMin), delta: 1, ttl: time.Hour}})
	}
	if v, _ := l.checkAndCountInfo(refusalScopes(), 0); v == nil {
		t.Fatal("admitted")
	}
}

// rolledBack reports whether m holds no count for the group and total scopes and no negative counter at all.
func rolledBack(m *memoryStore) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.data {
		if e.value < 0 {
			return false
		}
	}
	for _, sc := range refusalScopes()[1:] {
		for _, w := range []string{windowMin, windowDay, windowHour} {
			if e := m.data[reqKey(sc.kind, sc.id, w)]; e != nil && e.value != 0 {
				return false
			}
		}
	}
	return true
}

func requireRolledBack(t *testing.T, store, fallback *memoryStore) {
	t.Helper()
	waitFor(t, func() bool { return rolledBack(store) && rolledBack(fallback) })
}

func TestRejectionRollback(t *testing.T) {
	t.Parallel()

	t.Run("a late store gets the rollback after the count", func(t *testing.T) {
		t.Parallel()
		s := &faultStore{memoryStore: newMemoryStore(), release: make(chan struct{})}
		l := newResvLimiter(s, 20*time.Millisecond)
		refuse(t, l, l.fallback)
		if !rolledBack(l.fallback) || !rolledBack(s.memoryStore) {
			t.Fatal("the fallback keeps the count, or the store went below zero")
		}
		close(s.release)
		waitFor(t, func() bool {
			v, _ := s.get(reqKey("user", "u", windowMin))
			return v == 1 && len(s.writes()) == 2
		})
		requireRolledBack(t, s.memoryStore, l.fallback)
	})

	t.Run("a late store that fails gets no rollback", func(t *testing.T) {
		t.Parallel()
		s := &faultStore{memoryStore: newMemoryStore(), release: make(chan struct{}), reject: true}
		l := newResvLimiter(s, 20*time.Millisecond)
		refuse(t, l, l.fallback)
		close(s.release)
		waitFor(t, func() bool { return l.storeFailureCounts().incrGet == 1 })
		time.Sleep(20 * time.Millisecond)
		requireRolledBack(t, s.memoryStore, l.fallback)
	})

	t.Run("a store that fails at once gets no rollback", func(t *testing.T) {
		t.Parallel()
		s := &faultStore{memoryStore: newMemoryStore(), reject: true}
		l := newResvLimiter(s, time.Minute)
		refuse(t, l, l.fallback)
		requireRolledBack(t, s.memoryStore, l.fallback)
	})

	t.Run("an open latch leaves the store alone", func(t *testing.T) {
		t.Parallel()
		s := &faultStore{memoryStore: newMemoryStore()}
		l := newResvLimiter(s, time.Minute)
		latchStore(l, true)
		refuse(t, l, l.fallback)
		requireRolledBack(t, s.memoryStore, l.fallback)
		if len(s.writes()) != 0 {
			t.Fatalf("%d store writes", len(s.writes()))
		}
	})

	t.Run("a latch that opens after the count still rolls the store back", func(t *testing.T) {
		t.Parallel()
		s := &faultStore{memoryStore: newMemoryStore()}
		l := newResvLimiter(s, time.Minute)
		s.after = func() { latchStore(l, true) }
		refuse(t, l, s.memoryStore)
		requireRolledBack(t, s.memoryStore, l.fallback)
	})

	t.Run("a fast store gets one batch", func(t *testing.T) {
		t.Parallel()
		s := &faultStore{memoryStore: newMemoryStore()}
		l := newResvLimiter(s, time.Minute)
		refuse(t, l, s.memoryStore)
		wb, et := bucketsFor(resvNow), enforceTTLsFor()
		var want []counterIncr
		for _, e := range requestCountEntries(refusalScopes()[1:], wb, et) {
			e.delta = -1
			want = append(want, e)
		}
		want = append(want,
			rejectionCounterIncr("user", "u", windowDay, wb.day, et.day),
			rejectionCounterIncr(totalScopeKind, totalScopeID, windowDay, wb.day, et.day),
			rejectionCounterIncr("user", "u", windowMonth, wb.month, et.month))
		got := s.writes()
		if len(got) != 1 {
			t.Fatalf("%d batches", len(got))
		}
		assert.ElementsMatch(t, want, got[0])
		requireRolledBack(t, s.memoryStore, l.fallback)
	})
}

type reserveFixture struct {
	h      http.Handler
	gw     *Gateway
	store  *callCountingStore
	upBody string
	hits   atomic.Int64
	status atomic.Int64
	hold   time.Duration
}

// newReserveFixture serves chat completions with usage 30+30 tokens after
// f.hold, for a user alice limited by limits.
func newReserveFixture(t *testing.T, limits *LimitsConfig, hold time.Duration, mut ...func(*Config)) *reserveFixture {
	t.Helper()
	f := &reserveFixture{hold: hold, upBody: memberLimitsUpstreamBody}
	f.status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		time.Sleep(f.hold)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(f.status.Load()))
		_, _ = w.Write([]byte(f.upBody))
	}))
	t.Cleanup(srv.Close)
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: providerTypeOpenAI, BaseURL: srv.URL, APIKey: "k", Models: []string{"gpt-test"}}}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: limits}}}
	for _, m := range mut {
		m(cfg)
	}
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	require.NoError(t, err)
	f.gw = h.(*Gateway)
	f.h = h
	f.gw.limiter.spawn = func(fn func()) { fn() }
	f.store = &callCountingStore{counterStore: newMemoryStore()}
	f.gw.limiter.store = f.store
	f.gw.limiter.nowFn = func() time.Time { return time.Date(2026, 8, 20, 10, 0, 30, 0, time.UTC) }
	return f
}

// chat posts a chat request whose body is about estTokens*4 bytes.
func (f *reserveFixture) chat(t *testing.T, estTokens int) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(map[string]any{"model": "gpt-test", "messages": []any{map[string]any{"role": "user", "content": strings.Repeat("x", estTokens*4)}}})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(b)))
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func (f *reserveFixture) minuteTokens() int64 {
	now := f.gw.limiter.now()
	in, _ := f.gw.limiter.getCounter("user", "alice", metricTokIn, windowMin, now)
	out, _ := f.gw.limiter.getCounter("user", "alice", metricTokOut, windowMin, now)
	return in + out
}

func TestTPMReserve_BurstOvershootBounded(t *testing.T) {
	f := newReserveFixture(t, &LimitsConfig{TokensPerMinute: 1_200_000}, 400*time.Millisecond)
	var wg sync.WaitGroup
	var ok, refused atomic.Int64
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch f.chat(t, 180_000).Code {
			case http.StatusOK:
				ok.Add(1)
			case http.StatusTooManyRequests:
				refused.Add(1)
			}
		}()
	}
	wg.Wait()
	assert.LessOrEqual(t, ok.Load(), int64(7), "reservations stop the burst at the limit")
	assert.Equal(t, int64(10), ok.Load()+refused.Load())
}

func TestTPMReserve_ReconcilesToActualUsage(t *testing.T) {
	f := newReserveFixture(t, &LimitsConfig{TokensPerMinute: 1_200_000}, 0)
	require.Equal(t, http.StatusOK, f.chat(t, 180_000).Code)
	assert.EqualValues(t, 60, f.minuteTokens(), "reservation replaced by the 30+30 reported tokens")
}

func TestTPMReserve_ReleasedWhenUpstreamFails(t *testing.T) {
	f := newReserveFixture(t, &LimitsConfig{TokensPerMinute: 1_200_000}, 0)
	f.status.Store(http.StatusBadRequest)
	f.upBody = `{"error":{"message":"bad"}}`
	require.NotEqual(t, http.StatusOK, f.chat(t, 180_000).Code)
	assert.EqualValues(t, 0, f.minuteTokens(), "a failed call releases its reservation")
}

func TestTPMReserve_RolledBackOnRefusal(t *testing.T) {
	f := newReserveFixture(t, &LimitsConfig{RequestsPerMinute: 1, TokensPerMinute: 1_200_000}, 0)
	require.Equal(t, http.StatusOK, f.chat(t, 180_000).Code)
	require.Equal(t, http.StatusTooManyRequests, f.chat(t, 180_000).Code)
	assert.EqualValues(t, 60, f.minuteTokens(), "the refused request leaves no reservation")
}

func TestTPMReserve_NoStoreCallsWithoutTokensPerMinute(t *testing.T) {
	f := newReserveFixture(t, &LimitsConfig{RequestsPerMinute: 100}, 0)
	require.Equal(t, http.StatusOK, f.chat(t, 180_000).Code)
	assert.EqualValues(t, 3, f.store.calls.Load())
	for _, k := range []string{metricTokIn, metricTokOut} {
		v, _ := f.gw.limiter.getCounter("user", "alice", k, windowMin, f.gw.limiter.now())
		assert.EqualValues(t, 0, v, "no minute token counter without tokensPerMinute")
	}
}

func TestTPMReserve_ReservationWithoutLimitMakesNoEntries(t *testing.T) {
	store := &callCountingStore{counterStore: newMemoryStore()}
	l := newLimiter(store, true)
	scopes := []limitScope{{kind: "user", id: "u", limits: &LimitsConfig{RequestsPerMinute: 5}}, {kind: totalScopeKind, id: totalScopeID}}
	v, _ := l.checkAndCountInfo(scopes, 180_000)
	require.Nil(t, v)
	assert.EqualValues(t, 1, store.calls.Load())
	assert.Nil(t, scopes[0].resv)
	l.releaseReservations(scopes)
	assert.EqualValues(t, 1, store.calls.Load(), "nothing to release")
}

func TestTPMReserve_SettlesIntoCompletionMinute(t *testing.T) {
	now := time.Date(2026, 8, 20, 10, 0, 30, 0, time.UTC)
	l := newLimiter(nil, true)
	l.nowFn = func() time.Time { return now }
	scopes := []limitScope{{kind: "user", id: "u", limits: &LimitsConfig{TokensPerMinute: 1_000_000}}}
	v, _ := l.checkAndCountInfo(scopes, 180_000)
	require.Nil(t, v)
	got, _ := l.getCounter("user", "u", metricTokIn, windowMin, now)
	assert.EqualValues(t, 180_000, got)

	later := now.Add(time.Minute)
	l.nowFn = func() time.Time { return later }
	l.account(scopes, usage{prompt: 500, completion: 20}, 0)
	got, _ = l.getCounter("user", "u", metricTokIn, windowMin, now)
	assert.EqualValues(t, 0, got, "reservation leaves the minute it was made in")
	got, _ = l.getCounter("user", "u", metricTokIn, windowMin, later)
	assert.EqualValues(t, 500, got)

	l.account(scopes, usage{prompt: 500}, 0)
	got, _ = l.getCounter("user", "u", metricTokIn, windowMin, later)
	assert.EqualValues(t, 1000, got, "a settled reservation is not released twice (failover re-accounting)")
}

const (
	anthropicCachedBody = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":8000,"cache_creation_input_tokens":2000,"cache_read_input_tokens":160000,"output_tokens":500}}`
	anthropicCachedSSE  = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-test\",\"content\":[],\"usage\":{\"input_tokens\":8000,\"cache_creation_input_tokens\":2000,\"cache_read_input_tokens\":160000,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":500}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	openAICachedBody = `{"id":"c1","model":"gpt-test","choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":170000,"completion_tokens":500,"prompt_tokens_details":{"cached_tokens":160000}}}`
	openAICachedSSE  = "data: {\"id\":\"c1\",\"model\":\"gpt-test\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"id\":\"c1\",\"model\":\"gpt-test\",\"choices\":[],\"usage\":{\"prompt_tokens\":170000,\"completion_tokens\":500,\"prompt_tokens_details\":{\"cached_tokens\":160000}}}\n\n" +
		"data: [DONE]\n\n"
)

const tpmCacheLimit = 1_200_000

// cachedUsageGateway serves upstream (content type ct, body upstreamBody) for
// both providers and gives alice a tokensPerMinute limit.
func cachedUsageGateway(t *testing.T, ct, upstreamBody string) *Gateway {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ct)
		_, _ = w.Write([]byte(upstreamBody))
	}))
	t.Cleanup(srv.Close)
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"anthropic": {Type: providerTypeAnthropic, BaseURL: srv.URL, APIKey: "k", Models: []string{"claude-test"}},
		"openai":    {Type: providerTypeOpenAI, BaseURL: srv.URL, APIKey: "k", Models: []string{"gpt-test"}},
	}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: &LimitsConfig{TokensPerMinute: tpmCacheLimit}}}}
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	require.NoError(t, err)
	gw := h.(*Gateway)
	gw.limiter.spawn = func(f func()) { f() }
	return gw
}

func TestTokensPerMinute_ExcludesCachedPromptTokens(t *testing.T) {
	cases := []struct {
		name, path, ct, upstream, reqBody, authHeader string
	}{
		{"messages passthrough", "/v1/messages", "application/json", anthropicCachedBody, `{"model":"claude-test","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`, "x-api-key"},
		{"chat translated anthropic", "/v1/chat/completions", "application/json", anthropicCachedBody, `{"model":"claude-test","messages":[{"role":"user","content":"hi"}]}`, "Authorization"},
		{"chat translated anthropic stream", "/v1/chat/completions", "text/event-stream", anthropicCachedSSE, `{"model":"claude-test","stream":true,"messages":[{"role":"user","content":"hi"}]}`, "Authorization"},
		{"native anthropic", "/anthropic/v1/messages", "application/json", anthropicCachedBody, `{"model":"claude-test","messages":[]}`, "Authorization"},
		{"native anthropic stream", "/anthropic/v1/messages", "text/event-stream", anthropicCachedSSE, `{"model":"claude-test","stream":true,"messages":[]}`, "Authorization"},
		{"chat openai", "/v1/chat/completions", "application/json", openAICachedBody, `{"model":"gpt-test","messages":[{"role":"user","content":"hi"}]}`, "Authorization"},
		{"chat openai stream", "/v1/chat/completions", "text/event-stream", openAICachedSSE, `{"model":"gpt-test","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`, "Authorization"},
		{"native openai", "/openai/v1/chat/completions", "application/json", openAICachedBody, `{"model":"gpt-test","messages":[]}`, "Authorization"},
		{"native openai stream", "/openai/v1/chat/completions", "text/event-stream", openAICachedSSE, `{"model":"gpt-test","stream":true,"messages":[]}`, "Authorization"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gw := cachedUsageGateway(t, c.ct, c.upstream)
			req := httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(c.reqBody))
			if c.authHeader == "x-api-key" {
				req.Header.Set("x-api-key", "sk-alice")
			} else {
				req.Header.Set("Authorization", "Bearer sk-alice")
			}
			rec := httptest.NewRecorder()
			gw.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			now := time.Now()
			minIn, _ := gw.limiter.getCounter("user", "alice", metricTokIn, windowMin, now)
			minOut, _ := gw.limiter.getCounter("user", "alice", metricTokOut, windowMin, now)
			dayIn, _ := gw.limiter.getCounter("user", "alice", metricTokIn, windowDay, now)
			assert.EqualValues(t, 500, minOut)
			assert.Equal(t, int64(170000), dayIn, "day window keeps the full prompt count")
			assert.EqualValues(t, 10000, minIn, "minute window counts uncached input only (170K prompt - 160K cached)")
		})
	}
}

func TestUsageMinutePrompt(t *testing.T) {
	assert.EqualValues(t, 100, usage{prompt: 100}.minutePrompt())
	assert.EqualValues(t, 40, usage{prompt: 100, cached: 60}.minutePrompt())
	assert.EqualValues(t, 0, usage{prompt: 100, cached: 100}.minutePrompt())
	assert.EqualValues(t, 0, usage{prompt: 100, cached: 500}.minutePrompt(), "cached beyond prompt clamps to zero")
	assert.EqualValues(t, 100, usage{prompt: 100, cached: -5}.minutePrompt())
}

func TestTokensPerMinute_CachedHeavyClientIsNotLockedOut(t *testing.T) {
	now := time.Date(2026, 8, 20, 10, 0, 30, 0, time.UTC)
	l := newLimiter(nil, true)
	l.nowFn = func() time.Time { return now }
	scopes := []limitScope{{kind: "user", id: "u", limits: &LimitsConfig{TokensPerMinute: 100_000}}}
	for i := 0; i < 5; i++ {
		require.Nil(t, l.checkAndCount(scopes), "request %d", i+1)
		l.account(scopes, usage{prompt: 170_000, cached: 160_000, completion: 1_000}, 0)
	}
	assert.Nil(t, l.checkAndCount(scopes), "55K uncached input + output stays under 100K")
	l.account(scopes, usage{prompt: 170_000, cached: 100_000, completion: 1_000}, 0)
	assert.NotNil(t, l.checkAndCount(scopes), "uncached usage past the limit still blocks")
}
