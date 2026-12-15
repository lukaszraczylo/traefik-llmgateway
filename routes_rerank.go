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

// handleRerank implements POST /v1/rerank. It shares runUnified's entire
// pipeline — auth, group/model allow lists, prefix and alias resolution,
// smart router pools declared with models, limits (kind "reranking", so
// limitExemptKinds exempts it exactly like embeddings), metrics, usage
// logging, error shapes — and differs only in the client-shape validation
// below and the adapter method invoked.
func (g *Gateway) handleRerank(w http.ResponseWriter, r *http.Request, u *user, grp *group) {
	g.runUnified(w, r, u, grp, cacheEndpointRerank, validateRerankRequest, func(a providerAdapter, ctx context.Context, w http.ResponseWriter, req map[string]any) (usage, error) {
		return a.rerank(ctx, w, req)
	})
}

// validateRerankRequest rejects a malformed rerank request before any
// upstream call, so a client mistake costs no provider request and gets the
// same 400 envelope every other bad client body does. It is deliberately
// shape-only: the adapter's own translation repeats these checks because an
// adapter is also reachable directly, and sharing the helpers keeps both
// answers identical.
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
