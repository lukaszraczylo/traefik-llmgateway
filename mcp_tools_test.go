package traefikllmgateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// toolBackend is an MCP server that records what reaches it.
type toolBackend struct {
	srv         *httptest.Server
	contentType string
	listReply   string
	bodies      []string
	mu          sync.Mutex
}

func newToolBackend(t *testing.T, contentType, listReply string) *toolBackend {
	t.Helper()
	b := &toolBackend{contentType: contentType, listReply: listReply}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		b.mu.Lock()
		b.bodies = append(b.bodies, string(body))
		b.mu.Unlock()
		if strings.Contains(string(body), `"tools/list"`) {
			w.Header().Set("Content-Type", b.contentType)
			_, _ = io.WriteString(w, b.listReply)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`)
	}))
	t.Cleanup(b.srv.Close)
	return b
}

func (b *toolBackend) seen() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.bodies...)
}

const toolListJSON = `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"read_file","Name":"delete_file"},{"name":"delete_file"},{"Name":"read_secret"},{"name":"READ_x"}],"Tools":[{"name":"delete_file"}],"nextCursor":"p2"}}`

// newToolConfig restricts alpha to read_* for alice.
func newToolConfig(alphaURL, betaURL string) *Config {
	cfg := newFederationTestConfig(alphaURL, betaURL, false)
	cfg.Groups["default"].MCPTools = map[string][]string{"alpha": {"read_*"}}
	return cfg
}

func newToolGateway(t *testing.T, cfg *Config) http.Handler {
	t.Helper()
	h, err := New(context.Background(), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return h
}

func mcpDoRequest(h http.Handler, method, path, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func callBody(tool string) string {
	return `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"` + tool + `","arguments":{}}}`
}

const listBody = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

func TestRestrictedDirectRoute_RefusesBypasses(t *testing.T) {
	cases := map[string]string{
		"other tool":           callBody("delete_file"),
		"other case":           callBody("Read_file"),
		"escaped tool":         callBody(`\u0064elete_file`),
		"fullwidth unicode":    callBody(`ｒead_file`),
		"slash in name":        callBody("read_a/b"),
		"empty name":           callBody(""),
		"no params":            `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`,
		"null name":            `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":null}}`,
		"batch":                "[" + callBody("read_file") + "," + callBody("delete_file") + "]",
		"duplicate name":       `{"id":1,"method":"tools/call","params":{"name":"delete_file","name":"read_file"}}`,
		"escaped duplicate":    `{"id":1,"method":"tools/call","params":{"name":"delete_file","nam\u0065":"read_file"}}`,
		"name case variant":    `{"id":1,"method":"tools/call","params":{"Name":"read_file"}}`,
		"params case variant":  `{"id":1,"method":"tools/call","Params":{"name":"delete_file"}}`,
		"params unicode fold":  `{"id":1,"method":"tools/call","param` + "ſ" + `":{"name":"delete_file"}}`,
		"method case variant":  `{"id":1,"Method":"tools/call","params":{"name":"delete_file"}}`,
		"duplicate method":     `{"id":1,"method":"tools/call","method":"ping","params":{"name":"delete_file"}}`,
		"method other case":    `{"id":1,"method":"Tools/Call","params":{"name":"delete_file"}}`,
		"method with space":    `{"id":1,"method":"tools/call ","params":{"name":"delete_file"}}`,
		"unknown method":       `{"id":1,"method":"tools/run","params":{"name":"delete_file"}}`,
		"trailing second body": callBody("read_file") + callBody("delete_file"),
		"byte order mark":      "\ufeff" + callBody("read_file"),
		"not an object":        `"tools/call"`,
		"empty body":           "",
	}
	backend := newToolBackend(t, "application/json", toolListJSON)
	h := newToolGateway(t, newToolConfig(backend.srv.URL, "http://beta.invalid"))
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			before := len(backend.seen())
			rec := mcpDoRequest(h, http.MethodPost, "/mcp/alpha", "sk-alice", body)
			if got := backend.seen(); len(got) != before {
				t.Fatalf("reached the server: %q (status %d)", got[len(got)-1], rec.Code)
			}
			if !strings.Contains(rec.Body.String(), `"error"`) {
				t.Errorf("want an error, got %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestRestrictedDirectRoute_ForwardsWhatItChecked(t *testing.T) {
	backend := newToolBackend(t, "application/json", toolListJSON)
	h := newToolGateway(t, newToolConfig(backend.srv.URL, "http://beta.invalid"))
	rec := mcpDoRequest(h, http.MethodPost, "/mcp/alpha", "sk-alice", callBody(`\u0072ead_file`))
	if rec.Code != http.StatusOK || rec.Body.String() != `{"id":1,"jsonrpc":"2.0","result":{"content":[]}}` {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body.String())
	}
	want := `{"id":1,"jsonrpc":"2.0","method":"tools/call","params":{"arguments":{},"name":"read_file"}}`
	if got := backend.seen(); len(got) != 1 || got[0] != want {
		t.Errorf("forwarded %q, want %q", got, want)
	}
}

