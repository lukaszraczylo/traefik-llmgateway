package traefikllmgateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func decisionInt(v int) *int { return &v }

func TestCompileSmartDecisionDefaults(t *testing.T) {
	d, err := compileSmartDecision("r", &SmartRouterDecisionConfig{Provider: "gx10"}, smartClassifierV2)
	if err != nil {
		t.Fatal(err)
	}
	if d.provider != "gx10" || d.path != "/v1/decide" || d.live || d.timeout != 500*time.Millisecond || d.minProb != 700 || d.band != 100 {
		t.Fatalf("defaults wrong: %+v", d)
	}
}

func TestCompileSmartDecisionLiveAndOverrides(t *testing.T) {
	d, err := compileSmartDecision("r", &SmartRouterDecisionConfig{
		Provider: "gx10", Path: "/x", Mode: "live", Timeout: "2s", MinProb: decisionInt(1000), Band: decisionInt(1),
	}, smartClassifierV2)
	if err != nil {
		t.Fatal(err)
	}
	if !d.live || d.path != "/x" || d.timeout != 2*time.Second || d.minProb != 1000 || d.band != 1 {
		t.Fatalf("overrides wrong: %+v", d)
	}
	if d, err = compileSmartDecision("r", &SmartRouterDecisionConfig{Provider: "g", Timeout: "50ms"}, smartClassifierV2); err != nil || d.timeout != 50*time.Millisecond {
		t.Fatalf("min timeout rejected: %v %+v", err, d)
	}
}

func TestCompileSmartDecisionErrors(t *testing.T) {
	cases := []struct {
		name       string
		cfg        *SmartRouterDecisionConfig
		classifier string
	}{
		{"mode on", &SmartRouterDecisionConfig{Provider: "p", Mode: "on"}, "v2"},
		{"timeout too low", &SmartRouterDecisionConfig{Provider: "p", Timeout: "10ms"}, "v2"},
		{"timeout too high", &SmartRouterDecisionConfig{Provider: "p", Timeout: "3s"}, "v2"},
		{"timeout garbage", &SmartRouterDecisionConfig{Provider: "p", Timeout: "abc"}, "v2"},
		{"minProb 0", &SmartRouterDecisionConfig{Provider: "p", MinProb: decisionInt(0)}, "v2"},
		{"minProb 1001", &SmartRouterDecisionConfig{Provider: "p", MinProb: decisionInt(1001)}, "v2"},
		{"band 0", &SmartRouterDecisionConfig{Provider: "p", Band: decisionInt(0)}, "v2"},
		{"band 1001", &SmartRouterDecisionConfig{Provider: "p", Band: decisionInt(1001)}, "v2"},
		{"empty provider", &SmartRouterDecisionConfig{}, "v2"},
		{"classifier v1", &SmartRouterDecisionConfig{Provider: "p"}, "v1"},
		{"classifier empty", &SmartRouterDecisionConfig{Provider: "p"}, ""},
		{"path without slash", &SmartRouterDecisionConfig{Provider: "p", Path: "v1/decide"}, "v2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, err := compileSmartDecision("myrouter", tc.cfg, tc.classifier)
			if err == nil || d != nil {
				t.Fatalf("want error, got %+v %v", d, err)
			}
			if !strings.Contains(err.Error(), `router "myrouter"`) {
				t.Fatalf("error must name router: %v", err)
			}
		})
	}
}

func TestCompileSmartDecisionOff(t *testing.T) {
	if d, err := compileSmartDecision("r", nil, smartClassifierV1); d != nil || err != nil {
		t.Fatalf("nil cfg: %+v %v", d, err)
	}
	if d, err := compileSmartDecision("r", &SmartRouterDecisionConfig{Mode: "off"}, smartClassifierV1); d != nil || err != nil {
		t.Fatalf("off: %+v %v", d, err)
	}
}

func decisionRouters(provider string) map[string]*smartRouter {
	return map[string]*smartRouter{"r": {name: "r", decision: &smartDecisionCfg{provider: provider, path: "/v1/decide"}}}
}

