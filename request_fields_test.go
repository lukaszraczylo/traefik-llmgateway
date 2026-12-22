package traefikllmgateway

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func withField(k string, v any) map[string]any {
	return map[string]any{"model": "m", "messages": []any{}, "tools": []any{map[string]any{"function": map[string]any{"name": "f"}}}, k: v}
}

var testSchema = map[string]any{"type": "object"}

var testJSONSchemaFormat = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "x", "schema": testSchema}}

func TestGeminiResponseFormat(t *testing.T) {
	out, err := geminiRequestFromOpenAI(withField("response_format", testJSONSchemaFormat))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"responseMimeType": "application/json", "responseJsonSchema": testSchema}, out["generationConfig"])

	out, err = geminiRequestFromOpenAI(withField("response_format", map[string]any{"type": "json_object"}))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"responseMimeType": "application/json"}, out["generationConfig"])
}

func TestAnthropicResponseFormat(t *testing.T) {
	out, err := anthropicRequestFromOpenAI(withField("response_format", testJSONSchemaFormat))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"format": map[string]any{"type": "json_schema", "schema": testSchema}}, out["output_config"])

	object := withField("response_format", map[string]any{"type": "json_object"})
	out, err = anthropicRequestFromOpenAI(object)
	require.NoError(t, err)
	assert.NotContains(t, out, "output_config")
	assert.Equal(t, []string{"response_format"}, anthropicDroppedFields(object))
}

func TestDefaultAndUnknownResponseFormat(t *testing.T) {
	for _, v := range []any{nil, map[string]any{"type": "text"}} {
		a, err := anthropicRequestFromOpenAI(withField("response_format", v))
		require.NoError(t, err)
		assert.NotContains(t, a, "output_config")
		g, err := geminiRequestFromOpenAI(withField("response_format", v))
		require.NoError(t, err)
		assert.NotContains(t, g, "generationConfig")
	}
	bad := withField("response_format", map[string]any{"type": "xml"})
	a, err := anthropicRequestFromOpenAI(bad)
	require.NoError(t, err)
	assert.NotContains(t, a, "output_config")
	assert.Equal(t, []string{"response_format"}, anthropicDroppedFields(bad))
	_, err = geminiRequestFromOpenAI(bad)
	assert.IsType(t, &translateError{}, err)
}

func TestParallelToolCalls(t *testing.T) {
	out, err := anthropicRequestFromOpenAI(withField("parallel_tool_calls", false))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"type": "auto", "disable_parallel_tool_use": true}, out["tool_choice"])

	req := withField("parallel_tool_calls", false)
	req["tool_choice"] = "required"
	out, err = anthropicRequestFromOpenAI(req)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"type": "any", "disable_parallel_tool_use": true}, out["tool_choice"])

	_, err = geminiRequestFromOpenAI(withField("parallel_tool_calls", false))
	require.NoError(t, err)
	assert.Equal(t, []string{"parallel_tool_calls"}, geminiDroppedFields(withField("parallel_tool_calls", false)))

	for _, v := range []any{true, nil} {
		out, err = anthropicRequestFromOpenAI(withField("parallel_tool_calls", v))
		require.NoError(t, err)
		assert.NotContains(t, out, "tool_choice")
		_, err = geminiRequestFromOpenAI(withField("parallel_tool_calls", v))
		require.NoError(t, err)
	}
	noTools := map[string]any{"messages": []any{}, "parallel_tool_calls": false}
	_, err = geminiRequestFromOpenAI(noTools)
	require.NoError(t, err)
	out, err = anthropicRequestFromOpenAI(noTools)
	require.NoError(t, err)
	assert.NotContains(t, out, "tool_choice")
}

func TestNullMaxCompletionTokensFallsBack(t *testing.T) {
	req := map[string]any{"messages": []any{}, "max_completion_tokens": nil, "max_tokens": 100.0}
	a, err := anthropicRequestFromOpenAI(req)
	require.NoError(t, err)
	assert.Equal(t, int64(100), a["max_tokens"])
	g, err := geminiRequestFromOpenAI(req)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"maxOutputTokens": int64(100)}, g["generationConfig"])
	assert.Equal(t, int64(100), requestedOutputTokens(req, cacheEndpointChat))
}
