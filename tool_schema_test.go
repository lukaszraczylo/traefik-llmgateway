package traefikllmgateway

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func toJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

const emptyObjectSchema = `{"properties":{},"type":"object"}`

func TestToolWithoutParametersGetsObjectSchema(t *testing.T) {
	for _, fn := range []map[string]any{{"name": "f"}, {"name": "f", "parameters": nil}} {
		tools := []any{map[string]any{"type": "function", "function": fn}}
		assert.Contains(t, toJSON(t, anthropicToolsFromOpenAI(tools)), `"input_schema":`+emptyObjectSchema)
		assert.NotContains(t, toJSON(t, geminiToolsFromOpenAI(tools)), "parameters")
	}
	out, dropped := openAIToolsFromAnthropic([]any{map[string]any{"name": "f"}})
	assert.Empty(t, dropped)
	assert.Contains(t, toJSON(t, out), `"parameters":`+emptyObjectSchema)
}

func TestGeminiSendsParametersJSONSchema(t *testing.T) {
	out := toJSON(t, geminiToolsFromOpenAI([]any{map[string]any{"function": map[string]any{
		"name": "f", "parameters": map[string]any{"type": "object", "additionalProperties": false},
	}}}))
	assert.Contains(t, out, `"parametersJsonSchema":{"additionalProperties":false,"type":"object"}`)
	assert.NotContains(t, out, `"parameters":`)
}

func TestAnthropicServerToolsDropped(t *testing.T) {
	req := map[string]any{
		"model": "gpt-test", "messages": []any{},
		"tools": []any{
			map[string]any{"type": "web_search_20250305", "name": "web_search"},
			map[string]any{"type": "custom", "name": "a"},
			map[string]any{"name": "b"},
		},
		"tool_choice": map[string]any{"type": "tool", "name": "web_search"},
	}
	out, dropped, err := openAIRequestFromAnthropic(req)
	require.NoError(t, err)
	assert.Len(t, out["tools"], 2)
	assert.NotContains(t, out, "tool_choice")
	assert.ElementsMatch(t, []string{"tool type web_search_20250305", "tool_choice:web_search"}, dropped)

	req["tools"] = []any{map[string]any{"type": "bash_20250124", "name": "bash"}}
	req["tool_choice"] = map[string]any{"type": "any"}
	out, dropped, err = openAIRequestFromAnthropic(req)
	require.NoError(t, err)
	assert.NotContains(t, out, "tools")
	assert.NotContains(t, out, "tool_choice")
	assert.Contains(t, dropped, "tool type bash_20250124")
}
