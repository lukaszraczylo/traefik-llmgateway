package traefikllmgateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func auditMembers(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString(`,"k` + strconv.Itoa(i) + `":0`)
	}
	return b.String()
}

func TestAuditMCPObjectMemberCap(t *testing.T) {
	envelope := func(extra int) string { // 3 members plus extra
		return `{"jsonrpc":"2.0","id":1,"method":"ping"` + auditMembers(extra) + `}`
	}
	params := func(extra int) string { // 1 member plus extra
		return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_x"` + auditMembers(extra) + `}}`
	}
	cases := []struct {
		name, body string
		refused    bool
	}{
		{"envelope at cap", envelope(61), false},
		{"envelope over cap", envelope(62), true},
		{"params at cap", params(63), false},
		{"params over cap", params(64), true},
		{"arguments are not capped", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_x","arguments":{"a":0` + auditMembers(500) + `}}}`, false},
		{"long s duplicate", `{"id":1,"method":"ping","x":{},"s":1,"ſ":2}`, true},
		{"kelvin duplicate", `{"id":1,"method":"ping","k":1,"K":2}`, true},
	}
	for _, tc := range cases {
		if _, err := parseRestrictedMessage([]byte(tc.body)); (err != nil) != tc.refused {
			t.Errorf("%s: err = %v, refused want %v", tc.name, err, tc.refused)
		}
	}
}

func auditGateway(t *testing.T, backendURL string) (*Gateway, http.Handler) {
	t.Helper()
	cfg := newToolConfig(backendURL, backendURL)
	cfg.Groups["default"].Limits = &LimitsConfig{RequestsPerDay: 1}
	cfg.MaxInFlightBodyRequests = 1
	h := newToolGateway(t, cfg)
	gw, ok := h.(*Gateway)
	if !ok {
		t.Fatal("handler is not a *Gateway")
	}
	return gw, h
}

func TestAuditMCPBodyNeedsAdmissionSlot(t *testing.T) {
	b := newToolBackend(t, "application/json", `{"jsonrpc":"2.0","id":1,"result":{}}`)
	for _, path := range []string{"/mcp/alpha", "/mcp"} {
		gw, h := auditGateway(t, b.srv.URL)
		gw.bodyAdmission <- struct{}{}
		rec := mcpDoRequest(h, http.MethodPost, path, "sk-alice", callBody("read_x"))
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
			t.Errorf("%s with no free slot: status %d, want 503 with Retry-After", path, rec.Code)
		}
		<-gw.bodyAdmission
		// The refusal must not have used the one request of the day.
		ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
		if rec = mcpDoRequest(h, http.MethodPost, path, "sk-alice", ping); rec.Code != http.StatusOK {
			t.Errorf("%s after release: status %d body %s", path, rec.Code, rec.Body)
		}
	}
	// Routes that stream the body take no slot.
	for _, path := range []string{"/mcp/beta", "/a2a/none"} {
		gw, h := auditGateway(t, b.srv.URL)
		gw.bodyAdmission <- struct{}{}
		if rec := mcpDoRequest(h, http.MethodPost, path, "sk-alice", callBody("read_x")); rec.Code == http.StatusServiceUnavailable {
			t.Errorf("%s took a body slot", path)
		}
	}
}

