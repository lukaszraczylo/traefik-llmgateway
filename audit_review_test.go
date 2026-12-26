package traefikllmgateway

import (
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/stretchr/testify/assert"
)

func reviewUpstream(t *testing.T) (*httptest.Server, *[]http.Header) {
	t.Helper()
	seen := &[]http.Header{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		*seen = append(*seen, r.Header.Clone())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"m1","type":"message","role":"assistant","content":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"input_tokens":1,"output_tokens":1}}`)
	}))
	t.Cleanup(s.Close)
	return s, seen
}

func reviewDo(g *Gateway, path, contentType, body string, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	for k, v := range header {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer "+billingKey)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	return rec
}

func TestReviewLargeCheckedBodies(t *testing.T) {
	srv, seen := reviewUpstream(t)
	body := `{"model":"m1","input":"` + strings.Repeat("a", 5<<20) + `"}`
	tokens := &LimitsConfig{TokensPerDay: 1 << 30}
	cases := []struct {
		group      *GroupConfig
		limits     *LimitsConfig
		name, path string
	}{
		{&GroupConfig{}, tokens, "token-limited responses", "/p/v1/responses"},
		{&GroupConfig{Models: []string{"m1"}}, nil, "restricted deployments path", "/p/openai/deployments/m1/chat/completions"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			*seen = nil
			g := billingGateway(t, "openai", srv.URL, c.group, c.limits)
			rec := reviewDo(g, c.path, "application/json", body, nil)
			assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Len(t, *seen, 1)
		})
	}
	t.Run("over the passthrough bound", func(t *testing.T) {
		g := billingGateway(t, "openai", srv.URL, &GroupConfig{}, tokens)
		rec := reviewDo(g, "/p/v1/responses", "application/json", `{"input":"`+strings.Repeat("a", maxPassthroughBytes)+`"}`, nil)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	})
}

func utf16LE(s string) string {
	var b strings.Builder
	b.WriteString("\xff\xfe")
	for _, c := range utf16.Encode([]rune(s)) {
		b.Write(binary.LittleEndian.AppendUint16(nil, c))
	}
	return b.String()
}

func TestReviewFieldCheckBypasses(t *testing.T) {
	srv, seen := reviewUpstream(t)
	bg := `{"model":"m1","input":"x","background":true}`
	const js = "application/json"
	tokens := &LimitsConfig{TokensPerDay: 1000}
	cost := &LimitsConfig{CostPerDayUSD: 5}
	cases := []struct {
		limits                        *LimitsConfig
		header                        http.Header
		name, path, contentType, body string
		status                        int
	}{
		{tokens, nil, "octet stream", "/p/v1/responses", "application/octet-stream", bg, 400},
		{tokens, nil, "multipart type", "/p/v1/responses", "multipart/form-data; boundary=b", bg, 400},
		{tokens, nil, "utf16", "/p/v1/responses", js, utf16LE(bg), 400},
		{tokens, nil, "dot segment", "/p/v1/responses/.", js, bg, 400},
		{tokens, nil, "encoded dot", "/p/v1/responses/%2e", js, bg, 400},
		{tokens, nil, "case", "/p/v1/Responses", js, bg, 400},
		{tokens, nil, "path parameter", "/p/v1/responses;x", js, bg, 400},
		{tokens, http.Header{"Content-Encoding": {"identity", "gzip"}}, "second encoding", "/p/v1/responses", js, "{}", 400},
		{cost, nil, "utf16 selector", "/p/v1/chat/completions", js, utf16LE(`{"model":"m1","models":["big"]}`), 400},
		{cost, nil, "octet selector", "/p/v1/chat/completions", "application/octet-stream", `{"model":"m1","models":["big"]}`, 400},
		{tokens, nil, "empty body", "/p/v1/responses", js, "", 200},
		{cost, nil, "binary upload elsewhere", "/p/v1/files", "application/octet-stream", "\x00\x01", 200},
		{cost, nil, "multipart upload elsewhere", "/p/v1/audio/transcriptions", "multipart/form-data; boundary=b", "--b\r\n\r\nx\r\n--b--\r\n", 200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			*seen = nil
			g := billingGateway(t, "openai", srv.URL, &GroupConfig{}, c.limits)
			rec := reviewDo(g, c.path, c.contentType, c.body, c.header)
			assert.Equal(t, c.status, rec.Code, rec.Body.String())
			if c.status != http.StatusOK {
				assert.Empty(t, *seen)
			}
		})
	}
}

func TestReviewMediaAndCountTokensSelectors(t *testing.T) {
	srv, seen := reviewUpstream(t)
	const js = "application/json"
	const mp = "multipart/form-data; boundary=b"
	upload := func(name string) string {
		return "--b\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nm1\r\n" +
			"--b\r\nContent-Disposition: form-data; name=\"" + name + "\"\r\n\r\nbig\r\n--b--\r\n"
	}
	restricted := &GroupConfig{Models: []string{"m1", "p/m1"}}
	cost := &LimitsConfig{CostPerDayUSD: 5}
	cases := []struct {
		group                                *GroupConfig
		limits                               *LimitsConfig
		name, ptype, path, contentType, body string
		refused                              bool
	}{
		{restricted, nil, "images case variant", "openai", "/v1/images/generations", js, `{"model":"m1","Model":"big","prompt":"x"}`, true},
		{restricted, nil, "images fallbacks", "openai", "/v1/images/generations", js, `{"model":"m1","fallbacks":["big"],"prompt":"x"}`, true},
		{&GroupConfig{}, cost, "speech models under budget", "openai", "/v1/audio/speech", js, `{"model":"m1","models":["big"],"input":"x"}`, true},
		{&GroupConfig{}, nil, "images fallbacks unlimited", "openai", "/v1/images/generations", js, `{"model":"m1","fallbacks":["big"],"prompt":"x"}`, false},
		{&GroupConfig{}, nil, "upload case variant", "openai", "/v1/audio/transcriptions", mp, upload("Model"), true},
		{restricted, nil, "upload fallbacks", "openai", "/v1/audio/transcriptions", mp, upload("fallbacks"), true},
		{restricted, nil, "upload models array", "openai", "/v1/audio/transcriptions", mp, upload("Models[]"), true},
		{&GroupConfig{}, nil, "upload fallbacks unlimited", "openai", "/v1/audio/transcriptions", mp, upload("fallbacks"), false},
		{restricted, nil, "upload other field", "openai", "/v1/audio/transcriptions", mp, upload("language"), false},
		{restricted, nil, "count case variant", "anthropic", "/v1/messages/count_tokens", js, `{"model":"m1","Model":"big","messages":[]}`, true},
		{restricted, nil, "count fallbacks", "anthropic", "/v1/messages/count_tokens", js, `{"model":"m1","fallbacks":["big"],"messages":[]}`, true},
		{restricted, nil, "count plain", "anthropic", "/v1/messages/count_tokens", js, `{"model":"m1","messages":[]}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			*seen = nil
			g := billingGateway(t, c.ptype, srv.URL, c.group, c.limits)
			rec := reviewDo(g, c.path, c.contentType, c.body, nil)
			if c.refused {
				assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				assert.Empty(t, *seen)
				return
			}
			assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Len(t, *seen, 1)
		})
	}
}

