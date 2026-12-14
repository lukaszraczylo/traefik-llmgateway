// This file checks the workers-ai embeddings dialect under Yaegi: the run path, the envelope unwrap, and the bare
// translateError that handleAdapterError finds only by a direct type assertion.
package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/traefik/yaegi/interp"
)

const waProbeOK = "ok"

const waProbeModel = "@cf/google/embeddinggemma-2"

const waProbeSource = `
func workersAIEmbeddingsProbe(base string) string {
	a := PKG.newOpenAIAdapter("cf", base, "k")
	a.embeddingsDialect = "workers-ai"
	rec := httptest.NewRecorder()
	u, err := a.embeddings(context.Background(), rec, map[string]any{"model": "MODEL", "input": "hi"})
	if err != nil {
		return "embeddings: " + err.Error()
	}
	if u.prompt != 6 {
		return fmt.Sprintf("usage prompt = %d, want 6", u.prompt)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "\"embedding\"") || strings.Contains(body, "\"success\"") {
		return "body is not the unwrapped result: " + body
	}
	_, err = a.embeddings(context.Background(), httptest.NewRecorder(), map[string]any{"model": "@cf/../x", "input": "hi"})
	if _, ok := err.(*PKG.translateError); !ok {
		return fmt.Sprintf("bad model id returned %T, want a bare *translateError", err)
	}
	return "ok"
}`

// exerciseWorkersAIEmbeddings runs the workers-ai embeddings dialect under the interpreter against a fake run endpoint.
func exerciseWorkersAIEmbeddings(i *interp.Interpreter, pkgName string) error {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":{"object":"list","data":[{"index":0,"object":"embedding","embedding":[0.1]}],"usage":{"prompt_tokens":6}},"success":true}`))
	}))
	defer srv.Close()

	for _, imp := range []string{"context", "fmt", "strings", "net/http/httptest"} {
		// An earlier probe can have imported the package into this interpreter already.
		if _, err := i.Eval(fmt.Sprintf("import %q", imp)); err != nil && !strings.Contains(err.Error(), "redeclared") {
			return fmt.Errorf("workers-ai probe: import %s under yaegi: %w", imp, err)
		}
	}
	src := strings.ReplaceAll(strings.ReplaceAll(waProbeSource, "PKG", pkgName), "MODEL", waProbeModel)
	if _, err := i.Eval(src); err != nil {
		return fmt.Errorf("workers-ai probe: declare the probe under yaegi: %w", err)
	}
	v, err := i.Eval(fmt.Sprintf("workersAIEmbeddingsProbe(%q)", srv.URL))
	if err != nil {
		return fmt.Errorf("workers-ai probe: run under yaegi: %w", err)
	}
	if got := v.String(); got != waProbeOK {
		return fmt.Errorf("workers-ai probe: %s", got)
	}
	if want := "/run/" + waProbeModel; gotPath != want {
		return fmt.Errorf("workers-ai probe: upstream path = %q, want %q", gotPath, want)
	}
	fmt.Println("yaegi-check: the workers-ai embeddings dialect calls the run endpoint and unwraps the result under the interpreter")
	return nil
}
