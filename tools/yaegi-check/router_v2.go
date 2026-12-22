// This file adds the smart router v2 probes: calibration (live mode), adaptive
// selection and the saturation downgrade, interpreted under Yaegi.
//
// They build their OWN Gateway (own config, own upstreams) so the learning
// counters start at zero and the shared harness's traffic cannot skew them.
// Calibration offsets and bandit arms refresh on the router learner's 60 s
// ticker (routerLearnInterval, not configurable), so the probe seeds both from
// real traffic, waits for one tick, and then asserts the routing change.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/traefik/yaegi/interp"
)

const (
	rv2UserKey  = "sk-rv2-user"  // #nosec G101 -- test fixture literal, not a real credential
	rv2AdminKey = "sk-rv2-admin" // #nosec G101 -- test fixture literal, not a real credential

	rv2Calib = "rv2-calib"
	rv2Adapt = "rv2-adapt"
	rv2Sat   = "rv2-sat"
	rv2Aff   = "rv2-aff"
	rv2Fail  = "rv2-toolfail"
	rv2Cap   = "rv2-lengthcut"
	rv2First = "rv2-firstoutput"
	rv2Drop  = "rv2-dropped"
	rv2Leave = "rv2-leave"

	// rv2Ask scores 151 under the default v1 weights: below the rv2-calib t1 minScore (200)
	// until calibration lowers that threshold by 100, and 51 points above the rv2-sat t1 minScore.
	rv2Ask = "write a function in python that reverses a linked list and explain the complexity"

	rv2Seeds        = 60
	rv2CalibDelta   = 100
	rv2AdaptChecks  = 25
	rv2AffLoops     = 30
	rv2AffSteps     = 6
	rv2LearnWait    = 100 * time.Second
	rv2PollEvery    = time.Second
	rv2HoldArrival  = 5 * time.Second
	rv2GoodBody     = `{"id":"c","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`
	rv2EmptyBody    = `{"id":"c","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":0}}`
	rv2CutBody      = `{"id":"c","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"part"},"finish_reason":"length"}],"usage":{"prompt_tokens":3,"completion_tokens":1500}}`
	rv2HoldProvider = "rv2-hold"
	rv2Measure      = "rv2-measure"
	rv2Think        = "rv2-think"
	rv2Silence      = 1500 * time.Millisecond
)

// rv2Upstream answers every request with body.
func rv2Upstream(body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
}

// rv2Hold is an upstream that parks requests until released, so a provider shows in-flight load.
type rv2Hold struct {
	srv     *httptest.Server
	arrived chan struct{}
	release chan struct{}
	block   atomic.Bool
}

func newRV2Hold() *rv2Hold {
	h := &rv2Hold{arrived: make(chan struct{}, 4), release: make(chan struct{})}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.block.Load() {
			h.arrived <- struct{}{}
			select {
			case <-h.release:
			case <-r.Context().Done():
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(rv2GoodBody))
	}))
	return h
}