func TestValidateRouterDecisions(t *testing.T) {
	cfg := &Config{Providers: map[string]*ProviderConfig{
		"gx10":  {PathBaseURLs: map[string]string{"/v1/decide": "http://x"}},
		"bare":  {},
		"decid": {PathBaseURLs: map[string]string{"/v1/decider": "http://x"}},
		"wide":  {PathBaseURLs: map[string]string{"/v1": "http://x"}},
	}}
	if err := validateRouterDecisions(decisionRouters("gx10"), cfg); err != nil {
		t.Fatalf("matching key: %v", err)
	}
	if err := validateRouterDecisions(decisionRouters("wide"), cfg); err != nil {
		t.Fatalf("whole-segment prefix: %v", err)
	}
	if err := validateRouterDecisions(map[string]*smartRouter{"r": {name: "r"}}, cfg); err != nil {
		t.Fatalf("no decision: %v", err)
	}
	err := validateRouterDecisions(decisionRouters("nope"), cfg)
	if err == nil || !strings.Contains(err.Error(), `"r"`) || !strings.Contains(err.Error(), `"nope"`) {
		t.Fatalf("unknown provider: %v", err)
	}
	for _, p := range []string{"bare", "decid"} {
		if err := validateRouterDecisions(decisionRouters(p), cfg); err == nil || !strings.Contains(err.Error(), p) {
			t.Fatalf("provider %s without matching prefix: %v", p, err)
		}
	}
}

func TestLongestPathPrefix(t *testing.T) {
	m := map[string]string{"/v1": "a", "/v1/decide": "b"}
	if k, ok := longestPathPrefix("/v1/decide/x", m); !ok || k != "/v1/decide" {
		t.Fatalf("got %q %v", k, ok)
	}
	if _, ok := longestPathPrefix("/v2", m); ok {
		t.Fatal("unexpected match")
	}
}

func TestCompileSmartRouterDecisionWiring(t *testing.T) {
	cfg := &SmartRouterConfig{
		Classifier: "v2",
		Tiers:      []SmartRouterTier{{Name: "a", Models: []string{"p/a"}}},
		Decision:   &SmartRouterDecisionConfig{Provider: "gx10", Mode: "live"},
	}
	rt, err := compileSmartRouter("r", cfg, nil)
	if err != nil || rt.decision == nil || !rt.decision.live {
		t.Fatalf("decision not compiled: %v %+v", err, rt)
	}
	cfg.Classifier = ""
	if _, err = compileSmartRouter("r", cfg, nil); err == nil {
		t.Fatal("v1 router with decision must fail")
	}
	cfg.Decision = nil
	if rt, err = compileSmartRouter("r", cfg, nil); err != nil || rt.decision != nil {
		t.Fatalf("absent decision must stay off: %v", err)
	}
}

type decisionFixture struct {
	g    *Gateway
	rt   *smartRouter
	clk  *decisionClock
	hits *int64
}

type decisionClock struct {
	t  time.Time
	mu sync.Mutex
}

func (c *decisionClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *decisionClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

const decisionOKBody = `{"model":"THX-02","answers":{"tier":{"type":"score","probabilities":{"0":0.1,"1":0.15,"2":0.75}}},"latency_ms":5}`

// newDecisionFixture builds a gateway whose "gx10" provider serves /v1/decide from handler.
func newDecisionFixture(t *testing.T, tierCount int, timeout string, handler http.HandlerFunc) *decisionFixture {
	t.Helper()
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	tiers := make([]SmartRouterTier, tierCount)
	models := make([]string, tierCount)
	for i := range tiers {
		models[i] = "m" + string(rune('0'+i))
		tiers[i] = SmartRouterTier{Name: "t" + string(rune('a'+i)), MinScore: i * 250, Models: []string{models[i]}}
	}
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"gx10": {Type: "openai", BaseURL: srv.URL, APIKey: "k", Models: models, PathBaseURLs: map[string]string{"/v1/decide": srv.URL}},
	}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: &LimitsConfig{}}}}
	cfg.SmartRouters = map[string]*SmartRouterConfig{"auto": {
		Tiers:      tiers,
		Classifier: smartClassifierV2,
		Decision:   &SmartRouterDecisionConfig{Provider: "gx10", Timeout: timeout},
	}}
	_, g := buildRouterGateway(t, cfg)
	rt := g.registry.routers["auto"]
	if rt == nil || rt.decision == nil {
		t.Fatal("router or decision missing")
	}
	clk := &decisionClock{t: time.Unix(1_700_000_000, 0)}
	rt.decision.dec = newSmartDecider(clk.now)
	return &decisionFixture{g: g, rt: rt, clk: clk, hits: &hits}
}

func (f *decisionFixture) hitCount() int64 { return atomic.LoadInt64(f.hits) }

func okHandler(w http.ResponseWriter, _ *http.Request) {
	_, _ = io.WriteString(w, decisionOKBody)
}

