// Command yaegi-check mirrors the Plugin Catalog analyzer (piceus): it
// interprets the plugin under Yaegi, decodes .traefik.yml testData, calls
// CreateConfig and New, and sends real requests through the handler. Any
// failure exits non-zero.
//
// It is a separate module so that yaegi never becomes a plugin dependency. The
// only non-stdlib runtime dependency of the plugin is oss-telemetry, vendored
// so Yaegi can resolve it.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/traefik/yaegi/interp"
	"github.com/traefik/yaegi/stdlib"
)

// testDataUserAPIKey and testDataWantModel come from .traefik.yml testData.
// attemptAccountingAdminAPIKey is an extra admin user added by run().
//
// The slow provider and short request deadline prove that recordProviderAttempt
// classifies a deadline as a failure when interpreted: an interpreted interface
// can fail to match a compiled value's methods, which go test does not show
// (matchesSentinel, limits.go).
const (
	testDataUserAPIKey           = "test-user-key"
	testDataWantModel            = "gpt-test"
	attemptAccountingAdminAPIKey = "sk-admin1"
	slowProviderName             = "slow"
	slowProviderModel            = "gpt-test"
	slowUpstreamSleep            = 600 * time.Millisecond
	slowRequestDeadline          = 60 * time.Millisecond
	// yaegiMetaContextTokens is a string because it is spliced into
	// attemptAccountingOverride's JSON text.
	yaegiMetaContextTokens = "128000"
)

// The timeout provider has requestTimeout "80ms" against 600ms of upstream
// silence. It proves the gateway's own adapter timeout interpreted, with no
// client deadline.
const (
	timeoutProviderName = "hungtimeout"
	// A unique model id: with "gpt-test" this hung provider could win the bare
	// id and break other probes.
	timeoutProviderModel          = "gpt-timeout-test"
	timeoutProviderRequestTimeout = "80ms"
	timeoutUpstreamSleep          = 600 * time.Millisecond
	// timeoutProbeMaxWait is far below the upstream's sleep, so a pass means
	// the timeout aborted the request.
	timeoutProbeMaxWait = 3 * time.Second
)

// The hung-body provider sends headers and then stalls, so only the body
// watchdog (watchdogBody, timeout.go) can abort it.
const (
	hungBodyProviderName = "hungbody"
	// hungBodyProviderModel is unique, as timeoutProviderModel is.
	hungBodyProviderModel          = "gpt-bodystall-test"
	hungBodyProviderRequestTimeout = "80ms"
	hungBodyUpstreamSleep          = 600 * time.Millisecond
)

// provenanceEst*: an upstream that answers 200 with no "usage", so accounting
// estimates it. This proves the estimate and the provenance metrics
// interpreted.
const (
	provenanceEstProviderName = "provenance-est"
	// provenanceEstProviderModel is unique, as timeoutProviderModel is.
	provenanceEstProviderModel = "gpt-provenance-est-test"
)

// excludedTopLevelDirs are left out of the GOPATH copy. vendor/ is copied
// because Yaegi resolves oss-telemetry from it. webui/ is excluded: its
// node_modules is huge and holds a stray .go file.
var excludedTopLevelDirs = map[string]bool{
	"tools":        true,
	"integration":  true,
	".superpowers": true,
	"docs":         true,
	".git":         true,
	"webui":        true,
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "yaegi-check: FAIL:", err)
		os.Exit(1)
	}
	fmt.Println("yaegi-check: OK")
}

