package traefikllmgateway

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOpenAIForwardStream_MalformedChoicesKeepUsage(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"tool_calls object", `data: {"choices":[{"delta":{"tool_calls":{"function":{"arguments":"x"}}}}],"usage":{"prompt_tokens":7,"completion_tokens":9}}` + "\n\n"},
		{"choices object", `data: {"choices":{"delta":{}},"usage":{"prompt_tokens":7,"completion_tokens":9}}` + "\n\n"},
		{"choice not object", `data: {"choices":["x"],"usage":{"prompt_tokens":7,"completion_tokens":9}}` + "\n\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			u, err := (&openaiAdapter{}).forwardStream(rec, strings.NewReader(tt.body+"data: [DONE]\n\n"), false)
			if err != nil {
				t.Fatalf("forwardStream: %v", err)
			}
			if u.prompt != 7 || u.completion != 9 {
				t.Fatalf("usage = %d/%d, want 7/9", u.prompt, u.completion)
			}
			if !strings.Contains(rec.Body.String(), `"choices"`) {
				t.Errorf("chunk with choices was suppressed: %q", rec.Body.String())
			}
		})
	}
}