func rv2Post(handler http.Handler, model, text string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"`+model+`","messages":[{"role":"user","content":"`+text+`"}]}`,
	))
	req.Header.Set("Authorization", "Bearer "+rv2UserKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func rv2Metrics(handler http.Handler) string {
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer "+rv2AdminKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Body.String()
}

// rv2Sample returns the value of the first metrics line that starts with prefix, and whether one exists.
func rv2Sample(body, prefix string) (int, bool) {
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		v, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, prefix)))
		if err == nil {
			return v, true
		}
	}
	return 0, false
}

func newRouterV2Handler(i *interp.Interpreter, pkgName, cfgJSON string) (http.Handler, error) {
	cfgVal, err := i.Eval(pkgName + ".CreateConfig()")
	if err != nil {
		return nil, fmt.Errorf("router v2 probe: call %s.CreateConfig() under yaegi: %w", pkgName, err)
	}
	if !cfgVal.CanInterface() {
		return nil, fmt.Errorf("router v2 probe: %s.CreateConfig() result cannot be used via reflect.Value.Interface", pkgName)
	}
	if err = json.Unmarshal([]byte(cfgJSON), cfgVal.Interface()); err != nil {
		return nil, fmt.Errorf("router v2 probe: decode its own config into the interpreted Config: %w", err)
	}
	newVal, err := i.Eval(pkgName + ".New")
	if err != nil {
		return nil, fmt.Errorf("router v2 probe: resolve %s.New under yaegi: %w", pkgName, err)
	}
	if newVal.Kind() != reflect.Func {
		return nil, fmt.Errorf("router v2 probe: %s.New is not a function (kind %s)", pkgName, newVal.Kind())
	}
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	results := newVal.Call([]reflect.Value{
		reflect.ValueOf(context.Background()),
		reflect.ValueOf(next),
		cfgVal,
		reflect.ValueOf("llmgw-check-router-v2"),
	})
	if len(results) != 2 {
		return nil, fmt.Errorf("router v2 probe: %s.New returned %d values, want 2 (http.Handler, error)", pkgName, len(results))
	}
	if errVal := results[1]; !errVal.IsNil() {
		return nil, fmt.Errorf("router v2 probe: %s.New returned an error: %v", pkgName, errVal.Interface())
	}
	handler, ok := results[0].Interface().(http.Handler)
	if !ok || handler == nil {
		return nil, fmt.Errorf("router v2 probe: %s.New's returned value is not a usable http.Handler", pkgName)
	}
	return handler, nil
}

func rv2ProviderJSON(name, url string) string {
	return `"` + name + `":{"type":"openai","baseUrl":"` + url + `","apiKey":"sk-up","models":["m"]}`
}

func rv2Config(urls map[string]string) string {
	providers := make([]string, 0, len(urls))
	for name, url := range urls {
		providers = append(providers, rv2ProviderJSON(name, url))
	}
	return `{"providers":{` + strings.Join(providers, ",") + `},` +
		`"groups":{"rv2g":{}},` +
		`"users":{"inline":[{"name":"rv2-user","group":"rv2g","apiKey":"` + rv2UserKey + `"},{"name":"rv2-admin","group":"rv2g","apiKey":"` + rv2AdminKey + `","admin":true}]},` +
		`"admin":{"enabled":true},"metrics":{"enabled":true},` +
		`"concurrencyAutodetect":true,"maxConcurrency":1,"requestLog":{"router":true},` +
		`"smartRouters":{` +
		`"` + rv2Calib + `":{"calibration":{"mode":"live","step":` + strconv.Itoa(rv2CalibDelta) + `,"minSamples":50},"tiers":[{"name":"t0","minScore":0,"models":["rv2-low/m"]},{"name":"t1","minScore":200,"models":["rv2-hi/m"]}]},` +
		`"` + rv2Adapt + `":{"selection":"adaptive","adaptive":{"explorePct":0},"tiers":[{"name":"t0","minScore":0,"models":["rv2-good/m","rv2-flaky/m"]}]},` +
		`"` + rv2Aff + `":{"selection":"adaptive","adaptive":{"explorePct":0},"classifier":"v2","session":{"enabled":true},"tiers":[{"name":"t0","minScore":0,"models":["rv2-fast/m","rv2-hi/m"]}]},` +
		`"` + rv2Fail + `":{"classifier":"v2","session":{"enabled":true},"tiers":[{"name":"t0","minScore":0,"models":["rv2-fast/m"]},{"name":"t1","minScore":900,"models":["rv2-hi/m"]}]},` +
		`"` + rv2Cap + `":{"classifier":"v2","session":{"enabled":true},"tiers":[{"name":"t0","minScore":0,"models":["rv2-cut/m"]},{"name":"t1","minScore":900,"models":["rv2-hi/m"]}]},` +
		`"` + rv2First + `":{"firstByteTimeout":"1s","firstOutputDeadline":true,"tiers":[{"name":"t0","minScore":0,"models":["rv2-stuck/m","rv2-hi/m"]}]},` +
		`"` + rv2Measure + `":{"firstByteTimeout":"1s","tiers":[{"name":"t0","minScore":0,"models":["rv2-stuck/m","rv2-hi/m"]}]},` +
		`"` + rv2Think + `":{"firstByteTimeout":"1s","firstOutputDeadline":true,"tiers":[{"name":"t0","minScore":0,"models":["rv2-think/m","rv2-hi/m"]}]},` +
		`"` + rv2Drop + `":{"firstByteTimeout":"5s","firstOutputDeadline":true,"tiers":[{"name":"t0","minScore":0,"models":["rv2-drop/m","rv2-hi/m"]}]},` +
		`"` + rv2Leave + `":{"tiers":[{"name":"t0","minScore":0,"models":["rv2-leave/m"]}]},` +
		`"` + rv2Sat + `":{"saturationDowngrade":true,"tiers":[{"name":"t0","minScore":0,"models":["rv2-fast/m"]},{"name":"t1","minScore":100,"models":["` + rv2HoldProvider + `/m"]}]}}}`
}

// exerciseRouterV2 runs the calibration, adaptive-selection and saturation-downgrade probes against one
// dedicated interpreted Gateway.
func exerciseRouterV2(i *interp.Interpreter, pkgName string) error {
	good, empty := rv2Upstream(rv2GoodBody), rv2Upstream(rv2EmptyBody)
	cut := rv2Upstream(rv2CutBody)
	stuck := rv2StuckStream()
	defer stuck.Close()
	drop := rv2DroppingStream()
	defer drop.Close()
	think := rv2ThinkingStream()
	defer think.Close()
	finished := rv2FinishedStream()
	defer finished.Close()
	hold := newRV2Hold()
	defer cut.Close()
	defer good.Close()
	defer empty.Close()
	defer hold.srv.Close()

	handler, err := newRouterV2Handler(i, pkgName, rv2Config(map[string]string{
		"rv2-low": empty.URL, "rv2-hi": good.URL, "rv2-good": good.URL, "rv2-flaky": empty.URL,
		"rv2-fast": good.URL, "rv2-cut": cut.URL, "rv2-stuck": stuck.URL, "rv2-drop": drop.URL, "rv2-think": think.URL, "rv2-leave": finished.URL, rv2HoldProvider: hold.srv.URL,
	}))
	if err != nil {
		return err
	}
	if err := exerciseRouterSaturation(handler, hold); err != nil {
		return err
	}
	if err := exerciseRouterAffinity(i, handler); err != nil {
		return err
	}
	if err := exerciseRouterLengthCut(handler); err != nil {
		return err
	}
	if err := exerciseRouterFirstOutput(handler); err != nil {
		return err
	}
	if err := exerciseRouterDroppedStream(i, handler); err != nil {
		return err
	}
	if err := exerciseRouterDeadlineOff(handler); err != nil {
		return err
	}
	if err := exerciseRouterSilentThinking(handler); err != nil {
		return err
	}
	if err := exerciseRouterClientLeaves(handler); err != nil {
		return err
	}
	return exerciseRouterLearning(handler)
}

// exerciseRouterAffinity runs tool loops over two equal candidates: each loop stays on one of them, and
// the first requests reach both.
func exerciseRouterAffinity(i *interp.Interpreter, handler http.Handler) error {
	first := make(map[string]int)
	for loop := 0; loop < rv2AffLoops; loop++ {
		msgs := `{"role":"user","content":"list the files"}`
		served := ""
		for step := 0; step < rv2AffSteps; step++ {
			body := `{"model":"` + rv2Aff + `","metadata":{"user_id":"loop-` + strconv.Itoa(loop) + `"},"messages":[` + msgs + `]}`
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+rv2UserKey)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			got := rec.Header().Get("X-Llmgw-Routed-Model")
			if rec.Code != http.StatusOK || (step > 0 && got != served) {
				return fmt.Errorf("router %q loop %d step %d: status=%d routed=%q, want 200 %q", rv2Aff, loop, step, rec.Code, got, served)
			}
			served = got
			id := "c" + strconv.Itoa(step)
			msgs += `,{"role":"assistant","content":null,"tool_calls":[{"id":"` + id + `","type":"function","function":{"name":"ls","arguments":"{}"}}]},{"role":"tool","tool_call_id":"` + id + `","content":"a.go"}`
		}
		first[served]++
	}
	if len(first) != 2 {
		return fmt.Errorf("router %q: first requests reached %v, want both candidates", rv2Aff, first)
	}
	line, err := rv2LogLine(i, handler, rv2Aff)
	if err != nil {
		return err
	}
	for _, want := range []string{`"router":{"sessionHash":"`, `"askHash":"`, `"margin":`, `"score":`, `"cachedPromptTokens":0`} {
		if !strings.Contains(line, want) {
			return fmt.Errorf("router %q request log: %q lacks %q", rv2Aff, line, want)
		}
	}
	fmt.Println("yaegi-check: requestLog.router added the routing facts to the log line under the interpreter")
	if err := exerciseRouterToolFail(handler); err != nil {
		return err
	}
	fmt.Printf("yaegi-check: loop affinity kept %d tool loops of %d steps on one candidate each, over both candidates, under the interpreter\n", rv2AffLoops, rv2AffSteps)
	return nil
}

// exerciseRouterSaturation parks one request on rv2-hold's only slot, so tier t1 of rv2-sat is saturated:
// a score-routed request starts one tier down, and returns to t1 once the slot frees.
func exerciseRouterSaturation(handler http.Handler, hold *rv2Hold) error {
	rec := rv2Post(handler, rv2Sat, rv2Ask)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Llmgw-Router-Tier") != "t1" || rec.Header().Get("X-Llmgw-Router-Downgraded") != "" {
		return fmt.Errorf("router %q unsaturated: status=%d tier=%q downgraded=%q, want 200 t1 and no downgrade header", rv2Sat, rec.Code, rec.Header().Get("X-Llmgw-Router-Tier"), rec.Header().Get("X-Llmgw-Router-Downgraded"))
	}

	hold.block.Store(true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		rv2Post(handler, rv2HoldProvider+"/m", "hold")
	}()
	select {
	case <-hold.arrived:
	case <-time.After(rv2HoldArrival):
		close(hold.release)
		return fmt.Errorf("router %q: the parked request never reached the %s upstream", rv2Sat, rv2HoldProvider)
	}

	rec = rv2Post(handler, rv2Sat, rv2Ask)
	downgraded := rec.Code == http.StatusOK && rec.Header().Get("X-Llmgw-Router-Tier") == "t0" && rec.Header().Get("X-Llmgw-Router-Downgraded") == "t1"
	body := rv2Metrics(handler)
	close(hold.release)
	<-done
	hold.block.Store(false)
	if !downgraded {
		return fmt.Errorf("router %q saturated: status=%d tier=%q downgraded=%q, want 200 t0 downgraded from t1", rv2Sat, rec.Code, rec.Header().Get("X-Llmgw-Router-Tier"), rec.Header().Get("X-Llmgw-Router-Downgraded"))
	}
	want := `llmgateway_router_requests_total{router="` + rv2Sat + `",tier="t0",reason="saturated"} `
	if n, ok := rv2Sample(body, want); !ok || n != 1 {
		return fmt.Errorf("GET /metrics: %q = %d (found %v), want 1", want, n, ok)
	}

	rec = rv2Post(handler, rv2Sat, rv2Ask)
	if rec.Header().Get("X-Llmgw-Router-Tier") != "t1" || rec.Header().Get("X-Llmgw-Router-Downgraded") != "" {
		return fmt.Errorf("router %q after the slot freed: tier=%q downgraded=%q, want t1 and no downgrade header", rv2Sat, rec.Header().Get("X-Llmgw-Router-Tier"), rec.Header().Get("X-Llmgw-Router-Downgraded"))
	}
	fmt.Println("yaegi-check: saturated tier t1 downgraded a score-routed request to t0 with the downgrade header and counter, and routed back to t1 once the slot freed under the interpreter")
	return nil
}

// exerciseRouterToolFail repeats a tool result in one session: a search hit stays on t0, and a shell
// failure climbs to t1.
func exerciseRouterToolFail(handler http.Handler) error {
	for _, c := range []struct{ user, result, tier string }{
		{"tf-hit", `"errors.go:42: return fmt.Errorf(\"error: %w\", err)"`, "t0"},
		{"tf-bad", `"bash: line 1: foo: command not found"`, "t1"},
		{"tf-blocks-hit", `[{"type":"text","text":"a.go"}]`, "t0"},
		{"tf-blocks-bad", `[{"type":"text","text":"a.go"},{"type":"text","text":"bash: line 1: foo: command not found"}]`, "t1"},
	} {
		msgs := `{"role":"user","content":"list the files"}`
		tier := ""
		for step := 0; step < rv2AffSteps; step++ {
			id := "c" + strconv.Itoa(step)
			msgs += `,{"role":"assistant","content":null,"tool_calls":[{"id":"` + id + `","type":"function","function":{"name":"g","arguments":"{}"}}]},{"role":"tool","tool_call_id":"` + id + `","content":` + c.result + `}`
			body := `{"model":"` + rv2Fail + `","metadata":{"user_id":"` + c.user + `"},"messages":[` + msgs + `]}`
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+rv2UserKey)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				return fmt.Errorf("router %q %s step %d: status=%d body=%s", rv2Fail, c.user, step, rec.Code, rec.Body.String())
			}
			tier = rec.Header().Get("X-Llmgw-Router-Tier")
		}
		if tier != c.tier {
			return fmt.Errorf("router %q %s: tier=%q after %d steps, want %q", rv2Fail, c.user, tier, rv2AffSteps, c.tier)
		}
	}
	fmt.Println("yaegi-check: a repeated search hit stayed on t0 and a repeated shell failure climbed to t1, as a string and as text blocks, under the interpreter")
	return nil
}

// exerciseRouterLengthCut cuts every t0 answer at 1500 tokens: the next ask stays on t0 only when
// the client set that cap.
func exerciseRouterLengthCut(handler http.Handler) error {
	for _, c := range []struct{ user, limit, tier string }{
		{"cut-capped", `"max_tokens":1500,`, "t0"},
		{"cut-free", "", "t1"},
	} {
		msgs := `{"role":"user","content":"hi"}`
		tier := ""
		for turn := 0; turn < 2; turn++ {
			body := `{"model":"` + rv2Cap + `",` + c.limit + `"metadata":{"user_id":"` + c.user + `"},"messages":[` + msgs + `]}`
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+rv2UserKey)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				return fmt.Errorf("router %q %s turn %d: status=%d body=%s", rv2Cap, c.user, turn, rec.Code, rec.Body.String())
			}
			tier = rec.Header().Get("X-Llmgw-Router-Tier")
			msgs += `,{"role":"assistant","content":"part"},{"role":"user","content":"and again"}`
		}
		if tier != c.tier {
			return fmt.Errorf("router %q %s: tier=%q on the next ask, want %q", rv2Cap, c.user, tier, c.tier)
		}
	}
	fmt.Println("yaegi-check: a cut at the client's cap stayed on t0 and a cut without a cap climbed to t1 under the interpreter")
	return nil
}

// rv2StuckStream sends a role-only event at once and then no output until the caller leaves.
func rv2StuckStream() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"stuck\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(rv2HoldArrival):
		}
	}))
}

// exerciseRouterFirstOutput checks that the deadline fires on a role-only stream and that the client
// gets the next model's answer only.
func exerciseRouterFirstOutput(handler http.Handler) error {
	body := `{"model":"` + rv2First + `","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+rv2UserKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if got := rec.Header().Get("X-Llmgw-Routed-Model"); rec.Code != http.StatusOK || got != "rv2-hi/m" || strings.Contains(rec.Body.String(), "stuck") {
		return fmt.Errorf("router %q: status=%d routed=%q body=%q, want 200 from rv2-hi/m without the first attempt", rv2First, rec.Code, got, rec.Body.String())
	}
	fmt.Println("yaegi-check: a role-only stream missed the first-output deadline and failed over with nothing sent, under the interpreter")
	return nil
}

