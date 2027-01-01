// This file probes request refusals and accounting paths under Yaegi. They depend on closures,
// httptrace hooks, context values and type switches that only an interpreted run can prove.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/traefik/yaegi/interp"
)

const (
	rgUser    = "sk-rg-user"    // #nosec G101 -- test fixture literal, not a real credential
	rgCapped  = "sk-rg-capped"  // #nosec G101 -- test fixture literal, not a real credential
	rgUni     = "sk-rg-uni"     // #nosec G101 -- test fixture literal, not a real credential
	rgPass    = "sk-rg-pass"    // #nosec G101 -- test fixture literal, not a real credential
	rgCRLF    = "sk-rg-crlf"    // #nosec G101 -- test fixture literal, not a real credential
	rgLimited = "sk-rg-limited" // #nosec G101 -- test fixture literal, not a real credential
	rgAdmin   = "sk-rg-admin"   // #nosec G101 -- test fixture literal, not a real credential
	rgTokened = "sk-rg-tokened" // #nosec G101 -- test fixture literal, not a real credential

	// rgPause makes each upstream write arrive in its own read.
	rgPause = 20 * time.Millisecond
	rgWait  = 10 * time.Second
	rgTools = 2500
)

func rgSend(handler http.Handler, path, key, contentType, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func rgJSON(handler http.Handler, path, key, body string) *httptest.ResponseRecorder {
	return rgSend(handler, path, key, "application/json", body)
}

// rgTokens reads the day's prompt and completion tokens of one user from the admin usage API.
func rgTokens(handler http.Handler, user string) (in, out int64, err error) {
	req := httptest.NewRequest(http.MethodGet, "/admin/api/usage", nil)
	req.Header.Set("Authorization", "Bearer "+rgAdmin)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	var body struct {
		Users []struct {
			ID  string `json:"id"`
			In  int64  `json:"tokensInPerDay"`
			Out int64  `json:"tokensOutPerDay"`
		} `json:"users"`
	}
	if err = json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		return 0, 0, fmt.Errorf("admin usage: status=%d: %w", rec.Code, err)
	}
	for _, u := range body.Users {
		if u.ID == user {
			return u.In, u.Out, nil
		}
	}
	return 0, 0, fmt.Errorf("admin usage has no user %q: %s", user, rec.Body.String())
}

func rgFlushWrite(w http.ResponseWriter, parts ...string) {
	for _, p := range parts {
		_, _ = io.WriteString(w, p)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(rgPause)
	}
}

type rgUpstream struct {
	arrived chan struct{}
	last    []byte
	mu      sync.Mutex
	hits    atomic.Int64
}

func (u *rgUpstream) lastBody() []byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.last
}

