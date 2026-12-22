// This file probes restricted MCP routes and configured target headers under Yaegi: the reply writer that
// filters and redacts sits between interpreted code and net/http, so only an interpreted run can prove it.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/traefik/yaegi/interp"
)

const (
	mrSecret  = "ys-mcp-header-secret" // #nosec G101 -- test fixture literal, not a real credential
	mrLimited = "sk-mr-limited"        // #nosec G101 -- test fixture literal, not a real credential
	mrOpen    = "sk-mr-open"           // #nosec G101 -- test fixture literal, not a real credential
	// mrPause splits an upstream reply into two reads.
	mrPause    = 20 * time.Millisecond
	mrRedacted = `"text":"***"`
)

type mrUpstream struct {
	calls []string
	// badAuth counts requests that arrived without the configured header.
	badAuth int
	mu      sync.Mutex
}

func (u *mrUpstream) seen(method string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, c := range u.calls {
		if c == method {
			n++
		}
	}
	return n
}

func (u *mrUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var msg struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
		ID json.RawMessage `json:"id"`
	}
	_ = json.Unmarshal(raw, &msg)
	method := msg.Method
	if r.Method == http.MethodDelete {
		method = "DELETE"
	}
	if method == "tools/call" {
		method += " " + msg.Params.Name
	}
	u.mu.Lock()
	u.calls = append(u.calls, method)
	if r.Header.Get("Authorization") != "Bearer "+mrSecret {
		u.badAuth++
	}
	u.mu.Unlock()

	w.Header().Set("X-Echo", "Bearer "+mrSecret)
	w.Header().Set("Mcp-Session-Id", "mr-session")
	id := string(msg.ID)
	var reply string
	switch {
	case msg.Method == "tools/list":
		reply = `{"jsonrpc":"2.0","id":` + id + `,"result":{"tools":[{"name":"read_a","description":"key ` + mrSecret + `"},{"name":"write_b"}]}}`
	case msg.Method == "initialize":
		reply = `{"jsonrpc":"2.0","id":` + id + `,"result":{"protocolVersion":"2025-03-26","capabilities":{}}}`
	case msg.ID == nil:
		w.WriteHeader(http.StatusAccepted)
		return
	default:
		reply = `{"jsonrpc":"2.0","id":` + id + `,"result":{"content":[{"type":"text","text":"` + mrSecret + `"}]}}`
	}
	// read_s demands a session, which drives the handshake, the retry and the deferred close.
	if method == "tools/call read_s" && r.Header.Get("Mcp-Session-Id") == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	switch r.URL.Path {
	case "/events":
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{\"data\":\""+mrSecret+"\"}}\r\n\r\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(mrPause)
		_, _ = io.WriteString(w, ": keep "+mrSecret+"\n\nevent: message\ndata: "+reply+"\n\n")
	case "/split":
		// The secret straddles two writes, so only the held tail can catch it.
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: a "+mrSecret[:7])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(mrPause)
		_, _ = io.WriteString(w, mrSecret[7:]+" z\n\n")
	default:
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	}
}

func mrConfig(url string) string {
	server := func(path string) string {
		return `{"url":"` + url + path + `","headers":{"Authorization":"Bearer ` + mrSecret + `"}}`
	}
	return `{"providers":{` + rv2ProviderJSON("mr", url) + `},` +
		`"mcpServers":{"js":` + server("/json") + `,"ev":` + server("/events") + `,"split":` + server("/split") + `},` +
		`"groups":{"lim":{"mcpServers":["js","ev"],"mcpTools":{"js":["read_*"],"ev":["read_*"]}},"open":{"mcpServers":["split"]}},` +
		`"users":{"inline":[{"name":"lim","group":"lim","apiKey":"` + mrLimited + `"},{"name":"open","group":"open","apiKey":"` + mrOpen + `"}]}}`
}