// rv2DroppingStream sends a role-only event and then drops the connection.
func rv2DroppingStream() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"dropped\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		panic(http.ErrAbortHandler)
	}))
}

// exerciseRouterDroppedStream checks that a stream that drops before any output fails over and is not billed.
func exerciseRouterDroppedStream(i *interp.Interpreter, handler http.Handler) error {
	var rec *httptest.ResponseRecorder
	line, err := rv2Logged(i, func() { rec = rv2Stream(handler, rv2Drop) })
	if err != nil {
		return err
	}
	if got := rec.Header().Get("X-Llmgw-Routed-Model"); rec.Code != http.StatusOK || got != "rv2-hi/m" || strings.Contains(rec.Body.String(), "dropped") {
		return fmt.Errorf("router %q: status=%d routed=%q body=%q, want 200 from rv2-hi/m without the first attempt", rv2Drop, rec.Code, got, rec.Body.String())
	}
	// The second model answers without a stream and reports 3 prompt tokens.
	if !strings.Contains(line, `"promptTokens":3,`) {
		return fmt.Errorf("router %q: %q bills more than the answer's 3 prompt tokens", rv2Drop, line)
	}
	fmt.Println("yaegi-check: a stream that dropped before any output failed over and cost nothing, under the interpreter")
	return nil
}

