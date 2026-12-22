package traefikllmgateway

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	routerLogReply = `{"id":"c","object":"chat.completion","model":"m1","choices":[{"index":0,"message":{"role":"assistant","content":"SECRET-ANSWER"},"finish_reason":"stop"}],"usage":{"prompt_tokens":90,"completion_tokens":2,"total_tokens":92,"prompt_tokens_details":{"cached_tokens":64}}}`
	routerLogBody  = `{"model":"auto","metadata":{"user_id":"SECRET-SESSION-ID"},"messages":[{"role":"user","content":"SECRET-PROMPT hello"}]}`
	// routerLogBaseline is the routed line without requestLog.router, with the varying values blanked.
	routerLogBaseline = `{"time":"","log":"request","gateway":"llmgw","requestId":"","method":"POST","path":"/v1/chat/completions","route":"chat/completions","user":"alice","group":"default","model":"auto","servedModel":"m1","provider":"openai","tier":"t0","routerReason":"score","outcome":"ok","attempts":1,"status":200,"promptTokens":90,"completionTokens":2,"costMicroUsd":0,"firstByteMs":0,"durationMs":0,"stream":false,"clientCanceled":false}`
)

var routerLogBlock = regexp.MustCompile(`"router":\{[^}]*\},`)

var routerLogVarying = regexp.MustCompile(`"(time|requestId)":"[^"]*"|"(firstByteMs|durationMs)":\d+`)

// routerLogLineFor sends one routed request and returns its log line.
func routerLogLineFor(t *testing.T, mutate func(*Config)) string {
	t.Helper()
	gw, sink := newLogGateway(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(routerLogReply))
	}, func(c *Config) {
		c.SmartRouters = map[string]*SmartRouterConfig{"auto": {
			Classifier: smartClassifierV2,
			Session:    &SmartRouterSessionConfig{Enabled: true},
			Tiers: []SmartRouterTier{
				{Name: "t0", MinScore: 0, Models: []string{"m1"}},
				{Name: "t1", MinScore: 900, Models: []string{"openai/m1"}},
			},
		}}
		if mutate != nil {
			mutate(c)
		}
	})
	w := httptest.NewRecorder()
	gw.ServeHTTP(w, logRequest(http.MethodPost, "/v1/chat/completions", "sk-alice-secret", routerLogBody))
	require.Equal(t, 200, w.Code, w.Body.String())
	sink.mu.Lock()
	defer sink.mu.Unlock()
	return strings.TrimSpace(sink.buf.String())
}

func blankVarying(line string) string {
	return routerLogVarying.ReplaceAllStringFunc(line, func(m string) string {
		if strings.HasSuffix(m, `"`) {
			return m[:strings.Index(m, ":")] + `:""`
		}
		return m[:strings.Index(m, ":")] + `:0`
	})
}

func TestRequestLogRouterOffIsUnchanged(t *testing.T) {
	assert.Equal(t, routerLogBaseline, blankVarying(routerLogLineFor(t, nil)))
	off := func(c *Config) { c.RequestLog = &RequestLogConfig{Router: false} }
	assert.Equal(t, routerLogBaseline, blankVarying(routerLogLineFor(t, off)))
}

func TestRequestLogRouterFields(t *testing.T) {
	on := func(c *Config) { c.RequestLog = &RequestLogConfig{Router: true} }
	line := routerLogLineFor(t, on)
	for _, secret := range []string{"SECRET-PROMPT", "SECRET-ANSWER", "SECRET-SESSION-ID", "sk-alice"} {
		assert.NotContains(t, line, secret)
	}
	got := blankVarying(line)
	block := routerLogBlock.FindString(got)
	assert.Regexp(t, `^"router":\{"sessionHash":"[0-9a-f]{32}","askHash":"[0-9a-f]{32}","score":\d+,"margin":\d+,"floorCause":"none","cachedPromptTokens":64\},$`, block)
	assert.Equal(t, routerLogBaseline, strings.Replace(got, block, "", 1), "the fields of today do not change")
	assert.Equal(t, got, blankVarying(routerLogLineFor(t, on)), "equal conversations join")
}

func TestRequestLogRouterHashNeedsTheSecret(t *testing.T) {
	const digest = "0123456789abcdef0123456789abcdef"
	plain := logHash(nil, "session", digest)
	keyed := logHash([]byte("s3cret"), "session", digest)
	assert.Len(t, plain, 2*sessionHashBytes)
	assert.NotEqual(t, digest, plain, "the Redis key is never logged")
	assert.NotEqual(t, plain, keyed)
	assert.NotEqual(t, keyed, logHash([]byte("other"), "session", digest))
	assert.NotEqual(t, keyed, logHash([]byte("s3cret"), "ask", digest), "the two hashes have their own domains")
}

func TestRequestLogBumpCause(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "", smartBumpCause(smartReasonScore, true))
	assert.Equal(t, "toolFail", smartBumpCause(smartReasonBump, true))
	assert.Equal(t, "regenerate", smartBumpCause(smartReasonBump, false))
}