// ServeHTTP picks the reply from a marker in the request body.
func (u *rgUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	u.hits.Add(1)
	u.mu.Lock()
	u.last = raw
	u.mu.Unlock()
	switch {
	case bytes.Contains(raw, []byte("rg-auth")):
		w.Header().Set("Www-Authenticate", "Bearer realm=rg-secret")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"type":"authentication_error","message":"rg-secret"}}`)
	case bytes.Contains(raw, []byte("rg-hang")):
		u.arrived <- struct{}{}
		<-r.Context().Done()
	case bytes.Contains(raw, []byte("rg-split")):
		w.Header().Set("Content-Type", "text/event-stream")
		// One event has two data lines, and its CRLF is split: a CR read alone must not end the event.
		rgFlushWrite(w,
			"data: {\"id\":\"c\",\"choices\":[{\"index\":0,\r",
			"\ndata: \"delta\":{\"content\":\"hel\"}}]}\r",
			"\n\r",
			"\ndata: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{\"cont",
			"ent\":\"lo\"}}]}\r\n\r\n",
			"data: {\"id\":\"c\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2}}\r\n\r\ndata: [DONE]\r\n\r\n")
	case bytes.Contains(raw, []byte("rg-responses")):
		w.Header().Set("Content-Type", "text/event-stream")
		// The last event is larger than the rolling tail, so only the streaming parser reads it whole.
		rgFlushWrite(w,
			"event: response.output_text.delta\r\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"a\"}\r\n\r",
			"\nevent: response.completed\r\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"m\",\"usage\":{\"input_tokens\":11,\"output_tokens\":7},\"output\":\"",
			strings.Repeat("x", 200<<10),
			"\"}}\r\n\r\n")
	default:
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c","object":"chat.completion","model":"m","text":"t","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}
}

func rgGateway(i *interp.Interpreter, pkgName, upstreamURL string) (http.Handler, error) {
	user := func(name, key, extra string) string {
		return `{"name":"` + name + `","group":"g","apiKey":"` + key + `"` + extra + `}`
	}
	const capped = `,"limits":{"costPerDayUSD":100}`
	users := []string{
		user("rg-user", rgUser, ""), user("rg-capped", rgCapped, capped),
		user("rg-uni", rgUni, ""), user("rg-pass", rgPass, ""), user("rg-crlf", rgCRLF, ""),
		user("rg-admin", rgAdmin, `,"admin":true`),
		user("rg-tokened", rgTokened, `,"limits":{"tokensPerDay":1000000}`),
	}
	return newRouterV2Handler(i, pkgName, `{"providers":{`+rv2ProviderJSON("rg", upstreamURL)+`},`+
		`"pricing":{"rg/m":{"inputPerM":1,"outputPerM":2}},"admin":{"enabled":true},`+
		`"groups":{"g":{}},"users":{"inline":[`+strings.Join(users, ",")+`]}}`)
}

func exerciseRequestGuards(i *interp.Interpreter, pkgName string) error {
	up := &rgUpstream{arrived: make(chan struct{}, 1)}
	srv := httptest.NewServer(up)
	defer srv.Close()
	handler, err := rgGateway(i, pkgName, srv.URL)
	if err != nil {
		return err
	}
	for _, probe := range []func(http.Handler, *rgUpstream) error{
		rgMultipart, rgSplitStream, rgToolRun, rgResponsesUsage, rgRefusedFields, rgClientCancel,
		rgAsyncCreate, rgUpstreamAuth, rgDroppedToolModel,
	} {
		if err = probe(handler, up); err != nil {
			return err
		}
	}
	if err = rgCostBaseline(i, pkgName); err != nil {
		return err
	}
	if err = rgMCPBounds(i, pkgName); err != nil {
		return err
	}
	fmt.Println("yaegi-check: request refusals, the failover cost baseline, MCP bounds, split SSE streams and abandoned-call billing held under the interpreter")
	return nil
}

func rgMultipart(handler http.Handler, up *rgUpstream) error {
	for _, c := range []struct {
		disposition string
		want        int
		hits        int64
	}{
		{`attachment; name="model"`, http.StatusBadRequest, 0},
		{`form-data; name="model"; name*=utf-8''other`, http.StatusBadRequest, 0},
		{`form-data; name="model"`, http.StatusOK, 1},
	} {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreatePart(textproto.MIMEHeader{"Content-Disposition": {c.disposition}})
		if err != nil {
			return err
		}
		if _, err = io.WriteString(part, "rg/m"); err != nil {
			return err
		}
		if err = mw.Close(); err != nil {
			return err
		}
		before := up.hits.Load()
		rec := rgSend(handler, "/v1/audio/transcriptions", rgUser, mw.FormDataContentType(), body.String())
		if rec.Code != c.want || up.hits.Load()-before != c.hits {
			return fmt.Errorf("multipart %s: status=%d upstream calls=%d body=%s, want %d and %d", c.disposition, rec.Code, up.hits.Load()-before, rec.Body.String(), c.want, c.hits)
		}
	}
	return nil
}

func rgSplitStream(handler http.Handler, _ *rgUpstream) error {
	rec := rgJSON(handler, "/v1/messages", rgUser, `{"model":"rg/m","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"rg-split"}]}`)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `"text":"hel"`) || !strings.Contains(body, `"text":"lo"`) ||
		!strings.Contains(body, `"output_tokens":2`) || !strings.Contains(body, "event: message_stop") || strings.Contains(body, "event: error") {
		return fmt.Errorf("split CR/LF stream: status=%d body=%q, want both deltas, the usage and message_stop", rec.Code, body)
	}
	return nil
}