// exerciseRouterDeadlineOff checks that without firstOutputDeadline the role event goes out as before.
func exerciseRouterDeadlineOff(handler http.Handler) error {
	rec := rv2Stream(handler, rv2Measure)
	if got := rec.Header().Get("X-Llmgw-Routed-Model"); rec.Code != http.StatusOK || got != "rv2-stuck/m" || !strings.Contains(rec.Body.String(), "stuck") {
		return fmt.Errorf("router %q: status=%d routed=%q body=%q, want the role event of rv2-stuck/m", rv2Measure, rec.Code, got, rec.Body.String())
	}
	fmt.Println("yaegi-check: without firstOutputDeadline a role-only stream reached the client, under the interpreter")
	return nil
}

// rv2ThinkingStream opens a thinking block and stays silent for longer than the deadline.
func rv2ThinkingStream() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"content_block_start\",\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(rv2Silence):
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}
	}))
}

func exerciseRouterSilentThinking(handler http.Handler) error {
	rec := rv2Stream(handler, rv2Think)
	if got := rec.Header().Get("X-Llmgw-Routed-Model"); rec.Code != http.StatusOK || got != "rv2-think/m" {
		return fmt.Errorf("router %q: status=%d routed=%q, want 200 from rv2-think/m", rv2Think, rec.Code, got)
	}
	fmt.Println("yaegi-check: a silent thinking block met the first-output deadline, under the interpreter")
	return nil
}

