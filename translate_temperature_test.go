package traefikllmgateway

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAnthropicTemperatureClamp(t *testing.T) {
	tests := []struct {
		name    string
		in      any
		want    any
		dropped []string
	}{
		{"above one", 1.5, anthropicMaxTemperature, []string{droppedTemperature}},
		{"above one as json.Number", json.Number("2"), anthropicMaxTemperature, []string{droppedTemperature}},
		{"exactly one", json.Number("1"), json.Number("1"), nil},
		{"below one", 0.3, 0.3, nil},
		{"not a number", "hot", "hot", nil},
		{"null", nil, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := withField("temperature", tt.in)
			out, err := anthropicRequestFromOpenAI(req)
			require.NoError(t, err)
			assert.Equal(t, tt.want, out["temperature"])
			assert.Equal(t, tt.dropped, anthropicDroppedFields(req))
		})
	}
}

func TestOpenAITemperatureUntouched(t *testing.T) {
	out, _, err := openAIRequestFromAnthropic(map[string]any{"model": "m", "messages": []any{}, "temperature": 1.5})
	require.NoError(t, err)
	assert.Equal(t, 1.5, out["temperature"])
}