// run copies the plugin into a temporary GOPATH, interprets it and exercises
// the handler. args: repo root, default ".".
func run() error {
	repoRoot := "."
	if len(os.Args) > 1 {
		repoRoot = os.Args[1]
	}
	repoRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return fmt.Errorf("resolve repo root: %w", err)
	}

	modulePath, err := readModulePath(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		return fmt.Errorf("read module path: %w", err)
	}

	gopath, err := os.MkdirTemp("", "llmgw-yaegi-check-*")
	if err != nil {
		return fmt.Errorf("create temp GOPATH: %w", err)
	}
	defer os.RemoveAll(gopath) //nolint:errcheck // best-effort cleanup of a temp dir

	pkgDir := filepath.Join(gopath, "src", modulePath)
	if err = copyRepoSource(repoRoot, pkgDir); err != nil {
		return fmt.Errorf("copy repo source into GOPATH: %w", err)
	}

	// Disable telemetry before interpreting: stampReleaseVersion makes New
	// reach the telemetry call, which would ping the public endpoint. Set both
	// variables so a rename upstream cannot re-enable it.
	if err = os.Setenv("DO_NOT_TRACK", "1"); err != nil {
		return fmt.Errorf("set DO_NOT_TRACK: %w", err)
	}
	if err = os.Setenv("OSS_TELEMETRY_DISABLED", "1"); err != nil {
		return fmt.Errorf("set OSS_TELEMETRY_DISABLED: %w", err)
	}
	if err = stampReleaseVersion(pkgDir); err != nil {
		return fmt.Errorf("stamp a release version into the interpreted copy: %w", err)
	}

	pkgName, err := readPackageName(pkgDir)
	if err != nil {
		return fmt.Errorf("read plugin package name: %w", err)
	}

	i := interp.New(interp.Options{GoPath: gopath})
	if err = i.Use(stdlib.Symbols); err != nil {
		return fmt.Errorf("interp.Use(stdlib.Symbols): %w", err)
	}
	if _, err = i.Eval(`import "` + modulePath + `"`); err != nil {
		return fmt.Errorf("import plugin package under yaegi: %w", err)
	}

	cfgVal, err := i.Eval(pkgName + ".CreateConfig()")
	if err != nil {
		return fmt.Errorf("call %s.CreateConfig() under yaegi: %w", pkgName, err)
	}
	if !cfgVal.CanInterface() {
		return fmt.Errorf("%s.CreateConfig() result cannot be used via reflect.Value.Interface", pkgName)
	}

	testData, err := extractTraefikYAMLTestData(filepath.Join(repoRoot, ".traefik.yml"))
	if err != nil {
		return fmt.Errorf("extract .traefik.yml testData: %w", err)
	}
	testDataJSON, err := json.Marshal(testData)
	if err != nil {
		return fmt.Errorf("marshal testData: %w", err)
	}
	if err = json.Unmarshal(testDataJSON, cfgVal.Interface()); err != nil {
		return fmt.Errorf("decode .traefik.yml testData into the interpreted Config: %w", err)
	}

	// A second Unmarshal layers this override on testData: unmentioned fields
	// survive and maps merge by key, but providers.openai and the users.inline
	// slice are replaced, so "tester" is repeated.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqBody, _ := io.ReadAll(r.Body)
		if bytes.Contains(reqBody, []byte(`"stream":true`)) {
			writeFakeChatStream(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer upstream.Close()

	// slowUpstream never answers within slowRequestDeadline.
	slowUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(slowUpstreamSleep)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c2","object":"chat.completion","model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer slowUpstream.Close()

	// timeoutUpstream writes nothing for longer than the provider's
	// requestTimeout.
	timeoutUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(timeoutUpstreamSleep)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c4","object":"chat.completion","model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer timeoutUpstream.Close()

	// hungBodyUpstream sends headers, then nothing, past the requestTimeout.
	hungBodyUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		time.Sleep(hungBodyUpstreamSleep)
		_, _ = w.Write([]byte(`{"id":"c5","object":"chat.completion","model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer hungBodyUpstream.Close()

	// provenanceEstUpstream answers 200 with no "usage".
	provenanceEstUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"c-prov","object":"chat.completion","model":"` + provenanceEstProviderModel + `","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`))
	}))
	defer provenanceEstUpstream.Close()

	// eventsUpstreamErrorUpstream always 500s with no failover candidate, so
	// the 500 reaches the client.
	eventsUpstreamErrorUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"eventsprobe-upstream always fails","type":"server_error"}}`))
	}))
	defer eventsUpstreamErrorUpstream.Close()

	// mcpProbeUpstream answers tools/call with a body over
	// mcpBackendCallResponseMaxBytes, so errors.Is(err, errMCPResponseTooLarge)
	// runs interpreted.
	mcpProbeUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"`))
		chunk := bytes.Repeat([]byte("x"), 1<<20)
		for written := 0; written <= mcpProbeOversizeBytes; written += len(chunk) {
			if _, writeErr := w.Write(chunk); writeErr != nil {
				return
			}
		}
		_, _ = w.Write([]byte(`"}]}}`))
	}))
	defer mcpProbeUpstream.Close()
	// targetHealthDownUpstream is closed at once: only its unused URL is
	// needed, to drive the target unhealthy.
	targetHealthDownUpstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	targetHealthDownURL := targetHealthDownUpstream.URL
	targetHealthDownUpstream.Close()
	// targetHealthProbeOnlyUpstream answers "initialize" with a small result,
	// so the active probe succeeds. mcpProbeUpstream's body exceeds every cap,
	// so it can only fail.
	targetHealthProbeOnlyUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"federated","result":{"protocolVersion":"2025-11-25","capabilities":{}}}`))
	}))
	defer targetHealthProbeOnlyUpstream.Close()
	// anthropicProbeUpstream drives the /v1/messages passthrough interpreted. A
	// body with "make-it-fail" gets a 429 for the *providerHTTPError branch.
	anthropicProbeUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if bytes.Contains(raw, []byte("make-it-fail")) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`))
			return
		}
		if r.Header.Get("anthropic-version") == "" || r.Header.Get("x-api-key") == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"missing anthropic headers"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"msg_probe","type":"message","role":"assistant","model":"claude-upstream-real","content":[{"type":"text","text":"pong"}],"stop_reason":"end_turn","usage":{"input_tokens":7,"output_tokens":3}}`))
	}))
	defer anthropicProbeUpstream.Close()

	// Read the value from pricing_data_gen.go so the assertion survives `make
	// pricing-sync`.
	builtinLookupContextTokens, err := readBuiltinContextTokens(repoRoot, builtinLookupModelID)
	if err != nil {
		return fmt.Errorf("read builtin context tokens for %q from pricing_data_gen.go: %w", builtinLookupModelID, err)
	}

	// Breaker probe: /v1/models 401s until brkHealthy flips. brkModelsHits
	// proves that the open window stops discovery traffic.
	brkModelsHits := new(int64)
	brkHealthy := new(int64)
	brkUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/v1/models") {
			atomic.AddInt64(brkModelsHits, 1)
			if atomic.LoadInt64(brkHealthy) == 0 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"invalid api key","type":"invalid_request_error"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"brk-model"}]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c3","object":"chat.completion","model":"brk-model","choices":[],"usage":{}}`))
	}))
	defer brkUpstream.Close()

	// warmRetryUpstream 401s only the first /v1/models hit (New's warmFill), so
	// only the scheduled retry can succeed.
	warmRetryHits := new(int64)
	warmRetryUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/v1/models") {
			if atomic.AddInt64(warmRetryHits, 1) == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"message":"cold-start timeout","type":"invalid_request_error"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"warmretry-model"}]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c-warmretry","object":"chat.completion","model":"warmretry-model","choices":[],"usage":{}}`))
	}))
	defer warmRetryUpstream.Close()

	// Failover: two providers share one bare model id; A always 500s, B
	// answers.
	failoverAUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"failover-a is down","type":"server_error"}}`))
	}))
	defer failoverAUpstream.Close()
	failoverBHits := new(int64)
	failoverBUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(failoverBHits, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"c-failover","object":"chat.completion","model":"` + failoverModelID + `","choices":[{"index":0,"message":{"role":"assistant","content":"served by failover-b"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer failoverBUpstream.Close()

	// Group-aware bare winner: the group may use only bare-winner-b, so A must
	// never be hit.
	bareWinnerAHits := new(int64)
	bareWinnerAUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(bareWinnerAHits, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"bare-winner-a must never be reached by bareWinnerGroupName","type":"server_error"}}`))
	}))
	defer bareWinnerAUpstream.Close()
	bareWinnerBUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"c-bare-winner","object":"chat.completion","model":"` + bareWinnerModelID + `","choices":[{"index":0,"message":{"role":"assistant","content":"served by bare-winner-b"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer bareWinnerBUpstream.Close()

	// multiGroupB is reachable only through the user's personal grant, limited
	// to one model. A per-grant check must deny the other model; unioning
	// providers and models across grants would wrongly allow it.
	multiGroupBHits := new(int64)
	multiGroupBUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(multiGroupBHits, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"c-multi-group","object":"chat.completion","model":"` + multiGroupAllowedModelID + `","choices":[{"index":0,"message":{"role":"assistant","content":"served by multi-group-b"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer multiGroupBUpstream.Close()

	// multiGroupC and multiGroupSharedX share a bare model id with multiGroupB,
	// which sorts first but is granted only for another model; bareWinner must
	// skip it. multiGroupC also 500s chat completions to drive failover to
	// SharedX, and serves other paths for the passthroughPaths check.
	multiGroupCChatHits := new(int64)
	multiGroupCPassthroughHits := new(int64)
	multiGroupCUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			atomic.AddInt64(multiGroupCChatHits, 1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"multi-group-c chat completions always fails, forcing failover","type":"server_error"}}`))
			return
		}
		atomic.AddInt64(multiGroupCPassthroughHits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer multiGroupCUpstream.Close()
	multiGroupSharedXHits := new(int64)
	multiGroupSharedXUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			atomic.AddInt64(multiGroupSharedXHits, 1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"c-multi-group-shared-x","object":"chat.completion","model":"` + multiGroupSharedModelID + `","choices":[{"index":0,"message":{"role":"assistant","content":"served by multi-group-shared-x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer multiGroupSharedXUpstream.Close()

	// round3SharedUpstream must never be reached: both round3 cases deny first.
	round3PassthroughHits := new(int64)
	round3PassthroughUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(round3PassthroughHits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer round3PassthroughUpstream.Close()

	// failover.enabled defaults to false, so set it.

	// A user name with a quote, a backslash and a newline is legal config;
	// json.Marshal escapes it for the config document.
	trickyNameJSON, err := json.Marshal(metricsProbeTrickyUserName)
	if err != nil {
		return fmt.Errorf("marshal metrics escaping probe user name: %w", err)
	}

	attemptAccountingOverride := `{"rateLimitHeaders":true,"limitExemptKinds":["embedding","reranking"],"maxConcurrency":4,"concurrencyAutodetect":true,"failover":{"enabled":true},"breaker":{"failureThreshold":2,"openDuration":"3s","maxOpenDuration":"6s"},` +
		`"providers":{"openai":{"type":"openai","baseUrl":"` + upstream.URL + `","apiKey":"sk-up","models":["` + testDataWantModel + `","` + builtinLookupModelID + `"]},` +
		`"brk":{"type":"openai","baseUrl":"` + brkUpstream.URL + `","apiKey":"sk-up","discovery":true,"discoveryInterval":"1ms"},` +
		// No discoveryInterval override: the 1h default keeps request-driven
		// refresh from adding a hit, so only the warm-fill retry can.
		`"warmretry":{"type":"openai","baseUrl":"` + warmRetryUpstream.URL + `","apiKey":"sk-up","discovery":true},"` +
		slowProviderName + `":{"type":"openai","baseUrl":"` + slowUpstream.URL + `","apiKey":"sk-up","models":["` + slowProviderModel + `"]},` +
		// The requestTimeout probe provider.
		`"` + timeoutProviderName + `":{"type":"openai","baseUrl":"` + timeoutUpstream.URL + `","apiKey":"sk-up","requestTimeout":"` + timeoutProviderRequestTimeout + `","models":["` + timeoutProviderModel + `"]},` +
		// The stalled-body probe provider.
		`"` + hungBodyProviderName + `":{"type":"openai","baseUrl":"` + hungBodyUpstream.URL + `","apiKey":"sk-up","requestTimeout":"` + hungBodyProviderRequestTimeout + `","models":["` + hungBodyProviderModel + `"]},` +
		// The estimated-usage probe provider.
		`"` + provenanceEstProviderName + `":{"type":"openai","baseUrl":"` + provenanceEstUpstream.URL + `","apiKey":"sk-up","models":["` + provenanceEstProviderModel + `"]},` +
		// No failover candidate, so the upstream 500 reaches the client.
		`"` + eventsUpstreamErrorProviderName + `":{"type":"openai","baseUrl":"` + eventsUpstreamErrorUpstream.URL + `","apiKey":"sk-up","models":["` + eventsUpstreamErrorProviderModel + `"]},` +
		// routerProbeBadProvider and routerProbeOKProvider reuse the 500 and
		// 200 upstreams.
		`"` + routerProbeBadProvider + `":{"type":"openai","baseUrl":"` + eventsUpstreamErrorUpstream.URL + `","apiKey":"sk-up","models":["rp-bad"]},` +
		`"` + routerProbeOKProvider + `":{"type":"openai","baseUrl":"` + upstream.URL + `","apiKey":"sk-up","models":["rp-ok-a","rp-ok-b"]},` +
		// A real anthropic-type provider for the /v1/messages probes.
		`"anthropic":{"type":"anthropic","baseUrl":"` + anthropicProbeUpstream.URL + `","apiKey":"sk-anth","models":["claude-test"]},` + // #nosec G101 -- test fixture literal, not a real credential
		`"failover-a":{"type":"openai","baseUrl":"` + failoverAUpstream.URL + `","apiKey":"sk-up","models":["` + failoverModelID + `"]},` +
		`"failover-b":{"type":"openai","baseUrl":"` + failoverBUpstream.URL + `","apiKey":"sk-up","models":["` + failoverModelID + `"]},` +
		// Same id collision as failover-a/b, for the authorization check.
		`"bare-winner-a":{"type":"openai","baseUrl":"` + bareWinnerAUpstream.URL + `","apiKey":"sk-up","models":["` + bareWinnerModelID + `"]},` +
		`"bare-winner-b":{"type":"openai","baseUrl":"` + bareWinnerBUpstream.URL + `","apiKey":"sk-up","models":["` + bareWinnerModelID + `"]},` +
		// multi-group-b also lists the shared model id, so it is the
		// sorted-first bare-id owner.
		`"multi-group-b":{"type":"openai","baseUrl":"` + multiGroupBUpstream.URL + `","apiKey":"sk-up","models":["only","other","` + multiGroupSharedModelID + `"]},` +
		`"multi-group-c":{"type":"openai","baseUrl":"` + multiGroupCUpstream.URL + `","apiKey":"sk-up","models":["` + multiGroupSharedModelID + `"]},` +
		`"multi-group-shared-x":{"type":"openai","baseUrl":"` + multiGroupSharedXUpstream.URL + `","apiKey":"sk-up","models":["` + multiGroupSharedModelID + `"]},` +
		// No models list: passthrough authorization comes from groups alone.
		`"round3-shared":{"type":"openai","baseUrl":"` + round3PassthroughUpstream.URL + `","apiKey":"sk-up"}},` +
		// Map keys merge with testData's groups. Only the user's personal grant
		// names multi-group-b. multiGroupOps's passthroughPaths apply to its
		// own provider only and must not leak to multiGroupEng's.
		`"groups":{"` + bareWinnerGroupName + `":{"providers":["bare-winner-b"]},` +
		`"` + multiGroupEngGroupName + `":{"providers":["multi-group-shared-x"]},` +
		`"` + multiGroupOpsGroupName + `":{"providers":["multi-group-c"],"passthroughPaths":["` + multiGroupAllowedPathID + `"]},` +
		`"` + round3P1AGroupName + `":{"providers":["round3-shared"],"models":["` + round3ModelID + `"]},` +
		`"` + round3P1BGroupName + `":{"providers":["round3-shared"],"passthroughPaths":["v1/chat/completions"]},` +
		`"` + round3P2HomeGroupName + `":{"providers":["round3-alpha"]},` +
		`"` + round3P2FriendsGroupName + `":{"providers":["round3-shared"],"passthroughPaths":["v1/chat/completions"]},` +
		`"` + memberLimitsGroupName + `":{"memberLimits":{"requestsPerMinute":2,"pacing":{"startPct":50,"maxDelay":"20ms"}}},` +
		`"` + routerProbeDenyGroup + `":{"models":["` + routerProbeEscalating + `"]}},` +
		// One router escalates a failing tier 0; one uses hash selection.
		`"smartRouters":{"` + routerProbeEscalating + `":{"tiers":[{"name":"` + routerProbeTier0 + `","minScore":0,"models":["` + routerProbeBadProvider + `/rp-bad"]},{"name":"` + routerProbeTier1 + `","minScore":300,"models":["` + routerProbeOKProvider + `/rp-ok-a"]}]},` +
		`"` + routerProbeHashed + `":{"selection":"hash","tiers":[{"name":"rp-h0","minScore":0,"models":["` + routerProbeOKProvider + `/rp-ok-a","` + routerProbeOKProvider + `/rp-ok-b"]}]},` +
		`"` + routerProbeBalanced + `":{"selection":"balanced","tiers":[{"name":"rp-b0","minScore":0,"models":["` + routerProbeOKProvider + `/rp-ok-a","` + routerProbeOKProvider + `/rp-ok-b"]}]},` +
		`"` + routerProbePool + `":{"models":["` + routerProbeOKProvider + `/rp-ok-a","` + routerProbeOKProvider + `/rp-ok-b"]},` +
		`"` + routerProbeSession + `":{"classifier":"v2","session":{"enabled":true},"tiers":[{"name":"` + routerProbeTier0 + `","minScore":0,"models":["` + routerProbeBadProvider + `/rp-bad"]},{"name":"` + routerProbeTier1 + `","minScore":300,"models":["` + routerProbeOKProvider + `/rp-ok-b"]}]}},` +
		// modelMeta: an override for testDataWantModel; builtinLookupModelID
		// has none, so its context_window comes from builtinModelMetaTable;
		// free:true makes provenanceEstProviderModel free.
		`"modelMeta":{"` + testDataWantModel + `":{"contextTokens":` + yaegiMetaContextTokens + `,"inputCostPerMTokMicroUsd":1250000,"outputCostPerMTokMicroUsd":10000000},"` + provenanceEstProviderModel + `":{"free":true}},` +
		`"mcpServers":{"` + mcpProbeServerName + `":{"url":"` + mcpProbeUpstream.URL + `"},"` + targetHealthDownServerName + `":{"url":"` + targetHealthDownURL + `"},"` + targetHealthProbeOnlyServerName + `":{"url":"` + targetHealthProbeOnlyUpstream.URL + `"}},` +
		// targetHealth: probeInterval "60s" outlasts the run, so the warm-up
		// owns the only probe sweep and no later admin, metrics or listing call
		// can race a passive assertion.
		`"targetHealth":{"enabled":true,"probeInterval":"60s"},` +
		// metrics with modelLabel on. allowedCIDRs holds httptest.NewRequest's
		// default RemoteAddr (192.0.2.1), so the bypass is reachable.
		`"metrics":{"enabled":true,"allowedCIDRs":["` + metricsProbeAllowedCIDR + `"],"modelLabel":true},` +
		// Extra users: a tricky name for label escaping, one per grant or
		// bare-winner probe.
		`"admin":{"enabled":true},"users":{"inline":[{"name":"tester","group":"default","apiKey":"` + testDataUserAPIKey + `"},{"name":"admin1","group":"default","apiKey":"` + attemptAccountingAdminAPIKey + `","admin":true},{"name":` + string(trickyNameJSON) + `,"group":"default","apiKey":"sk-tricky"},{"name":"bare-winner-friend","group":"` + bareWinnerGroupName + `","apiKey":"` + bareWinnerFriendAPIKey + `"},{"name":"multi-group-user","group":"` + multiGroupEngGroupName + `","groups":["` + multiGroupOpsGroupName + `"],"apiKey":"` + multiGroupUserAPIKey + `","providers":["multi-group-b"],"models":["` + multiGroupAllowedModelID + `"]},{"name":"round3-p1-user","group":"` + round3P1AGroupName + `","groups":["` + round3P1BGroupName + `"],"apiKey":"` + round3P1UserAPIKey + `"},{"name":"round3-p2-user","group":"` + round3P2HomeGroupName + `","groups":["` + round3P2FriendsGroupName + `"],"apiKey":"` + round3P2UserAPIKey + `","providers":["round3-shared"],"models":["` + round3PersonalModelID + `"]},` +
		// The events probe user has requestsPerMinute:1, so its second call
		// gets a 429.
		`{"name":"events-probe","group":"default","apiKey":"` + eventsProbeUserAPIKey + `","limits":{"requestsPerMinute":1}},` +
		`{"name":"exempt-probe","group":"default","apiKey":"` + limitExemptProbeAPIKey + `","limits":{"requestsPerMinute":1,"tokensPerMinute":50}},` +
		`{"name":"member-a","group":"` + memberLimitsGroupName + `","apiKey":"` + memberLimitsUserAAPIKey + `"},` +
		`{"name":"member-b","group":"` + memberLimitsGroupName + `","apiKey":"` + memberLimitsUserBAPIKey + `"},` +
		`{"name":"router-deny","group":"` + routerProbeDenyGroup + `","apiKey":"` + routerProbeDenyAPIKey + `"}]}}`
	if err = json.Unmarshal([]byte(attemptAccountingOverride), cfgVal.Interface()); err != nil {
		return fmt.Errorf("decode attempt-accounting harness override into the interpreted Config: %w", err)
	}

	newVal, err := i.Eval(pkgName + ".New")
	if err != nil {
		return fmt.Errorf("resolve %s.New under yaegi: %w", pkgName, err)
	}
	if newVal.Kind() != reflect.Func {
		return fmt.Errorf("%s.New is not a function (kind %s)", pkgName, newVal.Kind())
	}

	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	results := newVal.Call([]reflect.Value{
		reflect.ValueOf(context.Background()),
		reflect.ValueOf(next),
		cfgVal,
		reflect.ValueOf("llmgw-check"),
	})
	if len(results) != 2 {
		return fmt.Errorf("%s.New returned %d values, want 2 (http.Handler, error)", pkgName, len(results))
	}
	if errVal := results[1]; !errVal.IsNil() {
		return fmt.Errorf("%s.New returned an error: %v", pkgName, errVal.Interface())
	}
	handlerVal := results[0]
	if handlerVal.IsNil() {
		return fmt.Errorf("%s.New returned a nil handler", pkgName)
	}
	handler, ok := handlerVal.Interface().(http.Handler)
	if !ok {
		return fmt.Errorf("%s.New's returned value does not implement http.Handler", pkgName)
	}

	// Runs first: it spends the only active probe sweep of the probeInterval
	// window, so no later call races it.
	if err := exerciseTargetHealthProbeWarmup(handler); err != nil {
		return err
	}

	if err := exerciseHandler(handler, builtinLookupContextTokens, failoverBHits); err != nil {
		return err
	}
	// Runs after exerciseHandler: it reads the passive health record of the
	// federated tools/call there.
	if err := exerciseTargetHealth(handler); err != nil {
		return err
	}
	// Uses its own providers and model id, so it cannot disturb later counters.
	if err := exerciseBareWinnerGroupAware(handler, bareWinnerAHits); err != nil {
		return err
	}
	// Own provider, groups and user.
	if err := exerciseMultiGroupPersonalGrant(handler, multiGroupBHits); err != nil {
		return err
	}
	// Same user as above, own providers and paths.
	if err := exerciseMultiGroupBareWinnerFailoverAndPassthroughPaths(handler, multiGroupBHits, multiGroupCChatHits, multiGroupCPassthroughHits, multiGroupSharedXHits); err != nil {
		return err
	}
	// Own providers, groups and users.
	if err := exerciseRound3ModelAndPathFromSameGrant(handler, round3PassthroughHits); err != nil {
		return err
	}
	// Breaker state machine, its named int32 breakerState with String(), and
	// the failure classification, all interpreted.
	if err := exerciseBreaker(handler, brkModelsHits, brkHealthy); err != nil {
		return err
	}
	// Own provider, so it does not disturb the breaker hit counts.
	if err := exerciseWarmFillRetry(handler, warmRetryHits); err != nil {
		return err
	}
	// After the breaker: GET /metrics runs maybeRefresh, which would disturb
	// its discovery hit counts.
	if err := exerciseMetricsRoute(handler); err != nil {
		return err
	}
	// After the metrics probe; needs the chat completion from exerciseHandler.
	if err := exerciseLatencyMetrics(handler); err != nil {
		return err
	}
	// Reads metrics and overview again, so it runs after the earlier
	// assertions.
	if err := exerciseUsageProvenance(handler); err != nil {
		return err
	}
	// Reads admin endpoints and sends one chat completion.
	if err := exerciseModelUsageRanking(handler); err != nil {
		return err
	}
	// Free-model detail only reads; the media probe adds one request that
	// nothing later checks.
	if err := exerciseFreeModelUsageDetail(handler); err != nil {
		return err
	}
	if err := exerciseMediaModelUsage(handler); err != nil {
		return err
	}
	// Both only read admin endpoints.
	if err := exerciseAdminOverviewReplicaAndWarnings(handler); err != nil {
		return err
	}
	if err := exerciseUsageModelsSpan(handler); err != nil {
		return err
	}
	if err := exerciseSmartRouter(handler); err != nil {
		return err
	}
	// Uses its own limited user.
	if err := exerciseRateLimitEventAndRejections(handler); err != nil {
		return err
	}
	if err := exerciseMemberLimits(handler); err != nil {
		return err
	}
	if err := exerciseAPIKeys(i, pkgName); err != nil {
		return err
	}
	if err := exerciseLimitExempt(handler); err != nil {
		return err
	}
	// Runs last: it reads the single newest event after producing it.
	if err := exerciseUpstreamAndTimeoutEvents(handler); err != nil {
		return err
	}
	// Own Gateway, fake Redis and upstream.
	if err := exerciseTranslate(i, pkgName); err != nil {
		return err
	}
	if err := exercisePromptCache(i, pkgName); err != nil {
		return err
	}
	if err := exerciseRouterV2(i, pkgName); err != nil {
		return err
	}
	if err := exerciseRouterFirstByte(i, pkgName); err != nil {
		return err
	}
	if err := exerciseSharedState(i, pkgName); err != nil {
		return err
	}
	if err := exerciseConfiguredURLKey(i, pkgName); err != nil {
		return err
	}
	if err := exerciseWorkersAIEmbeddings(i, pkgName); err != nil {
		return err
	}
	if err := exerciseWorkersAIRerank(i, pkgName); err != nil {
		return err
	}
	// Own Gateway with the cache on.
	if err := exerciseMessagesCacheUnrewritten(i, pkgName); err != nil {
		return err
	}
	// Own Gateway with a fake IdP.
	if err := exerciseOIDC(i, pkgName); err != nil {
		return err
	}
	if err := exerciseMCPRestricted(i, pkgName); err != nil {
		return err
	}
	if err := exerciseMessagesFaults(i, pkgName); err != nil {
		return err
	}
	if err := exerciseMessagesPing(i, pkgName); err != nil {
		return err
	}
	if err := exerciseRouterSessionKeys(i, pkgName); err != nil {
		return err
	}
	if err := exerciseRouterV3(i, pkgName); err != nil {
		return err
	}
	if err := exercisePathModel(i, pkgName); err != nil {
		return err
	}
	if err := exerciseRequestGuards(i, pkgName); err != nil {
		return err
	}
	if err := exerciseOpenSession(i, pkgName); err != nil {
		return err
	}
	return exerciseAdminRedesignStats(i, pkgName)
}

// builtinLookupModelID is a real entry of builtinModelMetaTable with no
// modelMeta override, so its context_window comes from the table lookup.
const builtinLookupModelID = "gpt-4o"

// The model id shared by failover-a and failover-b.
const failoverModelID = "failover-shared"

// Shared by bare-winner-a and bare-winner-b; the group may use only b, while a
// sorts first. bareWinner must pick by the caller's grants.
const bareWinnerModelID = "bare-winner-shared"

// May use bare-winner-b only.
const bareWinnerGroupName = "bare-winner-friends"

// bareWinnerFriendAPIKey is that group's user.
const bareWinnerFriendAPIKey = "sk-bare-winner-friend" // #nosec G101 -- test fixture literal, not a real credential

// The two member groups of the multi-group user; neither names multi-group-b.
const (
	multiGroupEngGroupName = "multi-group-eng"
	multiGroupOpsGroupName = "multi-group-ops"
)

// Member of both groups, plus a personal grant of multi-group-b limited to
// multiGroupAllowedModelID.
const multiGroupUserAPIKey = "sk-multi-group-user" // #nosec G101 -- test fixture literal, not a real credential

// Both are served by multi-group-b; the personal grant allows only the first,
// so the other must be denied.
const (
	multiGroupAllowedModelID = "multi-group-b/only"
	multiGroupDeniedModelID  = "multi-group-b/other"
)

// Bare id served by all three multi-group providers; see the upstream comment
// in run.
const multiGroupSharedModelID = "multi-group-shared"

// The one passthrough path multiGroupOps allows on multi-group-c;
// multiGroupEng's provider has no path limit.
const multiGroupAllowedPathID = "v1/allowed-path"

// A path outside that list, denied on multi-group-c.
const multiGroupDeniedPathID = "v1/other-path"

// round3 case 1: group A limits models, group B limits paths, on the same
// provider.
const (
	round3P1AGroupName = "round3-p1-a"
	round3P1BGroupName = "round3-p1-b"
	round3P1UserAPIKey = "sk-round3-p1-user" // #nosec G101 -- test fixture literal, not a real credential
	round3ModelID      = "round3-m1"
)

// round3 case 2: "home" (primary) has no limits, "friends" limits paths, and a
// personal grant limits the model.
const (
	round3P2HomeGroupName    = "round3-p2-home"
	round3P2FriendsGroupName = "round3-p2-friends"
	round3P2UserAPIKey       = "sk-round3-p2-user" // #nosec G101 -- test fixture literal, not a real credential
	round3PersonalModelID    = "round3-shared/m1"
)

// memberLimits (requestsPerMinute:2) give each of the two users an own counter.
const (
	memberLimitsGroupName   = "member-limits-group"
	memberLimitsUserAAPIKey = "sk-member-limits-a" // #nosec G101 -- test fixture literal, not a real credential
	memberLimitsUserBAPIKey = "sk-member-limits-b" // #nosec G101 -- test fixture literal, not a real credential
)

// exerciseMemberLimits: user A is refused on the third request while user B
// still has quota.
func exerciseMemberLimits(handler http.Handler) error {
	body := `{"model":"` + testDataWantModel + `","messages":[{"role":"user","content":"hi"}]}`
	post := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	steps := []struct {
		label string
		key   string
		want  int
	}{
		{"A 1st", memberLimitsUserAAPIKey, http.StatusOK},
		{"A 2nd", memberLimitsUserAAPIKey, http.StatusOK},
		{"A 3rd (over memberLimits requestsPerMinute:2)", memberLimitsUserAAPIKey, http.StatusTooManyRequests},
		{"B 1st (own counter)", memberLimitsUserBAPIKey, http.StatusOK},
	}
	for i, st := range steps {
		rec := post(st.key)
		if rec.Code != st.want {
			return fmt.Errorf("memberLimits harness, %s: status = %d, want %d, body=%s", st.label, rec.Code, st.want, rec.Body.String())
		}
		if got := rec.Header().Get("x-ratelimit-limit-requests"); got != "2" {
			return fmt.Errorf("memberLimits harness, %s: x-ratelimit-limit-requests = %q, want 2", st.label, got)
		}
		if i == 1 && rec.Header().Get("X-Llmgw-Paced-Ms") == "" {
			return fmt.Errorf("memberLimits harness, %s: X-Llmgw-Paced-Ms missing at 100%% of the limit", st.label)
		}
	}
	fmt.Println("yaegi-check: group memberLimits enforced per member user, with rate-limit headers and pacing, under the interpreter")
	return nil
}

// limitExemptProbeAPIKey's user has requestsPerMinute:1.
const limitExemptProbeAPIKey = "sk-limit-exempt-probe" // #nosec G101 -- test fixture literal, not a real credential

// exerciseLimitExempt: embedding and native rerank requests are never refused
// or given rate-limit headers; chat is refused.
func exerciseLimitExempt(handler http.Handler) error {
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+limitExemptProbeAPIKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	chat := `{"model":"` + testDataWantModel + `","messages":[{"role":"user","content":"hi"}]}`
	if rec := post("/v1/chat/completions", chat); rec.Code != http.StatusOK {
		return fmt.Errorf("limitExempt harness, chat 1st: status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	exempt := []struct{ label, path, body string }{
		{"embeddings", "/v1/embeddings", `{"model":"` + testDataWantModel + `","input":"hi"}`},
		{"rerank passthrough", "/openai/v1/rerank", `{"query":"q","documents":["a"]}`},
	}
	for _, e := range exempt {
		for i := 0; i < 3; i++ {
			rec := post(e.path, e.body)
			if rec.Code != http.StatusOK {
				return fmt.Errorf("limitExempt harness, %s #%d: status = %d, want 200, body=%s", e.label, i+1, rec.Code, rec.Body.String())
			}
			for k := range rec.Header() {
				lk := strings.ToLower(k)
				// RateLimit-Policy stays: it carries the global maxConcurrency member.
				if strings.HasPrefix(lk, "x-ratelimit-") || strings.HasPrefix(lk, "anthropic-ratelimit-") || lk == "ratelimit" || lk == "x-llmgw-paced-ms" {
					return fmt.Errorf("limitExempt harness, %s #%d: unexpected header %s on an exempt response", e.label, i+1, k)
				}
			}
		}
	}
	if rec := post("/v1/chat/completions", chat); rec.Code != http.StatusTooManyRequests {
		return fmt.Errorf("limitExempt harness, chat 2nd: status = %d, want 429, body=%s", rec.Code, rec.Body.String())
	}
	fmt.Println("yaegi-check: limitExemptKinds exempts embedding and reranking requests from limits, under the interpreter")
	return nil
}

// eventsProbeUserAPIKey's user: allow-all with requestsPerMinute:1.
const eventsProbeUserAPIKey = "sk-events-probe" // #nosec G101 -- test fixture literal, not a real credential

// One provider that always 500s, no failover, so each call records an upstream
// event.
const (
	eventsUpstreamErrorProviderName  = "eventsprobe-upstream"
	eventsUpstreamErrorProviderModel = "gpt-eventsprobe-upstream-test"
)

// The tool name carries the "<server>_" prefix, which alone routes tools/call.
const (
	mcpProbeServerName = "probe"
	mcpProbeToolName   = mcpProbeServerName + "_big"
)

// Nothing listens on targetHealthDownServerName's URL.
// targetHealthFailureThreshold copies the plugin's unexported default.
const (
	targetHealthDownServerName   = "target-health-down"
	targetHealthFailureThreshold = 3
)

// Never proxied, so only the active probe can write its health entry, which
// makes source == "probe" deterministic.
const targetHealthProbeOnlyServerName = "target-health-probe-only"

// Must contain httptest.NewRequest's default RemoteAddr.
const metricsProbeAllowedCIDR = "192.0.2.0/24"

// An address outside the allowlist (TEST-NET-3).
const metricsProbeOutsideAddr = "203.0.113.9:5555"

// A name that needs label escaping.
const metricsProbeTrickyUserName = "weird\"user\\name\nwith-newline"

// Over mcpBackendCallResponseMaxBytes. A literal, because this harness compiles
// against nothing from the plugin.
const mcpProbeOversizeBytes = 11 << 20

// "upstream error" here means errors.Is returned false under Yaegi.
const mcpTooLargeWantMessage = "response too large"

// Any value other than devPluginVersion.
const stampedCheckVersion = "9.9.9-yaegicheck"

// stampReleaseVersion rewrites pluginVersion in the GOPATH copy, so New reaches
// the telemetry call and the vendored package runs interpreted. Telemetry
// itself stays disabled by env.
func stampReleaseVersion(pkgDir string) error {
	path := filepath.Join(pkgDir, "version.go")
	data, err := os.ReadFile(path) //nolint:gosec // a temp dir this harness just created
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	pattern := regexp.MustCompile(`(pluginVersion\s*=\s*")[^"]*(")`)
	if !pattern.Match(data) {
		return fmt.Errorf("no pluginVersion constant found in %s — has version.go been renamed?", path)
	}
	stamped := pattern.ReplaceAll(data, []byte(`${1}`+stampedCheckVersion+`${2}`))
	// pkgDir is a temp dir run() created itself, and the filename is a
	// constant — no external input reaches this path.
	if err := os.WriteFile(path, stamped, 0o600); err != nil { //nolint:gosec // G703: path is filepath.Join(<temp dir we created>, "version.go")
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// readBuiltinContextTokens reads modelID's ContextTokens from
// pricing_data_gen.go.
func readBuiltinContextTokens(repoRoot, modelID string) (int, error) {
	data, err := os.ReadFile(filepath.Join(repoRoot, "pricing_data_gen.go")) //nolint:gosec // G703: repoRoot is the dev operator's own argv, joined with a fixed file name
	if err != nil {
		return 0, fmt.Errorf("read pricing_data_gen.go: %w", err)
	}
	pattern := regexp.MustCompile(regexp.QuoteMeta(`"`+modelID+`":`) + `\s*\{ContextTokens:\s*(\d+)`)
	m := pattern.FindSubmatch(data)
	if m == nil {
		return 0, fmt.Errorf("no builtinModelMetaTable entry found for %q — pick a different, currently-present stable id", modelID)
	}
	n, err := strconv.Atoi(string(m[1]))
	if err != nil {
		return 0, fmt.Errorf("parse ContextTokens for %q: %w", modelID, err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("builtinModelMetaTable entry for %q has ContextTokens=%d, want > 0", modelID, n)
	}
	return n, nil
}

// readHealth returns a provider's healthState from the admin overview.
func readHealth(handler http.Handler, name string) (string, error) {
	req := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	req.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return "", fmt.Errorf("GET /admin/api/overview: status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		return "", err
	}
	providers, _ := body["providers"].([]any)
	for _, raw := range providers {
		p, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if p["name"] == name {
			s, _ := p["healthState"].(string)
			return s, nil
		}
	}
	return "", fmt.Errorf("provider %q not in overview: %s", name, rec.Body.String())
}

// readProviderModels returns a provider's model ids from the admin overview.
func readProviderModels(handler http.Handler, name string) ([]string, error) {
	req := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	req.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return nil, fmt.Errorf("GET /admin/api/overview: status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		return nil, err
	}
	providers, _ := body["providers"].([]any)
	for _, raw := range providers {
		p, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if p["name"] != name {
			continue
		}
		rawModels, _ := p["models"].([]any)
		models := make([]string, 0, len(rawModels))
		for _, rm := range rawModels {
			if s, ok := rm.(string); ok {
				models = append(models, s)
			}
		}
		return models, nil
	}
	return nil, fmt.Errorf("provider %q not in overview: %s", name, rec.Body.String())
}

// drive sends n GET /v1/models, each running maybeRefresh, spaced so the 1ms
// discovery interval allows a new fetch.
func drive(handler http.Handler, n int) {
	for i := 0; i < n; i++ {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
		handler.ServeHTTP(httptest.NewRecorder(), req)
		time.Sleep(20 * time.Millisecond)
	}
}

// exerciseBreaker takes "brk" through closed, open, half-open and closed again.
func exerciseBreaker(handler http.Handler, hits, healthy *int64) error {
	// Phase 1: hammer with the upstream 401ing. The breaker must open.
	deadline := time.Now().Add(10 * time.Second)
	state := ""
	for time.Now().Before(deadline) {
		drive(handler, 5)
		s, err := readHealth(handler, "brk")
		if err != nil {
			return err
		}
		state = s
		if s == "open" {
			break
		}
	}
	if state != "open" {
		return fmt.Errorf("BREAKER-1: healthState = %q after sustained 401s, want %q (upstream /v1/models hits=%d)", state, "open", atomic.LoadInt64(hits))
	}
	openedAtHits := atomic.LoadInt64(hits)
	fmt.Printf("yaegi-check: breaker opened after %d upstream /v1/models hits\n", openedAtHits)

	// While open, nothing may reach the upstream. Bounded by time: slow
	// interpreted requests would outlast openDuration.
	for start := time.Now(); time.Since(start) < time.Second; {
		drive(handler, 1)
	}
	duringOpen := atomic.LoadInt64(hits) - openedAtHits
	if duringOpen != 0 {
		return fmt.Errorf("BREAKER-2: %d upstream /v1/models hits during the open window, want 0 — backoff did not suppress discovery", duringOpen)
	}
	fmt.Println("yaegi-check: breaker open window suppressed all discovery hits")

	// Phase 3: provider recovers. After the backoff window elapses the
	// half-open probe must run and CLOSE the breaker again.
	atomic.StoreInt64(healthy, 1)
	recovered := false
	recoverDeadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(recoverDeadline) {
		drive(handler, 5)
		s, err := readHealth(handler, "brk")
		if err != nil {
			return err
		}
		if s == "closed" {
			recovered = true
			break
		}
	}
	if !recovered {
		return fmt.Errorf("BREAKER-3: breaker never returned to closed after the provider recovered (hits=%d)", atomic.LoadInt64(hits))
	}
	fmt.Println("yaegi-check: recovered provider closed the breaker again")
	return nil
}

// exerciseWarmFillRetry: New's warm fill gets a 401, and only the retry after
// warmFillRetryDelay (10s) can succeed. The retry may already have run, so poll
// until the model appears, then require exactly 2 hits.
func exerciseWarmFillRetry(handler http.Handler, hits *int64) error {
	// warmFillRetryDelay (10s) plus warmFillTimeout (5s) plus slack.
	var models []string
	var err error
	recovered := false
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		models, err = readProviderModels(handler, "warmretry")
		if err != nil {
			return err
		}
		if len(models) == 1 && models[0] == "warmretry-model" {
			recovered = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !recovered {
		return fmt.Errorf("WARMFILLRETRY-1: provider %q never showed the retried model %q within 20s (hits=%d, models=%v)", "warmretry", "warmretry-model", atomic.LoadInt64(hits), models)
	}
	if got := atomic.LoadInt64(hits); got != 2 {
		return fmt.Errorf("WARMFILLRETRY-2: warmRetryUpstream saw %d /v1/models hits once recovered, want exactly 2 (the failed warm fill plus one retry — no maybeRefresh interference)", got)
	}
	fmt.Println("yaegi-check: warm-fill retry recovered the provider's discovered models after the scheduled delay")
	return nil
}

// exerciseMetricsRoute checks the /metrics gate (401 outside the allowlist, 403
// non-admin, 200 admin, 200 inside the allowlist) and the live body content:
// interpreted code can run without panic yet answer wrongly. It mirrors
// TestMetrics_GateMatrix.
func exerciseMetricsRoute(handler http.Handler) error {
	unauthReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	unauthReq.RemoteAddr = metricsProbeOutsideAddr
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, unauthReq)
	if rec.Code != http.StatusUnauthorized {
		return fmt.Errorf("GET /metrics (no key, outside allowedCIDRs): status = %d, want 401, body=%s", rec.Code, rec.Body.String())
	}

	nonAdminReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	nonAdminReq.RemoteAddr = metricsProbeOutsideAddr
	nonAdminReq.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, nonAdminReq)
	if rec.Code != http.StatusForbidden {
		return fmt.Errorf("GET /metrics (non-admin key): status = %d, want 403, body=%s", rec.Code, rec.Body.String())
	}

	adminReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	adminReq.RemoteAddr = metricsProbeOutsideAddr
	adminReq.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, adminReq)
	if rec.Code != http.StatusOK {
		return fmt.Errorf("GET /metrics (admin key): status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		return fmt.Errorf("GET /metrics (admin key): Content-Type = %q, want a text/plain prefix", ct)
	}
	body := rec.Body.String()
	// The expected escaped form, written by hand so the check does not depend
	// on escapeLabelValue.
	const metricsProbeEscapedTrickyName = `weird\"user\\name\nwith-newline`
	for _, want := range []string{
		"# TYPE llmgateway_requests_total counter",
		"# TYPE llmgateway_provider_healthy gauge",
		`llmgateway_provider_attempts_total{provider="openai"}`,
		"# TYPE llmgateway_provider_model_attempts_total counter",
		`llmgateway_provider_model_attempts_total{provider="openai",model="` + testDataWantModel + `"}`,
		`llmgateway_requests_total{scope_kind="user",scope_id="` + metricsProbeEscapedTrickyName + `"}`,
	} {
		if !strings.Contains(body, want) {
			return fmt.Errorf("GET /metrics (admin key): body missing %q — interpreted rendering diverged from the compiled shape; body=%s", want, body)
		}
	}
	if strings.Contains(body, metricsProbeTrickyUserName) {
		return fmt.Errorf("GET /metrics (admin key): body contains the RAW, unescaped tricky user name — escapeLabelValue did not run interpreted; body=%s", body)
	}

	allowlistedReq := httptest.NewRequest(http.MethodGet, "/metrics", nil) // default RemoteAddr, inside metricsProbeAllowedCIDR
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, allowlistedReq)
	if rec.Code != http.StatusOK {
		return fmt.Errorf("GET /metrics (no key, inside allowedCIDRs): status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}

	fmt.Println("yaegi-check: GET /metrics auth gate and rendering both verified interpreted")
	return nil
}

// exerciseLatencyMetrics parses /metrics with Prometheus's own expfmt parser: a
// malformed histogram fails the whole scrape. It relies on the chat completion
// that exerciseHandler already sent.
func exerciseLatencyMetrics(handler http.Handler) error {
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.RemoteAddr = metricsProbeOutsideAddr
	req.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return fmt.Errorf("GET /metrics (latency histogram probe): status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}

	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(rec.Body.String()))
	if err != nil {
		return fmt.Errorf("GET /metrics: a real Prometheus TextParser rejected the interpreted rendering: %w (body=%s)", err, rec.Body.String())
	}

	durationFamily, ok := families["llmgateway_upstream_duration_seconds"]
	if !ok {
		return fmt.Errorf("GET /metrics: no llmgateway_upstream_duration_seconds family in the parsed output (body=%s)", rec.Body.String())
	}
	if durationFamily.GetType() != dto.MetricType_HISTOGRAM {
		return fmt.Errorf("llmgateway_upstream_duration_seconds type = %s, want HISTOGRAM", durationFamily.GetType())
	}

	var openaiHist *dto.Histogram
	for _, m := range durationFamily.GetMetric() {
		var provider, stream string
		for _, lp := range m.GetLabel() {
			switch lp.GetName() {
			case "provider":
				provider = lp.GetValue()
			case "stream":
				stream = lp.GetValue()
			}
		}
		if provider == "openai" && stream == "false" {
			openaiHist = m.GetHistogram()
			break
		}
	}
	if openaiHist == nil {
		return fmt.Errorf("GET /metrics: no llmgateway_upstream_duration_seconds{provider=\"openai\",stream=\"false\"} series found (body=%s)", rec.Body.String())
	}

	// The structural checks of the compiled histogram test, on the real
	// parser's buckets.
	buckets := openaiHist.GetBucket()
	if len(buckets) == 0 {
		return fmt.Errorf("llmgateway_upstream_duration_seconds{provider=\"openai\",stream=\"false\"}: no buckets parsed")
	}
	prevBound := math.Inf(-1)
	var prevCount uint64
	for i, b := range buckets {
		if b.GetUpperBound() <= prevBound {
			return fmt.Errorf("bucket %d upper_bound=%v is not strictly greater than the previous bucket's %v — buckets must be strictly ascending", i, b.GetUpperBound(), prevBound)
		}
		if b.GetCumulativeCount() < prevCount {
			return fmt.Errorf("bucket %d cumulative_count=%d is less than the previous bucket's %d — buckets must be cumulative (non-decreasing)", i, b.GetCumulativeCount(), prevCount)
		}
		prevBound = b.GetUpperBound()
		prevCount = b.GetCumulativeCount()
	}
	if !math.IsInf(buckets[len(buckets)-1].GetUpperBound(), 1) {
		return fmt.Errorf("last bucket upper_bound = %v, want +Inf", buckets[len(buckets)-1].GetUpperBound())
	}
	if openaiHist.GetSampleCount() != prevCount {
		return fmt.Errorf("sample_count = %d, want %d — must exactly equal the final +Inf cumulative bucket", openaiHist.GetSampleCount(), prevCount)
	}
	if openaiHist.GetSampleCount() == 0 {
		return fmt.Errorf("sample_count = 0, want at least 1 (exerciseAttemptAccounting already drove one real, non-streaming chat completion against \"openai\")")
	}

	ttfbFamily, ok := families["llmgateway_upstream_ttfb_seconds"]
	if !ok {
		return fmt.Errorf("GET /metrics: no llmgateway_upstream_ttfb_seconds family in the parsed output (body=%s)", rec.Body.String())
	}
	if ttfbFamily.GetType() != dto.MetricType_HISTOGRAM {
		return fmt.Errorf("llmgateway_upstream_ttfb_seconds type = %s, want HISTOGRAM", ttfbFamily.GetType())
	}

	fmt.Println("yaegi-check: upstream-latency histograms parsed by a real Prometheus TextParser; buckets cumulative, strictly ascending, +Inf-terminated, sample_count consistent")
	return nil
}

// exerciseUsageProvenance sends one chat to the provider without "usage" and
// checks the "estimated" metric series; "reported" comes from earlier traffic.
func exerciseUsageProvenance(handler http.Handler) error {
	chatReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"`+provenanceEstProviderName+`/`+provenanceEstProviderModel+`","messages":[{"role":"user","content":"hi"}]}`,
	))
	chatReq.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
	chatReq.Header.Set("Content-Type", "application/json")
	chatRec := httptest.NewRecorder()
	handler.ServeHTTP(chatRec, chatReq)
	if chatRec.Code != http.StatusOK {
		return fmt.Errorf("POST /v1/chat/completions (usage-provenance harness): status = %d, want 200, body=%s", chatRec.Code, chatRec.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.RemoteAddr = metricsProbeOutsideAddr
	req.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return fmt.Errorf("GET /metrics (usage-provenance probe): status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}

	parser := expfmt.NewTextParser(model.LegacyValidation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(rec.Body.String()))
	if err != nil {
		return fmt.Errorf("GET /metrics: a real Prometheus TextParser rejected the interpreted rendering: %w (body=%s)", err, rec.Body.String())
	}

	requestsFamily, ok := families["llmgateway_usage_provenance_requests_total"]
	if !ok {
		return fmt.Errorf("GET /metrics: no llmgateway_usage_provenance_requests_total family in the parsed output (body=%s)", rec.Body.String())
	}
	if requestsFamily.GetType() != dto.MetricType_COUNTER {
		return fmt.Errorf("llmgateway_usage_provenance_requests_total type = %s, want COUNTER", requestsFamily.GetType())
	}
	tokensFamily, ok := families["llmgateway_usage_provenance_tokens_total"]
	if !ok {
		return fmt.Errorf("GET /metrics: no llmgateway_usage_provenance_tokens_total family in the parsed output (body=%s)", rec.Body.String())
	}
	if tokensFamily.GetType() != dto.MetricType_COUNTER {
		return fmt.Errorf("llmgateway_usage_provenance_tokens_total type = %s, want COUNTER", tokensFamily.GetType())
	}

	findSample := func(fam *dto.MetricFamily, provider, provenance string) *dto.Metric {
		for _, m := range fam.GetMetric() {
			var p, k string
			for _, lp := range m.GetLabel() {
				switch lp.GetName() {
				case "provider":
					p = lp.GetValue()
				case "provenance":
					k = lp.GetValue()
				}
			}
			if p == provider && k == provenance {
				return m
			}
		}
		return nil
	}

	estReq := findSample(requestsFamily, provenanceEstProviderName, "estimated")
	if estReq == nil {
		return fmt.Errorf(`GET /metrics: no llmgateway_usage_provenance_requests_total{provider=%q,provenance="estimated"} sample found (body=%s)`, provenanceEstProviderName, rec.Body.String())
	}
	if estReq.GetCounter().GetValue() != 1 {
		return fmt.Errorf(`llmgateway_usage_provenance_requests_total{provider=%q,provenance="estimated"} = %v, want 1`, provenanceEstProviderName, estReq.GetCounter().GetValue())
	}
	estTok := findSample(tokensFamily, provenanceEstProviderName, "estimated")
	if estTok == nil {
		return fmt.Errorf(`GET /metrics: no llmgateway_usage_provenance_tokens_total{provider=%q,provenance="estimated"} sample found (body=%s)`, provenanceEstProviderName, rec.Body.String())
	}
	if estTok.GetCounter().GetValue() <= 0 {
		return fmt.Errorf(`llmgateway_usage_provenance_tokens_total{provider=%q,provenance="estimated"} = %v, want > 0 (estimated substitutes a nonzero prompt count)`, provenanceEstProviderName, estTok.GetCounter().GetValue())
	}

	reportedReq := findSample(requestsFamily, "openai", "reported")
	if reportedReq == nil {
		return fmt.Errorf(`GET /metrics: no llmgateway_usage_provenance_requests_total{provider="openai",provenance="reported"} sample found (body=%s) — exerciseAttemptAccounting's own earlier real, usage-bearing traffic must have been classified "reported"`, rec.Body.String())
	}
	if reportedReq.GetCounter().GetValue() < 1 {
		return fmt.Errorf(`llmgateway_usage_provenance_requests_total{provider="openai",provenance="reported"} = %v, want >= 1`, reportedReq.GetCounter().GetValue())
	}

	// Overview must also carry the provenance view.
	adminReq := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	adminReq.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	adminRec := httptest.NewRecorder()
	handler.ServeHTTP(adminRec, adminReq)
	if adminRec.Code != http.StatusOK {
		return fmt.Errorf("GET /admin/api/overview (usage-provenance probe): status = %d, want 200, body=%s", adminRec.Code, adminRec.Body.String())
	}
	var overview map[string]any
	if err := json.Unmarshal(adminRec.Body.Bytes(), &overview); err != nil {
		return fmt.Errorf("decode GET /admin/api/overview body: %w", err)
	}
	providers, _ := overview["providers"].([]any)
	var provenanceEstProvider map[string]any
	for _, p := range providers {
		pm, ok := p.(map[string]any)
		if !ok {
			continue
		}
		if pm["name"] == provenanceEstProviderName {
			provenanceEstProvider = pm
			break
		}
	}
	if provenanceEstProvider == nil {
		return fmt.Errorf("GET /admin/api/overview: no provider entry named %q (body=%s)", provenanceEstProviderName, adminRec.Body.String())
	}
	provenanceField, _ := provenanceEstProvider["provenance"].(map[string]any)
	estimatedEntry, _ := provenanceField["estimated"].(map[string]any)
	if estimatedEntry == nil {
		return fmt.Errorf(`GET /admin/api/overview: provider %q has no provenance.estimated entry: %+v`, provenanceEstProviderName, provenanceField)
	}
	if reqs, _ := estimatedEntry["requests"].(float64); reqs != 1 {
		return fmt.Errorf("GET /admin/api/overview: provider %q provenance.estimated.requests = %v, want 1", provenanceEstProviderName, estimatedEntry["requests"])
	}
	if _, hasReported := provenanceField["reported"]; hasReported {
		return fmt.Errorf(`GET /admin/api/overview: provider %q provenance has a "reported" key, want it excluded from this compact admin summary: %+v`, provenanceEstProviderName, provenanceField)
	}

	fmt.Println("yaegi-check: usage-provenance metrics (llmgateway_usage_provenance_requests_total/-_tokens_total) and admin overview parsed by a real Prometheus TextParser/JSON decoder; estimated and reported provenances both present and distinct")
	return nil
}

// exerciseHandler checks GET /v1/models with and without credentials (401) plus
// the sub-probes. builtinContextTokens is the value read from the generated
// table.
func exerciseHandler(handler http.Handler, builtinContextTokens int, failoverBHits *int64) error {
	authedReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	authedReq.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
	authedRec := httptest.NewRecorder()
	handler.ServeHTTP(authedRec, authedReq)
	if authedRec.Code != http.StatusOK {
		return fmt.Errorf("GET /v1/models with the testData user key: status = %d, want 200, body=%s", authedRec.Code, authedRec.Body.String())
	}
	if !strings.Contains(authedRec.Body.String(), testDataWantModel) {
		return fmt.Errorf("GET /v1/models body does not contain %q: %s", testDataWantModel, authedRec.Body.String())
	}
	// The RateLimit-Policy header must carry the concurrency policy, and
	// X-Concurrency-Limit must be absent.
	const wantRateLimitPolicy = `"concurrency";q=4;qu="concurrent-requests"`
	if got := authedRec.Header().Get("RateLimit-Policy"); got != wantRateLimitPolicy {
		return fmt.Errorf("GET /v1/models RateLimit-Policy = %q, want %q", got, wantRateLimitPolicy)
	}
	if got := authedRec.Header().Get("X-Concurrency-Limit"); got != "" {
		return fmt.Errorf("GET /v1/models sent retired X-Concurrency-Limit = %q", got)
	}

	// Decode structurally: a substring match cannot tell which model holds a
	// context_window value.
	var modelsBody struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(authedRec.Body.Bytes(), &modelsBody); err != nil {
		return fmt.Errorf("decode GET /v1/models body: %w (body=%s)", err, authedRec.Body.String())
	}
	byID := make(map[string]map[string]any, len(modelsBody.Data))
	for _, entry := range modelsBody.Data {
		if id, ok := entry["id"].(string); ok {
			byID[id] = entry
		}
	}

	// The config override must reach context_window and pricing.
	overridden, ok := byID[testDataWantModel]
	if !ok {
		return fmt.Errorf("GET /v1/models body has no entry for %q: %s", testDataWantModel, authedRec.Body.String())
	}
	if cw, _ := overridden["context_window"].(float64); cw != 128000 {
		return fmt.Errorf("GET /v1/models %q context_window = %v, want 128000 (feature v0.23 config-override metadata harness): %s", testDataWantModel, overridden["context_window"], authedRec.Body.String())
	}
	pricing, _ := overridden["pricing"].(map[string]any)
	if pricing == nil || pricing["input_per_mtok_usd"] != 1.25 || pricing["output_per_mtok_usd"] != 10.0 {
		return fmt.Errorf("GET /v1/models %q pricing = %v, want {input_per_mtok_usd:1.25 output_per_mtok_usd:10} (feature v0.23 config-override metadata harness): %s", testDataWantModel, overridden["pricing"], authedRec.Body.String())
	}

	// No override here: the value can only come from builtinModelMetaTable.
	builtinLookedUp, ok := byID[builtinLookupModelID]
	if !ok {
		return fmt.Errorf("GET /v1/models body has no entry for %q: %s", builtinLookupModelID, authedRec.Body.String())
	}
	if cw, _ := builtinLookedUp["context_window"].(float64); int(cw) != builtinContextTokens {
		return fmt.Errorf("GET /v1/models %q context_window = %v, want %d (feature v0.23 builtin-table-lookup metadata harness, SHOULD-6): %s", builtinLookupModelID, builtinLookedUp["context_window"], builtinContextTokens, authedRec.Body.String())
	}

	if err := exerciseAttemptAccounting(handler); err != nil {
		return err
	}

	if err := exerciseFailover(handler, failoverBHits); err != nil {
		return err
	}

	if err := exerciseRequestTimeout(handler); err != nil {
		return err
	}

	if err := exerciseRequestTimeoutMidBodyStall(handler); err != nil {
		return err
	}

	if err := exerciseFederatedTooLarge(handler); err != nil {
		return err
	}

	if err := exerciseFederatedSSENegotiation(handler); err != nil {
		return err
	}

	if err := exerciseStampedVersion(handler); err != nil {
		return err
	}

	if err := exerciseMessagesRoute(handler); err != nil {
		return err
	}

	return exerciseAnonymousAccess(handler)
}

// A keyless request is served with the anonymous group's models only; a bad or
// malformed credential is still refused.
func exerciseAnonymousAccess(handler http.Handler) error {
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusOK {
		return fmt.Errorf("GET /v1/models without a key: status = %d, want 200 (anonymous), body=%s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, `"`+testDataWantModel+`"`) || strings.Contains(body, "gpt-test-large") {
		return fmt.Errorf("GET /v1/models without a key: want only the anonymous group's models, body=%s", body)
	}
	for _, authz := range []string{"Bearer wrong-key", "Basic dXNlcjpwYXNz"} {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", authz)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			return fmt.Errorf("GET /v1/models with Authorization %q: status = %d, want 401", strings.Fields(authz)[0], rec.Code)
		}
	}
	fmt.Println("yaegi-check: anonymous access served keyless /v1/models and rejected bad credentials, interpreted")
	return nil
}

// exerciseAttemptAccounting sends one request that succeeds and one that misses
// its deadline against the slow provider, then expects the second to count as a
// failure. This runs the errors.Is chain (matchesSentinel) and the spawned
// counter write interpreted.
//
// exerciseStampedVersion then requires overview to report stampedCheckVersion:
// that proves the stamp landed, so New reached the telemetry call into the
// vendored package.
func exerciseStampedVersion(handler http.Handler) error {
	req := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	req.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return fmt.Errorf("GET /admin/api/overview: status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var overview struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil {
		return fmt.Errorf("decode GET /admin/api/overview body: %w", err)
	}
	if overview.Version != stampedCheckVersion {
		return fmt.Errorf("interpreted plugin reports version %q, want %q — stampReleaseVersion did not take effect, so New's telemetry gate short-circuited on the dev sentinel and the vendored oss-telemetry call was never exercised under Yaegi", overview.Version, stampedCheckVersion)
	}
	return nil
}

// postMessages drives one POST /v1/messages through handler with the given
// auth header name/value and JSON body, returning the recorder.
func postMessages(handler http.Handler, hdrName, hdrValue, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(hdrName, hdrValue)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// exerciseMessagesRoute drives /v1/messages interpreted: both auth headers,
// streaming, both error envelopes, the translated path, the Anthropic
// passthrough with its upstream error, and a tool_use round trip.
func exerciseMessagesRoute(handler http.Handler) error {
	// 1. x-api-key, translated path.
	rec := postMessages(handler, "x-api-key", testDataUserAPIKey,
		`{"model":"`+testDataWantModel+`","max_tokens":64,"system":"be terse","messages":[{"role":"user","content":[{"type":"text","text":"ping"}]}]}`)
	if rec.Code != http.StatusOK {
		return fmt.Errorf("POST /v1/messages (x-api-key, translated): status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var msg map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &msg); err != nil {
		return fmt.Errorf("POST /v1/messages: decode body: %w (body=%s)", err, rec.Body.String())
	}
	if msg["type"] != "message" || msg["role"] != "assistant" {
		return fmt.Errorf("POST /v1/messages translated: type/role = %v/%v, want message/assistant: %s", msg["type"], msg["role"], rec.Body.String())
	}
	if msg["model"] != testDataWantModel {
		return fmt.Errorf("POST /v1/messages translated: model = %v, want %q (the client's requested alias echoed back, item 4 fix): %s", msg["model"], testDataWantModel, rec.Body.String())
	}
	if msg["stop_reason"] != "end_turn" {
		return fmt.Errorf("POST /v1/messages translated: stop_reason = %v, want end_turn: %s", msg["stop_reason"], rec.Body.String())
	}
	content, _ := msg["content"].([]any)
	if len(content) != 1 {
		return fmt.Errorf("POST /v1/messages translated: content len = %d, want 1: %s", len(content), rec.Body.String())
	}
	block, _ := content[0].(map[string]any)
	if block["type"] != "text" || block["text"] != "hi" {
		return fmt.Errorf("POST /v1/messages translated: content[0] = %v, want text/hi: %s", content[0], rec.Body.String())
	}
	usg, _ := msg["usage"].(map[string]any)
	if usg == nil || usg["input_tokens"] != float64(1) || usg["output_tokens"] != float64(1) {
		return fmt.Errorf("POST /v1/messages translated: usage = %v, want input=1 output=1: %s", msg["usage"], rec.Body.String())
	}

	// 2. Bearer auth.
	bearerRec := postMessages(handler, "Authorization", "Bearer "+testDataUserAPIKey,
		`{"model":"`+testDataWantModel+`","max_tokens":64,"messages":[{"role":"user","content":"ping"}]}`)
	if bearerRec.Code != http.StatusOK {
		return fmt.Errorf("POST /v1/messages (Authorization: Bearer): status = %d, want 200, body=%s", bearerRec.Code, bearerRec.Body.String())
	}

	// 3. A bad key gets a 401 in Anthropic shape.
	badRec := postMessages(handler, "x-api-key", "not-a-real-key",
		`{"model":"`+testDataWantModel+`","max_tokens":64,"messages":[{"role":"user","content":"ping"}]}`)
	if badRec.Code != http.StatusUnauthorized {
		return fmt.Errorf("POST /v1/messages with a bad key: status = %d, want 401, body=%s", badRec.Code, badRec.Body.String())
	}
	if err := assertAnthropicErrorShape("bad key 401", badRec.Body.Bytes()); err != nil {
		return err
	}

	// 4. Streaming.
	streamRec := postMessages(handler, "x-api-key", testDataUserAPIKey,
		`{"model":"`+testDataWantModel+`","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"ping"}]}`)
	if err := assertAnthropicStream(streamRec); err != nil {
		return err
	}

	// 5. An unknown model is a 404 in Anthropic shape.
	unknownRec := postMessages(handler, "x-api-key", testDataUserAPIKey,
		`{"model":"no-such-model-anywhere","max_tokens":64,"messages":[{"role":"user","content":"ping"}]}`)
	if unknownRec.Code != http.StatusNotFound {
		return fmt.Errorf("POST /v1/messages with an unknown model: status = %d, want 404, body=%s", unknownRec.Code, unknownRec.Body.String())
	}
	if err := assertAnthropicErrorShape("unknown model 404", unknownRec.Body.Bytes()); err != nil {
		return err
	}

	// 6. Anthropic passthrough: only "model" is rewritten, to the client's
	// alias.
	passRec := postMessages(handler, "x-api-key", testDataUserAPIKey,
		`{"model":"claude-test","max_tokens":64,"system":"be terse","messages":[{"role":"user","content":"ping"}]}`)
	if passRec.Code != http.StatusOK {
		return fmt.Errorf("POST /v1/messages (anthropic passthrough): status = %d, want 200, body=%s", passRec.Code, passRec.Body.String())
	}
	var pass map[string]any
	if err := json.Unmarshal(passRec.Body.Bytes(), &pass); err != nil {
		return fmt.Errorf("POST /v1/messages passthrough: decode body: %w (body=%s)", err, passRec.Body.String())
	}
	if pass["id"] != "msg_probe" {
		return fmt.Errorf("POST /v1/messages passthrough: id = %v, want msg_probe (every field but \"model\" must survive the passthrough unchanged): %s", pass["id"], passRec.Body.String())
	}
	if pass["model"] != "claude-test" {
		return fmt.Errorf("POST /v1/messages passthrough: model = %v, want \"claude-test\" (the client's requested alias echoed back, item 4 fix — not anthropicProbeUpstream's own \"claude-upstream-real\"): %s", pass["model"], passRec.Body.String())
	}

	// 6b. The *providerHTTPError type assertion.
	upErrRec := postMessages(handler, "x-api-key", testDataUserAPIKey,
		`{"model":"claude-test","max_tokens":64,"messages":[{"role":"user","content":"make-it-fail"}]}`)
	if upErrRec.Code != http.StatusTooManyRequests {
		return fmt.Errorf("POST /v1/messages (upstream 429): status = %d, want 429, body=%s", upErrRec.Code, upErrRec.Body.String())
	}
	if err := assertAnthropicErrorShape("upstream 429", upErrRec.Body.Bytes()); err != nil {
		return err
	}
	// No X-Llmgw-Cache assertion: no cache is configured here, so it could not
	// fail; go test covers it.

	// 7. A tool_use round trip on the translated path.
	toolRec := postMessages(handler, "x-api-key", testDataUserAPIKey,
		`{"model":"`+testDataWantModel+`","max_tokens":64,`+
			`"tools":[{"name":"get_weather","description":"w","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}}],`+
			`"tool_choice":{"type":"auto"},`+
			`"messages":[{"role":"user","content":"weather?"},`+
			`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"London"}}]},`+
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"sunny"}]}]}`)
	if toolRec.Code != http.StatusOK {
		return fmt.Errorf("POST /v1/messages (tool_use round trip): status = %d, want 200, body=%s", toolRec.Code, toolRec.Body.String())
	}
	return nil
}

// assertAnthropicErrorShape checks b is {"type":"error","error":{"type":...,
// "message":...}} — what an Anthropic SDK client parses.
func assertAnthropicErrorShape(label string, b []byte) error {
	var env map[string]any
	if err := json.Unmarshal(b, &env); err != nil {
		return fmt.Errorf("/v1/messages %s: body is not JSON: %w (body=%s)", label, err, string(b))
	}
	if env["type"] != "error" {
		return fmt.Errorf("/v1/messages %s: top-level \"type\" = %v, want \"error\" (Anthropic envelope): %s", label, env["type"], string(b))
	}
	inner, _ := env["error"].(map[string]any)
	if inner == nil {
		return fmt.Errorf("/v1/messages %s: no \"error\" object: %s", label, string(b))
	}
	if _, ok := inner["type"].(string); !ok {
		return fmt.Errorf("/v1/messages %s: error.type missing: %s", label, string(b))
	}
	if _, ok := inner["message"].(string); !ok {
		return fmt.Errorf("/v1/messages %s: error.message missing: %s", label, string(b))
	}
	return nil
}

// exerciseFederatedTooLarge checks that an oversized federated reply yields
// mcpTooLargeWantMessage, which pins errors.Is under Yaegi.
func exerciseFederatedTooLarge(handler http.Handler) error {
	body := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"` + mcpProbeToolName + `","arguments":{}}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return fmt.Errorf("POST /mcp tools/call: status = %d, want 200 (JSON-RPC reports the failure in the body, not the status), body=%s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		return fmt.Errorf("decode POST /mcp tools/call body: %w (body=%s)", err, rec.Body.String())
	}
	if resp.Error == nil {
		return fmt.Errorf("POST /mcp tools/call returned no JSON-RPC error, want %q — the probe upstream's oversized response should have tripped the cap: %s", mcpTooLargeWantMessage, rec.Body.String())
	}
	if resp.Error.Message != mcpTooLargeWantMessage {
		return fmt.Errorf("POST /mcp tools/call error message = %q, want %q — errors.Is(err, errMCPResponseTooLarge) did not match under the interpreter (mcp_federation.go)", resp.Error.Message, mcpTooLargeWantMessage)
	}
	return nil
}

// targetHealthProbeView decodes an admin target's "health" object; the plugin
// type is unexported.
type targetHealthProbeView struct {
	State  string `json:"state"`
	Source string `json:"source"`
}

// pollTargetHealth polls /admin/api/targets until want holds or 5s pass: the
// sweep runs on its own goroutine.
func pollTargetHealth(handler http.Handler, name string, want func(targetHealthProbeView) bool) (targetHealthProbeView, error) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		health, err := readTargetHealth(handler, name)
		if err != nil {
			return targetHealthProbeView{}, err
		}
		if want(health) || time.Now().After(deadline) {
			return health, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// readTargetHealth returns name's own "health" object from GET
// /admin/api/targets, searching both mcpServers and agents (mcpProbeServerName
// and targetHealthDownServerName are both MCP servers, but this checks
// both arrays so a future agent-shaped call site can reuse it unchanged).
func readTargetHealth(handler http.Handler, name string) (targetHealthProbeView, error) {
	req := httptest.NewRequest(http.MethodGet, "/admin/api/targets", nil)
	req.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return targetHealthProbeView{}, fmt.Errorf("GET /admin/api/targets: status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		MCPServers []struct {
			Name   string                `json:"name"`
			Health targetHealthProbeView `json:"health"`
		} `json:"mcpServers"`
		Agents []struct {
			Name   string                `json:"name"`
			Health targetHealthProbeView `json:"health"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		return targetHealthProbeView{}, fmt.Errorf("decode GET /admin/api/targets body: %w (body=%s)", err, rec.Body.String())
	}
	for _, s := range body.MCPServers {
		if s.Name == name {
			return s.Health, nil
		}
	}
	for _, a := range body.Agents {
		if a.Name == name {
			return a.Health, nil
		}
	}
	return targetHealthProbeView{}, fmt.Errorf("target %q not in GET /admin/api/targets: %s", name, rec.Body.String())
}

// exerciseTargetHealthProbeWarmup runs first and owns the only probe sweep of
// the probeInterval window, so no later route can overwrite a passive
// observation. It waits for every MCP server's probe write, because the probes
// run concurrently. The probe-only target must read "healthy": a panic in an
// interpreted probe is recovered and would leave "unknown".
func exerciseTargetHealthProbeWarmup(handler http.Handler) error {
	warmupServerNames := []string{mcpProbeServerName, targetHealthDownServerName, targetHealthProbeOnlyServerName}
	var probeOnlyHealth targetHealthProbeView
	for _, name := range warmupServerNames {
		health, err := pollTargetHealth(handler, name, func(h targetHealthProbeView) bool {
			return h.Source == "probe"
		})
		if err != nil {
			return err
		}
		if health.Source != "probe" {
			return fmt.Errorf("TARGETHEALTH-PROBE-1: GET /admin/api/targets: %q health.source = %q, want %q (the warmup sweep must probe every configured MCP server before any later exercise runs)", name, health.Source, "probe")
		}
		if name == targetHealthProbeOnlyServerName {
			probeOnlyHealth = health
		}
	}
	if probeOnlyHealth.State != "healthy" {
		return fmt.Errorf("TARGETHEALTH-PROBE-2: GET /admin/api/targets: %q health.state = %q, want healthy (targetHealthProbeOnlyUpstream always answers initialize successfully)", targetHealthProbeOnlyServerName, probeOnlyHealth.State)
	}

	fmt.Println("yaegi-check: target health active probe sweep ran and recorded correctly interpreted")
	return nil
}

// exerciseTargetHealth: (a) one failed federated call leaves mcpProbeServerName
// "unknown", because it never succeeded and is under the threshold. (b)
// Threshold failures through the dead target's proxy path make it "unhealthy"
// in admin and in llmgateway_target_healthy.
func exerciseTargetHealth(handler http.Handler) error {
	probeHealth, err := readTargetHealth(handler, mcpProbeServerName)
	if err != nil {
		return err
	}
	if probeHealth.State != "unknown" {
		return fmt.Errorf("TARGETHEALTH-1: GET /admin/api/targets: %q health.state = %q, want unknown (one failed federated tools/call attempt, never having succeeded, below threshold — F4): %+v", mcpProbeServerName, probeHealth.State, probeHealth)
	}
	if probeHealth.Source != "traffic" {
		return fmt.Errorf("TARGETHEALTH-2: GET /admin/api/targets: %q health.source = %q, want %q", mcpProbeServerName, probeHealth.Source, "traffic")
	}

	for i := 0; i < targetHealthFailureThreshold; i++ {
		req := httptest.NewRequest(http.MethodGet, "/mcp/"+targetHealthDownServerName+"/tools/list", nil)
		req.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadGateway {
			return fmt.Errorf("TARGETHEALTH-3: GET /mcp/%s/tools/list attempt %d: status = %d, want 502 (dead upstream), body=%s", targetHealthDownServerName, i, rec.Code, rec.Body.String())
		}
	}

	downHealth, err := readTargetHealth(handler, targetHealthDownServerName)
	if err != nil {
		return err
	}
	if downHealth.State != "unhealthy" {
		return fmt.Errorf("TARGETHEALTH-4: GET /admin/api/targets: %q health.state = %q, want unhealthy after %d consecutive failures: %+v", targetHealthDownServerName, downHealth.State, targetHealthFailureThreshold, downHealth)
	}

	metricsReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	metricsReq.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	metricsRec := httptest.NewRecorder()
	handler.ServeHTTP(metricsRec, metricsReq)
	if metricsRec.Code != http.StatusOK {
		return fmt.Errorf("GET /metrics: status = %d, want 200, body=%s", metricsRec.Code, metricsRec.Body.String())
	}
	wantSample := `llmgateway_target_healthy{kind="mcp",target="` + targetHealthDownServerName + `"} 0`
	if !strings.Contains(metricsRec.Body.String(), wantSample) {
		return fmt.Errorf("TARGETHEALTH-5: GET /metrics missing %q — interpreted target-health metric diverged from the compiled shape; body=%s", wantSample, metricsRec.Body.String())
	}

	fmt.Println("yaegi-check: target health tracked and exposed correctly interpreted (admin API + /metrics)")
	return nil
}

// exerciseFederatedSSENegotiation checks POST /mcp "ping" with and without the
// SSE Accept header, so that sse.go's writer runs interpreted. ping needs no
// upstream.
func exerciseFederatedSSENegotiation(handler http.Handler) error {
	pingBody := `{"jsonrpc":"2.0","id":1,"method":"ping"}`

	jsonReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(pingBody))
	jsonReq.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
	jsonReq.Header.Set("Content-Type", "application/json")
	jsonRec := httptest.NewRecorder()
	handler.ServeHTTP(jsonRec, jsonReq)
	if jsonRec.Code != http.StatusOK {
		return fmt.Errorf("POST /mcp ping (no Accept header): status = %d, want 200, body=%s", jsonRec.Code, jsonRec.Body.String())
	}
	if ct := jsonRec.Header().Get("Content-Type"); ct != "application/json" {
		return fmt.Errorf("POST /mcp ping (no Accept header): Content-Type = %q, want %q — default framing must not change interpreted", ct, "application/json")
	}

	sseReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(pingBody))
	sseReq.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
	sseReq.Header.Set("Content-Type", "application/json")
	sseReq.Header.Set("Accept", "application/json, text/event-stream")
	sseRec := httptest.NewRecorder()
	handler.ServeHTTP(sseRec, sseReq)
	if sseRec.Code != http.StatusOK {
		return fmt.Errorf("POST /mcp ping (Accept: text/event-stream): status = %d, want 200, body=%s", sseRec.Code, sseRec.Body.String())
	}
	if ct := sseRec.Header().Get("Content-Type"); ct != "text/event-stream" {
		return fmt.Errorf("POST /mcp ping (Accept: text/event-stream): Content-Type = %q, want %q — SSE negotiation did not run interpreted", ct, "text/event-stream")
	}

	body := sseRec.Body.String()
	if !strings.HasPrefix(body, "data: ") {
		return fmt.Errorf("POST /mcp ping (Accept: text/event-stream): body does not start with \"data: \": %q", body)
	}
	if !strings.HasSuffix(body, "\n\n") {
		return fmt.Errorf("POST /mcp ping (Accept: text/event-stream): body does not end with the SSE blank-line terminator — the exact missing-terminator defect class this negotiation was added to fix: %q", body)
	}

	dataLine := strings.TrimSuffix(strings.TrimPrefix(body, "data: "), "\n\n")
	var resp struct {
		Result map[string]any  `json:"result"`
		ID     json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal([]byte(dataLine), &resp); err != nil {
		return fmt.Errorf("POST /mcp ping (Accept: text/event-stream): data line is not valid JSON-RPC: %w (line=%q)", err, dataLine)
	}
	if string(resp.ID) != "1" {
		return fmt.Errorf("POST /mcp ping (Accept: text/event-stream): id = %s, want the client's own id 1 echoed back", resp.ID)
	}

	fmt.Println("yaegi-check: federated MCP content negotiation served both JSON and SSE framing correctly, interpreted")
	return nil
}

// exerciseFailover: the 500 from failover-a must be followed by failover-b's
// answer.
func exerciseFailover(handler http.Handler, bHits *int64) error {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"`+failoverModelID+`","messages":[{"role":"user","content":"hi"}]}`,
	))
	req.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		return fmt.Errorf("POST /v1/chat/completions (feat/failover harness): status = %d, want 200 (failover-a's 500 must fall through to failover-b), body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "served by failover-b") {
		return fmt.Errorf("POST /v1/chat/completions (feat/failover harness): body does not contain failover-b's own content, want the SECOND provider's response: %s", rec.Body.String())
	}
	if atomic.LoadInt64(bHits) != 1 {
		return fmt.Errorf("feat/failover harness: failover-b upstream hit count = %d, want exactly 1", atomic.LoadInt64(bHits))
	}
	fmt.Println("yaegi-check: failover fell through from failover-a to failover-b and served its response")
	return nil
}

// exerciseBareWinnerGroupAware: a group entitled only to bare-winner-b must get
// the bare id there, although bare-winner-a sorts first. aHits must stay 0,
// unlike a failover.
func exerciseBareWinnerGroupAware(handler http.Handler, aHits *int64) error {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"`+bareWinnerModelID+`","messages":[{"role":"user","content":"hi"}]}`,
	))
	req.Header.Set("Authorization", "Bearer "+bareWinnerFriendAPIKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		return fmt.Errorf("POST /v1/chat/completions (fix/group-aware-bare-winner harness): status = %d, want 200 (%s is entitled to \"bare-winner-b\", which serves the bare id), body=%s", rec.Code, bareWinnerGroupName, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "served by bare-winner-b") {
		return fmt.Errorf("POST /v1/chat/completions (fix/group-aware-bare-winner harness): body does not contain bare-winner-b's own content, want the group-visible provider's response: %s", rec.Body.String())
	}
	if got := atomic.LoadInt64(aHits); got != 0 {
		return fmt.Errorf("fix/group-aware-bare-winner harness: bare-winner-a upstream hit count = %d, want exactly 0 (%s can never reach bare-winner-a)", got, bareWinnerGroupName)
	}

	// The catalog must attribute the bare id to bare-winner-b and never show
	// bare-winner-a.
	listReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	listReq.Header.Set("Authorization", "Bearer "+bareWinnerFriendAPIKey)
	listRec := httptest.NewRecorder()
	handler.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		return fmt.Errorf("GET /v1/models (fix/group-aware-bare-winner harness): status = %d, want 200, body=%s", listRec.Code, listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), "bare-winner-a") {
		return fmt.Errorf("GET /v1/models (fix/group-aware-bare-winner harness): body names bare-winner-a, want it invisible to %s entirely: %s", bareWinnerGroupName, listRec.Body.String())
	}
	var listBody struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listBody); err != nil {
		return fmt.Errorf("decode GET /v1/models body (fix/group-aware-bare-winner harness): %w (body=%s)", err, listRec.Body.String())
	}
	found := false
	for _, entry := range listBody.Data {
		if entry["id"] != bareWinnerModelID {
			continue
		}
		found = true
		if entry["owned_by"] != "bare-winner-b" {
			return fmt.Errorf("GET /v1/models entry %v: owned_by = %v, want %q (this group's own visible winner)", entry, entry["owned_by"], "bare-winner-b")
		}
	}
	if !found {
		return fmt.Errorf("GET /v1/models body has no bare entry for %q: %s", bareWinnerModelID, listRec.Body.String())
	}

	fmt.Println("yaegi-check: group-aware bareWinner resolved and listed bare-winner-shared via bare-winner-b, never touching bare-winner-a")
	return nil
}

// exerciseMultiGroupPersonalGrant: the personal grant's model must work, and
// another model of the same provider must be denied. Provider and model must
// come from one grant.
func exerciseMultiGroupPersonalGrant(handler http.Handler, bHits *int64) error {
	allowedBody := `{"model":"` + multiGroupAllowedModelID + `","messages":[{"role":"user","content":"hi"}]}`
	allowedReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(allowedBody))
	allowedReq.Header.Set("Authorization", "Bearer "+multiGroupUserAPIKey)
	allowedReq.Header.Set("Content-Type", "application/json")
	allowedRec := httptest.NewRecorder()
	handler.ServeHTTP(allowedRec, allowedReq)
	if allowedRec.Code != http.StatusOK {
		return fmt.Errorf("POST /v1/chat/completions (multi-group/personal-grant harness, allowed model): status = %d, want 200, body=%s", allowedRec.Code, allowedRec.Body.String())
	}
	if !strings.Contains(allowedRec.Body.String(), "served by multi-group-b") {
		return fmt.Errorf("POST /v1/chat/completions (multi-group/personal-grant harness, allowed model): body does not contain multi-group-b's own content: %s", allowedRec.Body.String())
	}
	if got := atomic.LoadInt64(bHits); got != 1 {
		return fmt.Errorf("multi-group/personal-grant harness: multi-group-b upstream hit count = %d, want exactly 1 after the allowed request", got)
	}

	deniedBody := `{"model":"` + multiGroupDeniedModelID + `","messages":[{"role":"user","content":"hi"}]}`
	deniedReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(deniedBody))
	deniedReq.Header.Set("Authorization", "Bearer "+multiGroupUserAPIKey)
	deniedReq.Header.Set("Content-Type", "application/json")
	deniedRec := httptest.NewRecorder()
	handler.ServeHTTP(deniedRec, deniedReq)
	if deniedRec.Code != http.StatusForbidden {
		return fmt.Errorf("POST /v1/chat/completions (multi-group/personal-grant harness, cross-grant model): status = %d, want 403 (the personal grant's own Models list denies %q; neither member group's grant may leak into authorizing it), body=%s", deniedRec.Code, multiGroupDeniedModelID, deniedRec.Body.String())
	}
	if got := atomic.LoadInt64(bHits); got != 1 {
		return fmt.Errorf("multi-group/personal-grant harness: multi-group-b upstream hit count = %d, want still exactly 1 (the denied request must never reach the upstream)", got)
	}

	fmt.Println("yaegi-check: multi-group user with a personal grant resolved the personal-grant provider's allowed model and was denied a cross-grant model")
	return nil
}

