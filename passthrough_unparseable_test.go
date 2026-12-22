package traefikllmgateway

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPassthroughModelRestriction_UnparseableBodyHasNoModel(t *testing.T) {
	for name, body := range map[string]string{
		"syntax error after model": `{"model":"gpt-allowed","x":NaN,"model":"gpt-forbidden"}`,
		"second document":          `{"model":"gpt-allowed"}{"model":"gpt-forbidden"}`,
		"trailing garbage":         `{"model":"gpt-allowed"},"model":"gpt-forbidden"}`,
		"unterminated object":      `{"model":"gpt-allowed","a":1`,
		"trailing beyond the peek": `{"model":"gpt-allowed"}` + strings.Repeat(" ", maxModelPeekBytes) + `{"model":"gpt-forbidden"}`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newModelKeyEnv(t, restrictToAllowed)
			rec := e.post(body, "application/json")
			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Empty(t, e.seen())
		})
	}
	t.Run("trailing whitespace is whole", func(t *testing.T) {
		e := newModelKeyEnv(t, restrictToAllowed)
		rec := e.post("{\"model\":\"gpt-allowed\"} \r\n\t\n", "application/json")
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

func TestLimitExempt_UnparseableBodyNamesNoModel(t *testing.T) {
	for name, body := range map[string]string{
		"syntax error after model": `{"model":"bge-reranker","x":NaN,"model":"gpt-test"}`,
		"second document":          `{"model":"bge-reranker"}{"model":"gpt-test"}`,
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := exemptGateway(t, []string{"reranking"}, &LimitsConfig{RequestsPerMinute: 1},
				map[string]string{"bge-reranker": "reranking"})
			exemptPost(h, "/openai/v1/score", body)
			assert.Equal(t, http.StatusTooManyRequests, exemptPost(h, "/openai/v1/score", body).Code)
		})
	}
}