func TestRouterDecisionRequestBody(t *testing.T) {
	for _, n := range []int{2, 4} {
		f := newDecisionFixture(t, n, "", okHandler)
		var got decisionRequest
		if err := json.Unmarshal(decisionRequestBody(f.rt, "hello"), &got); err != nil {
			t.Fatal(err)
		}
		names := make([]string, n)
		for i, tr := range f.rt.tiers {
			names[i] = tr.name
		}
		q := got.Questions["tier"]
		if q.Type != "score" || got.State != "hello" || !reflect.DeepEqual(q.Criteria, names) {
			t.Fatalf("n=%d body wrong: %+v", n, got)
		}
		want := "Pick the cheapest tier whose model can answer this request well. Tiers run from cheapest and weakest to strongest: " + strings.Join(names, ", ") + "."
		if q.Instructions != want {
			t.Fatalf("instructions %q", q.Instructions)
		}
	}
}

func TestRouterDecisionDecode(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		tiers  int
		rank   int
		prob   int
		wantOK bool
	}{
		{"argmax", `{"answers":{"tier":{"probabilities":{"0":0.1,"1":0.15,"2":0.75}}}}`, 3, 2, 750, true},
		{"rounds per mille", `{"answers":{"tier":{"probabilities":{"0":0.9235,"1":0.0765}}}}`, 2, 0, 924, true},
		{"missing answers", `{"model":"THX-02"}`, 3, 0, 0, false},
		{"key out of range", `{"answers":{"tier":{"probabilities":{"0":0.1,"3":0.9}}}}`, 3, 0, 0, false},
		{"non json", `not json`, 3, 0, 0, false},
		{"empty map", `{"answers":{"tier":{"probabilities":{}}}}`, 3, 0, 0, false},
		{"error envelope", `{"error":"bad"}`, 3, 0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rank, prob, ok := decodeDecisionAnswer([]byte(tt.body), tt.tiers)
			if ok != tt.wantOK || (ok && (rank != tt.rank || prob != tt.prob)) {
				t.Fatalf("got (%d,%d,%v)", rank, prob, ok)
			}
		})
	}
}

func TestRouterDecisionState(t *testing.T) {
	sys := strings.Repeat("s", 2000)
	ask := strings.Repeat("a", 10000)
	if got := decisionState(sys, ask); len(got) != 1024+2+8192 {
		t.Fatalf("len %d", len(got))
	}
	if got := decisionState("", ask); got != ask[:8192] {
		t.Fatalf("empty system len %d", len(got))
	}
	if got := decisionState(sys, ask); !strings.HasPrefix(got, sys[:1024]+"\n\n"+ask[:8]) {
		t.Fatal("head of system and ask not kept")
	}
	multi := strings.Repeat("é", 600)
	if got := decisionState(multi, multi); !utf8.ValidString(got) {
		t.Fatal("cut inside a rune")
	}
}

func TestRouterDecisionStatusErrors(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized} {
		f := newDecisionFixture(t, 3, "", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":"nope"}`)
		})
		if a := f.g.askDecisionModel(context.Background(), f.rt, "s"); a.outcome != decisionError {
			t.Fatalf("status %d: outcome %q", status, a.outcome)
		}
	}
}

func TestRouterDecisionBadBodyIsError(t *testing.T) {
	f := newDecisionFixture(t, 3, "", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) })
	if a := f.g.askDecisionModel(context.Background(), f.rt, "s"); a.outcome != decisionError {
		t.Fatalf("outcome %q", a.outcome)
	}
}

func TestRouterDecisionSendsAuthAndPath(t *testing.T) {
	var auth, path string
	f := newDecisionFixture(t, 3, "", func(w http.ResponseWriter, r *http.Request) {
		auth, path = r.Header.Get("Authorization"), r.URL.Path
		okHandler(w, r)
	})
	a := f.g.askDecisionModel(context.Background(), f.rt, "s")
	if a.outcome != "" || a.rank != 2 || a.prob != 750 {
		t.Fatalf("answer %+v", a)
	}
	if auth != "Bearer k" || path != "/v1/decide" {
		t.Fatalf("auth %q path %q", auth, path)
	}
}

func TestRouterDecisionTimeout(t *testing.T) {
	f := newDecisionFixture(t, 3, "50ms", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
		okHandler(w, r)
	})
	start := time.Now()
	a := f.g.askDecisionModel(context.Background(), f.rt, "s")
	if a.outcome != decisionTimeout {
		t.Fatalf("outcome %q", a.outcome)
	}
	if el := time.Since(start); el > time.Second {
		t.Fatalf("took %s", el)
	}
}

