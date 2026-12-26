// This file probes MCP session binding and the anonymous browser Origin refusal under Yaegi: the reply
// writer that signs session ids sits between interpreted code and net/http.
package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"

	"github.com/traefik/yaegi/interp"
)

const (
	osAlice = "sk-os-alice" // #nosec G101 -- test fixture literal, not a real credential
	osBob   = "sk-os-bob"   // #nosec G101 -- test fixture literal, not a real credential
)

var osSigned = regexp.MustCompile(`^os-sess\.[0-9a-f]{64}$`)

// osUpstream records the session id of each request that reaches the MCP server.
type osUpstream struct {
	headers []string
	queries []string
	mu      sync.Mutex
}

func (u *osUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	u.mu.Lock()
	u.headers = append(u.headers, r.Header.Get("Mcp-Session-Id"))
	u.queries = append(u.queries, r.URL.RawQuery)
	u.mu.Unlock()
	if strings.HasSuffix(r.URL.Path, "/sse") {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: endpoint\ndata: /messages?sessionId=os-sess\n\n")
		return
	}
	w.Header().Set("Mcp-Session-Id", "os-sess")
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
}

func (u *osUpstream) last() (header, query string, hits int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.headers) == 0 {
		return "", "", 0
	}
	return u.headers[len(u.headers)-1], u.queries[len(u.queries)-1], len(u.headers)
}

func osSend(handler http.Handler, method, path, key string, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for name, values := range header {
		req.Header[name] = values
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func exerciseOpenSession(i *interp.Interpreter, pkgName string) error {
	up := &osUpstream{}
	srv := httptest.NewServer(up)
	defer srv.Close()
	cfg := `{"providers":{` + rv2ProviderJSON("os", srv.URL) + `},"mcpServers":{"s":{"url":"` + srv.URL + `"}},` +
		`"groups":{"g":{}},"users":{"anonymousGroup":"g","inline":[{"name":"alice","group":"g","apiKey":"` + osAlice +
		`"},{"name":"bob","group":"g","apiKey":"` + osBob + `"}]}}`
	handler, err := newRouterV2Handler(i, pkgName, cfg)
	if err != nil {
		return err
	}
	if err = osHeaderSession(handler, up); err != nil {
		return err
	}
	if err = osSSESession(handler, up); err != nil {
		return err
	}
	if err = osAnonymousOrigin(handler); err != nil {
		return err
	}
	fmt.Println("yaegi-check: MCP session ids were signed and bound to their user, and an anonymous browser origin was refused, under the interpreter")
	return nil
}

func osHeaderSession(handler http.Handler, up *osUpstream) error {
	rec := osSend(handler, http.MethodPost, "/mcp/s/", osAlice, nil)
	signed := rec.Header().Get("Mcp-Session-Id")
	if rec.Code != http.StatusOK || !osSigned.MatchString(signed) {
		return fmt.Errorf("OPENSESSION-1: status=%d Mcp-Session-Id=%q body=%s, want os-sess.<64 hex>", rec.Code, signed, rec.Body.String())
	}
	header := http.Header{"Mcp-Session-Id": {signed}}
	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		_, _, before := up.last()
		rec = osSend(handler, method, "/mcp/s/", osAlice, header)
		if got, _, hits := up.last(); rec.Code != http.StatusOK || hits != before+1 || got != "os-sess" {
			return fmt.Errorf("OPENSESSION-2: owner %s: status=%d upstream id=%q hits=%d, want 200 and os-sess", method, rec.Code, got, hits-before)
		}
		_, _, before = up.last()
		rec = osSend(handler, method, "/mcp/s/", osBob, header)
		if _, _, hits := up.last(); rec.Code != http.StatusNotFound || hits != before {
			return fmt.Errorf("OPENSESSION-3: other user %s: status=%d upstream hits=%d, want 404 and none", method, rec.Code, hits-before)
		}
	}
	return nil
}

func osSSESession(handler http.Handler, up *osUpstream) error {
	rec := osSend(handler, http.MethodGet, "/mcp/s/sse", osAlice, nil)
	body := rec.Body.String()
	_, rest, found := strings.Cut(body, "data: /messages?sessionId=")
	signed, _, ended := strings.Cut(rest, "\n\n")
	if rec.Code != http.StatusOK || !found || !ended || !osSigned.MatchString(signed) {
		return fmt.Errorf("OPENSESSION-4: status=%d body=%q, want a signed endpoint event", rec.Code, body)
	}
	_, _, before := up.last()
	rec = osSend(handler, http.MethodPost, "/mcp/s/messages?sessionId="+signed, osAlice, nil)
	if _, query, hits := up.last(); rec.Code != http.StatusOK || hits != before+1 || query != "sessionId=os-sess" {
		return fmt.Errorf("OPENSESSION-5: signed endpoint POST: status=%d upstream query=%q, want 200 and sessionId=os-sess", rec.Code, query)
	}
	_, _, before = up.last()
	rec = osSend(handler, http.MethodPost, "/mcp/s/messages?sessionId="+signed, osBob, nil)
	if _, _, hits := up.last(); rec.Code != http.StatusNotFound || hits != before {
		return fmt.Errorf("OPENSESSION-6: other user endpoint POST: status=%d upstream hits=%d, want 404 and none", rec.Code, hits-before)
	}
	return nil
}

func osAnonymousOrigin(handler http.Handler) error {
	evil := http.Header{"Origin": {"https://evil.example"}}
	for _, path := range []string{"/v1/models", "/os/v1/models"} {
		if rec := osSend(handler, http.MethodGet, path, "", evil); rec.Code != http.StatusForbidden {
			return fmt.Errorf("OPENSESSION-7: anonymous GET %s with Origin: status=%d body=%s, want 403", path, rec.Code, rec.Body.String())
		}
		if rec := osSend(handler, http.MethodGet, path, "", nil); rec.Code != http.StatusOK {
			return fmt.Errorf("OPENSESSION-8: anonymous GET %s with no Origin: status=%d body=%s, want 200", path, rec.Code, rec.Body.String())
		}
	}
	return nil
}
