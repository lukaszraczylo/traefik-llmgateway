package traefikllmgateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type pathModelUpstream struct {
	srv  *httptest.Server
	last http.Header
	hits int
	mu   sync.Mutex
}

func newPathModelUpstream(t *testing.T, respHeader http.Header) *pathModelUpstream {
	t.Helper()
	up := &pathModelUpstream{}
	up.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		up.mu.Lock()
		up.hits++
		up.last = r.Header.Clone()
		up.mu.Unlock()
		for k, v := range respHeader {
			w.Header()[k] = v
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(up.srv.Close)
	return up
}

func (u *pathModelUpstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits
}

func newPathModelGateway(t *testing.T, providerType string, models []string, up *pathModelUpstream) http.Handler {
	t.Helper()
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"p":     {Type: providerType, BaseURL: up.srv.URL, APIKey: "k", Models: []string{"m"}},
		"other": {Type: "openai", BaseURL: up.srv.URL, APIKey: "k", Models: []string{"m"}},
	}
	cfg.Groups = map[string]*GroupConfig{"g": {Models: models}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "u", APIKey: "key", Group: "g"}}}
	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "x")
	require.NoError(t, err)
	return h
}

func pathModelDo(h http.Handler, path, body string, header http.Header) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer key")
	r.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		r.Header[k] = v
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestPassthroughPathModel_Authorisation(t *testing.T) {
	t.Parallel()
	const allowedBody = `{"model":"allowed"}`
	tests := []struct {
		name, provider, path, body string
		want                       int
	}{
		{"gemini body cannot authorise path model", "gemini", "/p/v1beta/models/secret:generateContent", allowedBody, 403},
		{"gemini allowed path model needs no body model", "gemini", "/p/v1beta/models/allowed:generateContent", `{}`, 200},
		{"gemini unknown path", "gemini", "/p/v1beta/openai/chat/completions", allowedBody, 403},
		{"gemini two markers", "gemini", "/p/v1beta/models/allowed:generateContent/models/secret:generateContent", allowedBody, 403},
		{"gemini encoded slash", "gemini", "/p/v1beta/models/allowed%2F..:generateContent", allowedBody, 403},
		{"deployments path wins", "openai", "/p/openai/deployments/secret/chat/completions", allowedBody, 403},
		{"deployments allowed", "openai", "/p/openai/deployments/allowed/chat/completions", `{}`, 200},
		{"engines path wins", "openai", "/p/v1/engines/secret/completions", allowedBody, 403},
		{"run path wins", "openai", "/p/run/@cf/meta/secret", allowedBody, 403},
		{"run remainder is the model", "openai", "/p/ai/run/@cf/meta/allowed", `{}`, 200},
		{"encoded marker", "openai", "/p/openai/deploy%6Dents/secret/chat/completions", allowedBody, 403},
		{"marker case", "openai", "/p/openai/Deployments/secret/chat/completions", allowedBody, 403},
		{"empty segment", "openai", "/p/openai/deployments//secret/chat/completions", allowedBody, 403},
		{"encoded slash in model", "openai", "/p/openai/deployments/allowed%2Fsecret/chat/completions", allowedBody, 403},
		{"encoded slash before marker", "openai", "/p/openai%2Fdeployments%2Fsecret/chat/completions", allowedBody, 403},
		{"two markers", "openai", "/p/deployments/allowed/engines/secret/completions", allowedBody, 403},
		{"plain path uses body", "openai", "/p/v1/chat/completions", allowedBody, 200},
		{"foreign prefix not stripped", "openai", "/p/v1/chat/completions", `{"model":"other/allowed"}`, 403},
		{"own prefix stripped", "openai", "/p/v1/chat/completions", `{"model":"p/allowed"}`, 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			up := newPathModelUpstream(t, nil)
			models := []string{"allowed", "@cf/meta/allowed"}
			w := pathModelDo(newPathModelGateway(t, tt.provider, models, up), tt.path, tt.body, nil)
			assert.Equal(t, tt.want, w.Code, w.Body.String())
			assert.Equal(t, tt.want == 200, up.count() == 1)
		})
	}
}

func TestPassthroughPathModel_UnrestrictedKeepsWorking(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/p/v1beta/openai/chat/completions", "/p/openai//deployments/a%2Fb/x"} {
		up := newPathModelUpstream(t, nil)
		w := pathModelDo(newPathModelGateway(t, "gemini", nil, up), path, `{}`, nil)
		assert.Equal(t, 200, w.Code, path)
	}
}

