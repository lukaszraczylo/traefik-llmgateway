package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"

	"github.com/traefik/yaegi/interp"
)

// exerciseAPIKeys builds a second gateway to prove that apiKeys lists decode and
// work interpreted, in the config and in the users file. The testData reader
// cannot express a list of objects inside a list item, so the config is JSON.
func exerciseAPIKeys(i *interp.Interpreter, pkgName string) error {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.String()+r.Header.Get("X-Goog-Api-Key"), "yk-") {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer upstream.Close()

	users, err := os.CreateTemp("", "llmgw-users-*.json")
	if err != nil {
		return fmt.Errorf("create users file: %w", err)
	}
	defer os.Remove(users.Name()) //nolint:errcheck // best-effort cleanup of a temp file
	_, err = users.WriteString(`{"users":[{"name":"file","group":"all","apiKeys":[{"key":"yk-file"},{"key":"yk-file-old","expiresAt":"2000-01-01T00:00:00Z"}]}]}`)
	if closeErr := users.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("write users file: %w", err)
	}

	cfgVal, err := i.Eval(pkgName + ".CreateConfig()")
	if err != nil {
		return fmt.Errorf("CreateConfig: %w", err)
	}
	config := `{"providers":{"gem":{"type":"gemini","baseUrl":"` + upstream.URL + `","apiKey":"provider","models":["m"]},` +
		`"run":{"type":"openai","baseUrl":"` + upstream.URL + `/ai/run","apiKey":"provider","models":["m"]}},` +
		`"groups":{"all":{},"one":{"models":["allowed"]}},` +
		`"users":{"file":` + quote(users.Name()) + `,"inline":[` +
		`{"name":"list","group":"all","apiKeys":[{"key":"yk-list"},{"key":"yk-old","expiresAt":"2000-01-01T00:00:00Z"}]},` +
		`{"name":"one","group":"one","apiKey":"yk-one"}]}}`
	if err = json.Unmarshal([]byte(config), cfgVal.Interface()); err != nil {
		return fmt.Errorf("decode apiKeys config: %w", err)
	}
	newVal, err := i.Eval(pkgName + ".New")
	if err != nil {
		return fmt.Errorf("resolve New: %w", err)
	}
	results := newVal.Call([]reflect.Value{
		reflect.ValueOf(context.Background()),
		reflect.ValueOf(http.NotFoundHandler()),
		cfgVal,
		reflect.ValueOf("llmgw-keys"),
	})
	if errVal := results[1]; !errVal.IsNil() {
		return fmt.Errorf("the gateway with apiKeys did not start: %v", errVal.Interface())
	}
	handler, ok := results[0].Interface().(http.Handler)
	if !ok {
		return errors.New("the gateway with apiKeys is not an http.Handler")
	}

	const gemini = "/gem/v1beta/models/m:generateContent"
	for _, probe := range []struct {
		path, header, value string
		want                int
	}{
		{"/v1/models", "Authorization", "Bearer yk-list", http.StatusOK},
		{"/v1/models", "Authorization", "Bearer yk-old", http.StatusUnauthorized},
		{"/v1/models", "Authorization", "Bearer yk-file", http.StatusOK},
		{"/v1/models", "Authorization", "Bearer yk-file-old", http.StatusUnauthorized},
		{gemini, "X-Goog-Api-Key", "yk-list", http.StatusOK},
		{gemini + "?alt=sse&key=yk-list", "", "", http.StatusOK},
		{gemini + "?key=yk-old", "", "", http.StatusUnauthorized},
		{"/run/allowed", "Authorization", "Bearer yk-one", http.StatusOK},
		{"/run/secret", "Authorization", "Bearer yk-one", http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodPost, probe.path, strings.NewReader(`{"model":"allowed"}`))
		if probe.path == "/v1/models" {
			req = httptest.NewRequest(http.MethodGet, probe.path, nil)
		}
		if probe.header != "" {
			req.Header.Set(probe.header, probe.value)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != probe.want {
			return fmt.Errorf("apiKeys probe %s %s: status = %d, want %d, body=%s", probe.path, probe.value, rec.Code, probe.want, rec.Body.String())
		}
	}
	fmt.Println("yaegi-check: apiKeys, expiry, Gemini key places and the marker base path work interpreted")
	return nil
}

func quote(s string) string {
	b, _ := json.Marshal(s) // a string always marshals
	return string(b)
}
