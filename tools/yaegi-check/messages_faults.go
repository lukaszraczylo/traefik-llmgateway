// This file probes the /v1/messages failure branches under Yaegi: a type assertion from error to
// *providerHTTPError (the tool image retry), double-%w stream errors and the replayed cached usage.
package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"

	"github.com/traefik/yaegi/interp"
)

const (
	mfKey  = "sk-mf-user" // #nosec G101 -- test fixture literal, not a real credential
	mfNote = "image omitted: the model did not accept it"
)

type mfUpstream struct {
	withImage, without atomic.Int64
}

// ServeHTTP refuses images for the vis-* models, with the status the model name carries.
func (u *mfUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	body := string(raw)
	if strings.Contains(r.URL.Path, "/messages") || strings.Contains(body, `"model":"cut"`) {
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(r.URL.Path, "/messages") {
			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-cut\",\"content\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":0}}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"half\"}}]}\n\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if strings.Contains(body, `"image_url"`) {
		u.withImage.Add(1)
		switch {
		case strings.Contains(body, `"model":"vis-400"`), strings.Contains(body, `"model":"vis-yes"`):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"this model does not support image input"}}`)
			return
		case strings.Contains(body, `"model":"vis-500"`):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"cannot decode image"}}`)
			return
		case strings.Contains(body, `"model":"vis-down"`):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"out of memory"}}`)
			return
		}
	} else if strings.Contains(body, mfNote) {
		u.without.Add(1)
	}
	_, _ = io.WriteString(w, `{"id":"c","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":4}}}`)
}

func mfMessages(handler http.Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("X-Api-Key", mfKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func mfImage(model string) string {
	return `{"model":"` + model + `","max_tokens":8,"messages":[{"role":"user","content":"look"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"shot","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}]}`
}

func exerciseMessagesFaults(i *interp.Interpreter, pkgName string) error {
	up := &mfUpstream{}
	srv := httptest.NewServer(up)
	defer srv.Close()
	cfg := `{"modelMeta":{"mf/vis-yes":{"vision":true}},"providers":{"mf":{"type":"openai","baseUrl":"` + srv.URL + `","apiKey":"sk-up","models":["vis-400","vis-yes","vis-500","vis-down","cut","plain"]},` +
		`"mfa":{"type":"anthropic","baseUrl":"` + srv.URL + `","apiKey":"sk-up","models":["claude-cut"]}},` +
		`"groups":{"g":{}},"users":{"inline":[{"name":"mf","group":"g","apiKey":"` + mfKey + `"}]}}`
	handler, err := newRouterV2Handler(i, pkgName, cfg)
	if err != nil {
		return err
	}

	for _, c := range []struct {
		model            string
		wantStatus       int
		withImage, strip int64
	}{
		{"mf/vis-400", http.StatusOK, 1, 1},
		// The refusal is remembered, so the second request goes stripped at once.
		{"mf/vis-400", http.StatusOK, 1, 2},
		{"mf/vis-500", http.StatusOK, 2, 3},
		// This refusal does not name a missing image input, so it is not remembered.
		{"mf/vis-500", http.StatusOK, 3, 4},
		// A 500 that is not about images stays a failure and is not sent again.
		{"mf/vis-down", http.StatusInternalServerError, 4, 4},
		// vision true gets the retry, but the refusal is never remembered.
		{"mf/vis-yes", http.StatusOK, 5, 5},
		{"mf/vis-yes", http.StatusOK, 6, 6},
	} {
		rec := mfMessages(handler, mfImage(c.model))
		if rec.Code != c.wantStatus || up.withImage.Load() != c.withImage || up.without.Load() != c.strip {
			return fmt.Errorf("tool image %s: status=%d with-image=%d stripped=%d body=%s, want %d %d %d", c.model, rec.Code, up.withImage.Load(), up.without.Load(), rec.Body.String(), c.wantStatus, c.withImage, c.strip)
		}
	}

	const ask = `"max_tokens":8,"stream":true,"messages":[{"role":"user","content":"u"}]}`
	for _, model := range []string{"mf/cut", "mfa/claude-cut"} {
		body := mfMessages(handler, `{"model":"`+model+`",`+ask).Body.String()
		if !strings.Contains(body, "event: error") || strings.Contains(body, "event: message_stop") {
			return fmt.Errorf("cut stream %s: body=%q, want an error event and no message_stop", model, body)
		}
	}

	// The upstream answers JSON to a stream request, so the gateway replays it as events.
	body := mfMessages(handler, `{"model":"mf/plain",`+ask).Body.String()
	if strings.Count(body, `"cache_read_input_tokens":4`) != 2 || strings.Count(body, `"input_tokens":6`) != 2 || !strings.Contains(body, "event: message_stop") {
		return fmt.Errorf("replayed usage: body=%q, want input_tokens 6 and cache_read_input_tokens 4 at the start and the end", body)
	}
	fmt.Println("yaegi-check: tool_result images were stripped after a refusal and remembered, cut streams ended in an error event and replayed usage kept the cached tokens under the interpreter")
	return nil
}