func TestReviewToolModels(t *testing.T) {
	srv, seen := reviewUpstream(t)
	const msg = `{"model":"m1","max_tokens":5,"messages":[{"role":"user","content":"x"}],"tools":[{"type":"advisor_20260301","name":"advisor","model":"big"}]}`
	const chat = `{"model":"m1","messages":[],"tools":[{"type":"advisor_20260301","model":"big"}]}`
	const resp = `{"model":"m1","input":"x","tools":[{"type":"image_generation","model":"big"}]}`
	restricted := &GroupConfig{Models: []string{"m1", "p/m1"}}
	cost := &LimitsConfig{CostPerDayUSD: 5}
	cases := []struct {
		group                   *GroupConfig
		limits                  *LimitsConfig
		name, ptype, path, body string
		status                  int
	}{
		{restricted, nil, "messages", "anthropic", "/v1/messages", msg, 403},
		{restricted, nil, "unified chat", "openai", "/v1/chat/completions", chat, 403},
		{restricted, nil, "native responses", "openai", "/p/v1/responses", resp, 403},
		{restricted, nil, "native folded keys", "openai", "/p/v1/responses", `{"model":"m1","Tools":[{"Model":"big","model":"m1"}]}`, 403},
		{restricted, nil, "native messages", "anthropic", "/p/v1/messages", msg, 403},
		{&GroupConfig{}, cost, "budget messages", "anthropic", "/v1/messages", msg, 400},
		{&GroupConfig{}, cost, "budget native", "openai", "/p/v1/responses", resp, 400},
		{restricted, nil, "allowed tool model", "openai", "/p/v1/responses", `{"model":"m1","tools":[{"type":"image_generation","model":"m1"}]}`, 200},
		{restricted, nil, "function tool", "openai", "/p/v1/responses", `{"model":"m1","tools":[{"type":"function","name":"f","parameters":{"properties":{"model":{"type":"string"}}}}]}`, 200},
		{&GroupConfig{}, nil, "unlimited caller", "openai", "/p/v1/responses", resp, 200},
		{&GroupConfig{}, nil, "unlimited unified", "anthropic", "/v1/messages", msg, 200},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			*seen = nil
			g := billingGateway(t, c.ptype, srv.URL, c.group, c.limits)
			rec := reviewDo(g, c.path, "application/json", c.body, nil)
			assert.Equal(t, c.status, rec.Code, rec.Body.String())
			if c.status != http.StatusOK {
				assert.Empty(t, *seen)
			}
		})
	}
}