// exerciseMultiGroupBareWinnerFailoverAndPassthroughPaths: the bare id must
// resolve to multi-group-c, not the sorted-first multi-group-b; failover
// reaches shared-x and not multi-group-b; /v1/models lists only the entitled
// owners; passthroughPaths stay with their own provider.
func exerciseMultiGroupBareWinnerFailoverAndPassthroughPaths(handler http.Handler, bHits, cChatHits, cPassthroughHits, sharedXHits *int64) error {
	bHitsBefore := atomic.LoadInt64(bHits) // exerciseMultiGroupPersonalGrant already drove one hit

	// --- HIGH-2 + failover ---
	body := `{"model":"` + multiGroupSharedModelID + `","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+multiGroupUserAPIKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return fmt.Errorf("POST /v1/chat/completions (multi-group bareWinner/failover harness): status = %d, want 200 (bareWinner must land on \"multi-group-c\" via multiGroupOpsGroupName's own grant, then fail over to \"multi-group-shared-x\" once multi-group-c's own upstream 500s), body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "served by multi-group-shared-x") {
		return fmt.Errorf("POST /v1/chat/completions (multi-group bareWinner/failover harness): body does not contain multi-group-shared-x's own content, want the failover candidate's response: %s", rec.Body.String())
	}
	if got := atomic.LoadInt64(cChatHits); got != 1 {
		return fmt.Errorf("multi-group bareWinner/failover harness: multi-group-c chat-completions hit count = %d, want exactly 1 (bareWinner must choose multi-group-c as primary — a pre-fix, union-based bareWinner would pick \"multi-group-b\" first and never reach multi-group-c at all)", got)
	}
	if got := atomic.LoadInt64(sharedXHits); got != 1 {
		return fmt.Errorf("multi-group bareWinner/failover harness: multi-group-shared-x hit count = %d, want exactly 1 (the correctly-included failover candidate)", got)
	}
	if got := atomic.LoadInt64(bHits) - bHitsBefore; got != 0 {
		return fmt.Errorf("multi-group bareWinner/failover harness: multi-group-b hit count delta = %d, want exactly 0 (the personal grant's own Models list does not cover %q; multi-group-b must never be offered as a failover candidate for it)", got, multiGroupSharedModelID)
	}

	// --- GET /v1/models: the union this principal is entitled to ---
	listReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	listReq.Header.Set("Authorization", "Bearer "+multiGroupUserAPIKey)
	listRec := httptest.NewRecorder()
	handler.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		return fmt.Errorf("GET /v1/models (multi-group bareWinner harness): status = %d, want 200, body=%s", listRec.Code, listRec.Body.String())
	}
	var listBody struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listBody); err != nil {
		return fmt.Errorf("decode GET /v1/models body (multi-group bareWinner harness): %w (body=%s)", err, listRec.Body.String())
	}
	ownedBy := map[string]string{}
	for _, entry := range listBody.Data {
		id, idOK := entry["id"].(string)
		owner, ownerOK := entry["owned_by"].(string)
		if idOK && ownerOK {
			ownedBy[id] = owner
		}
	}
	if ownedBy[multiGroupSharedModelID] != "multi-group-c" {
		return fmt.Errorf("GET /v1/models (multi-group bareWinner harness): bare %q owned_by = %q, want \"multi-group-c\"", multiGroupSharedModelID, ownedBy[multiGroupSharedModelID])
	}
	if _, ok := ownedBy["multi-group-c/"+multiGroupSharedModelID]; !ok {
		return fmt.Errorf("GET /v1/models (multi-group bareWinner harness): missing \"multi-group-c/%s\"", multiGroupSharedModelID)
	}
	if _, ok := ownedBy["multi-group-shared-x/"+multiGroupSharedModelID]; !ok {
		return fmt.Errorf("GET /v1/models (multi-group bareWinner harness): missing \"multi-group-shared-x/%s\"", multiGroupSharedModelID)
	}
	if _, ok := ownedBy["multi-group-b/"+multiGroupSharedModelID]; ok {
		return fmt.Errorf("GET /v1/models (multi-group bareWinner harness): \"multi-group-b/%s\" must be absent (the personal grant's own Models list does not cover it)", multiGroupSharedModelID)
	}

	// --- HIGH-1: passthroughPaths coupled to the provider ---
	deniedPathReq := httptest.NewRequest(http.MethodPost, "/multi-group-c/"+multiGroupDeniedPathID, strings.NewReader(`{}`))
	deniedPathReq.Header.Set("Authorization", "Bearer "+multiGroupUserAPIKey)
	deniedPathReq.Header.Set("Content-Type", "application/json")
	deniedPathRec := httptest.NewRecorder()
	handler.ServeHTTP(deniedPathRec, deniedPathReq)
	if deniedPathRec.Code != http.StatusForbidden {
		return fmt.Errorf("POST /multi-group-c/%s (multi-group passthroughPaths harness): status = %d, want 403 (multiGroupOpsGroupName's own path restriction on its OWN provider must survive, never stripped by multiGroupEngGroupName's own unrestricted paths on a DIFFERENT provider), body=%s", multiGroupDeniedPathID, deniedPathRec.Code, deniedPathRec.Body.String())
	}
	if got := atomic.LoadInt64(cPassthroughHits); got != 0 {
		return fmt.Errorf("multi-group passthroughPaths harness: multi-group-c passthrough hit count = %d, want exactly 0 (the denied-path request must never reach the upstream)", got)
	}

	allowedPathReq := httptest.NewRequest(http.MethodPost, "/multi-group-c/"+multiGroupAllowedPathID, strings.NewReader(`{}`))
	allowedPathReq.Header.Set("Authorization", "Bearer "+multiGroupUserAPIKey)
	allowedPathReq.Header.Set("Content-Type", "application/json")
	allowedPathRec := httptest.NewRecorder()
	handler.ServeHTTP(allowedPathRec, allowedPathReq)
	if allowedPathRec.Code != http.StatusOK {
		return fmt.Errorf("POST /multi-group-c/%s (multi-group passthroughPaths harness): status = %d, want 200 (multiGroupOpsGroupName's own allowed path), body=%s", multiGroupAllowedPathID, allowedPathRec.Code, allowedPathRec.Body.String())
	}
	if got := atomic.LoadInt64(cPassthroughHits); got != 1 {
		return fmt.Errorf("multi-group passthroughPaths harness: multi-group-c passthrough hit count = %d, want exactly 1 after the allowed-path request", got)
	}

	sharedXPathReq := httptest.NewRequest(http.MethodPost, "/multi-group-shared-x/"+multiGroupDeniedPathID, strings.NewReader(`{}`))
	sharedXPathReq.Header.Set("Authorization", "Bearer "+multiGroupUserAPIKey)
	sharedXPathReq.Header.Set("Content-Type", "application/json")
	sharedXPathRec := httptest.NewRecorder()
	handler.ServeHTTP(sharedXPathRec, sharedXPathReq)
	if sharedXPathRec.Code != http.StatusOK {
		return fmt.Errorf("POST /multi-group-shared-x/%s (multi-group passthroughPaths harness): status = %d, want 200 (multiGroupEngGroupName's own provider carries no path restriction at all, regardless of multiGroupOpsGroupName's own restriction on a DIFFERENT provider), body=%s", multiGroupDeniedPathID, sharedXPathRec.Code, sharedXPathRec.Body.String())
	}

	fmt.Println("yaegi-check: multi-group principal's bareWinner/listFor/failover chose the grant-authorized owner, GET /v1/models showed exactly the union, and passthroughPaths stayed coupled to its own provider")
	return nil
}

// exerciseRound3ModelAndPathFromSameGrant: model and path authorization of a
// native passthrough must come from one grant. Both cases must get 403 without
// reaching the upstream.
func exerciseRound3ModelAndPathFromSameGrant(handler http.Handler, hits *int64) error {
	hitsBefore := atomic.LoadInt64(hits)

	p1Body := `{"model":"round3-m2"}`
	p1Req := httptest.NewRequest(http.MethodPost, "/round3-shared/v1/files", strings.NewReader(p1Body))
	p1Req.Header.Set("Authorization", "Bearer "+round3P1UserAPIKey)
	p1Req.Header.Set("Content-Type", "application/json")
	p1Rec := httptest.NewRecorder()
	handler.ServeHTTP(p1Rec, p1Req)
	if p1Rec.Code != http.StatusForbidden {
		return fmt.Errorf("P1 POST /round3-shared/v1/files (round-3 model+path-from-same-grant harness): status = %d, want 403 — round3P1AGroupName's own unrestricted path must never combine with round3P1BGroupName's own unrestricted model to authorize %q, body=%s", p1Rec.Code, round3ModelID, p1Rec.Body.String())
	}

	p2Body := `{"model":"round3-shared/other"}`
	p2Req := httptest.NewRequest(http.MethodPost, "/round3-shared/v1/files", strings.NewReader(p2Body))
	p2Req.Header.Set("Authorization", "Bearer "+round3P2UserAPIKey)
	p2Req.Header.Set("Content-Type", "application/json")
	p2Rec := httptest.NewRecorder()
	handler.ServeHTTP(p2Rec, p2Req)
	if p2Rec.Code != http.StatusForbidden {
		return fmt.Errorf("P2 POST /round3-shared/v1/files (round-3 model+path-from-same-grant harness): status = %d, want 403 — home's own unrestricted paths and friends' own unrestricted models must not combine to authorize a model the personal grant itself denies, body=%s", p2Rec.Code, p2Rec.Body.String())
	}

	if got := atomic.LoadInt64(hits) - hitsBefore; got != 0 {
		return fmt.Errorf("round-3 model+path-from-same-grant harness: round3-shared upstream hit count delta = %d, want exactly 0 (neither P1's nor P2's denied request may ever reach the upstream)", got)
	}

	// Positive control: the personal grant's allowed model on a path of the
	// primary group, whose paths a personal grant borrows.
	p2PositiveBody := `{"model":"` + round3PersonalModelID + `"}`
	p2PositiveReq := httptest.NewRequest(http.MethodPost, "/round3-shared/v1/files", strings.NewReader(p2PositiveBody))
	p2PositiveReq.Header.Set("Authorization", "Bearer "+round3P2UserAPIKey)
	p2PositiveReq.Header.Set("Content-Type", "application/json")
	p2PositiveRec := httptest.NewRecorder()
	handler.ServeHTTP(p2PositiveRec, p2PositiveReq)
	if p2PositiveRec.Code != http.StatusOK {
		return fmt.Errorf("P2+ POST /round3-shared/v1/files (round-3 model+path-from-same-grant harness): status = %d, want 200 — the personal grant's own model (%q) on a path the PRIMARY group (home) allows must succeed, body=%s", p2PositiveRec.Code, round3PersonalModelID, p2PositiveRec.Body.String())
	}
	if got := atomic.LoadInt64(hits) - hitsBefore; got != 1 {
		return fmt.Errorf("round-3 model+path-from-same-grant harness: round3-shared upstream hit count delta after the P2+ positive case = %d, want exactly 1", got)
	}

	fmt.Println("yaegi-check: native passthrough denied a model and a path that could only be authorized by combining two DIFFERENT grants (P1: two member groups; P2: primary group's paths + a personal grant's own model restriction), and allowed the personal grant's own model on the primary group's own path (P2+)")
	return nil
}

// exerciseRequestTimeout: with no client deadline, the provider's 80ms
// requestTimeout must abort a silent upstream, which proves the gateway's own
// header timeout interpreted.
func exerciseRequestTimeout(handler http.Handler) error {
	body := `{"model":"` + timeoutProviderName + `/` + timeoutProviderModel + `","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	start := time.Now()
	handler.ServeHTTP(rec, req)
	elapsed := time.Since(start)

	if elapsed > timeoutProbeMaxWait {
		return fmt.Errorf("POST /v1/chat/completions (hung provider %q) took %s, want well under %s — a hung provider must be aborted under the interpreter, not merely in compiled tests: %s", timeoutProviderName, elapsed, timeoutProbeMaxWait, rec.Body.String())
	}
	if rec.Code != http.StatusBadGateway {
		return fmt.Errorf("POST /v1/chat/completions (hung provider %q): status = %d, want 502 (upstream connection error, provider-attributed), body=%s", timeoutProviderName, rec.Code, rec.Body.String())
	}
	return nil
}

// exerciseRequestTimeoutMidBodyStall covers what the header-timeout probe
// cannot: the upstream sends headers and then stalls, so only the body watchdog
// (watchdogBody, timeout.go) can abort. It hands a method value to
// time.AfterFunc and uses sync/atomic functions under Yaegi.
func exerciseRequestTimeoutMidBodyStall(handler http.Handler) error {
	body := `{"model":"` + hungBodyProviderName + `/` + hungBodyProviderModel + `","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	start := time.Now()
	handler.ServeHTTP(rec, req)
	elapsed := time.Since(start)

	if elapsed > timeoutProbeMaxWait {
		return fmt.Errorf("POST /v1/chat/completions (mid-body-stall provider %q) took %s, want well under %s — a provider that sends headers then stalls must still be aborted under the interpreter, not merely in compiled tests: %s", hungBodyProviderName, elapsed, timeoutProbeMaxWait, rec.Body.String())
	}
	if rec.Code != http.StatusBadGateway {
		return fmt.Errorf("POST /v1/chat/completions (mid-body-stall provider %q): status = %d, want 502 (upstream connection error, provider-attributed), body=%s", hungBodyProviderName, rec.Code, rec.Body.String())
	}
	return nil
}

func exerciseAttemptAccounting(handler http.Handler) error {
	chatReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"`+testDataWantModel+`","messages":[{"role":"user","content":"hi"}]}`,
	))
	chatReq.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
	chatReq.Header.Set("Content-Type", "application/json")
	chatRec := httptest.NewRecorder()
	handler.ServeHTTP(chatRec, chatReq)
	if chatRec.Code != http.StatusOK {
		return fmt.Errorf("POST /v1/chat/completions (attempt-accounting harness): status = %d, want 200, body=%s", chatRec.Code, chatRec.Body.String())
	}

	attemptsDay, failuresDay, err := pollProviderAttemptCounters(handler, "openai")
	if err != nil {
		return err
	}
	if attemptsDay != 1 {
		return fmt.Errorf(`admin overview provider "openai" attemptsDay = %v, want 1 (Feature A attempt-accounting harness)`, attemptsDay)
	}
	if failuresDay != 0 {
		return fmt.Errorf(`admin overview provider "openai" failuresDay = %v, want 0`, failuresDay)
	}

	// A real deadline against a slow upstream must count as a failure when
	// interpreted.
	slowCtx, cancel := context.WithTimeout(context.Background(), slowRequestDeadline)
	defer cancel()
	slowReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"`+slowProviderName+`/`+slowProviderModel+`","messages":[{"role":"user","content":"hi"}]}`,
	)).WithContext(slowCtx)
	slowReq.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
	slowReq.Header.Set("Content-Type", "application/json")
	slowRec := httptest.NewRecorder()
	handler.ServeHTTP(slowRec, slowReq)
	// No status assertion: the point is the provider-health counter.

	slowAttemptsDay, slowFailuresDay, err := pollProviderAttemptCounters(handler, slowProviderName)
	if err != nil {
		return err
	}
	if slowAttemptsDay != 1 {
		return fmt.Errorf("admin overview provider %q attemptsDay = %v, want 1 (SHOULD-A timeout harness)", slowProviderName, slowAttemptsDay)
	}
	if slowFailuresDay != 1 {
		return fmt.Errorf("admin overview provider %q failuresDay = %v, want 1 — a real interpreted context-deadline timeout must count as a provider-health failure (SHOULD-A, closes the round-2 blocker)", slowProviderName, slowFailuresDay)
	}
	return nil
}

// pollProviderAttemptCounters polls overview until attemptsDay is nonzero or 2s
// pass: recordProviderAttempt writes on its own goroutine (limiter.spawn).
func pollProviderAttemptCounters(handler http.Handler, providerName string) (attemptsDay, failuresDay float64, err error) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		attemptsDay, failuresDay, err = readProviderAttemptCounters(handler, providerName)
		if err != nil {
			return 0, 0, err
		}
		if attemptsDay != 0 || time.Now().After(deadline) {
			return attemptsDay, failuresDay, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// readProviderAttemptCounters returns providerName's attemptsDay and
// failuresDay from overview, by name because providers are sorted.
func readProviderAttemptCounters(handler http.Handler, providerName string) (attemptsDay, failuresDay float64, err error) {
	req := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	req.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return 0, 0, fmt.Errorf("GET /admin/api/overview: status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}

	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		return 0, 0, fmt.Errorf("decode GET /admin/api/overview body: %w", err)
	}
	providers, ok := body["providers"].([]any)
	if !ok {
		return 0, 0, fmt.Errorf("admin overview body has no providers array: %s", rec.Body.String())
	}
	for _, raw := range providers {
		p, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if name, _ := p["name"].(string); name != providerName {
			continue
		}
		attemptsDay, _ = p["attemptsDay"].(float64)
		failuresDay, _ = p["failuresDay"].(float64)
		return attemptsDay, failuresDay, nil
	}
	return 0, 0, fmt.Errorf("admin overview body has no provider named %q: %s", providerName, rec.Body.String())
}

// readModulePath returns the module path declared by goModPath's
// "module" directive.
func readModulePath(goModPath string) (string, error) {
	f, err := os.Open(goModPath) //nolint:gosec // G703: dev tool reading go.mod under the repo root given on its own command line
	if err != nil {
		return "", err
	}
	defer f.Close() //nolint:errcheck // read-side close; nothing actionable on failure

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if after, ok := strings.CutPrefix(line, "module "); ok {
			return strings.TrimSpace(after), nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("no module directive found in %s", goModPath)
}

// readPackageName returns the package name declared by the first
// non-test .go file it finds directly inside dir. The plugin is a single
// root package, so any one of its files' declarations suffices.
func readPackageName(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		pkgName, err := scanPackageDecl(filepath.Join(dir, name))
		if err != nil {
			return "", err
		}
		if pkgName != "" {
			return pkgName, nil
		}
	}
	return "", fmt.Errorf("no package declaration found in %s", dir)
}

// scanPackageDecl reads path's leading "package X" line, if any.
func scanPackageDecl(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // G703: dev tool reading Go files under the repo root given on its own command line
	if err != nil {
		return "", err
	}
	defer f.Close() //nolint:errcheck // read-side close; nothing actionable on failure

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if after, ok := strings.CutPrefix(line, "package "); ok {
			return strings.TrimSpace(after), nil
		}
	}
	return "", scanner.Err()
}

// copyRepoSource copies repoRoot into destDir (GOPATH/src/{modulePath}, where
// Yaegi resolves imports), minus excludedTopLevelDirs.
func copyRepoSource(repoRoot, destDir string) error {
	entries, err := os.ReadDir(repoRoot)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(destDir, 0o750); err != nil { //nolint:gosec // G703: dev tool copying under paths from its own command line and temp dirs
		return err
	}
	for _, e := range entries {
		if excludedTopLevelDirs[e.Name()] {
			continue
		}
		src := filepath.Join(repoRoot, e.Name())
		dst := filepath.Join(destDir, e.Name())
		if e.IsDir() {
			if err := copyDir(src, dst); err != nil {
				return err
			}
			continue
		}
		if err := copyFile(src, dst); err != nil {
			return err
		}
	}
	return nil
}

// copyDir recursively copies src to dst.
func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error { //nolint:gosec // G703: dev tool copying under paths from its own command line and temp dirs
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o750) //nolint:gosec // G703: dev tool copying under paths from its own command line and temp dirs
		}
		return copyFile(path, target)
	})
}

// copyFile copies src to dst, creating dst's parent directory if needed.
func copyFile(src, dst string) error {
	in, err := os.Open(src) //nolint:gosec // G703: dev tool copying under paths from its own command line and temp dirs
	if err != nil {
		return err
	}
	defer in.Close() //nolint:errcheck // read-side close; nothing actionable on failure

	if err = os.MkdirAll(filepath.Dir(dst), 0o750); err != nil { //nolint:gosec // G703: dev tool copying under paths from its own command line and temp dirs
		return err
	}
	out, err := os.Create(dst) //nolint:gosec // G703: dev tool copying under paths from its own command line and temp dirs
	if err != nil {
		return err
	}
	defer out.Close() //nolint:errcheck // Close's error is checked explicitly below
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Close()
}

// yamlLine is one non-blank, non-comment line of a YAML file, with
// leading whitespace stripped and recorded as indent.
type yamlLine struct {
	text   string
	indent int
}

// extractTraefikYAMLTestData reads .traefik.yml's testData with a small
// indentation parser that covers only that file's shape. Traefik parses YAML
// itself, so the plugin never does.
func extractTraefikYAMLTestData(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // G703: dev tool copying under paths from its own command line and temp dirs
	if err != nil {
		return nil, err
	}
	lines := tokenizeYAMLLines(string(raw))
	block := extractTestDataBlock(lines)
	if block == nil {
		return nil, fmt.Errorf("%s has no top-level testData: block", path)
	}
	pos := 0
	v := parseBlock(block, &pos, block[0].indent)
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s testData: block is not a map", path)
	}
	return m, nil
}

// tokenizeYAMLLines splits raw into non-blank, non-comment yamlLines,
// each carrying its own leading-space count as indent.
func tokenizeYAMLLines(raw string) []yamlLine {
	var out []yamlLine
	for _, ln := range strings.Split(raw, "\n") {
		trimmedRight := strings.TrimRight(ln, " \t\r")
		content := strings.TrimLeft(trimmedRight, " ")
		if content == "" || strings.HasPrefix(content, "#") {
			continue
		}
		out = append(out, yamlLine{indent: len(trimmedRight) - len(content), text: content})
	}
	return out
}

// extractTestDataBlock returns the lines nested under a top-level (indent
// 0) "testData:" line, or nil if lines has none.
func extractTestDataBlock(lines []yamlLine) []yamlLine {
	for i, l := range lines {
		if l.indent != 0 || l.text != "testData:" {
			continue
		}
		var block []yamlLine
		for j := i + 1; j < len(lines) && lines[j].indent > 0; j++ {
			block = append(block, lines[j])
		}
		return block
	}
	return nil
}

// parseBlock parses the run of lines starting at *pos that share indent,
// dispatching to parseList when the first such line is a "-" item and to
// parseMap otherwise.
func parseBlock(lines []yamlLine, pos *int, indent int) any {
	if *pos >= len(lines) || lines[*pos].indent != indent {
		return map[string]any{}
	}
	if strings.HasPrefix(lines[*pos].text, "-") {
		return parseList(lines, pos, indent)
	}
	return parseMap(lines, pos, indent)
}

// parseMap consumes every consecutive "key: value" line at indent,
// recursing into parseBlock for a key whose value is empty (a nested
// block follows on deeper-indented lines).
func parseMap(lines []yamlLine, pos *int, indent int) map[string]any {
	m := map[string]any{}
	for *pos < len(lines) && lines[*pos].indent == indent {
		key, val, _ := strings.Cut(lines[*pos].text, ":")
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		*pos++
		if val != "" {
			m[key] = collectionOrScalar(val)
			continue
		}
		if *pos < len(lines) && lines[*pos].indent > indent {
			m[key] = parseBlock(lines, pos, lines[*pos].indent)
		} else {
			m[key] = map[string]any{}
		}
	}
	return m
}

// parseList reads the "- ..." lines at indent. An item with a colon starts a
// flat map; any other item is a scalar.
func parseList(lines []yamlLine, pos *int, indent int) []any {
	var out []any
	for *pos < len(lines) && lines[*pos].indent == indent && strings.HasPrefix(lines[*pos].text, "-") {
		item := strings.TrimSpace(strings.TrimPrefix(lines[*pos].text, "-"))
		if item == "" {
			*pos++
			continue
		}
		if !strings.Contains(item, ":") {
			out = append(out, parseScalar(item))
			*pos++
			continue
		}

		m := map[string]any{}
		key, val, _ := strings.Cut(item, ":")
		m[strings.TrimSpace(key)] = collectionOrScalar(strings.TrimSpace(val))
		*pos++

		childIndent := indent + 2
		for *pos < len(lines) && lines[*pos].indent >= childIndent {
			k, v, _ := strings.Cut(lines[*pos].text, ":")
			m[strings.TrimSpace(k)] = collectionOrScalar(strings.TrimSpace(v))
			*pos++
		}
		out = append(out, m)
	}
	return out
}

// collectionOrScalar maps "{}", "[]" and "[a, b]" to collections and anything
// else to a scalar. It does not recurse.
func collectionOrScalar(val string) any {
	switch val {
	case "{}":
		return map[string]any{}
	case "[]":
		return []any{}
	}
	if strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") {
		var items []any
		for _, part := range strings.Split(val[1:len(val)-1], ",") {
			items = append(items, parseScalar(strings.TrimSpace(part)))
		}
		return items
	}
	return parseScalar(val)
}

// parseScalar converts a YAML scalar token to a bool, int64, float64, or
// string, in that preference order, stripping a matching pair of quotes
// first.
func parseScalar(s string) any {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	switch s {
	case "true":
		return true
	case "false":
		return false
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f
	}
	return s
}

// modelUsageCanonicalID is the "provider/model" scope id that the chat probe is
// attributed to.
const modelUsageCanonicalID = "openai/" + testDataWantModel

// exerciseModelUsageRanking runs one chat completion, then reads the model
// ranking and the model's history. The path uses a post-response scope
// (withModelScope), sort.Slice and a JSON encode of a new type, which can all
// differ under Yaegi.
func exerciseModelUsageRanking(handler http.Handler) error {
	chatReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"`+testDataWantModel+`","messages":[{"role":"user","content":"hi"}]}`,
	))
	chatReq.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
	chatReq.Header.Set("Content-Type", "application/json")
	chatRec := httptest.NewRecorder()
	handler.ServeHTTP(chatRec, chatReq)
	if chatRec.Code != http.StatusOK {
		return fmt.Errorf("POST /v1/chat/completions (model-usage harness): status = %d, want 200, body=%s", chatRec.Code, chatRec.Body.String())
	}

	models, err := pollModelRanking(handler)
	if err != nil {
		return err
	}

	// Every ranked entry must be nonzero, or the server-side filter did not
	// run.
	var found bool
	for _, raw := range models {
		entry, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("GET /admin/api/usage/models: entry is not an object: %v", raw)
		}
		id, _ := entry["id"].(string)
		value, _ := entry["value"].(float64)
		if value == 0 {
			return fmt.Errorf("GET /admin/api/usage/models listed %q at value 0 — only non-zero models may be returned", id)
		}
		if id == modelUsageCanonicalID {
			found = true
		}
	}
	if !found {
		return fmt.Errorf("GET /admin/api/usage/models did not list %q after a served request: %v", modelUsageCanonicalID, models)
	}

	// Model usage is a scope kind, so it must also answer as a history scope.
	histReq := httptest.NewRequest(http.MethodGet,
		"/admin/api/usage/history?scope=model:"+url.QueryEscape(modelUsageCanonicalID)+"&metric=req&window=day&span=1", nil)
	histReq.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	histRec := httptest.NewRecorder()
	handler.ServeHTTP(histRec, histReq)
	if histRec.Code != http.StatusOK {
		return fmt.Errorf("GET /admin/api/usage/history for scope model:%s: status = %d, want 200, body=%s",
			modelUsageCanonicalID, histRec.Code, histRec.Body.String())
	}
	var hist map[string]any
	if err := json.Unmarshal(histRec.Body.Bytes(), &hist); err != nil {
		return fmt.Errorf("decode model history body: %w", err)
	}
	points, ok := hist["points"].([]any)
	if !ok || len(points) != 1 {
		return fmt.Errorf("model history points = %v, want exactly 1 bucket: %s", hist["points"], histRec.Body.String())
	}
	point, ok := points[0].(map[string]any)
	if !ok {
		return fmt.Errorf("model history point is not an object: %v", points[0])
	}
	if value, _ := point["value"].(float64); value < 1 {
		return fmt.Errorf("model history value = %v, want at least 1 request attributed to %q", point["value"], modelUsageCanonicalID)
	}

	// An unknown id must 404, not return an empty series.
	unknownReq := httptest.NewRequest(http.MethodGet,
		"/admin/api/usage/history?scope=model:openai/no-such-model&metric=req&window=day&span=1", nil)
	unknownReq.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	unknownRec := httptest.NewRecorder()
	handler.ServeHTTP(unknownRec, unknownReq)
	if unknownRec.Code != http.StatusNotFound {
		return fmt.Errorf("GET /admin/api/usage/history for an uncatalogued model: status = %d, want 404, body=%s",
			unknownRec.Code, unknownRec.Body.String())
	}

	fmt.Println("yaegi-check: per-model usage ranking and model-scoped history served under the interpreter; only non-zero models listed, uncatalogued model 404s")
	return nil
}