func TestRouterDecisionClientCancelSkipsBreaker(t *testing.T) {
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	var slow atomic.Bool
	slow.Store(true)
	f := newDecisionFixture(t, 3, "2s", func(w http.ResponseWriter, r *http.Request) {
		if slow.Load() {
			started <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		okHandler(w, r)
	})
	t.Cleanup(func() { close(release) })
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-started
			cancel()
		}()
		if a := f.g.askDecisionModel(ctx, f.rt, "c"+strconv.Itoa(i)); a.outcome != decisionError {
			t.Fatalf("cancel %d outcome %q", i, a.outcome)
		}
	}
	slow.Store(false)
	before := f.hitCount()
	if a := f.g.askDecisionModel(context.Background(), f.rt, "after"); a.outcome != "" || f.hitCount() != before+1 {
		t.Fatalf("breaker opened by client cancels: outcome %q", a.outcome)
	}
}

func TestRouterDecisionBreaker(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	f := newDecisionFixture(t, 3, "", func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		okHandler(w, r)
	})
	ctx := context.Background()
	ask := func(i int) decisionAnswer { return f.g.askDecisionModel(ctx, f.rt, "s"+strconv.Itoa(i)) }
	for i := 0; i < 3; i++ {
		if a := ask(i); a.outcome != decisionError {
			t.Fatalf("call %d outcome %q", i, a.outcome)
		}
	}
	if a := ask(3); a.outcome != decisionBreaker || f.hitCount() != 3 {
		t.Fatalf("outcome %q hits %d", a.outcome, f.hitCount())
	}
	f.clk.advance(30 * time.Second)
	fail.Store(false)
	if a := ask(4); a.outcome != "" || f.hitCount() != 4 {
		t.Fatalf("after reopen: outcome %q hits %d", a.outcome, f.hitCount())
	}
	// A success resets the count: two failures then no trip.
	fail.Store(true)
	ask(5)
	ask(6)
	fail.Store(false)
	ask(7)
	fail.Store(true)
	ask(8)
	ask(9)
	if a := ask(10); a.outcome == decisionBreaker {
		t.Fatal("breaker tripped although a success reset the count")
	}
}

func TestRouterDecisionCache(t *testing.T) {
	f := newDecisionFixture(t, 3, "", okHandler)
	ctx := context.Background()
	first := f.g.askDecisionModel(ctx, f.rt, "same")
	second := f.g.askDecisionModel(ctx, f.rt, "same")
	if first.outcome != "" || second.outcome != decisionCache || second.rank != first.rank || second.prob != first.prob || f.hitCount() != 1 {
		t.Fatalf("first %+v second %+v hits %d", first, second, f.hitCount())
	}
	f.clk.advance(10*time.Minute + time.Second)
	if a := f.g.askDecisionModel(ctx, f.rt, "same"); a.outcome != "" || f.hitCount() != 2 {
		t.Fatalf("after ttl: %+v hits %d", a, f.hitCount())
	}
	for i := 0; i < 1100; i++ {
		f.g.askDecisionModel(ctx, f.rt, "state-"+strconv.Itoa(i))
	}
	if n := f.rt.decision.dec.cacheLen(); n > 1024 {
		t.Fatalf("cache size %d", n)
	}
}

func TestRouterDecisionCacheServedWhileBreakerOpen(t *testing.T) {
	var fail atomic.Bool
	f := newDecisionFixture(t, 3, "", func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		okHandler(w, r)
	})
	ctx := context.Background()
	f.g.askDecisionModel(ctx, f.rt, "warm")
	fail.Store(true)
	for i := 0; i < 3; i++ {
		f.g.askDecisionModel(ctx, f.rt, "cold"+strconv.Itoa(i))
	}
	if a := f.g.askDecisionModel(ctx, f.rt, "warm"); a.outcome != decisionCache {
		t.Fatalf("outcome %q", a.outcome)
	}
}

func TestRouterDecisionContextCancel(t *testing.T) {
	f := newDecisionFixture(t, 3, "", func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan decisionAnswer, 1)
	go func() { done <- f.g.askDecisionModel(ctx, f.rt, "s") }()
	select {
	case a := <-done:
		if a.outcome != decisionTimeout && a.outcome != decisionError {
			t.Fatalf("outcome %q", a.outcome)
		}
	case <-time.After(time.Second):
		t.Fatal("hung")
	}
}

func TestRouterDecisionConcurrent(t *testing.T) {
	f := newDecisionFixture(t, 3, "", okHandler)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			f.g.askDecisionModel(context.Background(), f.rt, "s"+strconv.Itoa(i%4))
		}(i)
	}
	wg.Wait()
}