func TestAuditMCPBodySlotReleased(t *testing.T) {
	var (
		mu   sync.Mutex
		gw   *Gateway
		held []int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		held = append(held, len(gw.bodyAdmission))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`)
	}))
	t.Cleanup(srv.Close)
	cfg := newToolConfig(srv.URL, srv.URL)
	cfg.MaxInFlightBodyRequests = 1
	h := newToolGateway(t, cfg)
	var ok bool
	if gw, ok = h.(*Gateway); !ok {
		t.Fatal("handler is not a *Gateway")
	}
	huge := `{"id":1,"method":"ping","x":"` + strings.Repeat("a", maxRequestBytes) + `"}`
	cases := []struct {
		path, body string
		status     int
	}{
		{"/mcp/alpha", callBody("read_x"), http.StatusOK},
		{"/mcp/alpha", callBody("delete_x"), http.StatusOK},
		{"/mcp/alpha", "not json", http.StatusBadRequest},
		{"/mcp/alpha", huge, http.StatusRequestEntityTooLarge},
		{"/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"alpha_read_x","arguments":{}}}`, http.StatusOK},
		{"/mcp", "not json", http.StatusOK},
		{"/mcp", huge, http.StatusRequestEntityTooLarge},
	}
	for i, tc := range cases {
		rec := mcpDoRequest(h, http.MethodPost, tc.path, "sk-alice", tc.body)
		if rec.Code != tc.status {
			t.Errorf("case %d %s: status %d, want %d", i, tc.path, rec.Code, tc.status)
		}
		if n := len(gw.bodyAdmission); n != 0 {
			t.Fatalf("case %d %s: %d body slots still held", i, tc.path, n)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(held) == 0 {
		t.Fatal("no upstream call")
	}
	for _, n := range held {
		if n != 0 {
			t.Errorf("a body slot was held during an upstream call: %v", held)
			break
		}
	}
}

func TestAuditMCPBodyUsesUserSlot(t *testing.T) {
	b := newToolBackend(t, "application/json", `{"jsonrpc":"2.0","id":1,"result":{}}`)
	for _, path := range []string{"/mcp/alpha", "/mcp"} {
		gw, h := auditGateway(t, b.srv.URL)
		for gw.userSlots.acquire("alice") {
		}
		rec := mcpDoRequest(h, http.MethodPost, path, "sk-alice", callBody("read_x"))
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s with no free user slot: status %d, want 503", path, rec.Code)
		}
		if n := len(gw.bodyAdmission); n != 0 {
			t.Errorf("%s: %d body slots still held", path, n)
		}
	}
}

func TestAuditMCPToolsListByteCap(t *testing.T) {
	var (
		mu    sync.Mutex
		pages int
	)
	pad := strings.Repeat("a", 3<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		pages++
		n := strconv.Itoa(pages)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"t`+n+`","description":"`+pad+`"}],"nextCursor":"`+n+`"}}`)
	}))
	t.Cleanup(srv.Close)
	cfg := newFederationTestConfig(srv.URL, srv.URL, true)
	h := newToolGateway(t, cfg)
	rec := mcpDoRequest(h, http.MethodPost, "/mcp", "sk-alice", listBody)
	body := rec.Body.String()
	if !strings.Contains(body, `"alpha_t1"`) || !strings.Contains(body, `"alpha_t2"`) || strings.Contains(body, `"alpha_t3"`) {
		t.Errorf("status %d, want the tools of the first two pages only, got %d bytes", rec.Code, len(body))
	}
	mu.Lock()
	defer mu.Unlock()
	if pages != 3 {
		t.Errorf("pages fetched = %d, want 3", pages)
	}
}

// auditToolPages serves pages of tiny tools, always with a next cursor.
func auditToolPages(t *testing.T, perPage int) (string, *int32) {
	t.Helper()
	var b strings.Builder
	for i := 0; i < perPage; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"name":"t` + strconv.Itoa(i) + `"}`)
	}
	page := `{"jsonrpc":"2.0","id":1,"result":{"tools":[` + b.String() + `],"nextCursor":"n"}}`
	served := new(int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		atomic.AddInt32(served, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, page)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, served
}

func auditListedNames(t *testing.T, h http.Handler) []string {
	t.Helper()
	rec := mcpDoRequest(h, http.MethodPost, "/mcp", "sk-alice", listBody)
	var reply struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatalf("status %d: %v", rec.Code, err)
	}
	names := make([]string, 0, len(reply.Result.Tools))
	for _, tool := range reply.Result.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func TestAuditMCPToolsListCountCap(t *testing.T) {
	url, served := auditToolPages(t, 1500)
	names := auditListedNames(t, newToolGateway(t, newFederationTestConfig(url, url, true)))
	// Page two repeats page one's names, so dedupe leaves 1500 of the 2000 kept.
	if len(names) != 1500 {
		t.Errorf("tools = %d, want 1500", len(names))
	}
	if n := atomic.LoadInt32(served); n != 2 {
		t.Errorf("pages fetched = %d, want 2", n)
	}
}

func TestAuditMCPToolsListCallCapIsShared(t *testing.T) {
	big, _ := auditToolPages(t, 3000)
	small, _ := auditToolPages(t, 10)
	names := auditListedNames(t, newToolGateway(t, newFederationTestConfig(big, small, false)))
	var alpha, beta int
	for _, name := range names {
		if strings.HasPrefix(name, "alpha_") {
			alpha++
		} else {
			beta++
		}
	}
	// beta serves 10 names on 20 pages; its 200 entries all fit beside alpha's share.
	if beta != 10 || alpha != 1800 {
		t.Errorf("alpha = %d, beta = %d, want 1800 and 10", alpha, beta)
	}
}
