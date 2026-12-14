package traefikllmgateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// embeddingsDialectWorkersAI is the ProviderConfig.EmbeddingsDialect value
// for the native run endpoint of Cloudflare Workers AI.
const embeddingsDialectWorkersAI = "workers-ai"

// validateEmbeddingsDialect rejects an unknown dialect, and any dialect on a
// provider that is not openai-type.
func validateEmbeddingsDialect(name, providerType, dialect string) error {
	if dialect == "" {
		return nil
	}
	if providerType != providerTypeOpenAI {
		return fmt.Errorf("llmgateway: provider %q: embeddingsDialect is supported for type %q only", name, providerTypeOpenAI)
	}
	if dialect != embeddingsDialectWorkersAI {
		return fmt.Errorf("llmgateway: provider %q: embeddingsDialect %q is not supported, want %q", name, dialect, embeddingsDialectWorkersAI)
	}
	return nil
}

// workersAIEnvelope is the wrapper the Workers AI REST API puts around every
// result.
type workersAIEnvelope struct {
	Result  json.RawMessage `json:"result"`
	Success bool            `json:"success"`
}

// workersAIRunPath returns "/run/<model>". A Workers AI model id is itself a
// path ("@cf/google/embeddinggemma-2"), so an id that would address another
// path is refused.
func workersAIRunPath(model string) (string, error) {
	for _, seg := range strings.Split(model, "/") {
		if seg == "" || seg == "." || seg == ".." || url.PathEscape(seg) != seg {
			return "", &translateError{msg: fmt.Sprintf("model %q is not a valid workers-ai model id", model)}
		}
	}
	return "/run/" + model, nil
}

// workersAIEmbeddings serves embeddings from POST {base}/run/{model}. The
// model goes in the path, and the OpenAI-shaped answer arrives inside the
// "result" field of the Workers AI envelope.
func (a *openaiAdapter) workersAIEmbeddings(ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
	model, _ := req["model"].(string)
	path, err := workersAIRunPath(model)
	if err != nil {
		return usage{}, err
	}
	delete(req, "model")

	resp, err := upstreamJSON(ctx, a.client, http.MethodPost, a.baseForCtx(ctx)+path, a.requestHeaders(true), req, a.retry, a.timeout, a.adapterName)
	if err != nil {
		return usage{}, err
	}
	defer resp.Body.Close() //nolint:errcheck

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return usage{}, newProviderHTTPError(resp)
	}
	body, err := readAllLimited(resp.Body, resp.ContentLength, maxResponseBytes)
	if err != nil {
		return usage{}, fmt.Errorf("%w: read response body: %w", errUpstream, err)
	}
	var env workersAIEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return usage{}, fmt.Errorf("%w: decode workers-ai response: %w", errUpstream, err)
	}
	if !env.Success || len(env.Result) == 0 || string(env.Result) == "null" {
		return usage{}, fmt.Errorf("%w: workers-ai response carries no result", errUpstream)
	}
	return a.writeJSON(w, resp.StatusCode, "application/json", env.Result), nil
}