func TestPassthroughKind_BodyModelNeverExemptsGeneration(t *testing.T) {
	t.Parallel()
	g := &Gateway{cfg: &Config{
		LimitExemptKinds: []string{"local"},
		Providers:        map[string]*ProviderConfig{"p": {Kinds: map[string]string{"emb": "local"}}},
	}}
	kind := func(path, body string) string {
		r := httptest.NewRequest(http.MethodPost, "/p/"+path, strings.NewReader(body))
		return g.passthroughKind(r, "p", path)
	}
	for _, path := range []string{
		"v1/chat/completions", "v1/completions/", "v1/responses", "v1/messages", "v1/chat%2Fcompletions",
		"v1beta/models/x:generateContent", "v1beta/models/x:streamGenerateContent",
	} {
		assert.Empty(t, kind(path, `{"model":"emb"}`), path)
	}
	assert.Equal(t, "local", kind("api/embed", `{"model":"emb"}`))
	assert.Equal(t, "local", kind("openai/deployments/emb/x", `{}`))
	assert.Empty(t, kind("openai/deployments/chat/x", `{"model":"emb"}`))
}

func TestPassthroughPathModel_CostGate(t *testing.T) {
	t.Parallel()
	up := newPathModelUpstream(t, nil)
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"o": {Type: "openai", BaseURL: up.srv.URL, APIKey: "k", Models: []string{"m"}},
		"g": {Type: "gemini", BaseURL: up.srv.URL, APIKey: "k", Models: []string{"m"}},
	}
	cfg.Pricing = map[string]*ModelPricing{"priced": {InputPerM: 1, OutputPerM: 1}}
	cfg.Groups = map[string]*GroupConfig{"g": {Limits: &LimitsConfig{CostPerDayUSD: 100}}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "u", APIKey: "key", Group: "g"}}}
	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "x")
	require.NoError(t, err)

	w := pathModelDo(h, "/o/openai/deployments/unpriced-dep/chat/completions", `{"model":"priced"}`, nil)
	assert.Equal(t, http.StatusPaymentRequired, w.Code, "the body model cannot price the path model")
	w = pathModelDo(h, "/o/openai/deployments/priced/chat/completions", `{}`, nil)
	assert.Equal(t, 200, w.Code, w.Body.String())
	// The upstream can run the path's model, so the body's price must not admit it.
	w = pathModelDo(h, "/o/openai//deployments/unpriced-dep/chat/completions", `{"model":"priced"}`, nil)
	assert.Equal(t, http.StatusPaymentRequired, w.Code, "an ambiguous path is not gated on the body model")
	// Gemini passthrough with the model in the URL stays ungated, as documented.
	w = pathModelDo(h, "/g/v1beta/models/unpriced:generateContent", `{}`, nil)
	assert.Equal(t, 200, w.Code, w.Body.String())
}

func TestPassthroughPathModel_ChoosesUpstreamBase(t *testing.T) {
	t.Parallel()
	def, own := newPathModelUpstream(t, nil), newPathModelUpstream(t, nil)
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"o": {
		Type: "openai", BaseURL: def.srv.URL, APIKey: "k", Models: []string{"m"},
		ModelBaseURLs: map[string]string{"dep": own.srv.URL},
	}}
	cfg.Groups = map[string]*GroupConfig{"g": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "u", APIKey: "key", Group: "g"}}}
	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "x")
	require.NoError(t, err)

	w := pathModelDo(h, "/o/openai/deployments/dep/chat/completions", `{"model":"other"}`, nil)
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, 1, own.count())
	assert.Zero(t, def.count())
}

// A base that ends in a model marker makes the upstream read the model from
// the request path, although the request path holds no marker.
func TestPassthroughPathModel_MarkerInBase(t *testing.T) {
	t.Parallel()
	const body = `{"model":"allowed"}`
	shapes := []struct{ name, suffix, tail string }{
		{"run", "/ai/run", ""},
		{"run trailing slash", "/ai/RUN/", ""},
		{"deployments", "/openai/deployments", "/chat/completions"},
		{"engines", "/v1/engines", "/completions"},
	}
	// "p" is restricted on "other" too, so the multi-grant branch is reached.
	grants := map[string]map[string]*GroupConfig{
		"single": {"g": {Models: []string{"allowed"}}},
		"multi":  {"g": {Providers: []string{"p"}, Models: []string{"allowed"}}, "h": {Providers: []string{"other"}}},
	}
	for _, shape := range shapes {
		for where, apply := range map[string]func(pc *ProviderConfig, plain, marked string){
			"baseUrl": func(pc *ProviderConfig, _, marked string) { pc.BaseURL = marked },
			"perPath": func(pc *ProviderConfig, plain, marked string) {
				pc.BaseURL, pc.PathBaseURLs = plain, map[string]string{"/secret": marked, "/allowed": marked}
			},
			"perModel": func(pc *ProviderConfig, plain, marked string) {
				pc.BaseURL, pc.ModelBaseURLs = plain, map[string]string{"allowed": marked}
			},
		} {
			for kind, groups := range grants {
				name := shape.name + " " + where + " " + kind
				up := newPathModelUpstream(t, nil)
				pc := &ProviderConfig{Type: "openai", APIKey: "k", Models: []string{"m"}}
				apply(pc, up.srv.URL, strings.TrimSuffix(up.srv.URL+shape.suffix, "/"))
				cfg := CreateConfig()
				cfg.Providers = map[string]*ProviderConfig{"p": pc, "other": {Type: "openai", BaseURL: up.srv.URL, APIKey: "k", Models: []string{"m"}}}
				cfg.Groups = groups
				u := &UserConfig{Name: "u", APIKey: "key", Group: "g"}
				if kind == "multi" {
					u.Groups = []string{"h"}
				}
				cfg.Users = &UsersConfig{Inline: []*UserConfig{u}}
				h, err := New(context.Background(), http.NotFoundHandler(), cfg, "x")
				require.NoError(t, err)

				w := pathModelDo(h, "/p/secret"+shape.tail, body, nil)
				assert.Equal(t, http.StatusForbidden, w.Code, name)
				assert.Zero(t, up.count(), name)
				w = pathModelDo(h, "/p/allowed"+shape.tail, body, nil)
				assert.Equal(t, http.StatusOK, w.Code, name+" "+w.Body.String())
			}
		}
	}
}