// pollModelRanking polls until a model is ranked or 2s pass: the accounting
// write can lag under Yaegi.
func pollModelRanking(handler http.Handler) ([]any, error) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		req := httptest.NewRequest(http.MethodGet, "/admin/api/usage/models?metric=req&window=day", nil)
		req.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			return nil, fmt.Errorf("GET /admin/api/usage/models: status = %d, want 200, body=%s", rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			return nil, fmt.Errorf("decode GET /admin/api/usage/models body: %w", err)
		}
		models, ok := body["models"].([]any)
		if !ok {
			return nil, fmt.Errorf("admin usage/models body has no models array: %s", rec.Body.String())
		}
		if len(models) > 0 || time.Now().After(deadline) {
			return models, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// freeModelDetailCanonicalID is free only because attemptAccountingOverride
// sets modelMeta free:true; it has no price.
const freeModelDetailCanonicalID = provenanceEstProviderName + "/" + provenanceEstProviderModel

// pollUsageModelsDetail is pollModelRanking for detail=1.
func pollUsageModelsDetail(handler http.Handler) ([]any, error) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		req := httptest.NewRequest(http.MethodGet, "/admin/api/usage/models?metric=cost&window=day&detail=1", nil)
		req.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			return nil, fmt.Errorf("GET /admin/api/usage/models?detail=1: status = %d, want 200, body=%s", rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			return nil, fmt.Errorf("decode GET /admin/api/usage/models?detail=1 body: %w", err)
		}
		models, ok := body["models"].([]any)
		if !ok {
			return nil, fmt.Errorf("admin usage/models?detail=1 body has no models array: %s", rec.Body.String())
		}
		if len(models) > 0 || time.Now().After(deadline) {
			return models, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// exerciseFreeModelUsageDetail checks that a zero-cost free model still ranks
// by cost with detail=1; without detail, zero entries are dropped.
func exerciseFreeModelUsageDetail(handler http.Handler) error {
	models, err := pollUsageModelsDetail(handler)
	if err != nil {
		return err
	}
	for _, raw := range models {
		entry, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("GET /admin/api/usage/models?detail=1: entry is not an object: %v", raw)
		}
		if id, _ := entry["id"].(string); id != freeModelDetailCanonicalID {
			continue
		}
		value, _ := entry["value"].(float64)
		if value != 0 {
			return fmt.Errorf("detail=1 entry %q: value = %v, want 0 (metric=cost, and its price is genuinely unknown)", freeModelDetailCanonicalID, value)
		}
		free, _ := entry["free"].(bool)
		if !free {
			return fmt.Errorf("detail=1 entry %q: free = %v, want true (modelMeta free:true override)", freeModelDetailCanonicalID, entry["free"])
		}
		requests, _ := entry["requests"].(float64)
		if requests <= 0 {
			return fmt.Errorf("detail=1 entry %q: requests = %v, want > 0", freeModelDetailCanonicalID, entry["requests"])
		}
		fmt.Println("yaegi-check: GET /admin/api/usage/models detail=1 lists a modelMeta-free model at value 0 with its real request count, under the interpreter")
		return nil
	}
	return fmt.Errorf("GET /admin/api/usage/models?detail=1 did not list %q: %v", freeModelDetailCanonicalID, models)
}

// modelUsageDetailRequests reads id's request count. No poll: account() writes
// synchronously. A missing id is 0.
func modelUsageDetailRequests(handler http.Handler, id string) (int64, error) {
	models, err := pollUsageModelsDetail(handler)
	if err != nil {
		return 0, err
	}
	for _, raw := range models {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if entry["id"] != id {
			continue
		}
		reqs, _ := entry["requests"].(float64)
		return int64(reqs), nil
	}
	return 0, nil
}

// exerciseMediaModelUsage checks that POST /v1/images/generations adds exactly
// one request to the model's counter (withModelScope with an empty scope list).
func exerciseMediaModelUsage(handler http.Handler) error {
	before, err := modelUsageDetailRequests(handler, modelUsageCanonicalID)
	if err != nil {
		return err
	}

	imgReq := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(
		`{"model":"`+testDataWantModel+`","prompt":"a cat"}`,
	))
	imgReq.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
	imgReq.Header.Set("Content-Type", "application/json")
	imgRec := httptest.NewRecorder()
	handler.ServeHTTP(imgRec, imgReq)
	if imgRec.Code != http.StatusOK {
		return fmt.Errorf("POST /v1/images/generations (media-model-usage harness): status = %d, want 200, body=%s", imgRec.Code, imgRec.Body.String())
	}

	after, err := modelUsageDetailRequests(handler, modelUsageCanonicalID)
	if err != nil {
		return err
	}
	if after != before+1 {
		return fmt.Errorf("GET /admin/api/usage/models detail=1 requests for %q = %d, want exactly %d (before=%d, one served media request must add exactly one)", modelUsageCanonicalID, after, before+1, before)
	}

	fmt.Println("yaegi-check: a served media route (POST /v1/images/generations) incremented its model's own per-model request counter, under the interpreter")
	return nil
}