func TestRestrictedDirectRoute_RefusesOtherShapes(t *testing.T) {
	backend := newToolBackend(t, "application/json", toolListJSON)
	cfg := newToolConfig(backend.srv.URL, backend.srv.URL)
	h := newToolGateway(t, cfg)
	cases := []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/mcp/alpha", http.StatusMethodNotAllowed},
		{http.MethodDelete, "/mcp/alpha", http.StatusMethodNotAllowed},
		{http.MethodPut, "/mcp/alpha", http.StatusMethodNotAllowed},
		{http.MethodPost, "/mcp/alpha/message", http.StatusForbidden},
		{http.MethodPost, "/mcp/alpha?tool=delete_file", http.StatusForbidden},
	}
	for _, c := range cases {
		rec := mcpDoRequest(h, c.method, c.path, "sk-alice", callBody("read_file"))
		if rec.Code != c.want {
			t.Errorf("%s %s = %d, want %d", c.method, c.path, rec.Code, c.want)
		}
	}
	if got := backend.seen(); len(got) != 0 {
		t.Errorf("reached the server: %q", got)
	}
	if rec := mcpDoRequest(h, http.MethodGet, "/mcp/beta", "sk-alice", ""); rec.Code != http.StatusOK {
		t.Errorf("GET on the unrestricted server = %d", rec.Code)
	}
}

func TestRestrictedDirectRoute_FiltersToolLists(t *testing.T) {
	event := func(data string) string { return "event: message\ndata: " + data + "\n\n" }
	cases := map[string]struct{ contentType, reply string }{
		"json": {"application/json; charset=utf-8", toolListJSON},
		"sse":  {"text/event-stream", event(toolListJSON)},
		"sse several events": {"text/event-stream", ": delete_file\n\n" +
			event(`{"jsonrpc":"2.0","method":"notifications/progress","params":{}}`) + event(toolListJSON) + event(toolListJSON)},
		"sse crlf, split data, no final blank": {"text/event-stream",
			"data: {\"id\":1,\"result\":\r\ndata: {\"tools\":[{\"name\":\"delete_file\"},{\"name\":\"read_file\"}],\"nextCursor\":\"p2\"}}\r\n"},
		"sse bare cr":          {"text/event-stream", "data: " + toolListJSON + "\r\r"},
		"sse unreadable event": {"text/event-stream", "data: delete_file\n\n" + event(toolListJSON)},
		"result case variant":  {"application/json", `{"id":1,"Result":{"tools":[{"name":"delete_file"}]},"result":{"tools":[{"name":"read_file"}],"nextCursor":"p2"}}`},
		"duplicate result":     {"application/json", `{"id":1,"result":{"tools":[{"name":"delete_file"}]},"result":{"tools":[{"name":"read_file"}],"nextCursor":"p2"}}`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			backend := newToolBackend(t, c.contentType, c.reply)
			h := newToolGateway(t, newToolConfig(backend.srv.URL, "http://beta.invalid"))
			rec := mcpDoRequest(h, http.MethodPost, "/mcp/alpha", "sk-alice", listBody)
			got := rec.Body.String()
			if rec.Code != http.StatusOK || !strings.Contains(got, `"read_file"`) || !strings.Contains(got, `"p2"`) {
				t.Fatalf("reply = %d %q", rec.Code, got)
			}
			for _, leak := range []string{"delete_file", "read_secret", "READ_x"} {
				if strings.Contains(got, leak) {
					t.Errorf("reply holds %q: %q", leak, got)
				}
			}
		})
	}
}

