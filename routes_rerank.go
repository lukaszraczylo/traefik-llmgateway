package traefikllmgateway

import (
	"context"
	"errors"
	"net/http"
)

// rerankPath is the unified rerank route, following the llama.cpp / vLLM /
// Jina / Cohere convention: {"model","query","documents","top_n",
// "return_documents"} in, {"object":"list","model","results"} out.
const rerankPath = "/v1/rerank"

// handleRerank implements POST /v1/rerank. It runs runUnified's whole pipeline,
// with limit kind "reranking", and differs only in validation and adapter
// method.
func (g *Gateway) handleRerank(w http.ResponseWriter, r *http.Request, u *user, grp *group) {
	g.runUnified(w, r, u, grp, cacheEndpointRerank, validateRerankRequest, func(a providerAdapter, ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
		return a.rerank(ctx, w, req)
	})
}

// validateRerankRequest rejects a bad body before any upstream call.
// Shape-only: adapters repeat it through the same helpers, because they are
// reachable directly.
func validateRerankRequest(req map[string]any) error {
	if query, _ := req["query"].(string); query == "" {
		return errors.New("query is required")
	}
	docs, _ := req["documents"].([]any)
	if len(docs) == 0 {
		return errors.New("documents must not be empty")
	}
	if _, err := rerankDocumentTexts(docs); err != nil {
		return err
	}
	if _, _, err := rerankTopN(req["top_n"]); err != nil {
		return err
	}
	return nil
}