// exerciseAdminOverviewReplicaAndWarnings checks that overview reports a
// replica id and a warnings array that is never null (a nil slice under Yaegi
// would encode as null). Only presence and type are asserted.
func exerciseAdminOverviewReplicaAndWarnings(handler http.Handler) error {
	req := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	req.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return fmt.Errorf("GET /admin/api/overview (replica/warnings probe): status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		return fmt.Errorf("decode GET /admin/api/overview body: %w", err)
	}
	replica, _ := body["replica"].(string)
	if replica == "" {
		return fmt.Errorf(`GET /admin/api/overview: "replica" = %q, want non-empty (F4/F9: os.Hostname() -> $HOSTNAME -> "unknown")`, replica)
	}
	if _, ok := body["warnings"].([]any); !ok {
		return fmt.Errorf(`GET /admin/api/overview: "warnings" did not decode as a JSON array (want never-nil, F10): %v`, body["warnings"])
	}
	fmt.Println("yaegi-check: GET /admin/api/overview carries a non-empty replica id and a never-nil warnings array under the interpreter")
	return nil
}

// exerciseUsageModelsSpan checks ?span= on /admin/api/usage/models; 24 is
// within the hour window's cap.
func exerciseUsageModelsSpan(handler http.Handler) error {
	req := httptest.NewRequest(http.MethodGet, "/admin/api/usage/models?metric=req&window=hour&span=24", nil)
	req.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return fmt.Errorf("GET /admin/api/usage/models?span=24: status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		return fmt.Errorf("decode GET /admin/api/usage/models body: %w", err)
	}
	if span, _ := body["span"].(float64); span != 24 {
		return fmt.Errorf(`GET /admin/api/usage/models?span=24: "span" = %v, want 24 (F2's own echoed, resolved span)`, body["span"])
	}
	fmt.Println("yaegi-check: GET /admin/api/usage/models honors ?span=24 on window=hour and echoes it back under the interpreter")
	return nil
}

