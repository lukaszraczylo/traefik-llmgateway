// This file probes the dashboard's stats endpoints and the response-cache hit
// counter under Yaegi.
//
// It builds its own Gateway with userModel and latency stats and a fake Redis,
// so the shared probes' counters stay untouched. The cache is Redis-only, and
// last-seen writes "SET key v EX secs", whose "+OK" reply decodes to a string,
// not an integer: the memory store never takes that path.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"github.com/traefik/yaegi/interp"
)

const (
	adminRedesignUserAPIKey     = "sk-admin-redesign-user"  // #nosec G101 -- test fixture literal, not a real credential
	adminRedesignAdminAPIKey    = "sk-admin-redesign-admin" // #nosec G101 -- test fixture literal, not a real credential
	adminRedesignProviderName   = "arprov"
	adminRedesignProviderAPIKey = "sk-admin-redesign-provider-literal-should-be-redacted" // #nosec G101 -- test fixture literal, not a real credential; the /config probe below asserts this exact string never appears in a redacted response
	adminRedesignModel          = "ar-model"
	adminRedesignFreeModel      = "ar-free-model"
	adminRedesignGroupName      = "arg"
)

// adminRedesignRespValue is one stored value and whether it was set.
type adminRedesignRespValue struct {
	v string
}

// probeRedisFake is a minimal RESP2 server with the commands redis_store.go
// sends; behavioralRedisServer lives in a _test.go file, so it cannot be
// imported.
type probeRedisFake struct {
	data map[string]adminRedesignRespValue
	mu   sync.Mutex
}

func newProbeRedisFake() (net.Listener, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen for the admin-redesign probe's fake Redis: %w", err)
	}
	s := &probeRedisFake{data: make(map[string]adminRedesignRespValue)}
	go s.acceptLoop(ln)
	return ln, nil
}

func (s *probeRedisFake) acceptLoop(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return // listener closed once the probe returns; not an error
		}
		go s.serve(conn)
	}
}

func (s *probeRedisFake) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	for {
		args, err := adminRedesignReadRESPCommand(r)
		if err != nil {
			return
		}
		if _, err := conn.Write(s.handle(args)); err != nil {
			return
		}
	}
}

func (s *probeRedisFake) handle(args []string) []byte {
	if len(args) == 0 {
		return []byte("-ERR empty command\r\n")
	}
	switch strings.ToUpper(args[0]) {
	case "SELECT", "AUTH", "EXPIRE":
		return []byte("+OK\r\n")
	case "GET":
		s.mu.Lock()
		val, ok := s.data[args[1]]
		s.mu.Unlock()
		if !ok {
			return []byte("$-1\r\n")
		}
		return []byte(fmt.Sprintf("$%d\r\n%s\r\n", len(val.v), val.v))
	case "SET":
		// A trailing "EX seconds" is ignored: this fake never expires keys.
		s.mu.Lock()
		s.data[args[1]] = adminRedesignRespValue{v: args[2]}
		s.mu.Unlock()
		return []byte("+OK\r\n")
	case "INCRBY":
		n, _ := strconv.ParseInt(args[2], 10, 64)
		s.mu.Lock()
		cur, _ := strconv.ParseInt(s.data[args[1]].v, 10, 64)
		cur += n
		s.data[args[1]] = adminRedesignRespValue{v: strconv.FormatInt(cur, 10)}
		s.mu.Unlock()
		return []byte(fmt.Appendf(nil, ":%d\r\n", cur))
	default:
		return []byte("-ERR unknown command\r\n")
	}
}

// adminRedesignReadLine and adminRedesignReadRESPCommand copy resp.go's
// readLine and resp_test.go's readRESPCommand.
func adminRedesignReadLine(r *bufio.Reader) (string, error) {
	var buf []byte
	for {
		b, err := r.ReadByte()
		if err != nil {
			return "", err
		}
		if b == '\n' {
			return strings.TrimSuffix(string(buf), "\r"), nil
		}
		buf = append(buf, b)
	}
}

func adminRedesignReadRESPCommand(r *bufio.Reader) ([]string, error) {
	line, err := adminRedesignReadLine(r)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("want array header, got %q", line)
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	args := make([]string, n)
	for i := 0; i < n; i++ {
		lenLine, err := adminRedesignReadLine(r)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(lenLine, "$") {
			return nil, fmt.Errorf("want bulk header, got %q", lenLine)
		}
		l, err := strconv.Atoi(lenLine[1:])
		if err != nil {
			return nil, err
		}
		buf := make([]byte, l+2)
		if _, err := readFull(r, buf); err != nil {
			return nil, err
		}
		args[i] = string(buf[:l])
	}
	return args, nil
}