func TestPassthroughPathModel_MarkerInBaseBillingAndUnrestricted(t *testing.T) {
	t.Parallel()
	up := newPathModelUpstream(t, nil)
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"o": {Type: "openai", BaseURL: up.srv.URL + "/ai/run", APIKey: "k", Models: []string{"m"}}}
	cfg.Pricing = map[string]*ModelPricing{"priced": {InputPerM: 1, OutputPerM: 1}}
	cfg.Groups = map[string]*GroupConfig{"capped": {Limits: &LimitsConfig{CostPerDayUSD: 100}}, "free": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{
		{Name: "u", APIKey: "key", Group: "capped"}, {Name: "f", APIKey: "free-key", Group: "free"},
	}}
	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "x")
	require.NoError(t, err)

	w := pathModelDo(h, "/o/unpriced", `{"model":"priced"}`, nil)
	assert.Equal(t, http.StatusPaymentRequired, w.Code, "the body model cannot price the path model")
	w = pathModelDo(h, "/o/priced", `{}`, nil)
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	free := http.Header{"Authorization": {"Bearer free-key"}}
	for _, path := range []string{"/o/unpriced", "/o/@cf/meta/llama", "/o/a%2Fb", "/o/"} {
		w = pathModelDo(h, path, `{}`, free)
		assert.Equal(t, http.StatusOK, w.Code, path)
	}
}

func TestPassthroughKind_MarkerInBase(t *testing.T) {
	t.Parallel()
	up := newPathModelUpstream(t, nil)
	cfg := CreateConfig()
	cfg.LimitExemptKinds = []string{"local"}
	cfg.Providers = map[string]*ProviderConfig{"o": {
		Type: "openai", BaseURL: up.srv.URL + "/ai/run", APIKey: "k", Models: []string{"m"},
		Kinds: map[string]string{"emb": "local"},
	}}
	cfg.Groups = map[string]*GroupConfig{"g": {Limits: &LimitsConfig{RequestsPerMinute: 1}}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "u", APIKey: "key", Group: "g"}}}
	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "x")
	require.NoError(t, err)

	require.Equal(t, http.StatusOK, pathModelDo(h, "/o/big", `{"model":"emb"}`, nil).Code)
	assert.Equal(t, http.StatusTooManyRequests, pathModelDo(h, "/o/big", `{"model":"emb"}`, nil).Code,
		"the body model must not exempt the path model")
	assert.Equal(t, http.StatusOK, pathModelDo(h, "/o/emb", `{}`, nil).Code)
}

// modelKeyEnv fronts an upstream that decodes the body into a Go struct,
// the way a case-folding, last-wins upstream does, and records the model
// it would have run.
type modelKeyEnv struct {
	h      http.Handler
	models []string
	mu     sync.Mutex
}

func (e *modelKeyEnv) seen() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.models...)
}

