package traefikllmgateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func cloneJSON(t *testing.T, v map[string]any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func lastBlockHasMarker(t *testing.T, content any) bool {
	t.Helper()
	blocks, ok := content.([]any)
	if !ok || len(blocks) == 0 {
		return false
	}
	m, _ := blocks[len(blocks)-1].(map[string]any)
	cc, _ := m["cache_control"].(map[string]any)
	return cc["type"] == "ephemeral"
}

func fiveMessageBody() map[string]any {
	return map[string]any{
		"model":  "claude-x",
		"system": "sys",
		"tools":  []any{map[string]any{"name": "a"}, map[string]any{"name": "b"}},
		"messages": []any{
			map[string]any{"role": "user", "content": "u0"},
			map[string]any{"role": "assistant", "content": "a1"},
			map[string]any{"role": "user", "content": "u2"},
			map[string]any{"role": "assistant", "content": "a3"},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "u4"}}},
		},
	}
}

func TestInjectCacheControlFourBreakpoints(t *testing.T) {
	out, n := injectCacheControl(fiveMessageBody())
	if n != 4 {
		t.Fatalf("added = %d, want 4", n)
	}
	tools := out["tools"].([]any)
	if _, ok := tools[0].(map[string]any)["cache_control"]; ok {
		t.Fatal("first tool marked")
	}
	if tools[1].(map[string]any)["cache_control"].(map[string]any)["type"] != "ephemeral" {
		t.Fatal("last tool not marked")
	}
	if !lastBlockHasMarker(t, out["system"]) {
		t.Fatalf("system not marked: %#v", out["system"])
	}
	msgs := out["messages"].([]any)
	for i, want := range []bool{false, false, true, false, true} {
		got := lastBlockHasMarker(t, msgs[i].(map[string]any)["content"])
		if got != want {
			t.Fatalf("message %d marked = %v, want %v", i, got, want)
		}
	}
}

func TestInjectCacheControlRollsForward(t *testing.T) {
	out1, _ := injectCacheControl(fiveMessageBody())
	_ = out1
	b := fiveMessageBody()
	msgs := b["messages"].([]any)
	b["messages"] = append(msgs,
		map[string]any{"role": "assistant", "content": "a5"},
		map[string]any{"role": "user", "content": "u6"})
	out2, n := injectCacheControl(b)
	if n != 4 {
		t.Fatalf("added = %d", n)
	}
	m2 := out2["messages"].([]any)
	if !lastBlockHasMarker(t, m2[4].(map[string]any)["content"]) {
		t.Fatal("marker 3 not on the former marker-4 message")
	}
	if !lastBlockHasMarker(t, m2[6].(map[string]any)["content"]) {
		t.Fatal("marker 4 not on the new last user message")
	}
	if lastBlockHasMarker(t, m2[2].(map[string]any)["content"]) {
		t.Fatal("old marker 3 still present")
	}
}

func TestInjectCacheControlSkipsWhenClientMarked(t *testing.T) {
	b := fiveMessageBody()
	b["messages"].([]any)[2] = map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "u2", "cache_control": map[string]any{"type": "ephemeral"}},
	}}
	want := cloneJSON(t, b)
	out, n := injectCacheControl(b)
	if n != 0 {
		t.Fatalf("added = %d, want 0", n)
	}
	if !reflect.DeepEqual(out, want) {
		t.Fatal("body changed")
	}
}

func TestInjectCacheControlLeavesInputUntouched(t *testing.T) {
	b := fiveMessageBody()
	want := cloneJSON(t, b)
	out, n := injectCacheControl(b)
	if n == 0 {
		t.Fatal("expected markers")
	}
	if !reflect.DeepEqual(b, want) {
		t.Fatal("input mutated")
	}
	if reflect.DeepEqual(out, want) {
		t.Fatal("output equals input")
	}
}