// readFull is io.ReadFull without the import.
func readFull(r *bufio.Reader, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		m, err := r.Read(buf[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// Local decodes of the admin responses, with only the asserted fields.
type adminRedesignUsageResp struct {
	Users []struct {
		ID       string `json:"id"`
		LastSeen int64  `json:"lastSeen"`
	} `json:"users"`
}

type adminRedesignSeriesResp struct {
	Buckets []string `json:"buckets"`
	Series  []struct {
		Scope  string  `json:"scope"`
		Points []int64 `json:"points"`
	} `json:"series"`
}

type adminRedesignTotalsResp struct {
	Rows []struct {
		Values map[string]int64 `json:"values"`
		ID     string           `json:"id"`
	} `json:"rows"`
}

type adminRedesignPerfResp struct {
	Rows []struct {
		ID    string `json:"id"`
		Count int64  `json:"count"`
	} `json:"rows"`
	LatencyEnabled bool `json:"latencyEnabled"`
}

type adminRedesignCatalogResp struct {
	Providers []struct {
		Name   string `json:"name"`
		Models []struct {
			ID          string `json:"id"`
			PriceSource string `json:"priceSource"`
		} `json:"models"`
	} `json:"providers"`
}

type adminRedesignConsumersResp struct {
	Users []struct {
		Name   string `json:"name"`
		Source string `json:"source"`
	} `json:"users"`
	Groups []struct {
		VisibleModels []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"visibleModels"`
	} `json:"groups"`
}

// adminRedesignGetJSON decodes a 200 response of req into out.
func adminRedesignGetJSON(handler http.Handler, path, apiKey string, out any) ([]byte, error) {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	body := rec.Body.Bytes()
	if rec.Code != http.StatusOK {
		return body, fmt.Errorf("GET %s: status = %d, want 200, body=%s", path, rec.Code, body)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return body, fmt.Errorf("GET %s: decode response: %w (body=%s)", path, err, body)
		}
	}
	return body, nil
}

// newAdminRedesignHandler builds one interpreted Gateway with userModel and
// latency stats, a real Redis and the cache on.
func newAdminRedesignHandler(i *interp.Interpreter, pkgName, upstreamURL, redisAddr string) (http.Handler, error) {
	cfgVal, err := i.Eval(pkgName + ".CreateConfig()")
	if err != nil {
		return nil, fmt.Errorf("admin-redesign probe: call %s.CreateConfig() under yaegi: %w", pkgName, err)
	}
	if !cfgVal.CanInterface() {
		return nil, fmt.Errorf("admin-redesign probe: %s.CreateConfig() result cannot be used via reflect.Value.Interface", pkgName)
	}

	cfgJSON := `{` +
		`"providers":{"` + adminRedesignProviderName + `":{"type":"openai","baseUrl":"` + upstreamURL + `","apiKey":"` + adminRedesignProviderAPIKey + `","models":["` + adminRedesignModel + `","` + adminRedesignFreeModel + `"]}},` +
		`"groups":{"` + adminRedesignGroupName + `":{}},` +
		`"users":{"inline":[` +
		`{"name":"ar-alice","group":"` + adminRedesignGroupName + `","apiKey":"` + adminRedesignUserAPIKey + `"},` +
		`{"name":"ar-admin","group":"` + adminRedesignGroupName + `","apiKey":"` + adminRedesignAdminAPIKey + `","admin":true}` +
		`]},` +
		`"admin":{"enabled":true,"stats":{"userModel":true,"latency":true}},` +
		`"modelMeta":{"` + adminRedesignProviderName + `/` + adminRedesignFreeModel + `":{"free":true}},` +
		`"redis":{"address":"` + redisAddr + `"},` +
		`"cache":{"enabled":true,"ttl":"1m"}` +
		`}`
	if err = json.Unmarshal([]byte(cfgJSON), cfgVal.Interface()); err != nil {
		return nil, fmt.Errorf("admin-redesign probe: decode its own config into the interpreted Config: %w", err)
	}

	newVal, err := i.Eval(pkgName + ".New")
	if err != nil {
		return nil, fmt.Errorf("admin-redesign probe: resolve %s.New under yaegi: %w", pkgName, err)
	}
	if newVal.Kind() != reflect.Func {
		return nil, fmt.Errorf("admin-redesign probe: %s.New is not a function (kind %s)", pkgName, newVal.Kind())
	}
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	results := newVal.Call([]reflect.Value{
		reflect.ValueOf(context.Background()),
		reflect.ValueOf(next),
		cfgVal,
		reflect.ValueOf("llmgw-check-admin-redesign"),
	})
	if len(results) != 2 {
		return nil, fmt.Errorf("admin-redesign probe: %s.New returned %d values, want 2 (http.Handler, error)", pkgName, len(results))
	}
	if errVal := results[1]; !errVal.IsNil() {
		return nil, fmt.Errorf("admin-redesign probe: %s.New returned an error: %v", pkgName, errVal.Interface())
	}
	handler, ok := results[0].Interface().(http.Handler)
	if !ok || handler == nil {
		return nil, fmt.Errorf("admin-redesign probe: %s.New's returned value is not a usable http.Handler", pkgName)
	}
	return handler, nil
}

// exerciseAdminRedesignStats checks every new endpoint and counter family on
// its own Gateway.
func exerciseAdminRedesignStats(i *interp.Interpreter, pkgName string) error {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"c-ar-1","object":"chat.completion","model":"` + adminRedesignModel + `","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
	defer upstream.Close()

	redisLn, redisErr := newProbeRedisFake()
	if redisErr != nil {
		return redisErr
	}
	defer func() { _ = redisLn.Close() }()

	handler, handlerErr := newAdminRedesignHandler(i, pkgName, upstream.URL, redisLn.Addr().String())
	if handlerErr != nil {
		return handlerErr
	}

	chatBody := `{"model":"` + adminRedesignModel + `","messages":[{"role":"user","content":"hi"}]}`
	chat := func() (*httptest.ResponseRecorder, error) {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(chatBody))
		req.Header.Set("Authorization", "Bearer "+adminRedesignUserAPIKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			return rec, fmt.Errorf("POST /v1/chat/completions (admin-redesign probe): status = %d, want 200, body=%s", rec.Code, rec.Body.String())
		}
		return rec, nil
	}

	// A cache miss, then the same body again for a hit: both write paths run.
	missRec, missErr := chat()
	if missErr != nil {
		return missErr
	}
	if got := missRec.Header().Get("X-Llmgw-Cache"); got != "miss" {
		return fmt.Errorf("admin-redesign probe: first POST /v1/chat/completions X-Llmgw-Cache = %q, want miss (body=%s)", got, missRec.Body.String())
	}
	hitRec, hitErr := chat()
	if hitErr != nil {
		return hitErr
	}
	if got := hitRec.Header().Get("X-Llmgw-Cache"); got != "hit" {
		return fmt.Errorf("admin-redesign probe: second POST /v1/chat/completions X-Llmgw-Cache = %q, want hit (body=%s)", got, hitRec.Body.String())
	}

	// (1) last-seen: GET /admin/api/usage's own lastSeen field, populated
	// by the SAME absolute-SET write the fake Redis above just decoded a
	// "+OK" reply for.
	var usage adminRedesignUsageResp
	if _, err := adminRedesignGetJSON(handler, "/admin/api/usage", adminRedesignAdminAPIKey, &usage); err != nil {
		return err
	}
	found := false
	for _, u := range usage.Users {
		if u.ID == "ar-alice" {
			found = true
			if u.LastSeen == 0 {
				return fmt.Errorf("admin-redesign probe: GET /admin/api/usage: ar-alice.lastSeen = 0, want non-zero after an admitted request")
			}
		}
	}
	if !found {
		return fmt.Errorf("admin-redesign probe: GET /admin/api/usage: no user entry named ar-alice")
	}

	// (2) usage/series: two scopes, 200, bucket/point arrays aligned.
	var series adminRedesignSeriesResp
	if _, err := adminRedesignGetJSON(handler,
		"/admin/api/usage/series?scope=user:ar-alice&scope=total&metric=req&window=day&span=3",
		adminRedesignAdminAPIKey, &series); err != nil {
		return err
	}
	if len(series.Series) != 2 {
		return fmt.Errorf("admin-redesign probe: GET /admin/api/usage/series: %d series, want 2 (user:ar-alice, total)", len(series.Series))
	}
	for _, s := range series.Series {
		if len(s.Points) != len(series.Buckets) {
			return fmt.Errorf("admin-redesign probe: GET /admin/api/usage/series: scope %q has %d points, want %d (aligned with buckets)", s.Scope, len(s.Points), len(series.Buckets))
		}
	}

	// (3) usage/totals?kind=user.
	var totals adminRedesignTotalsResp
	if _, err := adminRedesignGetJSON(handler, "/admin/api/usage/totals?kind=user&window=day", adminRedesignAdminAPIKey, &totals); err != nil {
		return err
	}
	totalsFound := false
	for _, r := range totals.Rows {
		if r.ID == "ar-alice" {
			totalsFound = true
		}
	}
	if !totalsFound {
		return fmt.Errorf("admin-redesign probe: GET /admin/api/usage/totals?kind=user: no row for ar-alice (rows=%v)", totals.Rows)
	}

	// (4) performance?kind=provider, stats.latency on: count>0 after one
	// request that actually completed (the miss above).
	var perf adminRedesignPerfResp
	if _, err := adminRedesignGetJSON(handler, "/admin/api/performance?kind=provider&window=day&id="+adminRedesignProviderName, adminRedesignAdminAPIKey, &perf); err != nil {
		return err
	}
	if !perf.LatencyEnabled {
		return fmt.Errorf("admin-redesign probe: GET /admin/api/performance: latencyEnabled = false, want true (admin.stats.latency is on)")
	}
	perfFound := false
	for _, r := range perf.Rows {
		if r.ID == adminRedesignProviderName {
			perfFound = true
			if r.Count <= 0 {
				return fmt.Errorf("admin-redesign probe: GET /admin/api/performance: provider %q count = %d, want > 0 after a completed request", adminRedesignProviderName, r.Count)
			}
		}
	}
	if !perfFound {
		return fmt.Errorf("admin-redesign probe: GET /admin/api/performance: no row for provider %q", adminRedesignProviderName)
	}

	// (5) catalog: the modelMeta-free model resolves to priceSource
	// "free" (billingPriceSource's modelMetaFree branch, pricing.go).
	var catalog adminRedesignCatalogResp
	if _, err := adminRedesignGetJSON(handler, "/admin/api/catalog", adminRedesignAdminAPIKey, &catalog); err != nil {
		return err
	}
	wantFreeID := adminRedesignProviderName + "/" + adminRedesignFreeModel
	catalogFound := false
	for _, p := range catalog.Providers {
		for _, m := range p.Models {
			if m.ID == wantFreeID {
				catalogFound = true
				if m.PriceSource != "free" {
					return fmt.Errorf("admin-redesign probe: GET /admin/api/catalog: %q priceSource = %q, want %q", wantFreeID, m.PriceSource, "free")
				}
			}
		}
	}
	if !catalogFound {
		return fmt.Errorf("admin-redesign probe: GET /admin/api/catalog: no model entry for %q", wantFreeID)
	}

	// (6) config: the literal provider API key never appears in the
	// redacted response, under the interpreter.
	configBody, configErr := adminRedesignGetJSON(handler, "/admin/api/config", adminRedesignAdminAPIKey, nil)
	if configErr != nil {
		return configErr
	}
	if strings.Contains(string(configBody), adminRedesignProviderAPIKey) {
		return fmt.Errorf("admin-redesign probe: GET /admin/api/config: the literal provider apiKey leaked into the redacted response: %s", configBody)
	}

	// (7) consumers: ar-alice's source is "inline" (Users.Inline, never
	// Users.File, in this probe's own config).
	var consumers adminRedesignConsumersResp
	if _, err := adminRedesignGetJSON(handler, "/admin/api/consumers", adminRedesignAdminAPIKey, &consumers); err != nil {
		return err
	}
	consumersFound := false
	for _, u := range consumers.Users {
		if u.Name == "ar-alice" {
			consumersFound = true
			if u.Source != "inline" {
				return fmt.Errorf("admin-redesign probe: GET /admin/api/consumers: ar-alice.source = %q, want %q", u.Source, "inline")
			}
		}
	}
	if !consumersFound {
		return fmt.Errorf("admin-redesign probe: GET /admin/api/consumers: no user entry named ar-alice")
	}
	if len(consumers.Groups) == 0 || len(consumers.Groups[0].VisibleModels) == 0 ||
		consumers.Groups[0].VisibleModels[0].ID == "" || consumers.Groups[0].VisibleModels[0].Kind == "" {
		return fmt.Errorf("admin-redesign probe: GET /admin/api/consumers: groups = %+v, want visibleModels with id and kind", consumers.Groups)
	}

	// (8) cache hit increments the total chit series — the second
	// (hit) chat request above.
	var chitSeries adminRedesignSeriesResp
	if _, err := adminRedesignGetJSON(handler, "/admin/api/usage/series?scope=total&metric=chit&window=day&span=1", adminRedesignAdminAPIKey, &chitSeries); err != nil {
		return err
	}
	if len(chitSeries.Series) != 1 || len(chitSeries.Series[0].Points) != 1 || chitSeries.Series[0].Points[0] < 1 {
		return fmt.Errorf("admin-redesign probe: GET /admin/api/usage/series?metric=chit: %+v, want exactly one series/point with a value >= 1 after a cache hit", chitSeries.Series)
	}

	return nil
}
