package traefikllmgateway

import (
	"encoding/json"
	"fmt"
)

// geminiImageAspectRatioBySize maps OpenAI "size" to Imagen aspectRatio. Other
// sizes are refused.
var geminiImageAspectRatioBySize = map[string]string{
	"1024x1024": "1:1",
	"1792x1024": "16:9",
	"1024x1792": "9:16",
	"512x512":   "1:1",
}

// geminiImageAspectRatio maps "size", default "1:1". An unknown size is a
// *translateError rather than silently ignored.
func geminiImageAspectRatio(size string) (string, error) {
	if size == "" {
		return "1:1", nil
	}
	ratio, ok := geminiImageAspectRatioBySize[size]
	if !ok {
		return "", &translateError{msg: fmt.Sprintf("size %q is not supported for gemini image generation", size)}
	}
	return ratio, nil
}

// maxImagesPerRequest bounds the Imagen sampleCount of one call.
const maxImagesPerRequest = 10

// geminiImagesRequestFromOpenAI maps an images.generations request to Imagen
// :predict. response_format "url" is refused (the gateway stores nothing;
// replies are b64_json), as are truthy "quality" and "style". n defaults to 1;
// above maxImagesPerRequest is refused. "model" goes in the URL.
func geminiImagesRequestFromOpenAI(req map[string]any) (map[string]any, error) {
	if rf, ok := req["response_format"].(string); ok && rf == "url" {
		return nil, &translateError{msg: `response_format "url" is not supported for gemini image generation (the gateway stores nothing to host a URL from)`}
	}
	if v, ok := req["quality"]; ok && isTruthy(v) {
		return nil, geminiUnsupportedFieldError("quality")
	}
	if v, ok := req["style"]; ok && isTruthy(v) {
		return nil, geminiUnsupportedFieldError("style")
	}

	prompt, _ := req["prompt"].(string)

	n := int64(1)
	if v, ok := req["n"]; ok {
		if parsed, ok2 := toInt64(v); ok2 && parsed > 0 {
			if parsed > maxImagesPerRequest {
				return nil, &translateError{msg: fmt.Sprintf("n must be at most %d for gemini image generation", maxImagesPerRequest)}
			}
			n = parsed
		}
	}

	size, _ := req["size"].(string)
	aspectRatio, err := geminiImageAspectRatio(size)
	if err != nil {
		return nil, err
	}

	return map[string]any{
		"instances": []any{map[string]any{"prompt": prompt}},
		"parameters": map[string]any{
			"sampleCount": n,
			"aspectRatio": aspectRatio,
		},
	}, nil
}

// geminiImagePrediction is one entry of Imagen's :predict response
// "predictions" array this translator reads.
type geminiImagePrediction struct {
	BytesBase64Encoded string `json:"bytesBase64Encoded"`
}

// geminiImagePredictResponse is the subset of Imagen's :predict response
// body this translator reads.
type geminiImagePredictResponse struct {
	Predictions []geminiImagePrediction `json:"predictions"`
}

// openAIImagesResponseFromGemini maps a :predict reply to
// {"created","data":[{"b64_json"}]}. Zero predictions give an empty, non-nil
// data array.
func openAIImagesResponseFromGemini(body []byte, created int64) (map[string]any, error) {
	var resp geminiImagePredictResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("%w: decode gemini images response: %w", errUpstream, err)
	}

	data := make([]any, len(resp.Predictions))
	for i, p := range resp.Predictions {
		data[i] = map[string]any{"b64_json": p.BytesBase64Encoded}
	}

	return map[string]any{
		"created": created,
		"data":    data,
	}, nil
}