func TestInjectCacheControlNoToolsNoSystem(t *testing.T) {
	b := map[string]any{"model": "m", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	out, n := injectCacheControl(b)
	if n != 1 {
		t.Fatalf("added = %d, want 1", n)
	}
	if !lastBlockHasMarker(t, out["messages"].([]any)[0].(map[string]any)["content"]) {
		t.Fatal("user message not marked")
	}
	if _, ok := out["system"]; ok {
		t.Fatal("system created")
	}
}

func TestPromptCacheConfigValidation(t *testing.T) {
	cases := map[string]*ProviderConfig{
		"inject-on-openai": {Type: providerTypeOpenAI, BaseURL: "http://x", PromptCache: &PromptCacheConfig{Inject: true}},
		"key-on-anthropic": {Type: providerTypeAnthropic, BaseURL: "http://x", APIKey: "k", PromptCache: &PromptCacheConfig{Key: true}},
	}
	for name, pc := range cases {
		cfg := CreateConfig()
		cfg.Providers = map[string]*ProviderConfig{"prov": pc}
		_, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
		if err == nil || !strings.Contains(err.Error(), `"prov"`) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
}

func TestAnthropicAdapterInjectsOnlyWhenEnabled(t *testing.T) {
	run := func(inject bool) string {
		var got string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			got = string(b)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"model":"claude-test","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
		}))
		defer srv.Close()
		a, err := newAnthropicAdapter("anthropic", srv.URL, "sk-ant")
		if err != nil {
			t.Fatal(err)
		}
		a.cacheInject = inject
		req := map[string]any{"model": "claude-test", "messages": []any{
			map[string]any{"role": "system", "content": "sys"},
			map[string]any{"role": "user", "content": "hi"},
		}}
		if _, err := a.chatCompletion(context.Background(), httptest.NewRecorder(), req); err != nil {
			t.Fatal(err)
		}
		return got
	}
	on, off := run(true), run(false)
	if strings.Contains(off, "cache_control") {
		t.Fatalf("disabled body has markers: %s", off)
	}
	if strings.Count(on, `"cache_control":{"type":"ephemeral"}`) != 2 {
		t.Fatalf("enabled body = %s", on)
	}
}

func TestMessagesPassthroughInjects(t *testing.T) {
	run := func(inject bool) string {
		var got string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			got = string(b)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"model":"claude-test","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
		}))
		defer srv.Close()
		gw := newMessagesTestGateway(t, srv.URL, "")
		if inject {
			gw.cfg.Providers["anthropic"].PromptCache = &PromptCacheConfig{Inject: true}
		}
		body := map[string]any{"model": "claude-test", "max_tokens": 10, "system": "sys", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, newMessagesRequest(t, body, "Authorization", "Bearer sk-alice"))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		return got
	}
	on, off := run(true), run(false)
	if strings.Contains(off, "cache_control") {
		t.Fatalf("disabled body has markers: %s", off)
	}
	if strings.Count(on, `"cache_control":{"type":"ephemeral"}`) != 2 {
		t.Fatalf("enabled body = %s", on)
	}
}

func TestInjectCacheControlSkipsEmptyTextBlock(t *testing.T) {
	b := map[string]any{
		"model": "m",
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "real"},
				map[string]any{"type": "text", "text": ""},
			}},
		},
	}
	out, _ := injectCacheControl(b)
	blocks := out["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if _, ok := blocks[0].(map[string]any)["cache_control"]; !ok {
		t.Fatalf("non-empty block not marked: %#v", blocks)
	}
	if _, ok := blocks[1].(map[string]any)["cache_control"]; ok {
		t.Fatal("empty block marked")
	}
}

var pckPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func pckBody(system, first string, extra ...any) map[string]any {
	msgs := []any{
		map[string]any{"role": "system", "content": system},
		map[string]any{"role": "user", "content": first},
	}
	msgs = append(msgs, extra...)
	return map[string]any{"model": "shared", "messages": msgs}
}

func pckKey(t *testing.T, body map[string]any, callerScope string) string {
	t.Helper()
	return hashPromptCacheKey(smartCallerID([]limitScope{{kind: "user", id: callerScope}}, nil), promptCacheSessionID(body, nil))
}