func rv2Stream(handler http.Handler, model string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"`+model+`","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+rv2UserKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// rv2FinishedStream sends an answer and its finish reason, then holds the stream open.
func rv2FinishedStream() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(rv2HoldArrival):
		}
	}))
}

// rv2Leaver cancels its request as soon as the finish reason arrives.
type rv2Leaver struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (l rv2Leaver) Write(b []byte) (int, error) {
	n, err := l.ResponseRecorder.Write(b)
	if strings.Contains(string(b), "\"finish_reason\"") {
		l.cancel()
	}
	return n, err
}

// exerciseRouterClientLeaves checks that leaving after the finish reason counts as ok.
func exerciseRouterClientLeaves(handler http.Handler) error {
	body := `{"model":"` + rv2Leave + `","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+rv2UserKey)
	handler.ServeHTTP(rv2Leaver{httptest.NewRecorder(), cancel}, req)
	for _, line := range strings.Split(rv2Metrics(handler), "\n") {
		if strings.Contains(line, `router="`+rv2Leave+`"`) && strings.Contains(line, `outcome="ok"`) {
			fmt.Println("yaegi-check: a client that left after the finish reason counted as ok under the interpreter")
			return nil
		}
	}
	return fmt.Errorf("router %q: no ok outcome after the client left", rv2Leave)
}

// rv2LogLine sends one request to model and returns what the interpreted gateway wrote to stderr.
func rv2LogLine(i *interp.Interpreter, handler http.Handler, model string) (string, error) {
	return rv2Logged(i, func() { rv2Post(handler, model, "hi") })
}

// rv2Logged returns what the interpreted gateway wrote to stderr while send ran.
func rv2Logged(i *interp.Interpreter, send func()) (string, error) {
	logs, err := os.CreateTemp("", "llmgw-rv2-*.log")
	if err != nil {
		return "", err
	}
	defer os.Remove(logs.Name()) //nolint:errcheck // best-effort cleanup of a temp file

	// The interpreter holds its own os.Stderr, so the swap must happen inside it.
	// A second call finds the import in place.
	if _, err = i.Eval(`import rv2os "os"`); err != nil && !strings.Contains(err.Error(), "redeclared") {
		return "", err
	}
	stderr, err := i.Eval("rv2os.Stderr")
	if err != nil || !stderr.CanSet() {
		return "", fmt.Errorf("router v2 probe: cannot redirect the interpreted os.Stderr: %v", err)
	}
	previous := reflect.ValueOf(stderr.Interface())
	stderr.Set(reflect.ValueOf(logs))
	send()
	stderr.Set(previous)
	if err = logs.Close(); err != nil {
		return "", err
	}
	out, err := os.ReadFile(logs.Name())
	return string(out), err
}

// exerciseRouterLearning seeds calibration counters (tier t0 answers empty, which counts as bad) and bandit
// arms (one good and one empty-answer candidate) with real traffic, waits for the learner's tick, and checks
// that the calibrated threshold now sends the ask to t1 and that adaptive selection always leads with the
// good candidate.
func exerciseRouterLearning(handler http.Handler) error {
	for n := 0; n < rv2Seeds; n++ {
		if rec := rv2Post(handler, rv2Calib, rv2Ask); rec.Code != http.StatusOK || rec.Header().Get("X-Llmgw-Router-Tier") != "t0" {
			return fmt.Errorf("router %q seed %d: status=%d tier=%q, want 200 t0", rv2Calib, n, rec.Code, rec.Header().Get("X-Llmgw-Router-Tier"))
		}
		if rec := rv2Post(handler, rv2Adapt, "hi"); rec.Code != http.StatusOK {
			return fmt.Errorf("router %q seed %d: status=%d body=%s", rv2Adapt, n, rec.Code, rec.Body.String())
		}
	}

	gauge := `llmgateway_router_calibration_delta{router="` + rv2Calib + `",tier="t1",mode="live"} `
	deadline := time.Now().Add(rv2LearnWait)
	var delta int
	var ok bool
	for time.Now().Before(deadline) {
		if delta, ok = rv2Sample(rv2Metrics(handler), gauge); ok && delta != 0 {
			break
		}
		time.Sleep(rv2PollEvery)
	}
	if delta != rv2CalibDelta {
		return fmt.Errorf("GET /metrics: %q = %d (found %v) after %s, want %d from %d bad answers", gauge, delta, ok, rv2LearnWait, rv2CalibDelta, rv2Seeds)
	}
	if rec := rv2Post(handler, rv2Calib, rv2Ask); rec.Header().Get("X-Llmgw-Router-Tier") != "t1" {
		return fmt.Errorf("router %q after calibration: tier=%q, want t1 (threshold 200 lowered by %d to 100, ask scores 151)", rv2Calib, rec.Header().Get("X-Llmgw-Router-Tier"), rv2CalibDelta)
	}

	for n := 0; n < rv2AdaptChecks; n++ {
		rec := rv2Post(handler, rv2Adapt, "hi")
		if got := rec.Header().Get("X-Llmgw-Routed-Model"); rec.Code != http.StatusOK || got != "rv2-good/m" {
			return fmt.Errorf("router %q adaptive check %d: status=%d routed=%q, want 200 rv2-good/m first every time", rv2Adapt, n, rec.Code, got)
		}
	}
	fmt.Printf("yaegi-check: live calibration lowered the t1 threshold by %d after %d bad answers and moved the ask to t1; adaptive selection led with the good candidate %d of %d times under the interpreter\n", rv2CalibDelta, rv2Seeds, rv2AdaptChecks, rv2AdaptChecks)
	return nil
}
