package traefikllmgateway

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 2^53+1 is the first integer a float64 cannot hold.
const bigIntLiteral = "9007199254740993"

func TestLargeIntegersSurviveRoutes(t *testing.T) {
	var got string
	srv := captureBody(t, &got)
	gw := newMessagesTestGateway(t, srv.URL, srv.URL)

	send := func(path, body string) string {
		got = ""
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(body)))
		req.Header.Set("Authorization", "Bearer sk-alice")
		gw.ServeHTTP(httptest.NewRecorder(), req)
		return got
	}
	toolUse := `{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"f","input":{"n":` + bigIntLiteral + `}}]}`
	toolCall := `{"role":"assistant","tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":"{\"n\":` + bigIntLiteral + `}"}}]}`

	assert.Contains(t, send("/v1/messages", `{"model":"claude-test","max_tokens":5,"messages":[`+toolUse+`]}`), `"n":`+bigIntLiteral)
	assert.Contains(t, send("/v1/messages", `{"model":"gpt-test","max_tokens":5,"messages":[`+toolUse+`]}`), `\"n\":`+bigIntLiteral)
	assert.Contains(t, send("/v1/chat/completions", `{"model":"claude-test","messages":[`+toolCall+`]}`), `"n":`+bigIntLiteral)
	assert.Contains(t, send("/v1/chat/completions", `{"model":"gpt-test","seed":`+bigIntLiteral+`,"messages":[]}`), `"seed":`+bigIntLiteral)
	assert.Empty(t, send("/v1/chat/completions", `{"model":"gpt-test","messages":[]} x`), "trailing data is still invalid")
}

func TestLargeIntegersSurviveTranslators(t *testing.T) {
	args := `{"n":` + bigIntLiteral + `}`

	out, err := reMarshalToolInput(json.RawMessage(args))
	require.NoError(t, err)
	assert.Equal(t, args, out)

	input, err := anthropicToolInputFromOpenAI(args)
	require.NoError(t, err)
	b, err := json.Marshal(input)
	require.NoError(t, err)
	assert.Equal(t, args, string(b))

	part, _, _, err := geminiFunctionCallPartFromOpenAI(map[string]any{"id": "a", "function": map[string]any{"name": "f", "arguments": args}})
	require.NoError(t, err)
	b, err = json.Marshal(part)
	require.NoError(t, err)
	assert.Contains(t, string(b), args)
}

func TestNumericHelpersReadJSONNumber(t *testing.T) {
	n, ok := toInt64(json.Number(bigIntLiteral))
	assert.True(t, ok)
	assert.Equal(t, int64(9007199254740993), n)
	n, ok = toInt64(json.Number("1.5e1"))
	assert.True(t, ok)
	assert.Equal(t, int64(15), n)
	n, ok = toInt64(json.Number("99999999999999999999"))
	assert.True(t, ok)
	assert.Equal(t, int64(math.MaxInt64), n)
	f, ok := toFloat64(json.Number("2"))
	assert.True(t, ok)
	assert.Equal(t, 2.0, f)
	assert.False(t, isTruthy(json.Number("0")))
	assert.False(t, isTruthy(json.Number("0.0")))
	assert.True(t, isTruthy(json.Number("1")))
}