func TestReviewAbandonedCostUnpricedAllowed(t *testing.T) {
	for _, pad := range []int{4000, 100 << 10} {
		t.Run(strconv.Itoa(pad), func(t *testing.T) {
			got, release := make(chan struct{}), make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				close(got)
				<-release
			}))
			t.Cleanup(srv.Close)
			t.Cleanup(func() { close(release) })
			g := billingGateway(t, "openai", srv.URL, &GroupConfig{}, &LimitsConfig{CostPerDayUSD: 5})
			g.cfg.AllowUnpricedWithCostBudget = true
			ctx, cancel := context.WithCancel(context.Background())
			go func() { <-got; cancel() }()
			body := `{"messages":[{"role":"user","content":"` + strings.Repeat("a", pad) + `"}],"model":"m1"}`
			req := httptest.NewRequest(http.MethodPost, "/p/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer "+billingKey)
			g.ServeHTTP(httptest.NewRecorder(), req)
			assert.Positive(t, billingDay(g, "cost"))
		})
	}
}

func TestReviewCRLinesParseLinearly(t *testing.T) {
	if testing.Short() {
		t.Skip("timing")
	}
	chunk := []byte(strings.Repeat("\r", 256<<10))
	b := &sseAccountingBuffer{typeName: "openai"}
	start := time.Now()
	for range 8 {
		b.Write(chunk) // #nosec G104 -- Write never fails
	}
	assert.Less(t, time.Since(start), 2*time.Second)
}

func TestReviewFallbackSelectorsAndOverrideHeaders(t *testing.T) {
	srv, seen := reviewUpstream(t)
	cost := &LimitsConfig{CostPerDayUSD: 5}
	for _, key := range []string{"context_window_fallbacks", "content_policy_fallbacks", "Context_Window_Fallbacks"} {
		for _, path := range []string{"/v1/chat/completions", "/p/v1/chat/completions"} {
			t.Run(key+path, func(t *testing.T) {
				*seen = nil
				g := billingGateway(t, "openai", srv.URL, &GroupConfig{}, cost)
				rec := reviewDo(g, path, "application/json", `{"model":"m1","messages":[],"`+key+`":["big"]}`, nil)
				assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				assert.Empty(t, *seen)
			})
		}
	}
	t.Run("override headers", func(t *testing.T) {
		*seen = nil
		g := billingGateway(t, "openai", srv.URL, &GroupConfig{}, nil)
		rec := reviewDo(g, "/p/v1/files", "application/json", `{}`, http.Header{"X-Http-Method": {"DELETE"}, "X-Method-Override": {"DELETE"}})
		assert.Equal(t, http.StatusOK, rec.Code)
		if assert.Len(t, *seen, 1) {
			assert.Empty(t, (*seen)[0].Get("X-Http-Method"))
			assert.Empty(t, (*seen)[0].Get("X-Method-Override"))
		}
	})
}