func TestPromptCacheKeyStableAcrossTurns(t *testing.T) {
	t.Parallel()
	short := pckBody("be terse", "hello")
	long := pckBody("be terse", "hello",
		map[string]any{"role": "assistant", "content": "hi"},
		map[string]any{"role": "user", "content": "more"})
	assert.Equal(t, pckKey(t, short, "alice"), pckKey(t, long, "alice"))
	assert.NotEqual(t, pckKey(t, short, "alice"), pckKey(t, pckBody("be terse", "other"), "alice"))
}

func TestPromptCacheKeyDiffersByCaller(t *testing.T) {
	t.Parallel()
	b := pckBody("s", "u")
	assert.NotEqual(t, pckKey(t, b, "alice"), pckKey(t, b, "bob"))
}

func TestPromptCacheKeyNoRawID(t *testing.T) {
	t.Parallel()
	b := pckBody("s", "u")
	b["metadata"] = map[string]any{"user_id": "alice@example.com"}
	k := pckKey(t, b, "alice")
	assert.Regexp(t, pckPattern, k)
	assert.NotContains(t, k, "alice")
}

type pckServers struct {
	bodies map[string][]string
	mu     sync.Mutex
}

func (p *pckServers) handler(name string, status int, resp string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		p.mu.Lock()
		p.bodies[name] = append(p.bodies[name], string(b))
		p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(resp))
	}
}

func (p *pckServers) last(name string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.bodies[name]
	if len(b) == 0 {
		return ""
	}
	return b[len(b)-1]
}

func newPckGateway(t *testing.T, key bool, alphaStatus int) (*Gateway, *pckServers) {
	t.Helper()
	ps := &pckServers{bodies: map[string][]string{}}
	alpha := httptest.NewServer(ps.handler("alpha", alphaStatus, successRespBody))
	t.Cleanup(alpha.Close)
	beta := httptest.NewServer(ps.handler("beta", http.StatusOK, successRespBody))
	t.Cleanup(beta.Close)
	cfg := twoProviderFailoverConfig(alpha, beta)
	if key {
		cfg.Providers["alpha"].PromptCache = &PromptCacheConfig{Key: true}
		cfg.Providers["beta"].PromptCache = &PromptCacheConfig{Key: true}
	}
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	require.NoError(t, err)
	gw, ok := h.(*Gateway)
	require.True(t, ok)
	return gw, ps
}

func servePck(t *testing.T, gw *Gateway, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	return rec
}

func TestPromptCacheKeyRespectsClient(t *testing.T) {
	gw, ps := newPckGateway(t, true, http.StatusOK)
	body := pckBody("s", "u")
	body["prompt_cache_key"] = ""
	servePck(t, gw, body)
	got := ps.last("alpha") + ps.last("beta")
	assert.Contains(t, got, `"prompt_cache_key":""`)
}

func TestPromptCacheKeyNotInPristine(t *testing.T) {
	gw, ps := newPckGateway(t, true, http.StatusInternalServerError)
	body := pckBody("s", "u")
	servePck(t, gw, body)
	a, b := ps.last("alpha"), ps.last("beta")
	require.NotEmpty(t, a)
	require.NotEmpty(t, b)
	re := regexp.MustCompile(`"prompt_cache_key":"([0-9a-f]{32})"`)
	ma, mb := re.FindStringSubmatch(a), re.FindStringSubmatch(b)
	require.Len(t, ma, 2)
	require.Len(t, mb, 2)
	assert.Equal(t, ma[1], mb[1], "same key on both attempts")
	assert.Equal(t, 1, strings.Count(b, "prompt_cache_key"), "key set once on the failover attempt")

}

func TestPromptCacheKeyLeavesResponseCacheKey(t *testing.T) {
	gw, _ := newPckGateway(t, true, http.StatusInternalServerError)
	redisLn := newBehavioralRedisServer(t)
	gw.cfg.Redis = &RedisConfig{Address: redisLn.Addr().String()}
	gw.cfg.Cache = CacheConfig{Enabled: true, TTL: "1m"}
	cfg := *gw.cfg
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), &cfg, "llmgw")
	require.NoError(t, err)
	g2, ok := h.(*Gateway)
	require.True(t, ok)
	require.NotNil(t, g2.cache)

	body := pckBody("s", "u")
	servePck(t, g2, body)
	k := cacheKey("beta", "shared", "shared", cacheEndpointChat, map[string]any{"model": "shared", "messages": body["messages"]})
	_, hit := g2.cache.lookup(k)
	assert.True(t, hit, "response-cache key must not include prompt_cache_key")
}

