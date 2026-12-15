// This file checks the workers-ai rerank dialect under Yaegi: the run path, the request translation to
// "query"/"contexts"/"top_k", and the rebuilt OpenAI-shaped answer.
package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/traefik/yaegi/interp"
)

const rrProbeOK = "ok"

const rrProbeModel = "@cf/baai/bge-reranker-base"

const rrProbeSource = `
func workersAIRerankProbe(base string) string {
	a := PKG.newOpenAIAdapter("cf", base, "k")
	a.rerankDialect = "workers-ai"
	rec := httptest.NewRecorder()
	req := map[string]any{"model": "MODEL", "query": "q", "documents": []any{"a", "b"}, "top_n": 1, "return_documents": true}
	req["__alias"] = "cf/MODEL"
	u, err := a.rerank(context.Background(), rec, req)
	if err != nil {
		return "rerank: " + err.Error()
	}
	if u.prompt != 0 || u.completion != 0 {
		return fmt.Sprintf("usage = %+v, want zero", u)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "\"object\":\"list\"") || !strings.Contains(body, "\"relevance_score\":0.9") {
		return "body is not the translated result: " + body
	}
	if !strings.Contains(body, "\"document\":{\"text\":\"b\"}") {
		return "return_documents was not echoed: " + body
	}
	if !strings.Contains(body, "\"model\":\"cf/MODEL\"") {
		return "the client's own model id was not echoed: " + body
	}
	_, err = a.rerank(context.Background(), httptest.NewRecorder(), map[string]any{"model": "@cf/../x", "query": "q", "documents": []any{"a"}})
	if _, ok := err.(*PKG.translateError); !ok {
		return fmt.Sprintf("bad model id returned %T, want a bare *translateError", err)
	}
	return "ok"
}`

// exerciseWorkersAIRerank runs the workers-ai rerank dialect under the interpreter against a fake run endpoint.
func exerciseWorkersAIRerank(i *interp.Interpreter, pkgName string) error {
	var gotPath string
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":{"response":[{"id":1,"score":0.9},{"id":0,"score":0.2}]},"success":true}`))
	}))
	defer srv.Close()

	for _, imp := range []string{"context", "fmt", "strings", "net/http/httptest"} {
		// An earlier probe can have imported the package into this interpreter already.
		if _, err := i.Eval(fmt.Sprintf("import %q", imp)); err != nil && !strings.Contains(err.Error(), "redeclared") {
			return fmt.Errorf("workers-ai rerank probe: import %s under yaegi: %w", imp, err)
		}
	}
	src := strings.ReplaceAll(strings.ReplaceAll(rrProbeSource, "PKG", pkgName), "MODEL", rrProbeModel)
	if _, err := i.Eval(src); err != nil {
		return fmt.Errorf("workers-ai rerank probe: declare the probe under yaegi: %w", err)
	}
	v, err := i.Eval(fmt.Sprintf("workersAIRerankProbe(%q)", srv.URL))
	if err != nil {
		return fmt.Errorf("workers-ai rerank probe: run under yaegi: %w", err)
	}
	if got := v.String(); got != rrProbeOK {
		return fmt.Errorf("workers-ai rerank probe: %s", got)
	}
	if want := "/run/" + rrProbeModel; gotPath != want {
		return fmt.Errorf("workers-ai rerank probe: upstream path = %q, want %q", gotPath, want)
	}
	for _, want := range []string{`"query":"q"`, `"contexts":[{"text":"a"},{"text":"b"}]`, `"top_k":1`} {
		if !strings.Contains(gotBody, want) {
			return fmt.Errorf("workers-ai rerank probe: upstream body %q lacks %s", gotBody, want)
		}
	}
	fmt.Println("yaegi-check: the workers-ai rerank dialect calls the run endpoint and rebuilds the OpenAI answer under the interpreter")
	return nil
}