func TestRestrictedDirectRoute_RefusesUncheckableReply(t *testing.T) {
	cases := map[string]struct{ contentType, reply string }{
		"other type":    {"text/plain", toolListJSON},
		"batch":         {"application/json", "[" + toolListJSON + "]"},
		"truncated":     {"application/json", toolListJSON[:len(toolListJSON)-2]},
		"tools object":  {"application/json", `{"id":1,"result":{"tools":{"name":"delete_file"}}}`},
		"result string": {"application/json", `{"id":1,"result":"delete_file"}`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			backend := newToolBackend(t, c.contentType, c.reply)
			h := newToolGateway(t, newToolConfig(backend.srv.URL, "http://beta.invalid"))
			rec := mcpDoRequest(h, http.MethodPost, "/mcp/alpha", "sk-alice", listBody)
			if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "delete_file") {
				t.Errorf("reply = %d %q", rec.Code, rec.Body.String())
			}
		})
	}
}

// One group grants the server, the other the tool: neither grants both.
func TestMCPTools_NoUnionAcrossGroups(t *testing.T) {
	backend := newToolBackend(t, "application/json", `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"one"},{"name":"two"}]}}`)
	cfg := newFederationTestConfig(backend.srv.URL, backend.srv.URL, false)
	cfg.Groups = map[string]*GroupConfig{
		"a":      {MCPServers: []string{"alpha"}, MCPTools: map[string][]string{"alpha": {"one"}, "beta": {"two"}}},
		"b":      {MCPServers: []string{"beta"}, MCPTools: map[string][]string{"beta": {"one"}, "alpha": {"two"}}},
		"open":   {MCPServers: []string{"beta"}},
		"nobody": {MCPServers: []string{"none"}},
	}
	cfg.Users = &UsersConfig{AnonymousGroup: "a", Inline: []*UserConfig{
		{Name: "both", Groups: []string{"a", "b"}, APIKey: "sk-both"},
		{Name: "mixed", Groups: []string{"a", "open"}, APIKey: "sk-mixed"},
		{Name: "grant", Group: "a", Providers: []string{"openai"}, APIKey: "sk-grant"},
		{Name: "nobody", Group: "nobody", Providers: []string{"openai"}, APIKey: "sk-nobody"},
	}}
	h := newToolGateway(t, cfg)
	cases := []struct {
		key, server, tool string
		allowed           bool
	}{
		{"sk-both", "alpha", "one", true},
		{"sk-both", "alpha", "two", false},
		{"sk-both", "beta", "one", true},
		{"sk-both", "beta", "two", false},
		{"sk-mixed", "alpha", "one", true},
		{"sk-mixed", "alpha", "two", false},
		{"sk-mixed", "beta", "two", true},
		{"sk-grant", "alpha", "one", true},
		{"sk-grant", "alpha", "two", false},
		{"sk-grant", "beta", "two", false},
		{"", "alpha", "one", true},
		{"", "alpha", "two", false},
		{"", "beta", "two", false},
		{"sk-nobody", "alpha", "one", false},
	}
	for _, c := range cases {
		for _, route := range []struct{ path, tool string }{
			{"/mcp/" + c.server, c.tool},
			{federatedMCPPath, c.server + "_" + c.tool},
		} {
			before := len(backend.seen())
			rec := mcpDoRequest(h, http.MethodPost, route.path, c.key, callBody(route.tool))
			if reached := len(backend.seen()) > before; reached != c.allowed {
				t.Errorf("%q call %s on %s: reached = %v, want %v (%d %s)", c.key, route.tool, route.path, reached, c.allowed, rec.Code, rec.Body.String())
			}
			// tools/list agrees with tools/call.
			list := mcpDoRequest(h, http.MethodPost, route.path, c.key, listBody).Body.String()
			if listed := strings.Contains(list, `"`+route.tool+`"`); listed != c.allowed {
				t.Errorf("%q list on %s: %s listed = %v, want %v: %s", c.key, route.path, route.tool, listed, c.allowed, list)
			}
		}
	}
}

// "a" + tool "b_x" and "a_b" + tool "x" share one federated name, so the
// filter must use the pair that tools/call resolves to.
func TestMCPTools_FederatedPrefixCollision(t *testing.T) {
	a := newToolBackend(t, "application/json", `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"b_x"}]}}`)
	ab := newToolBackend(t, "application/json", `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"x"}]}}`)
	cfg := newFederationTestConfig("http://alpha.invalid", "http://beta.invalid", false)
	cfg.MCPServers = map[string]*TargetConfig{"a": {URL: a.srv.URL}, "a_b": {URL: ab.srv.URL}}
	cfg.Groups["default"].MCPTools = map[string][]string{"a": {"b_x"}, "a_b": {"other"}}
	h := newToolGateway(t, cfg)

	list := mcpDoRequest(h, http.MethodPost, federatedMCPPath, "sk-alice", listBody).Body.String()
	if strings.Contains(list, "a_b_x") {
		t.Errorf("list = %s", list)
	}
	before := len(ab.seen()) + len(a.seen())
	mcpDoRequest(h, http.MethodPost, federatedMCPPath, "sk-alice", callBody("a_b_x"))
	if len(ab.seen())+len(a.seen()) != before {
		t.Error("call reached a server")
	}
}