// exerciseRateLimitEventAndRejections checks that a rejection reaches the event
// ring and total.rejectionsPerDay. The events probe user has
// requestsPerMinute:1, so the second call gets a 429.
func exerciseRateLimitEventAndRejections(handler http.Handler) error {
	body := `{"model":"` + testDataWantModel + `","messages":[{"role":"user","content":"hi"}]}`

	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req1.Header.Set("Authorization", "Bearer "+eventsProbeUserAPIKey)
	req1.Header.Set("Content-Type", "application/json")
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		return fmt.Errorf("POST /v1/chat/completions (rate-limit-event harness, 1st call): status = %d, want 200, body=%s", rec1.Code, rec1.Body.String())
	}

	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req2.Header.Set("Authorization", "Bearer "+eventsProbeUserAPIKey)
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests {
		return fmt.Errorf("POST /v1/chat/completions (rate-limit-event harness, 2nd call): status = %d, want 429 (over requestsPerMinute:1), body=%s", rec2.Code, rec2.Body.String())
	}

	eventsReq := httptest.NewRequest(http.MethodGet, "/admin/api/events?limit=10", nil)
	eventsReq.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	eventsRec := httptest.NewRecorder()
	handler.ServeHTTP(eventsRec, eventsReq)
	if eventsRec.Code != http.StatusOK {
		return fmt.Errorf("GET /admin/api/events?limit=10: status = %d, want 200, body=%s", eventsRec.Code, eventsRec.Body.String())
	}
	var eventsBody map[string]any
	if err := json.Unmarshal(eventsRec.Body.Bytes(), &eventsBody); err != nil {
		return fmt.Errorf("decode GET /admin/api/events body: %w", err)
	}
	events, _ := eventsBody["events"].([]any)
	if len(events) == 0 {
		return fmt.Errorf("GET /admin/api/events: want at least one event, body=%s", eventsRec.Body.String())
	}
	first, ok := events[0].(map[string]any)
	if !ok {
		return fmt.Errorf("GET /admin/api/events: events[0] is not an object: %v", events[0])
	}
	if kind, _ := first["kind"].(string); kind != "rate_limit" {
		return fmt.Errorf(`GET /admin/api/events: events[0] (newest first).kind = %q, want "rate_limit"`, kind)
	}
	if route, _ := first["route"].(string); route != "chat/completions" {
		return fmt.Errorf(`GET /admin/api/events: events[0].route = %q, want "chat/completions"`, route)
	}

	usageReq := httptest.NewRequest(http.MethodGet, "/admin/api/usage", nil)
	usageReq.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	usageRec := httptest.NewRecorder()
	handler.ServeHTTP(usageRec, usageReq)
	if usageRec.Code != http.StatusOK {
		return fmt.Errorf("GET /admin/api/usage: status = %d, want 200, body=%s", usageRec.Code, usageRec.Body.String())
	}
	var usageBody map[string]any
	if err := json.Unmarshal(usageRec.Body.Bytes(), &usageBody); err != nil {
		return fmt.Errorf("decode GET /admin/api/usage body: %w", err)
	}
	total, ok := usageBody["total"].(map[string]any)
	if !ok {
		return fmt.Errorf("GET /admin/api/usage: no total object: %s", usageRec.Body.String())
	}
	if rejPerDay, _ := total["rejectionsPerDay"].(float64); rejPerDay < 1 {
		return fmt.Errorf("GET /admin/api/usage: total.rejectionsPerDay = %v, want >= 1 after a real 429 (F4)", total["rejectionsPerDay"])
	}

	fmt.Println("yaegi-check: a real 429 recorded a rate_limit event (GET /admin/api/events) and incremented total.rejectionsPerDay (GET /admin/api/usage) under the interpreter")
	return nil
}