func TestRouterDecisionOutcomeNames(t *testing.T) {
	seen := map[string]bool{}
	for _, o := range routerDecisionOutcomes {
		if o == "" || seen[o] {
			t.Fatalf("bad outcome %q", o)
		}
		seen[o] = true
	}
	if len(seen) != 7 {
		t.Fatalf("got %d outcomes", len(seen))
	}
}

func TestRouterDecisionIgnoresRequestRecorders(t *testing.T) {
	f := newDecisionFixture(t, 3, "", okHandler)
	var attempts, latencies int64
	ctx := withAttemptRecorder(context.Background(), func(*http.Response, error) { atomic.AddInt64(&attempts, 1) })
	ctx = withLatencyRecorder(ctx, func(latencySample) { atomic.AddInt64(&latencies, 1) })
	if a := f.g.askDecisionModel(ctx, f.rt, "s"); a.outcome != "" {
		t.Fatalf("outcome %q", a.outcome)
	}
	if n := atomic.LoadInt64(&attempts); n != 0 {
		t.Fatalf("attempt recorder called %d times", n)
	}
	if n := atomic.LoadInt64(&latencies); n != 0 {
		t.Fatalf("latency recorder called %d times", n)
	}
}

func TestRouterDecisionNonOpenAIProviderIsError(t *testing.T) {
	f := newDecisionFixture(t, 3, "", okHandler)
	f.g.adapters["gx10"] = &fakeAdapter{}
	if a := f.g.askDecisionModel(context.Background(), f.rt, "s"); a.outcome != decisionError {
		t.Fatalf("outcome %q", a.outcome)
	}
}

func TestRouterDecisionParentCancelIsError(t *testing.T) {
	f := newDecisionFixture(t, 3, "", okHandler)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if a := f.g.askDecisionModel(ctx, f.rt, "s"); a.outcome != decisionError {
		t.Fatalf("outcome %q", a.outcome)
	}
}

func assistRouter(t *testing.T, band int, live bool, session bool) *smartRouter {
	t.Helper()
	rt := newClassifyTestRouter(t, func(c *SmartRouterConfig) {
		c.Classifier = smartClassifierV2
		c.Tiers = []SmartRouterTier{
			{Name: "cheap", MinScore: 0, Models: []string{"openai/gpt-mini"}},
			{Name: "mid", MinScore: 350, Models: []string{"openai/gpt-mid"}},
			{Name: "top", MinScore: 600, Models: []string{"openai/gpt-top"}},
		}
		if session {
			c.Session = &SmartRouterSessionConfig{Enabled: true}
		}
	})
	rt.decision = &smartDecisionCfg{band: band, minProb: 700, live: live}
	return rt
}

type stubAssist struct {
	ans   decisionAnswer
	calls int
}

func (s *stubAssist) fn(*smartFeatures) decisionAnswer {
	s.calls++
	return s.ans
}

const assistAsk = "hello there"

func TestSmartNearBoundary(t *testing.T) {
	rt := assistRouter(t, 100, true, false)
	assert.True(t, smartNearBoundary(rt, 300))
	assert.False(t, smartNearBoundary(rt, 120))
	assert.True(t, smartNearBoundary(rt, 690))
}

func TestApplyDecision(t *testing.T) {
	rt := assistRouter(t, 100, true, false)
	tests := []struct {
		name        string
		wantOutcome string
		ans         decisionAnswer
		rank        int
		wantRank    int
	}{
		{"override up one step", decisionOverride, decisionAnswer{rank: 2, prob: 900}, 0, 1},
		{"override down one step", decisionOverride, decisionAnswer{rank: 0, prob: 900}, 2, 1},
		{"agree", decisionAgree, decisionAnswer{rank: 1, prob: 800}, 1, 1},
		{"low confidence", decisionLowConf, decisionAnswer{rank: 0, prob: 650}, 1, 1},
		{"breaker", decisionBreaker, decisionAnswer{outcome: decisionBreaker}, 1, 1},
		{"timeout", decisionTimeout, decisionAnswer{outcome: decisionTimeout, rank: 2, prob: 999}, 1, 1},
		{"cache override", decisionCache, decisionAnswer{outcome: decisionCache, rank: 1, prob: 900}, 0, 1},
		{"cache low confidence keeps rank", decisionCache, decisionAnswer{outcome: decisionCache, rank: 2, prob: 100}, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotRank, gotOutcome := applyDecision(rt, tt.rank, tt.ans)
			assert.Equal(t, tt.wantRank, gotRank)
			assert.Equal(t, tt.wantOutcome, gotOutcome)
		})
	}
}