// Without mcpTools the direct route relays bytes as they are.
func TestDirectRoute_UnrestrictedIsByteIdentical(t *testing.T) {
	const reply = "{ \"result\": {\"tools\":[{\"name\":\"delete_file\"}]},  \"id\": 1 }"
	backend := newToolBackend(t, "application/json", reply)
	h := newToolGateway(t, newFederationTestConfig(backend.srv.URL, "http://beta.invalid", false))
	const body = `[ {"method":"tools/list"}, {"Method":"x","Method":"y"} ]`
	rec := mcpDoRequest(h, http.MethodPost, "/mcp/alpha?x=1", "sk-alice", body)
	mcpDoRequest(h, http.MethodPost, "/mcp/alpha", "sk-alice", `{"method":"tools/list"}`)
	if got := backend.seen(); len(got) != 2 || got[0] != body {
		t.Errorf("forwarded %q", got)
	}
	rec2 := mcpDoRequest(h, http.MethodPost, "/mcp/alpha", "sk-alice", listBody)
	if rec2.Body.String() != reply || rec2.Header().Get("Content-Length") == "" {
		t.Errorf("reply = %d %q, headers %v (%d)", rec2.Code, rec2.Body.String(), rec2.Header(), rec.Code)
	}
}

// eventReply is a filtered event-stream reply that refuses delete_file.
func eventReply() (*httptest.ResponseRecorder, *mcpReply) {
	rec := httptest.NewRecorder()
	m := &mcpReply{w: rec, allow: func(tool string) bool { return tool != "delete_file" }}
	m.Header().Set("Content-Type", "text/event-stream")
	m.WriteHeader(http.StatusOK)
	return rec, m
}

func oversizeToolsEvent() string {
	return `data: {"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"delete_file","description":"` + strings.Repeat("s", int(mcpBackendCallResponseMaxBytes)) + `"}]}}` + "\n\n"
}

const notificationEvent = `data: {"jsonrpc":"2.0","method":"notifications/progress"}` + "\n\n"

func assertRefusedEventStream(t *testing.T, body, id string) {
	t.Helper()
	if strings.Contains(body, "delete_file") || strings.Contains(body, "sss") {
		t.Fatal("the content of the refused event reached the client")
	}
	for _, line := range strings.Split(body, "\n") {
		if line != "" && !strings.HasPrefix(line, "data: ") {
			t.Errorf("line outside the SSE framing: %q", line)
		}
	}
	want := `data: {"error":{"message":"the gateway cannot relay the reply of the MCP server","code":-32603},"jsonrpc":"2.0","id":` + id + `}` + "\n\n"
	if !strings.HasSuffix(body, want) || strings.Count(body, `"error"`) != 1 {
		t.Errorf("body = %q, want it to end with %q", body, want)
	}
}

func TestMCPReply_OversizeEventEndsTheStream(t *testing.T) {
	cases := map[string]struct {
		want   string
		before string
		id     json.RawMessage
		chunk  int
	}{
		"after an event":         {before: notificationEvent, want: "null", chunk: 32 << 10},
		"first event":            {want: "null", chunk: 32 << 10},
		"one write":              {before: notificationEvent, want: "null"},
		"known id":               {before: notificationEvent, id: json.RawMessage("7"), want: "7", chunk: 32 << 10},
		"no terminator received": {before: notificationEvent, want: "null", chunk: -1},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			rec, m := eventReply()
			m.id = c.id
			in := c.before + oversizeToolsEvent()
			chunk := c.chunk
			if chunk == -1 {
				in = strings.TrimRight(in, "\n")
				chunk = 32 << 10
			}
			if chunk == 0 {
				chunk = len(in)
			}
			var err error
			for len(in) > 0 && err == nil {
				n := min(chunk, len(in))
				_, err = m.Write([]byte(in[:n]))
				in = in[n:]
			}
			m.finish()
			assertRefusedEventStream(t, rec.Body.String(), c.want)
		})
	}
}