func newModelKeyEnv(t *testing.T, mutate func(*Config)) *modelKeyEnv {
	t.Helper()
	e := &modelKeyEnv{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var s struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(b, &s)
		e.mu.Lock()
		e.models = append(e.models, s.Model)
		e.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"gpt-5","usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: "openai", BaseURL: srv.URL, APIKey: "sk-up", Models: []string{"cat-unpriced"}}}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: &LimitsConfig{CostPerDayUSD: 5}}}}
	if mutate != nil {
		mutate(cfg)
	}
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e.h = h
	return e
}

func (e *modelKeyEnv) post(body, contentType string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/openai/v1/native-endpoint", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-alice")
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func restrictToAllowed(c *Config) {
	c.Groups = map[string]*GroupConfig{"default": {Models: []string{"gpt-allowed"}}}
	c.Users.Inline[0].Limits = &LimitsConfig{}
}

func TestPassthroughCostGate_BOMPrefixedUnpricedModelRefused(t *testing.T) {
	e := newModelKeyEnv(t, nil)
	rec := e.post("\xef\xbb\xbf"+`{"model":"cat-unpriced"}`, "application/json")
	if rec.Code != http.StatusPaymentRequired || len(e.seen()) != 0 {
		t.Fatalf("status = %d, upstream saw %v, want 402 and no upstream call", rec.Code, e.seen())
	}
}

func TestPassthroughCostGate_CaseVariantSecondModelKeyRefused(t *testing.T) {
	e := newModelKeyEnv(t, nil)
	rec := e.post(`{"model":"gpt-5","MODEL":"cat-unpriced"}`, "application/json")
	if rec.Code != http.StatusPaymentRequired || len(e.seen()) != 0 {
		t.Fatalf("status = %d, upstream saw %v, want 402 and no upstream call", rec.Code, e.seen())
	}
}

func TestPassthroughModelRestriction_CaseVariantSecondModelKeyRefused(t *testing.T) {
	e := newModelKeyEnv(t, restrictToAllowed)
	rec := e.post(`{"model":"gpt-allowed","Model":"gpt-forbidden"}`, "application/json")
	if rec.Code != http.StatusForbidden || len(e.seen()) != 0 {
		t.Fatalf("status = %d, upstream saw %v, want 403 and no upstream call", rec.Code, e.seen())
	}
}

func TestPassthroughModelRestriction_LoneCaseVariantAllowedModelRefused(t *testing.T) {
	e := newModelKeyEnv(t, restrictToAllowed)
	for _, body := range []string{`{"Model":"gpt-allowed"}`, `{"model":"gpt-allowed","MODEL":"gpt-allowed"}`, `{"Model":"gpt-allowed","model":"gpt-allowed"}`} {
		if rec := e.post(body, "application/json"); rec.Code != http.StatusForbidden {
			t.Errorf("%s: status = %d, want 403", body, rec.Code)
		}
	}
	if len(e.seen()) != 0 {
		t.Errorf("upstream saw %v, want no call", e.seen())
	}
}

func TestPassthroughCostGate_LoneCaseVariantPricedModelRefused(t *testing.T) {
	e := newModelKeyEnv(t, nil)
	rec := e.post(`{"Model":"gpt-5"}`, "application/json")
	if rec.Code != http.StatusPaymentRequired || len(e.seen()) != 0 {
		t.Fatalf("status = %d, upstream saw %v, want 402 and no upstream call", rec.Code, e.seen())
	}
}

func TestPassthroughModelRestriction_LoneCaseVariantForbiddenModelDenied(t *testing.T) {
	e := newModelKeyEnv(t, restrictToAllowed)
	for _, body := range []string{`{"Model":"gpt-forbidden"}`, `{"MODEL":"gpt-forbidden"}`} {
		if rec := e.post(body, "application/json"); rec.Code != http.StatusForbidden {
			t.Errorf("%s: status = %d, want 403", body, rec.Code)
		}
	}
	if len(e.seen()) != 0 {
		t.Errorf("upstream saw %v, want no call", e.seen())
	}
}

func TestPassthroughCostGate_BinaryContentTypeStillUngated(t *testing.T) {
	e := newModelKeyEnv(t, nil)
	rec := e.post(`{"model":"cat-unpriced"}`, "application/octet-stream")
	if rec.Code != http.StatusOK || len(e.seen()) != 1 {
		t.Fatalf("status = %d, upstream calls = %d, want 200 and 1 (documented ungated shape)", rec.Code, len(e.seen()))
	}
}

func TestScanTopLevelModel_FoldsKeyCase(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		model     string
		found     bool
		duplicate bool
	}{
		{"exact", `{"model":"a"}`, "a", true, false},
		{"Model", `{"Model":"a"}`, "", false, true},
		{"MODEL", `{"MODEL":"a"}`, "", false, true},
		{"mOdEl", `{"mOdEl":"a"}`, "", false, true},
		{"escaped key", `{"model":"a"}`, "a", true, false},
		{"variant then exact", `{"Model":"a","model":"a"}`, "", false, true},
		{"exact then variant", `{"model":"a","MODEL":"b"}`, "", false, true},
		{"unrelated key", `{"models":"a","modelx":"b"}`, "", false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			model, found, closed, dup := scanTopLevelModel([]byte(c.body))
			if model != c.model || found != c.found || dup != c.duplicate || (!dup && !closed) {
				t.Errorf("got (%q, found=%v, closed=%v, dup=%v), want (%q, %v, dup=%v)", model, found, closed, dup, c.model, c.found, c.duplicate)
			}
		})
	}
}