func TestClassifyDecisionLiveOverrides(t *testing.T) {
	rt := assistRouter(t, 1000, true, false)
	plain := classifySmartWith(rt, userReq(assistAsk), cacheEndpointChat, nil, nil, nil)
	stub := &stubAssist{ans: decisionAnswer{rank: 2, prob: 900}}
	cls := classifySmartWith(rt, userReq(assistAsk), cacheEndpointChat, nil, nil, stub.fn)
	assert.Equal(t, 1, stub.calls)
	assert.Equal(t, plain.rank+1, cls.rank)
	assert.Equal(t, smartReasonModel, cls.reason)
	assert.Equal(t, decisionOverride, cls.decisionOutcome)
	assert.Equal(t, 2, cls.decisionTier)
	assert.Equal(t, plain.rank, cls.heuristicRank)
}

func TestClassifyDecisionShadowKeepsRank(t *testing.T) {
	rt := assistRouter(t, 1000, false, false)
	plain := classifySmartWith(rt, userReq(assistAsk), cacheEndpointChat, nil, nil, nil)
	stub := &stubAssist{ans: decisionAnswer{rank: 2, prob: 900}}
	cls := classifySmartWith(rt, userReq(assistAsk), cacheEndpointChat, nil, nil, stub.fn)
	assert.Equal(t, 1, stub.calls)
	assert.Equal(t, plain.rank, cls.rank)
	assert.Equal(t, plain.reason, cls.reason)
	assert.Equal(t, decisionOverride, cls.decisionOutcome)
	assert.Equal(t, 2, cls.decisionTier)
}

func TestClassifyDecisionTransportFailureHasNoTier(t *testing.T) {
	rt := assistRouter(t, 1000, true, false)
	plain := classifySmartWith(rt, userReq(assistAsk), cacheEndpointChat, nil, nil, nil)
	stub := &stubAssist{ans: decisionAnswer{outcome: decisionTimeout}}
	cls := classifySmartWith(rt, userReq(assistAsk), cacheEndpointChat, nil, nil, stub.fn)
	assert.Equal(t, plain.rank, cls.rank)
	assert.Equal(t, plain.reason, cls.reason)
	assert.Equal(t, decisionTimeout, cls.decisionOutcome)
	assert.Equal(t, -1, cls.decisionTier)
}

func TestClassifyDecisionFarFromBoundarySkips(t *testing.T) {
	rt := assistRouter(t, 100, true, false)
	stub := &stubAssist{ans: decisionAnswer{rank: 2, prob: 900}}
	cls := classifySmartWith(rt, userReq(assistAsk), cacheEndpointChat, nil, nil, stub.fn)
	require.Less(t, cls.score, 100, "the greeting must score far from the first boundary")
	assert.Equal(t, 0, stub.calls)
	assert.Equal(t, -1, cls.decisionTier)
	assert.Equal(t, "", cls.decisionOutcome)
}

func TestClassifyDecisionNoAssistKeepsDefaults(t *testing.T) {
	rt := assistRouter(t, 100, true, false)
	cls := classifySmartWith(rt, userReq(assistAsk), cacheEndpointChat, nil, nil, nil)
	assert.Equal(t, -1, cls.decisionTier)
	assert.Equal(t, "", cls.decisionOutcome)
}

func TestClassifyDecisionSessionPinnedSkips(t *testing.T) {
	rt := assistRouter(t, 1000, true, true)
	stub := &stubAssist{ans: decisionAnswer{rank: 0, prob: 900}}
	f := extractSmartV2(userReq(assistAsk), cacheEndpointChat)
	sc := &smartSessionRun{rt: rt, key: "k", now: 1010, sess: smartSession{found: true, pin: 2, loop: 2, seenAt: 1000, askAt: 1000, askHash: 1, msgCount: 1}}
	cls := classifySmartWith(rt, userReq(assistAsk), cacheEndpointChat, &f, sc, stub.fn)
	require.Equal(t, smartReasonSession, cls.reason)
	assert.Equal(t, 0, stub.calls)
	assert.Equal(t, -1, cls.decisionTier)
}

func TestClassifyDecisionLiveSkipsSettledRequest(t *testing.T) {
	rt := assistRouter(t, 1000, true, false)
	req := userReq(assistAsk)
	req["reasoning_effort"] = "high"
	stub := &stubAssist{ans: decisionAnswer{rank: 0, prob: 990}}
	cls := classifySmartWith(rt, req, cacheEndpointChat, nil, nil, stub.fn)
	assert.Equal(t, 0, stub.calls)
	assert.Equal(t, 2, cls.rank)
	assert.Equal(t, smartReasonFloor, cls.reason)
	assert.Equal(t, "", cls.decisionOutcome)
}

