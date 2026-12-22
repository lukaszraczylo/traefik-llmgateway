// This file probes, under Yaegi, which model a restricted group is authorised for on a passthrough route:
// the one in the path when the path names it, whatever the body says.
package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"

	"github.com/traefik/yaegi/interp"
)

const pmKey = "sk-pm-user" // #nosec G101 -- test fixture literal, not a real credential

func exercisePathModel(i *interp.Interpreter, pkgName string) error {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer up.Close()
	cfg := `{"providers":{"pmo":{"type":"openai","baseUrl":"` + up.URL + `","apiKey":"sk-up","models":["allowed"]},` +
		`"pmg":{"type":"gemini","baseUrl":"` + up.URL + `","apiKey":"sk-up","models":["allowed"]}},` +
		`"groups":{"one":{"models":["allowed"]}},"users":{"inline":[{"name":"pm","group":"one","apiKey":"` + pmKey + `"}]}}`
	handler, err := newRouterV2Handler(i, pkgName, cfg)
	if err != nil {
		return err
	}

	var served int64
	for _, c := range []struct {
		path string
		want int
	}{
		{"/pmo/openai/deployments/allowed/chat/completions", http.StatusOK},
		{"/pmo/openai/deployments/secret/chat/completions", http.StatusForbidden},
		{"/pmo/openai/deployments/allowed/engines/allowed/completions", http.StatusForbidden},
		{"/pmo/openai//deployments/allowed/chat/completions", http.StatusForbidden},
		{"/pmg/v1beta/models/allowed:generateContent", http.StatusOK},
		{"/pmg/v1beta/models/secret:generateContent", http.StatusForbidden},
		{"/pmg/v1beta/tunedModels/allowed:generateContent", http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(`{"model":"allowed"}`))
		req.Header.Set("Authorization", "Bearer "+pmKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if c.want == http.StatusOK {
			served++
		}
		if rec.Code != c.want || hits.Load() != served {
			return fmt.Errorf("path model %s: status=%d upstream calls=%d body=%s, want %d and %d", c.path, rec.Code, hits.Load(), rec.Body.String(), c.want, served)
		}
	}
	fmt.Println("yaegi-check: a passthrough route authorised the model the path names under the interpreter")
	return nil
}