// exerciseUpstreamAndTimeoutEvents checks recordUpstreamEvent's classification:
// Yaegi v0.16.1 can leave kind and status empty after a multi-value assignment
// with a method call. A single 500 provider gives kind "upstream". The hung
// provider gives a client 502 but an event status 504; the two differ on
// purpose.
func exerciseUpstreamAndTimeoutEvents(handler http.Handler) error {
	upstreamReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"`+eventsUpstreamErrorProviderModel+`","messages":[{"role":"user","content":"hi"}]}`,
	))
	upstreamReq.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
	upstreamReq.Header.Set("Content-Type", "application/json")
	upstreamRec := httptest.NewRecorder()
	handler.ServeHTTP(upstreamRec, upstreamReq)
	if upstreamRec.Code != http.StatusInternalServerError {
		return fmt.Errorf("POST /v1/chat/completions (upstream-event harness, provider %q): status = %d, want 500 (no failover candidate configured), body=%s", eventsUpstreamErrorProviderName, upstreamRec.Code, upstreamRec.Body.String())
	}
	kind, status, err := latestEventKindAndStatus(handler)
	if err != nil {
		return err
	}
	if kind != "upstream" {
		return fmt.Errorf(`GET /admin/api/events: newest event kind = %q, want "upstream" after a real 500`, kind)
	}
	if status != http.StatusInternalServerError {
		return fmt.Errorf("GET /admin/api/events: newest (upstream) event status = %d, want 500", status)
	}

	timeoutReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"`+timeoutProviderName+`/`+timeoutProviderModel+`","messages":[{"role":"user","content":"hi"}]}`,
	))
	timeoutReq.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
	timeoutReq.Header.Set("Content-Type", "application/json")
	timeoutRec := httptest.NewRecorder()
	handler.ServeHTTP(timeoutRec, timeoutReq)
	if timeoutRec.Code != http.StatusBadGateway {
		return fmt.Errorf("POST /v1/chat/completions (timeout-event harness, provider %q): status = %d, want 502 (upstream connection error, provider-attributed — exerciseRequestTimeout's own contract), body=%s", timeoutProviderName, timeoutRec.Code, timeoutRec.Body.String())
	}
	kind, status, err = latestEventKindAndStatus(handler)
	if err != nil {
		return err
	}
	if kind != "timeout" {
		return fmt.Errorf(`GET /admin/api/events: newest event kind = %q, want "timeout" after a real request-timeout abort`, kind)
	}
	if status != http.StatusGatewayTimeout {
		return fmt.Errorf("GET /admin/api/events: newest (timeout) event status = %d, want 504 (recordUpstreamEvent's own fixed value, distinct from the 502 the client saw)", status)
	}

	fmt.Println("yaegi-check: recordUpstreamEvent classified a real 500 as kind \"upstream\"/500 and a real request-timeout abort as kind \"timeout\"/504 under the interpreter")
	return nil
}