func TestClassifyDecisionShadowCallsEvenWhenSettled(t *testing.T) {
	rt := assistRouter(t, 1000, false, false)
	req := userReq(assistAsk)
	req["reasoning_effort"] = "high"
	stub := &stubAssist{ans: decisionAnswer{rank: 0, prob: 990}}
	cls := classifySmartWith(rt, req, cacheEndpointChat, nil, nil, stub.fn)
	assert.Equal(t, 1, stub.calls)
	assert.Equal(t, 2, cls.rank)
	assert.Equal(t, smartReasonFloor, cls.reason)
}

func TestExtractSmartV2KeepsRawHeads(t *testing.T) {
	long := strings.Repeat("a", 6000) + strings.Repeat("b", 6000)
	req := map[string]any{"messages": []any{msg("system", strings.Repeat("s", 900)+strings.Repeat("t", 900)), msg("user", long)}}
	f := extractSmartV2(req, cacheEndpointChat)
	assert.Equal(t, strings.Repeat("a", 6000)+strings.Repeat("b", 2192), f.ask)
	assert.Equal(t, strings.Repeat("s", 900)+strings.Repeat("t", 124), f.sysHead)
}

func TestExtractSmartV2KeepsRawAsk(t *testing.T) {
	f := extractSmartV2(userReq("Fix this:\n```\ncode\n```"), cacheEndpointChat)
	assert.Equal(t, "Fix this:\n```\ncode\n```", f.ask)
}

func TestRouterReasonNamesIncludeModel(t *testing.T) {
	assert.Equal(t, 11, routerReasonsMax)
	assert.Equal(t, smartReasonBump, routerReasonNames[7])
	assert.Equal(t, smartReasonModel, routerReasonNames[8])
	assert.Equal(t, routerReasonFallback, routerReasonNames[routerReasonsMax-1])
}

func TestPlanSmartRouterDecisionTimeoutFallsBack(t *testing.T) {
	slow := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(400 * time.Millisecond):
		case <-r.Context().Done():
		}
		okHandler(w, r)
	}
	f := newDecisionFixture(t, 3, "50ms", slow)
	f.rt.decision.live = true
	f.rt.decision.band = 1000
	base := newDecisionFixture(t, 3, "50ms", slow)
	base.rt.decision = nil

	req := userReq(assistAsk)
	got, err := f.g.planSmartRouter(context.Background(), f.rt, req, cacheEndpointChat, nil, &group{}, nil)
	require.NoError(t, err)
	want, err := base.g.planSmartRouter(context.Background(), base.rt, req, cacheEndpointChat, nil, &group{}, nil)
	require.NoError(t, err)
	assert.Equal(t, want.startTier, got.startTier)
	assert.Equal(t, decisionTimeout, got.decisionOutcome)
	assert.Equal(t, got.startTier, got.heuristicTier)
	assert.Equal(t, "", got.decisionTier)
}

func decisionStatsPlan(outcome, heuristic, model string) *routerPlan {
	return &routerPlan{
		router: "r", reason: "score", startTier: "mid",
		entries:         []routerPlanEntry{{tier: "mid"}},
		decisionOutcome: outcome, heuristicTier: heuristic, decisionTier: model,
	}
}

func TestRecordRouterDecisionStats(t *testing.T) {
	tests := []struct {
		plan      *routerPlan
		name      string
		wantTiers int
		wantOut   int
	}{
		{decisionStatsPlan(decisionOverride, "mid", "top"), "override", 1, 1},
		{decisionStatsPlan(decisionCache, "mid", "top"), "cache", 1, 1},
		{decisionStatsPlan(decisionTimeout, "", ""), "timeout", 0, 1},
		{decisionStatsPlan(decisionOverride, "mid", ""), "tier missing", 0, 1},
		{decisionStatsPlan("", "", ""), "no call", 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := &Gateway{cfg: &Config{Metrics: &MetricsConfig{Enabled: true}}, routerStats: newRouterStats()}
			g.recordRouterAttempt(tt.plan, 0, cacheEndpointChat, nil)
			dec, tiers := g.routerStats.decisionSnapshot()
			assert.Len(t, dec, tt.wantOut)
			assert.Len(t, tiers, tt.wantTiers)
			if tt.wantOut == 1 {
				assert.EqualValues(t, 1, dec[routerDecisionKey{router: "r", outcome: tt.plan.decisionOutcome}])
			}
			if tt.wantTiers == 1 {
				assert.EqualValues(t, 1, tiers[routerDecisionTierKey{router: "r", heuristic: "mid", model: "top"}])
			}
		})
	}
}