func rgToolRun(handler http.Handler, up *rgUpstream) error {
	result := func(id string) string {
		return `{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}]}`
	}
	use := func(id string) string { return `{"type":"tool_use","id":"` + id + `","name":"shot","input":{}}` }
	rec := rgJSON(handler, "/v1/messages", rgUser, `{"model":"rg/m","max_tokens":8,`+
		`"tools":[{"type":"web_search_20250305","name":"web_search"},{"name":"shot","input_schema":{"type":"object"}}],`+
		`"messages":[{"role":"user","content":"look"},`+
		`{"role":"assistant","content":[`+use("t1")+`,`+use("t2")+`,`+use("t3")+`]},`+result("t1")+`,`+result("t2")+`,`+result("t3")+`]}`)
	var sent struct {
		Messages []struct {
			Role string `json:"role"`
			ID   string `json:"tool_call_id"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(up.lastBody(), &sent); err != nil {
		return fmt.Errorf("tool run: status=%d, decode upstream body: %w", rec.Code, err)
	}
	var got []string
	for _, m := range sent.Messages {
		got = append(got, m.Role+m.ID)
	}
	// One user message after all the tool messages shows that the three results were one run.
	const want = "user assistant toolt1 toolt2 toolt3 user"
	if rec.Code != http.StatusOK || strings.Join(got, " ") != want {
		return fmt.Errorf("tool run: status=%d upstream messages=%q, want %q", rec.Code, strings.Join(got, " "), want)
	}
	if n := bytes.Count(up.lastBody(), []byte(`"image_url":{`)); n != 3 {
		return fmt.Errorf("tool run: upstream got %d images, want 3: %s", n, up.lastBody())
	}
	// The client tool has no "type", so it must not inherit the one of the server tool before it.
	if len(sent.Tools) != 1 || sent.Tools[0].Function.Name != "shot" {
		return fmt.Errorf("tool run: upstream tools=%+v, want only shot: %s", sent.Tools, up.lastBody())
	}
	return nil
}

func rgResponsesUsage(handler http.Handler, _ *rgUpstream) error {
	rec := rgJSON(handler, "/rg/v1/responses", rgCRLF, `{"model":"m","stream":true,"input":"rg-responses"}`)
	in, out, err := rgTokens(handler, "rg-crlf")
	if err != nil {
		return err
	}
	if rec.Code != http.StatusOK || in != 11 || out != 7 {
		return fmt.Errorf("CRLF response.completed: status=%d tokens in=%d out=%d, want 200, 11 and 7", rec.Code, in, out)
	}
	return nil
}

func rgRefusedFields(handler http.Handler, up *rgUpstream) error {
	for _, c := range []struct{ name, path, body, says string }{
		{"passthrough background", "/rg/v1/responses", `{"model":"m","input":"x","background":true}`, "background"},
		{"passthrough models", "/rg/v1/chat/completions", `{"model":"m","models":["x"]}`, "models"},
		{"unified models", "/v1/chat/completions", `{"model":"rg/m","messages":[],"models":["x"]}`, "models"},
		{"unified Stream", "/v1/chat/completions", `{"model":"rg/m","messages":[],"Stream":true}`, "spelled exactly"},
		{"messages Stream", "/v1/messages", `{"model":"rg/m","max_tokens":8,"messages":[],"Stream":true}`, "spelled exactly"},
		{"string stream", "/v1/chat/completions", `{"model":"rg/m","messages":[],"stream":"true"}`, "boolean"},
	} {
		before := up.hits.Load()
		rec := rgJSON(handler, c.path, rgCapped, c.body)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), c.says) || up.hits.Load() != before {
			return fmt.Errorf("%s: status=%d body=%s upstream calls=%d, want a 400 that names %q and none", c.name, rec.Code, rec.Body.String(), up.hits.Load()-before, c.says)
		}
	}
	// Entries that miss each assertion surround the tool model, which must still be seen.
	const tools = `{"model":"rg/m","messages":[],"tools":[{"type":"function"},5,{"model":"rg/other"},"x",{"model":7}]}`
	before := up.hits.Load()
	if rec := rgJSON(handler, "/v1/chat/completions", rgCapped, tools); rec.Code < http.StatusBadRequest || up.hits.Load() != before {
		return fmt.Errorf("tool model: status=%d body=%s upstream calls=%d, want a refusal and none", rec.Code, rec.Body.String(), up.hits.Load()-before)
	}
	if rec := rgJSON(handler, "/rg/v1/responses", rgCapped, `{"model":"m","input":"x","background":false}`); rec.Code != http.StatusOK {
		return fmt.Errorf("background false: status=%d body=%s, want 200", rec.Code, rec.Body.String())
	}
	return nil
}

func rgClientCancel(handler http.Handler, up *rgUpstream) error {
	for _, c := range []struct{ user, key, path string }{
		{"rg-uni", rgUni, "/v1/chat/completions"},
		{"rg-pass", rgPass, "/rg/v1/chat/completions"},
	} {
		model := "m"
		if strings.HasPrefix(c.path, "/v1/") {
			model = "rg/m"
		}
		body := `{"model":"` + model + `","messages":[{"role":"user","content":"rg-hang ` + strings.Repeat("p", 400) + `"}]}`
		ctx, cancel := context.WithCancel(context.Background())
		req := httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+c.key)
		req.Header.Set("Content-Type", "application/json")
		done := make(chan struct{})
		go func() {
			defer close(done)
			handler.ServeHTTP(httptest.NewRecorder(), req)
		}()
		select {
		case <-up.arrived:
		case <-time.After(rgWait):
			cancel()
			return fmt.Errorf("client cancel %s: the request never reached the upstream", c.path)
		}
		// The transport reports the written request on its own goroutine.
		time.Sleep(rgPause)
		cancel()
		select {
		case <-done:
		case <-time.After(rgWait):
			return fmt.Errorf("client cancel %s: the handler did not return", c.path)
		}
		in, out, err := rgTokens(handler, c.user)
		if err != nil {
			return err
		}
		if want := int64(len(body)+3) / 4; in != want || out != 0 {
			return fmt.Errorf("client cancel %s: tokens in=%d out=%d, want %d and 0", c.path, in, out, want)
		}
	}
	return nil
}

func rgAsyncCreate(handler http.Handler, up *rgUpstream) error {
	for _, c := range []struct {
		path, key string
		want      int
		hits      int64
	}{
		{"/rg/v1/batches", rgTokened, http.StatusPaymentRequired, 0},
		{"/rg/v1/messages/%62atches/", rgCapped, http.StatusPaymentRequired, 0},
		{"/rg/v1beta/models/m:batchGenerateContent", rgTokened, http.StatusPaymentRequired, 0},
		{"/rg/v1/batches/b/cancel", rgTokened, http.StatusOK, 1},
		{"/rg/v1/batches", rgUser, http.StatusOK, 1},
	} {
		before := up.hits.Load()
		rec := rgJSON(handler, c.path, c.key, `{"input_file_id":"f"}`)
		if rec.Code != c.want || up.hits.Load()-before != c.hits {
			return fmt.Errorf("async create %s: status=%d upstream calls=%d body=%s, want %d and %d", c.path, rec.Code, up.hits.Load()-before, rec.Body.String(), c.want, c.hits)
		}
	}
	return nil
}

func rgUpstreamAuth(handler http.Handler, _ *rgUpstream) error {
	for _, c := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"rg/m","messages":[{"role":"user","content":"rg-auth"}]}`},
		{"/v1/chat/completions", `{"model":"rg/m","stream":true,"messages":[{"role":"user","content":"rg-auth"}]}`},
		{"/v1/messages", `{"model":"rg/m","max_tokens":8,"messages":[{"role":"user","content":"rg-auth"}]}`},
		{"/rg/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"rg-auth"}]}`},
	} {
		rec := rgJSON(handler, c.path, rgUser, c.body)
		body := rec.Body.String()
		if rec.Code != http.StatusUnauthorized || strings.Contains(body, "rg-secret") || !strings.Contains(body, "gateway's credentials") || rec.Header().Get("Www-Authenticate") != "" {
			return fmt.Errorf("upstream 401 on %s: status=%d headers=%v body=%s, want a gateway 401 with no upstream detail", c.path, rec.Code, rec.Header(), body)
		}
	}
	return nil
}

// rgDroppedToolModel sends a tool model that the translation removes, so the cost budget does not refuse it.
func rgDroppedToolModel(handler http.Handler, up *rgUpstream) error {
	rec := rgJSON(handler, "/v1/messages", rgCapped, `{"model":"rg/m","max_tokens":8,"tools":[{"name":"t","model":"rg/other","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK || bytes.Contains(up.lastBody(), []byte("rg/other")) {
		return fmt.Errorf("dropped tool model: status=%d body=%s upstream=%s, want 200 and no tool model sent", rec.Code, rec.Body.String(), up.lastBody())
	}
	return nil
}

// rgCostBaseline opens the cheap winner's provider breaker with a refused key and checks that traffic does not move to the dearer provider.
func rgCostBaseline(i *interp.Interpreter, pkgName string) error {
	var cheap, dear, equal atomic.Int64
	serve := func(hits *atomic.Int64, status int) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				hits.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"id":"c","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
		}))
	}
	a, b, c := serve(&cheap, http.StatusUnauthorized), serve(&dear, http.StatusOK), serve(&equal, http.StatusOK)
	defer a.Close()
	defer b.Close()
	defer c.Close()
	provider := func(name, url, models string) string {
		return `"` + name + `":{"type":"openai","baseUrl":"` + url + `","apiKey":"sk-up","models":[` + models + `]}`
	}
	const low, high = `{"inputPerM":1,"outputPerM":2}`, `{"inputPerM":100,"outputPerM":200}`
	handler, err := newRouterV2Handler(i, pkgName, `{"failover":{"enabled":true},"providers":{`+
		provider("cba", a.URL, `"cb-dear","cb-equal"`)+`,`+provider("cbb", b.URL, `"cb-dear"`)+`,`+provider("cbc", c.URL, `"cb-equal"`)+`},`+
		`"pricing":{"cba/cb-dear":`+low+`,"cbb/cb-dear":`+high+`,"cba/cb-equal":`+low+`,"cbc/cb-equal":`+low+`},`+
		`"groups":{"g":{}},"users":{"inline":[{"name":"cb","group":"g","apiKey":"`+rgUser+`"}]}}`)
	if err != nil {
		return err
	}
	// Three failures open the breaker. The requests after that are the ones under test.
	for n := int64(1); n <= 5; n++ {
		rec := rgJSON(handler, "/v1/chat/completions", rgUser, `{"model":"cb-dear","messages":[]}`)
		if rec.Code == http.StatusOK || cheap.Load() != n || dear.Load() != 0 {
			return fmt.Errorf("cost baseline request %d: status=%d winner calls=%d dearer calls=%d, want a failure, %d and 0", n, rec.Code, cheap.Load(), dear.Load(), n)
		}
	}
	// An equal price moves to the other provider at once, which shows that the breaker is open.
	rec := rgJSON(handler, "/v1/chat/completions", rgUser, `{"model":"cb-equal","messages":[]}`)
	if rec.Code != http.StatusOK || cheap.Load() != 5 || equal.Load() != 1 {
		return fmt.Errorf("cost baseline open breaker: status=%d winner calls=%d equal calls=%d, want 200, 5 and 1", rec.Code, cheap.Load(), equal.Load())
	}
	return nil
}

func rgMembers(n int) string {
	var b strings.Builder
	for k := 0; k < n; k++ {
		b.WriteString(`,"x` + strconv.Itoa(k) + `":1`)
	}
	return b.String()
}

func rgMCPBounds(i *interp.Interpreter, pkgName string) error {
	var tools strings.Builder
	for k := 0; k < rgTools; k++ {
		if k > 0 {
			tools.WriteByte(',')
		}
		tools.WriteString(`{"name":"t` + strconv.Itoa(k) + `"}`)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(msg.ID)+`,"result":{"tools":[`+tools.String()+`]}}`)
	}))
	defer srv.Close()
	handler, err := newRouterV2Handler(i, pkgName, `{"providers":{`+rv2ProviderJSON("mb", srv.URL)+`},`+
		`"mcpServers":{"big":{"url":"`+srv.URL+`"}},`+
		`"groups":{"g":{"mcpServers":["big"]},"lim":{"mcpServers":["big"],"mcpTools":{"big":["t*"]}}},`+
		`"users":{"inline":[{"name":"mb","group":"g","apiKey":"`+rgUser+`"},{"name":"ml","group":"lim","apiKey":"`+rgLimited+`"}]}}`)
	if err != nil {
		return err
	}
	rec := rgJSON(handler, "/mcp", rgUser, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	var list struct {
		Result struct {
			Tools []json.RawMessage `json:"tools"`
		} `json:"result"`
	}
	if err = json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Result.Tools) != 2000 {
		return fmt.Errorf("federated tool cap: status=%d tools=%d err=%v, want 2000 of %d", rec.Code, len(list.Result.Tools), err, rgTools)
	}

	// jsonrpc, id and method are three members, so 61 more make 64.
	const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"`
	const call = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t1"`
	for _, c := range []struct {
		name, body string
		want       int
	}{
		{"64 envelope members", ping + rgMembers(61) + `}`, http.StatusOK},
		{"65 envelope members", ping + rgMembers(62) + `}`, http.StatusBadRequest},
		{"65 params members", call + rgMembers(64) + `}}`, http.StatusBadRequest},
	} {
		rec = rgJSON(handler, "/mcp/big/", rgLimited, c.body)
		if rec.Code != c.want || (c.want == http.StatusBadRequest && !strings.Contains(rec.Body.String(), "too many members")) {
			return fmt.Errorf("restricted MCP %s: status=%d body=%.300s, want %d", c.name, rec.Code, rec.Body.String(), c.want)
		}
	}

	huge := ping + `,"params":{"p":"` + strings.Repeat("x", 10<<20) + `"}}`
	for _, path := range []string{"/mcp", "/mcp/big/"} {
		if rec = rgJSON(handler, path, rgLimited, huge); rec.Code != http.StatusRequestEntityTooLarge {
			return fmt.Errorf("oversized POST %s: status=%d body=%.300s, want 413", path, rec.Code, rec.Body.String())
		}
	}
	return nil
}
