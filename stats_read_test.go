package traefikllmgateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// This file counts counterStore round trips per request. One redisStore call pipelines its whole batch, so
// calls equal round trips.

// roundTripCountingStore counts every call to the wrapped counterStore.
type roundTripCountingStore struct {
	delegate counterStore
	mu       sync.Mutex
	calls    int
}

func (s *roundTripCountingStore) getMulti(keys []string) ([]int64, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return s.delegate.getMulti(keys)
}

func (s *roundTripCountingStore) incrMulti(entries []counterIncr) ([]int64, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return s.delegate.incrMulti(entries)
}

func (s *roundTripCountingStore) incrAndGetMulti(entries []counterIncr, reads []string) ([]int64, []int64, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return s.delegate.incrAndGetMulti(entries, reads)
}

func (s *roundTripCountingStore) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// buildRoundTripTestGateway builds a one-provider Gateway, then swaps in a counting store and a synchronous
// spawn so async writes are counted deterministically.
func buildRoundTripTestGateway(t *testing.T, srv *httptest.Server, cfgFn func(*Config)) (*Gateway, *roundTripCountingStore) {
	t.Helper()
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"openai": {Type: "openai", BaseURL: srv.URL, APIKey: "k", Models: []string{"gpt-test"}},
	}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{
		{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: &LimitsConfig{}},
	}}
	if cfgFn != nil {
		cfgFn(cfg)
	}

	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw, ok := h.(*Gateway)
	if !ok {
		t.Fatal("handler is not *Gateway")
	}

	counting := &roundTripCountingStore{delegate: newMemoryStore()}
	gw.limiter.store = counting
	gw.limiter.spawn = func(f func()) { f() } // synchronous, so async writes are counted
	return gw, counting
}

const roundTripTestRespBody = `{"id":"chatcmpl-1","object":"chat.completion","model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`

func roundTripTestUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(roundTripTestRespBody))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func roundTripChatRequest(t *testing.T) *http.Request {
	t.Helper()
	body := map[string]any{"model": "gpt-test", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	return newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body)
}

// TestRoundTrips_SingleGroupChat_Defaults_TwoSyncOneAsync: with stats off a chat request costs 2 synchronous
// calls (admission, account) and 1 async one (recordProviderAttempt).
func TestRoundTrips_SingleGroupChat_Defaults_TwoSyncOneAsync(t *testing.T) {
	srv := roundTripTestUpstream(t)
	gw, counting := buildRoundTripTestGateway(t, srv, nil)

	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, roundTripChatRequest(t))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}

	got := counting.total()
	t.Logf("BEFORE (defaults, no admin stats): %d counterStore round trips for one single-group chat request", got)
	if got != 3 {
		t.Errorf("round trips = %d, want 3 (2 sync + 1 async, command table)", got)
	}
}

// TestRoundTrips_SingleGroupChat_AllStatsOn_NoNewSyncRoundTrips: with every admin stat on, a plain request
// still makes 2 synchronous calls; the new counters ride them. Async calls are 2, the second being
// recordLastSeen, due at most once per scope per lastSeenGateThrottle.
func TestRoundTrips_SingleGroupChat_AllStatsOn_NoNewSyncRoundTrips(t *testing.T) {
	srv := roundTripTestUpstream(t)
	gw, counting := buildRoundTripTestGateway(t, srv, func(cfg *Config) {
		cfg.Admin = &AdminConfig{Enabled: true, Stats: &AdminStatsConfig{UserModel: true, Latency: true}}
		cfg.Metrics = &MetricsConfig{Enabled: true}
	})

	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, roundTripChatRequest(t))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}

	got := counting.total()
	t.Logf("AFTER (admin.stats.userModel=true, admin.stats.latency=true, metrics on, no cache): %d counterStore round trips for the SAME single-group chat request", got)
	if got != 4 {
		t.Errorf("round trips with all stats on = %d, want 4 (2 sync + 2 async: checkAndCount, accountWith, recordProviderAttempt, recordLastSeen) — every new counter family rides an EXISTING sync batch except last-seen, which is its own async write by design (P9 fix)", got)
	}
}

// TestRoundTrips_SingleGroupChat_AdminEnabledStatsOff_FourRoundTripsWhenLastSeenDue: last seen depends on
// admin.enabled alone, not on the stats opt-ins, so this is 4 round trips, not 3.
func TestRoundTrips_SingleGroupChat_AdminEnabledStatsOff_FourRoundTripsWhenLastSeenDue(t *testing.T) {
	srv := roundTripTestUpstream(t)
	gw, counting := buildRoundTripTestGateway(t, srv, func(cfg *Config) {
		cfg.Admin = &AdminConfig{Enabled: true} // Stats left nil: userModel/latency both default off
	})

	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, roundTripChatRequest(t))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}

	got := counting.total()
	t.Logf("admin.enabled=true, stats.userModel/latency both off, last-seen due: %d counterStore round trips", got)
	if got != 4 {
		t.Errorf("round trips = %d, want 4 (2 sync + 2 async: checkAndCount, accountWith, recordProviderAttempt, recordLastSeen) — admin.enabled alone gates last-seen, not the opt-in stats", got)
	}
}

// TestRoundTrips_SingleGroupChat_CacheHit_AddsExactlyOneAsyncRoundTrip: a cache hit costs admission plus
// recordCacheHit, with no account or provider accounting.
func TestRoundTrips_SingleGroupChat_CacheHit_AddsExactlyOneAsyncRoundTrip(t *testing.T) {
	srv := roundTripTestUpstream(t)
	redisLn := newBehavioralRedisServer(t)
	gw, counting := buildRoundTripTestGateway(t, srv, func(cfg *Config) {
		cfg.Redis = &RedisConfig{Address: redisLn.Addr().String()}
		cfg.Cache = CacheConfig{Enabled: true, TTL: "1m"}
		cfg.Admin = &AdminConfig{Enabled: true}
	})
	// The response cache's own Redis calls are not counterStore calls and are not counted.

	req1 := roundTripChatRequest(t)
	rec1 := httptest.NewRecorder()
	gw.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK || rec1.Header().Get("X-Llmgw-Cache") != "miss" {
		t.Fatalf("first request: status=%d cache=%q, want 200/miss", rec1.Code, rec1.Header().Get("X-Llmgw-Cache"))
	}
	baseline := counting.total()
	t.Logf("miss (cache+admin on): %d cumulative counterStore round trips", baseline)

	req2 := roundTripChatRequest(t)
	rec2 := httptest.NewRecorder()
	gw.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || rec2.Header().Get("X-Llmgw-Cache") != "hit" {
		t.Fatalf("second request: status=%d cache=%q, want 200/hit", rec2.Code, rec2.Header().Get("X-Llmgw-Cache"))
	}

	hitOwnCalls := counting.total() - baseline
	t.Logf("hit (cache+admin on): %d counterStore round trips for this ONE request (checkAndCount + recordCacheHit)", hitOwnCalls)
	if hitOwnCalls != 2 {
		t.Errorf("cache-hit round trips = %d, want 2 (checkAndCount + recordCacheHit; no account(), no recordProviderAttempt)", hitOwnCalls)
	}
}