const (
	routerProbeBadProvider = "routerprobe-bad"
	routerProbeOKProvider  = "routerprobe-ok"
	routerProbeEscalating  = "rp-auto"
	routerProbeHashed      = "rp-hash"
	routerProbeBalanced    = "rp-bal"
	routerProbePool        = "rp-pool"
	routerProbeSession     = "rp-sess"
	routerProbeTier0       = "rp-t0"
	routerProbeTier1       = "rp-t1"
	routerProbeDenyGroup   = "routerprobe-deny"
	routerProbeDenyAPIKey  = "sk-router-deny" // #nosec G101 -- test fixture literal, not a real credential
)

func routerProbeChat(handler http.Handler, model, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`,
	))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// exerciseRouterBalanced sends two idle requests to a balanced router and wants two leaders:
// the rotation counter (sync/atomic) and the stable sort run under the interpreter.
func exerciseRouterBalanced(handler http.Handler, router string) error {
	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		rec := routerProbeChat(handler, router, testDataUserAPIKey)
		if rec.Code != http.StatusOK {
			return fmt.Errorf("POST /v1/chat/completions (router %q, balanced selection): status = %d, want 200, body=%s", router, rec.Code, rec.Body.String())
		}
		seen[rec.Header().Get("X-Llmgw-Routed-Model")] = true
	}
	if !seen[routerProbeOKProvider+"/rp-ok-a"] || !seen[routerProbeOKProvider+"/rp-ok-b"] {
		return fmt.Errorf("router %q: two idle requests reached %v, want one each on %s/rp-ok-a and %s/rp-ok-b", router, seen, routerProbeOKProvider, routerProbeOKProvider)
	}
	fmt.Printf("yaegi-check: router %q rotated two idle requests across both candidates under the interpreter\n", router)
	return nil
}

// exerciseSmartRouter drives the smart router under the interpreter: tier
// escalation after a 500, hash selection (hash/fnv), the escalation metric,
// and the *routerTargetError type assertion on a denied router.
func exerciseSmartRouter(handler http.Handler) error {
	rec := routerProbeChat(handler, routerProbeEscalating, testDataUserAPIKey)
	if rec.Code != http.StatusOK {
		return fmt.Errorf("POST /v1/chat/completions (router %q, tier-0 upstream 500): status = %d, want 200 via escalation, body=%s", routerProbeEscalating, rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Llmgw-Router-Tier"); got != routerProbeTier1 {
		return fmt.Errorf("router %q: X-Llmgw-Router-Tier = %q, want %q", routerProbeEscalating, got, routerProbeTier1)
	}

	rec = routerProbeChat(handler, routerProbeHashed, testDataUserAPIKey)
	if rec.Code != http.StatusOK {
		return fmt.Errorf("POST /v1/chat/completions (router %q, hash selection): status = %d, want 200, body=%s", routerProbeHashed, rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("X-Llmgw-Routed-Model"); !strings.HasPrefix(got, routerProbeOKProvider+"/rp-ok-") {
		return fmt.Errorf("router %q: X-Llmgw-Routed-Model = %q, want a %s/rp-ok-* model", routerProbeHashed, got, routerProbeOKProvider)
	}

	if err := exerciseRouterSession(handler); err != nil {
		return err
	}
	for _, router := range []string{routerProbeBalanced, routerProbePool} {
		if err := exerciseRouterBalanced(handler, router); err != nil {
			return err
		}
	}

	rec = routerProbeChat(handler, routerProbeEscalating, routerProbeDenyAPIKey)
	if rec.Code != http.StatusForbidden {
		return fmt.Errorf("POST /v1/chat/completions (router %q, every target denied): status = %d, want 403, body=%s", routerProbeEscalating, rec.Code, rec.Body.String())
	}
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env.Error.Message == "" {
		return fmt.Errorf("denied router response is not an error envelope: err=%v body=%s", err, rec.Body.String())
	}

	metricsReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	metricsReq.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	metricsRec := httptest.NewRecorder()
	handler.ServeHTTP(metricsRec, metricsReq)
	want := `llmgateway_router_escalations_total{router="` + routerProbeEscalating + `",from_tier="` + routerProbeTier0 + `",to_tier="` + routerProbeTier1 + `"} 1`
	if !strings.Contains(metricsRec.Body.String(), want) {
		return fmt.Errorf("GET /metrics: missing %q; body=%s", want, metricsRec.Body.String())
	}

	fmt.Println("yaegi-check: smart router escalated tier-0 500 to tier-1, hash selection served, denied router returned a 403 envelope, escalation metric incremented under the interpreter")
	return nil
}

// exerciseRouterSession drives a session-enabled v2 router under the interpreter: the first
// request escalates past the failing tier 0, so the pin makes the second one start at tier 1.
func exerciseRouterSession(handler http.Handler) error {
	post := func(text string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			`{"model":"`+routerProbeSession+`","metadata":{"user_id":"yaegi-probe"},"messages":[{"role":"user","content":"`+text+`"}]}`,
		))
		req.Header.Set("Authorization", "Bearer "+testDataUserAPIKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	first := post("hi")
	if first.Code != http.StatusOK || first.Header().Get("X-Llmgw-Router-Tier") != routerProbeTier1 || first.Header().Get("X-Llmgw-Router-Reason") != "score" {
		return fmt.Errorf("router %q first request: status=%d tier=%q reason=%q, want 200 %s score", routerProbeSession, first.Code, first.Header().Get("X-Llmgw-Router-Tier"), first.Header().Get("X-Llmgw-Router-Reason"), routerProbeTier1)
	}
	second := post("hello again")
	if second.Code != http.StatusOK || second.Header().Get("X-Llmgw-Router-Reason") != "session" {
		return fmt.Errorf("router %q second request: status=%d reason=%q, want 200 session", routerProbeSession, second.Code, second.Header().Get("X-Llmgw-Router-Reason"))
	}
	// The same ask again inside the regenerate window is a retry of an answer the user did not take.
	third := post("hello again")
	if third.Code != http.StatusOK || third.Header().Get("X-Llmgw-Router-Reason") != "bump" {
		return fmt.Errorf("router %q regenerate: status=%d reason=%q, want 200 bump", routerProbeSession, third.Code, third.Header().Get("X-Llmgw-Router-Reason"))
	}
	fmt.Println("yaegi-check: session router pinned the escalated tier, routed the next turn by the session and bumped a regenerate under the interpreter")
	return nil
}

// latestEventKindAndStatus returns the newest event's kind and status.
func latestEventKindAndStatus(handler http.Handler) (kind string, status int, err error) {
	req := httptest.NewRequest(http.MethodGet, "/admin/api/events?limit=1", nil)
	req.Header.Set("Authorization", "Bearer "+attemptAccountingAdminAPIKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return "", 0, fmt.Errorf("GET /admin/api/events?limit=1: status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if jsonErr := json.Unmarshal(rec.Body.Bytes(), &body); jsonErr != nil {
		return "", 0, fmt.Errorf("decode GET /admin/api/events body: %w", jsonErr)
	}
	events, _ := body["events"].([]any)
	if len(events) == 0 {
		return "", 0, fmt.Errorf("GET /admin/api/events?limit=1: want at least one event, body=%s", rec.Body.String())
	}
	first, ok := events[0].(map[string]any)
	if !ok {
		return "", 0, fmt.Errorf("GET /admin/api/events?limit=1: events[0] is not an object: %v", events[0])
	}
	k, _ := first["kind"].(string)
	s, _ := first["status"].(float64)
	return k, int(s), nil
}

// writeFakeChatStream answers a streaming chat completion with one text
// chunk, one tool call split over two chunks, the finish chunk, the usage
// chunk and [DONE], flushing after each frame.
func writeFakeChatStream(w http.ResponseWriter) {
	frames := []string{
		`{"id":"c1","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]}}]}`,
		`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"id":"c1","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
		`[DONE]`,
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	f, _ := w.(http.Flusher)
	for _, fr := range frames {
		_, _ = io.WriteString(w, "data: "+fr+"\n\n")
		if f != nil {
			f.Flush()
		}
	}
}

// assertAnthropicStream checks a streamed /v1/messages answer to
// writeFakeChatStream: event order, the text and tool_use blocks, the
// stop reason and the usage.
func assertAnthropicStream(rec *httptest.ResponseRecorder) error {
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/event-stream") {
		return fmt.Errorf("POST /v1/messages stream: status = %d, Content-Type = %q, body=%s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	var names []string
	var datas []map[string]any
	for _, frame := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n\n") {
		var name, data string
		for _, line := range strings.Split(frame, "\n") {
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				name = v
			}
			if v, ok := strings.CutPrefix(line, "data: "); ok {
				data = v
			}
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(data), &m); err != nil || m["type"] != name {
			return fmt.Errorf("POST /v1/messages stream: bad frame %q", frame)
		}
		names = append(names, name)
		datas = append(datas, m)
	}
	want := "message_start content_block_start content_block_delta content_block_stop content_block_start content_block_delta content_block_delta content_block_stop message_delta message_stop"
	if got := strings.Join(names, " "); got != want {
		return fmt.Errorf("POST /v1/messages stream: events = %s, want %s", got, want)
	}
	field := func(i int, key string) map[string]any { v, _ := datas[i][key].(map[string]any); return v }
	if field(0, "message")["model"] != testDataWantModel || field(2, "delta")["text"] != "hi" {
		return fmt.Errorf("POST /v1/messages stream: message_start/text = %v / %v", datas[0], datas[2])
	}
	if tool := field(4, "content_block"); tool["type"] != "tool_use" || tool["name"] != "get_weather" {
		return fmt.Errorf("POST /v1/messages stream: tool block = %v", tool)
	}
	args, _ := field(5, "delta")["partial_json"].(string)
	more, _ := field(6, "delta")["partial_json"].(string)
	if args+more != `{"city":"Paris"}` {
		return fmt.Errorf("POST /v1/messages stream: tool arguments = %q", args+more)
	}
	if field(8, "delta")["stop_reason"] != "tool_use" || field(8, "usage")["output_tokens"] != float64(1) {
		return fmt.Errorf("POST /v1/messages stream: message_delta = %v", datas[8])
	}
	fmt.Println("yaegi-check: /v1/messages streamed text and tool_use events, interpreted")
	return nil
}