func mrPost(handler http.Handler, path, key, accept, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// mrClean reports an error when a reply carries the header value.
func mrClean(label, body string, h http.Header) error {
	if strings.Contains(body, mrSecret) || strings.Contains(fmt.Sprint(h), mrSecret) {
		return fmt.Errorf("%s: the reply holds the configured header value: headers=%v body=%s", label, h, body)
	}
	return nil
}

// exerciseMCPRestricted captures the gateway's stderr, so that it can prove that no log line holds the header value.
func exerciseMCPRestricted(i *interp.Interpreter, pkgName string) error {
	logs, err := os.CreateTemp("", "llmgw-mr-*.log")
	if err != nil {
		return fmt.Errorf("mcp restricted probe: %w", err)
	}
	defer os.Remove(logs.Name()) //nolint:errcheck // best-effort cleanup of a temp file

	// The interpreter holds its own os.Stderr, so the swap must happen inside it.
	if _, err = i.Eval(`import mros "os"`); err != nil {
		return fmt.Errorf("mcp restricted probe: import os under yaegi: %w", err)
	}
	stderr, err := i.Eval("mros.Stderr")
	if err != nil || !stderr.CanSet() {
		return fmt.Errorf("mcp restricted probe: cannot redirect the interpreted os.Stderr: %v", err)
	}
	previous := reflect.ValueOf(stderr.Interface())
	stderr.Set(reflect.ValueOf(logs))
	err = mrRun(i, pkgName)
	stderr.Set(previous)

	written, readErr := os.ReadFile(logs.Name())
	_, _ = os.Stderr.Write(written)
	_ = logs.Close()
	switch {
	case err != nil:
		return err
	case readErr != nil:
		return fmt.Errorf("mcp restricted probe: read logs: %w", readErr)
	case !bytes.Contains(written, []byte("auth ok")):
		return fmt.Errorf("mcp restricted probe: captured no gateway log, so the log check proves nothing")
	case bytes.Contains(written, []byte(mrSecret)):
		return fmt.Errorf("mcp restricted probe: a log line holds the configured header value")
	}
	fmt.Println("yaegi-check: restricted MCP direct (JSON, multi-event SSE) and federated routes filtered tools, refused a tool call, sent the configured header and kept its value out of replies and logs under the interpreter")
	return nil
}

func mrRun(i *interp.Interpreter, pkgName string) error {
	up := &mrUpstream{}
	srv := httptest.NewServer(up)
	defer srv.Close()
	handler, err := newRouterV2Handler(i, pkgName, mrConfig(srv.URL))
	if err != nil {
		return err
	}

	const list = `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`
	rec := mrPost(handler, "/mcp/js/", mrLimited, "", list)
	if b := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(b, `"read_a"`) || strings.Contains(b, "write_b") {
		return fmt.Errorf("direct JSON tools/list: status=%d body=%s, want read_a only", rec.Code, b)
	}
	if err := mrClean("direct JSON tools/list", rec.Body.String(), rec.Header()); err != nil {
		return err
	}
	rec = mrPost(handler, "/mcp/js/", mrLimited, "", `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"write_b"}}`)
	if !strings.Contains(rec.Body.String(), "unknown tool: write_b") || up.seen("tools/call write_b") != 0 {
		return fmt.Errorf("direct refused tools/call: status=%d body=%s upstream calls=%d, want a refusal and none", rec.Code, rec.Body.String(), up.seen("tools/call write_b"))
	}
	rec = mrPost(handler, "/mcp/js/", mrLimited, "", `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"read_a"}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), mrRedacted) || up.seen("tools/call read_a") != 1 {
		return fmt.Errorf("direct allowed tools/call: status=%d body=%s, want the redacted reply", rec.Code, rec.Body.String())
	}
	if err := mrClean("direct tools/call", rec.Body.String(), rec.Header()); err != nil {
		return err
	}

	if err := mrStream(handler, list); err != nil {
		return err
	}

	rec = mrPost(handler, "/mcp/split/", mrOpen, "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if b := rec.Body.String(); !strings.HasPrefix(b, "data: a ") || !strings.HasSuffix(b, " z\n\n") {
		return fmt.Errorf("direct unrestricted split secret: status=%d body=%q, want the whole event", rec.Code, b)
	}
	if err := mrClean("direct unrestricted split secret", rec.Body.String(), rec.Header()); err != nil {
		return err
	}

	rec = mrPost(handler, "/mcp", mrLimited, "", list)
	if b := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(b, "js_read_a") || !strings.Contains(b, "ev_read_a") || strings.Contains(b, "write_b") {
		return fmt.Errorf("federated tools/list: status=%d body=%s, want js_read_a and ev_read_a only", rec.Code, b)
	}
	if err := mrClean("federated tools/list", rec.Body.String(), rec.Header()); err != nil {
		return err
	}
	rec = mrPost(handler, "/mcp", mrLimited, "", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"js_write_b"}}`)
	if !strings.Contains(rec.Body.String(), "unknown tool: js_write_b") || up.seen("tools/call write_b") != 0 {
		return fmt.Errorf("federated refused tools/call: status=%d body=%s, want a refusal and no upstream call", rec.Code, rec.Body.String())
	}
	rec = mrPost(handler, "/mcp", mrLimited, "", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"js_read_s"}}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), mrRedacted) || up.seen("tools/call read_s") != 2 {
		return fmt.Errorf("federated allowed tools/call: status=%d body=%s, want the redacted reply", rec.Code, rec.Body.String())
	}
	if err := mrClean("federated tools/call", rec.Body.String(), rec.Header()); err != nil {
		return err
	}
	if up.seen("notifications/initialized") != 1 || up.seen("DELETE") != 1 {
		return fmt.Errorf("federated tools/call: upstream saw %v, want one initialized notification and one session close", up.calls)
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	if up.badAuth != 0 {
		return fmt.Errorf("mcp upstream: %d of %d requests lacked the configured header (%v)", up.badAuth, len(up.calls), up.calls)
	}
	return nil
}

// mrStream checks a reply of three events. Timing is not checked: Yaegi drops http.Flusher (see newSSEWriter).
func mrStream(handler http.Handler, list string) error {
	rec := mrPost(handler, "/mcp/ev/", mrLimited, "text/event-stream", list)
	body := rec.Body.String()
	events := strings.Split(strings.TrimSuffix(body, "\n\n"), "\n\n")
	if rec.Code != http.StatusOK || len(events) != 3 || !strings.Contains(events[0], "notifications/message") || events[1] != ":" ||
		!strings.HasPrefix(events[2], "event: message\ndata: ") || !strings.Contains(events[2], "read_a") || strings.Contains(body, "write_b") {
		return fmt.Errorf("direct SSE tools/list: status=%d body=%q, want a notification, a bare comment and a message with read_a only", rec.Code, body)
	}
	return mrClean("direct SSE tools/list", body, rec.Header())
}