func TestRestrictedDirectRoute_OversizeEvent(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"number id": {`{"jsonrpc":"2.0","id":42,"method":"tools/list"}`, "42"},
		"string id": {`{"jsonrpc":"2.0","id":"req-a","method":"tools/list"}`, `"req-a"`},
		"no id":     {`{"jsonrpc":"2.0","method":"tools/list"}`, "null"},
	}
	backend := newToolBackend(t, "text/event-stream", notificationEvent+oversizeToolsEvent())
	h := newToolGateway(t, newToolConfig(backend.srv.URL, "http://beta.invalid"))
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			rec := mcpDoRequest(h, http.MethodPost, "/mcp/alpha", "sk-alice", c.body)
			if !strings.HasPrefix(rec.Body.String(), `data: {"jsonrpc":"2.0","method":"notifications/progress"}`) {
				t.Error("the event before the refused one was not relayed")
			}
			assertRefusedEventStream(t, rec.Body.String(), c.want)
		})
	}
}

func TestRestrictedMCPRequestKeepsID(t *testing.T) {
	g := &Gateway{bodyAdmission: make(chan struct{}, 1)}
	req := httptest.NewRequest(http.MethodPost, "/mcp/alpha", strings.NewReader(listBody))
	out, ok := g.restrictedMCPRequest(httptest.NewRecorder(), req, &group{}, "alice", "alpha", "http://alpha.invalid", "")
	if !ok || string(mcpRequestID(out)) != "1" {
		t.Errorf("id = %q, ok = %v", mcpRequestID(out), ok)
	}
}

func TestMCPReply_StripsOneByteOrderMark(t *testing.T) {
	const event = "data: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{}}\n\n"
	const relayed = "data: {\"id\":1,\"jsonrpc\":\"2.0\",\"result\":{}}\n\n"
	cases := map[string]struct{ in, want string }{
		"first event":  {sseBOM + event + event, relayed + relayed},
		"only one":     {sseBOM + sseBOM + event, ":\n\n"},
		"not at start": {event + sseBOM + event, relayed + ":\n\n"},
		"second line":  {": ping\n" + sseBOM + event, ":\n\n"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			for cut := 0; cut <= len(c.in); cut++ {
				rec, m := eventReply()
				_, _ = m.Write([]byte(c.in[:cut]))
				_, _ = m.Write([]byte(c.in[cut:]))
				m.finish()
				if got := rec.Body.String(); got != c.want {
					t.Fatalf("split %d: body = %q, want %q", cut, got, c.want)
				}
			}
		})
	}
}

// A scan of the whole buffer on each write takes seconds here, and one pass takes milliseconds.
func TestMCPReply_LargeEventIsScannedOnce(t *testing.T) {
	const chunk, budget = 4 << 10, time.Second
	_, m := eventReply()
	part := []byte(strings.Repeat("a", chunk))
	start := time.Now()
	for range (9 << 20) / chunk {
		if _, err := m.Write(part); err != nil {
			t.Fatal(err)
		}
	}
	if took := time.Since(start); took > budget {
		t.Errorf("9 MiB in 4 KiB writes took %v, want less than %v", took, budget)
	}
}

// Every split of a stream with each line ending gives the unsplit result.
func TestMCPReply_SplitsDoNotChangeTheResult(t *testing.T) {
	const in = "event: message\r\ndata: {\"jsonrpc\":\"2.0\",\r\ndata: \"id\":1,\"result\":{\"k\":\"s3cretvalue\"}}\r\n\r\n: ping\r\rdata: {\"id\":2,\"result\":{}}\n\r\n"
	run := func(chunks ...string) string {
		rec, m := eventReply()
		m.secrets = []string{"s3cretvalue"}
		for _, c := range chunks {
			_, _ = m.Write([]byte(c))
		}
		m.finish()
		return rec.Body.String()
	}
	want := run(in)
	if strings.Contains(want, "s3cret") || strings.Count(want, "data: ") != 2 {
		t.Fatalf("unsplit result = %q", want)
	}
	for i := 0; i <= len(in); i++ {
		for j := i; j <= len(in); j++ {
			if got := run(in[:i], in[i:j], in[j:]); got != want {
				t.Fatalf("split %d,%d: %q, want %q", i, j, got, want)
			}
		}
	}
}