func TestRouterDecisionMetricsExposition(t *testing.T) {
	g := newDecisionFixture(t, 3, "", okHandler).g
	g.cfg.Metrics = &MetricsConfig{Enabled: true}
	g.recordRouterAttempt(decisionStatsPlan(decisionOverride, "mid", "top"), 0, cacheEndpointChat, nil)
	out := scrape(g)
	assert.Contains(t, out, `llmgateway_router_decision_total{router="r",outcome="override"} 1`)
	assert.Contains(t, out, `llmgateway_router_decision_tiers_total{router="r",heuristic="mid",model="top"} 1`)
}

func TestAdminRouterDecisionView(t *testing.T) {
	f := newDecisionFixture(t, 3, "", okHandler)
	f.rt.decision.live = true
	f.g.cfg.Metrics = &MetricsConfig{Enabled: true}
	for _, p := range []*routerPlan{decisionStatsPlan(decisionOverride, "ta", "tc"), decisionStatsPlan(decisionTimeout, "", "")} {
		p.router = "auto"
		f.g.recordRouterAttempt(p, 0, cacheEndpointChat, nil)
	}
	views := f.g.buildAdminRouterViews()
	require.Len(t, views, 1)
	v := views[0]
	require.NotNil(t, v.Decision)
	assert.Equal(t, "live", v.Decision.Mode)
	assert.Equal(t, "500ms", v.Decision.Timeout)
	assert.Equal(t, "gx10", v.Decision.Provider)
	assert.Equal(t, "/v1/decide", v.Decision.Path)
	require.Len(t, v.Stats.DecisionOutcomes, len(routerDecisionOutcomes))
	for i, name := range routerDecisionOutcomes {
		assert.Equal(t, name, v.Stats.DecisionOutcomes[i].Name)
	}
	counts := map[string]int64{}
	for _, row := range v.Stats.DecisionOutcomes {
		counts[row.Name] = row.Count
	}
	assert.EqualValues(t, 1, counts[decisionOverride])
	assert.EqualValues(t, 1, counts[decisionTimeout])
	assert.EqualValues(t, 0, counts[decisionAgree])
	assert.Equal(t, []adminRouterDecisionTierView{{Heuristic: "ta", Model: "tc", Count: 1}}, v.Stats.Decision)

	f.rt.decision.live = false
	assert.Equal(t, "shadow", f.g.buildAdminRouterViews()[0].Decision.Mode)
}

func TestAdminRouterWithoutDecisionOmitsView(t *testing.T) {
	gw, _ := planTestGateway(t, nil)
	v := gw.buildAdminRouterViews()[0]
	assert.Nil(t, v.Decision)
	assert.Empty(t, v.Stats.DecisionOutcomes)
	assert.NotNil(t, v.Stats.DecisionOutcomes)
	assert.NotNil(t, v.Stats.Decision)
}

func TestRouterDecisionKeysNoText(t *testing.T) {
	k := routerDecisionKeyFor(routerDecisionKey{router: "r", outcome: decisionOverride}, "b")
	assert.Contains(t, k, metricRouterDec+routerKeySep+decisionOverride)
	m := routerDecisionTierKeyFor(routerDecisionTierKey{router: "r", heuristic: "mid", model: "top"}, "b")
	assert.Contains(t, m, metricRouterDmx+routerKeySep+"mid"+routerKeySep+"top")
	assert.False(t, strings.Contains(k+m, "hello"))
}

func TestPlanSmartRouterDecisionLiveOverride(t *testing.T) {
	f := newDecisionFixture(t, 3, "", okHandler)
	f.rt.decision.live = true
	f.rt.decision.band = 1000
	f.g.cfg.Metrics = &MetricsConfig{Enabled: true}
	plan, err := f.g.planSmartRouter(context.Background(), f.rt, userReq("hello"), cacheEndpointChat, nil, &group{}, nil)
	require.NoError(t, err)
	assert.Equal(t, smartReasonModel, plan.reason)
	assert.Equal(t, decisionOverride, plan.decisionOutcome)
	assert.Equal(t, "ta", plan.heuristicTier)
	assert.Equal(t, "tc", plan.decisionTier)
	assert.Equal(t, "tb", plan.startTier)

	f.g.recordRouterAttempt(plan, 0, cacheEndpointChat, nil)
	dec, tiers := f.g.routerStats.decisionSnapshot()
	assert.EqualValues(t, 1, dec[routerDecisionKey{router: "auto", outcome: decisionOverride}])
	assert.EqualValues(t, 1, tiers[routerDecisionTierKey{router: "auto", heuristic: "ta", model: "tc"}])
}
