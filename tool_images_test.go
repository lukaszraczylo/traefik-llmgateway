package traefikllmgateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// visionUpstream is an openai upstream that refuses a request that carries an image.
type visionUpstream struct {
	URL       string
	refusal   string
	bodies    []string
	status    int
	mu        sync.Mutex
	blind     bool // refuses images
	alwaysBad bool // refuses everything
}

func newVisionUpstream(t *testing.T, blind bool) *visionUpstream {
	t.Helper()
	u := &visionUpstream{blind: blind, status: http.StatusBadRequest, refusal: `{"error":{"message":"this model does not support image input"}}`}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.bodies = append(u.bodies, string(b))
		refuse := u.alwaysBad || (u.blind && strings.Contains(string(b), "image_url"))
		status, refusal := u.status, u.refusal
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if refuse {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, refusal)
			return
		}
		if strings.Contains(string(b), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, `{"id":"c","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)
	u.URL = srv.URL
	return u
}

// images reports, per upstream call, whether the call carried an image.
func (u *visionUpstream) images() []bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := []bool{}
	for _, b := range u.bodies {
		out = append(out, strings.Contains(b, "image_url"))
	}
	return out
}

func newVisionGateway(t *testing.T, mutate func(*Config), upstreams map[string]*visionUpstream) *Gateway {
	t.Helper()
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{}
	for name, u := range upstreams {
		cfg.Providers[name] = &ProviderConfig{Type: providerTypeOpenAI, BaseURL: u.URL, Models: []string{"m1"}}
	}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: &LimitsConfig{}}}}
	if mutate != nil {
		mutate(cfg)
	}
	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "llmgw")
	require.NoError(t, err)
	gw, ok := h.(*Gateway)
	require.True(t, ok)
	return gw
}

func imageBlock() map[string]any {
	return map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "aGk="}}
}

func toolImageBody(model string, stream bool) map[string]any {
	return map[string]any{"model": model, "max_tokens": 16, "stream": stream, "messages": []any{
		map[string]any{"role": "user", "content": "read it"},
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "a", "name": "read", "input": map[string]any{}}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "a", "content": []any{imageBlock()}}}},
	}}
}

func sendMessages(t *testing.T, gw *Gateway, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, newMessagesRequest(t, body, "x-api-key", "sk-alice"))
	return rec
}

func providerFails(t *testing.T, gw *Gateway, provider string, attempts int64) int64 {
	t.Helper()
	waitUntil(t, time.Second, func() bool {
		n, _ := gw.limiter.getCounter(kindProvider, provider, metricProvAttempt, windowDay, time.Now())
		return n == attempts
	})
	n, _ := gw.limiter.getCounter(kindProvider, provider, metricProvFail, windowDay, time.Now())
	return n
}

func TestToolResultImageRefusedIsRetriedAndRemembered(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "json", true: "stream"}[stream], func(t *testing.T) {
			u := newVisionUpstream(t, true)
			gw := newVisionGateway(t, nil, map[string]*visionUpstream{"a": u})

			rec := sendMessages(t, gw, toolImageBody("a/m1", stream))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, []bool{true, false}, u.images())
			assert.Contains(t, u.bodies[1], toolImageOmittedNote)

			rec = sendMessages(t, gw, toolImageBody("a/m1", stream))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, []bool{true, false, false}, u.images(), "the second turn is one call")
		})
	}
}

func TestToolResultImageRefusalStatuses(t *testing.T) {
	for _, tt := range []struct {
		name    string
		refusal string
		status  int
		retried bool
	}{
		{"415", `{}`, http.StatusUnsupportedMediaType, true},
		{"422", `{}`, http.StatusUnprocessableEntity, true},
		{"413", `{}`, http.StatusRequestEntityTooLarge, true},
		{"500 image", `{"error":"image input is not supported"}`, http.StatusInternalServerError, true},
		{"500 multimodal", `{"error":"Multimodal data unsupported"}`, http.StatusInternalServerError, true},
		{"500 other", `{"error":"out of memory"}`, http.StatusInternalServerError, false},
		{"401", `{}`, http.StatusUnauthorized, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			u := newVisionUpstream(t, true)
			u.status, u.refusal = tt.status, tt.refusal
			gw := newVisionGateway(t, nil, map[string]*visionUpstream{"a": u})

			rec := sendMessages(t, gw, toolImageBody("a/m1", false))
			if !tt.retried {
				assert.Equal(t, tt.status, rec.Code)
				assert.Equal(t, []bool{true}, u.images())
				return
			}
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, []bool{true, false}, u.images())
			attempts := int64(2)
			if tt.status == http.StatusInternalServerError {
				attempts = 1 // the held-back refusal is not recorded at all
			}
			assert.Zero(t, providerFails(t, gw, "a", attempts), "the refusal is not a provider failure")
		})
	}
}

func TestToolResultImageUnrelatedRefusalIsNotRemembered(t *testing.T) {
	u := newVisionUpstream(t, false)
	u.alwaysBad, u.refusal = true, `{"error":"max_tokens too large"}`
	gw := newVisionGateway(t, nil, map[string]*visionUpstream{"a": u})

	rec := sendMessages(t, gw, toolImageBody("a/m1", false))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "max_tokens too large")
	sendMessages(t, gw, toolImageBody("a/m1", false))
	assert.Equal(t, []bool{true, false, true, false}, u.images())
}

func TestToolResultImageVisionConfig(t *testing.T) {
	for _, vision := range []bool{false, true} {
		u := newVisionUpstream(t, true)
		gw := newVisionGateway(t, func(cfg *Config) {
			cfg.ModelMeta = map[string]*ModelMetaConfig{"a/m1": {Vision: &vision}}
		}, map[string]*visionUpstream{"a": u})

		rec := sendMessages(t, gw, toolImageBody("a/m1", false))
		if vision {
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, []bool{true, false}, u.images(), "a refusal gets one retry without the images")
			sendMessages(t, gw, toolImageBody("a/m1", false))
			assert.Equal(t, []bool{true, false, true, false}, u.images(), "vision true is never overruled by a remembered refusal")
			continue
		}
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, []bool{false}, u.images())
		assert.Contains(t, u.bodies[0], toolImageOmittedNote)
	}
}

func TestToolResultImageFailoverSendsImagesToAVisionModel(t *testing.T) {
	no := false
	blind, seeing := newVisionUpstream(t, false), newVisionUpstream(t, false)
	blind.alwaysBad, blind.status, blind.refusal = true, http.StatusServiceUnavailable, `{}`
	gw := newVisionGateway(t, func(cfg *Config) {
		enabled := true
		cfg.Failover = FailoverConfig{Enabled: &enabled}
		cfg.ModelMeta = map[string]*ModelMetaConfig{"a/m1": {Vision: &no}}
	}, map[string]*visionUpstream{"a": blind, "b": seeing})

	rec := sendMessages(t, gw, toolImageBody("m1", false))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []bool{false}, blind.images())
	assert.Equal(t, []bool{true}, seeing.images())
}

func TestDirectUserImageKeepsItsBehaviour(t *testing.T) {
	no := false
	for _, meta := range []map[string]*ModelMetaConfig{nil, {"a/m1": {Vision: &no}}} {
		u := newVisionUpstream(t, true)
		gw := newVisionGateway(t, func(cfg *Config) { cfg.ModelMeta = meta }, map[string]*visionUpstream{"a": u})

		rec := sendMessages(t, gw, map[string]any{"model": "a/m1", "max_tokens": 16, "messages": []any{
			map[string]any{"role": "user", "content": []any{imageBlock()}},
		}})
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Equal(t, []bool{true}, u.images())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type closeFlag struct {
	io.ReadCloser
	closed *bool
}

func (c closeFlag) Close() error {
	*c.closed = true
	return c.ReadCloser.Close()
}

func TestToolResultImageRetryClosesFirstResponseAndHonoursCancel(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		u := newVisionUpstream(t, true)
		gw := newVisionGateway(t, nil, map[string]*visionUpstream{"a": u})
		ctx, cancel := context.WithCancel(context.Background())
		adapter, ok := gw.adapters["a"].(*openaiAdapter)
		require.True(t, ok)
		next := adapter.client.Transport
		firstClosed, calls := false, 0
		adapter.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			resp, err := next.RoundTrip(r)
			if err != nil || calls > 1 {
				assert.True(t, firstClosed, "the first response is closed before the retry")
				return resp, err
			}
			resp.Body = closeFlag{ReadCloser: resp.Body, closed: &firstClosed}
			if cancelled {
				// Read the refusal now, so the cancel cannot cut it off.
				b, _ := io.ReadAll(resp.Body)
				resp.Body = closeFlag{ReadCloser: io.NopCloser(strings.NewReader(string(b))), closed: &firstClosed}
				cancel()
			}
			return resp, nil
		})

		rec := httptest.NewRecorder()
		gw.ServeHTTP(rec, newMessagesRequest(t, toolImageBody("a/m1", false), "x-api-key", "sk-alice").WithContext(ctx))
		cancel()
		if cancelled {
			assert.Equal(t, 1, calls)
			assert.False(t, adapter.refusesToolImages("m1", time.Now()))
			continue
		}
		assert.Equal(t, 2, calls)
		assert.True(t, adapter.refusesToolImages("m1", time.Now()))
	}
}

func TestRefusedImagesMemoryIsBoundedAndExpires(t *testing.T) {
	a := newOpenAIAdapter("a", "http://unused", "")
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < refusedImageModels+10; i++ {
		a.rememberRefusedImages(strings.Repeat("m", i+1), now.Add(time.Duration(i)*time.Second))
	}
	assert.Len(t, a.refusedImages, refusedImageModels)
	assert.False(t, a.refusesToolImages("m", now), "the oldest entry goes first")
	last := strings.Repeat("m", refusedImageModels+10)
	assert.True(t, a.refusesToolImages(last, now.Add(time.Minute)))
	assert.False(t, a.refusesToolImages(last, now.Add(refusedImageTTL+time.Hour)))
}
func TestToolResultImageURLSourceIsDropped(t *testing.T) {
	u := newVisionUpstream(t, false)
	gw := newVisionGateway(t, nil, map[string]*visionUpstream{"a": u})
	body := toolImageBody("a/m1", false)
	body["messages"].([]any)[2] = map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "a", "content": []any{
		map[string]any{"type": "text", "text": "see"},
		map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": "https://example.invalid/x.png"}},
	}}}}

	var rec *httptest.ResponseRecorder
	log := captureStderr(t, func() { rec = sendMessages(t, gw, body) })
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []bool{false}, u.images())
	assert.Contains(t, log, "tool_result image source url")
}

func TestToolResultImagesFollowTheWholeToolRun(t *testing.T) {
	result := func(id string, content any) map[string]any {
		return map[string]any{"type": "tool_result", "tool_use_id": id, "content": content}
	}
	out, _, err := openAIRequestFromAnthropic(map[string]any{"model": "m", "messages": []any{
		map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "tool_use", "id": "a", "name": "f"},
			map[string]any{"type": "tool_use", "id": "b", "name": "f"},
		}},
		map[string]any{"role": "user", "content": []any{result("a", []any{imageBlock()})}},
		map[string]any{"role": "user", "content": []any{result("b", "done")}},
	}})
	require.NoError(t, err)
	var roles []any
	for _, m := range out["messages"].([]any) {
		roles = append(roles, m.(map[string]any)["role"])
	}
	assert.Equal(t, []any{"assistant", "tool", "tool", "user"}, roles)
}

// twoUsers adds bob, so a test can show what one user's refusal does to another.
func twoUsers(cfg *Config) {
	cfg.Users.Inline = append(cfg.Users.Inline, &UserConfig{Name: "bob", Group: "default", APIKey: "sk-bob", Limits: &LimitsConfig{}})
}

func sendAsBob(t *testing.T, gw *Gateway, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, newMessagesRequest(t, body, "x-api-key", "sk-bob"))
	return rec
}

func (u *visionUpstream) setBlind(blind bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.blind = blind
}

func TestCorruptImageDoesNotTakeImagesFromOtherUsers(t *testing.T) {
	u := newVisionUpstream(t, true)
	u.refusal = `{"error":{"message":"Failed to load image: cannot identify image file"}}`
	gw := newVisionGateway(t, twoUsers, map[string]*visionUpstream{"a": u})

	rec := sendMessages(t, gw, toolImageBody("a/m1", false))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	u.setBlind(false)
	rec = sendAsBob(t, gw, toolImageBody("a/m1", false))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []bool{true, false, true}, u.images())
}

func TestContextOverflowKeepsImagesAndFailsOverToALargerModel(t *testing.T) {
	small, large := newVisionUpstream(t, true), newVisionUpstream(t, false)
	small.refusal = routerOverflowBody
	gw := newVisionGateway(t, func(cfg *Config) {
		twoUsers(cfg)
		cfg.SmartRouters = map[string]*SmartRouterConfig{routerName: {Tiers: []SmartRouterTier{
			{Name: "t0", MinScore: 0, Models: []string{"a/m1"}},
			{Name: "t1", MinScore: 1000, Models: []string{"b/m1"}},
		}}}
	}, map[string]*visionUpstream{"a": small, "b": large})

	rec := sendMessages(t, gw, toolImageBody(routerName, false))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []bool{true}, small.images())
	assert.Equal(t, []bool{true}, large.images())

	small.setBlind(false)
	rec = sendAsBob(t, gw, toolImageBody("a/m1", false))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []bool{true, true}, small.images())
}

func TestContextOverflowOnADirectModelIsNotRetried(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusInternalServerError} {
		u := newVisionUpstream(t, true)
		u.status, u.refusal = status, `{"error":"image tokens exceed the context window"}`
		gw := newVisionGateway(t, twoUsers, map[string]*visionUpstream{"a": u})

		rec := sendMessages(t, gw, toolImageBody("a/m1", false))
		assert.Equal(t, status, rec.Code)
		u.setBlind(false)
		rec = sendAsBob(t, gw, toolImageBody("a/m1", false))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, []bool{true, true}, u.images())
	}
}

func TestOnlyANoImageInputTextIsRemembered(t *testing.T) {
	for _, tt := range []struct {
		message    string
		remembered bool
	}{
		{"image input is not supported - hint: if this is unexpected, you may need to provide the mmproj", true},
		{"Multimodal data provided, but model does not support multimodal requests.", true},
		{"org/model is not a multimodal model", true},
		{"`image` input is not supported by this model", true},
		{"At most 0 image(s) may be provided in one prompt.", true},
		{"Model m1 does not support image inputs", true},
		{"Invalid content type. image_url is only supported by certain models.", true},
		{"messages[0]: unknown variant `image_url`, expected `text`", true},
		{"At most 1 image(s) may be provided in one prompt.", false},
		{"Failed to load image: cannot identify image file", false},
		{"image exceeds the maximum size", false},
		{"unsupported image media type", false},
		{"messages[0].content must be a string", false},
	} {
		u := newVisionUpstream(t, true)
		u.refusal = `{"error":{"message":"` + tt.message + `"}}`
		gw := newVisionGateway(t, nil, map[string]*visionUpstream{"a": u})

		for i := 0; i < 2; i++ {
			rec := sendMessages(t, gw, toolImageBody("a/m1", false))
			require.Equal(t, http.StatusOK, rec.Code, tt.message)
		}
		want := []bool{true, false, true, false}
		if tt.remembered {
			want = []bool{true, false, false}
		}
		assert.Equal(t, want, u.images(), tt.message)
	}
}
