package traefikllmgateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