func TestPromptCacheKeyOffByDefault(t *testing.T) {
	gw, ps := newPckGateway(t, false, http.StatusOK)
	servePck(t, gw, pckBody("s", "u"))
	assert.NotContains(t, ps.last("alpha")+ps.last("beta"), "prompt_cache_key")
}

func TestTranslatedMessagesGetsKey(t *testing.T) {
	ps := &pckServers{bodies: map[string][]string{}}
	srv := httptest.NewServer(ps.handler("openai", http.StatusOK, `{"id":"c","object":"chat.completion","model":"gpt-real","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":4}}`))
	defer srv.Close()
	gw := newMessagesTestGateway(t, "", srv.URL)
	gw.cfg.Providers["openai"].PromptCache = &PromptCacheConfig{Key: true}

	body := map[string]any{
		"model": "gpt-test", "max_tokens": 10, "system": "be terse",
		"messages": []any{map[string]any{"role": "user", "content": "hello"}},
	}
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, newMessagesRequest(t, body, "x-api-key", "sk-alice"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Regexp(t, `"prompt_cache_key":"[0-9a-f]{32}"`, ps.last("openai"))
}

func TestPromptCacheKeyMixedChainOnlyOptedIn(t *testing.T) {
	gw, ps := newPckGateway(t, false, http.StatusInternalServerError)
	gw.cfg.Providers["alpha"].PromptCache = &PromptCacheConfig{Key: true}
	servePck(t, gw, pckBody("s", "u"))
	assert.Contains(t, ps.last("alpha"), "prompt_cache_key")
	assert.NotContains(t, ps.last("beta"), "prompt_cache_key")
}

func messagesPckUpstream(t *testing.T, key bool, body map[string]any) string {
	t.Helper()
	ps := &pckServers{bodies: map[string][]string{}}
	srv := httptest.NewServer(ps.handler("openai", http.StatusOK, `{"id":"c","object":"chat.completion","model":"gpt-real","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":4}}`))
	defer srv.Close()
	gw := newMessagesTestGateway(t, "", srv.URL)
	if key {
		gw.cfg.Providers["openai"].PromptCache = &PromptCacheConfig{Key: true}
	}
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, newMessagesRequest(t, body, "x-api-key", "sk-alice"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	return ps.last("openai")
}

func TestTranslatedMessagesClientKeyOptionOff(t *testing.T) {
	mk := func(withKey bool) map[string]any {
		b := map[string]any{"model": "gpt-test", "max_tokens": 10, "messages": []any{map[string]any{"role": "user", "content": "hello"}}}
		if withKey {
			b["prompt_cache_key"] = "client-key"
		}
		return b
	}
	assert.Equal(t, messagesPckUpstream(t, false, mk(false)), messagesPckUpstream(t, false, mk(true)))
	assert.NotContains(t, messagesPckUpstream(t, false, mk(true)), "prompt_cache_key")
	assert.Contains(t, messagesPckUpstream(t, true, mk(true)), `"prompt_cache_key":"client-key"`)
}

// A top-level cache_control already uses one of the four breakpoints the API allows.
func TestInjectCacheControlSkipsTopLevelMarker(t *testing.T) {
	req := map[string]any{
		"cache_control": map[string]any{"type": "ephemeral"},
		"system":        "s",
		"tools":         []any{map[string]any{"name": "a"}},
		"messages":      []any{map[string]any{"role": "user", "content": "u"}, map[string]any{"role": "user", "content": "v"}},
	}
	out, added := injectCacheControl(req)
	assert.Zero(t, added)
	assert.Equal(t, req, out)
}
