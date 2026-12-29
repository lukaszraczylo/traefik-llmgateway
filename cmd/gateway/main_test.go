package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lukaszraczylo/oss-telemetry"
	traefikllmgateway "github.com/lukaszraczylo/traefik-llmgateway"
	yaml "go.yaml.in/yaml/v3"
)

// fixturePath is a production config without key material: every provider key
// is a file: reference. testdata/ is export-ignored, so it is not in the plugin
// tarball.
const fixturePath = "testdata/llmgw-config.yaml"

// Taken from the fixture: what the direct-YAML decode destroys.
const (
	fixtureProviders    = 18
	fixtureMCPServers   = 11
	fixtureModelAliases = 3
	fixtureModelMeta    = 21
	fixtureAgents       = 34
	fixtureGroups       = 3
	fixtureUsersFile    = "/llmgw/users/users.json"
	fixtureMetricsCIDR  = "192.0.2.0/24"
)

// bothFieldProviders carry both apiKey and baseUrl; anthropic has no baseUrl by
// design.
var bothFieldProviders = map[string]struct{ apiKey, baseURL string }{
	// G101 false positive: a file: reference, not a key.
	//nolint:gosec
	"alibaba": {
		apiKey:  "file:/llmgw/providers/alibaba",
		baseURL: "https://ws-example.eu-central-1.maas.aliyuncs.com/compatible-mode",
	},
	// G101 false positive: a file: reference.
	//nolint:gosec
	"cerebras": {
		apiKey:  "file:/llmgw/providers/cerebras",
		baseURL: "https://api.cerebras.ai",
	},
	"codex": {
		apiKey:  "unused",
		baseURL: "http://codex-shim.mcp-servers.svc.example.invalid:8080",
	},
}

// TestLoadConfigRoundTripPopulatesCamelCaseFields asserts values, not a nil
// error: the broken decode returns nil too.
func TestLoadConfigRoundTripPopulatesCamelCaseFields(t *testing.T) {
	cfg, err := loadConfig(fixturePath)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if got := len(cfg.Providers); got != fixtureProviders {
		t.Fatalf("providers = %d, want %d", got, fixtureProviders)
	}
	for name, want := range bothFieldProviders {
		pc, ok := cfg.Providers[name]
		if !ok {
			t.Fatalf("provider %q missing from decoded config", name)
		}
		if pc.APIKey != want.apiKey {
			t.Errorf("provider %q apiKey = %q, want %q", name, pc.APIKey, want.apiKey)
		}
		if pc.BaseURL != want.baseURL {
			t.Errorf("provider %q baseUrl = %q, want %q", name, pc.BaseURL, want.baseURL)
		}
	}

	// anthropic pins apiKey present and baseUrl absent.
	anthropic, ok := cfg.Providers["anthropic"]
	if !ok {
		t.Fatal("provider \"anthropic\" missing from decoded config")
	}
	if anthropic.APIKey != "file:/llmgw/providers/anthropic" {
		t.Errorf("anthropic apiKey = %q, want file:/llmgw/providers/anthropic", anthropic.APIKey)
	}
	if anthropic.BaseURL != "" {
		t.Errorf("anthropic baseUrl = %q, want empty (it defaults upstream)", anthropic.BaseURL)
	}

	// Per-provider camelCase keys beyond apiKey/baseUrl.
	if got := cfg.Providers["gx10"].DiscoveryInterval; got != "5m" {
		t.Errorf("gx10 discoveryInterval = %q, want 5m", got)
	}
	if got := cfg.Providers["gx10"].RequestTimeout; got != "15m" {
		t.Errorf("gx10 requestTimeout = %q, want 15m", got)
	}
	if got := cfg.Providers["macstudio"].MetadataPath; got != "/api/v0/models" {
		t.Errorf("macstudio metadataPath = %q, want /api/v0/models", got)
	}

	// Blocks the direct-yaml path drops wholesale, because their own
	// top-level keys are camelCase.
	if got := len(cfg.MCPServers); got != fixtureMCPServers {
		t.Errorf("mcpServers = %d, want %d", got, fixtureMCPServers)
	}
	if got := len(cfg.ModelAliases); got != fixtureModelAliases {
		t.Errorf("modelAliases = %d, want %d", got, fixtureModelAliases)
	}
	if got := cfg.ModelAliases["deepseek"]; got != "uni/deepseek-v4-flash-0731" {
		t.Errorf("modelAliases[deepseek] = %q, want uni/deepseek-v4-flash-0731", got)
	}
	if got := len(cfg.ModelMeta); got != fixtureModelMeta {
		t.Errorf("modelMeta = %d, want %d", got, fixtureModelMeta)
	}

	// A silently emptied metrics.allowedCIDRs is security-relevant.
	if cfg.Metrics == nil {
		t.Fatal("metrics block missing from decoded config")
	}
	if got := cfg.Metrics.AllowedCIDRs; len(got) != 1 || got[0] != fixtureMetricsCIDR {
		t.Errorf("metrics.allowedCIDRs = %v, want [%s]", got, fixtureMetricsCIDR)
	}
	if cfg.Redis == nil || cfg.Redis.FailOpen == nil || !*cfg.Redis.FailOpen {
		t.Errorf("redis.failOpen did not decode to *true (got %+v)", cfg.Redis)
	}

	// All-lowercase keys survive both decodes, which is why the broken one
	// looks plausible.
	if got := len(cfg.Agents); got != fixtureAgents {
		t.Errorf("agents = %d, want %d", got, fixtureAgents)
	}
	if got := len(cfg.Groups); got != fixtureGroups {
		t.Errorf("groups = %d, want %d", got, fixtureGroups)
	}
	if cfg.Users == nil || cfg.Users.File != fixtureUsersFile {
		t.Errorf("users.file did not decode to %s (got %+v)", fixtureUsersFile, cfg.Users)
	}
}

// TestDirectYAMLUnmarshalSilentlyLosesCamelCaseFields shows why loadConfig
// round-trips through JSON. It fails if Config gains yaml tags.
func TestDirectYAMLUnmarshalSilentlyLosesCamelCaseFields(t *testing.T) {
	raw, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	direct := traefikllmgateway.CreateConfig()
	if err := yaml.Unmarshal(raw, direct); err != nil {
		t.Fatalf("direct yaml.Unmarshal returned an error (%v); this test assumes it fails SILENTLY", err)
	}

	// The failure is silent, not loud: the structure that makes the
	// gateway boot is all still there.
	if got := len(direct.Providers); got != fixtureProviders {
		t.Fatalf("direct path providers = %d, want %d — the trap is that providers DO survive", got, fixtureProviders)
	}

	// ...but every camelCase leaf is gone.
	for name := range bothFieldProviders {
		pc, ok := direct.Providers[name]
		if !ok {
			t.Fatalf("direct path: provider %q missing entirely", name)
		}
		if pc.APIKey != "" {
			t.Errorf("direct path: provider %q apiKey = %q, want \"\" — expected the direct decode to lose it", name, pc.APIKey)
		}
		if pc.BaseURL != "" {
			t.Errorf("direct path: provider %q baseUrl = %q, want \"\" — expected the direct decode to lose it", name, pc.BaseURL)
		}
	}
	if len(direct.MCPServers) != 0 {
		t.Errorf("direct path: mcpServers = %d, want 0 (key is camelCase)", len(direct.MCPServers))
	}
	if len(direct.ModelAliases) != 0 {
		t.Errorf("direct path: modelAliases = %d, want 0 (key is camelCase)", len(direct.ModelAliases))
	}
	if len(direct.ModelMeta) != 0 {
		t.Errorf("direct path: modelMeta = %d, want 0 (key is camelCase)", len(direct.ModelMeta))
	}
	if direct.Metrics != nil && len(direct.Metrics.AllowedCIDRs) != 0 {
		t.Errorf("direct path: metrics.allowedCIDRs = %v, want empty (key is camelCase)",
			direct.Metrics.AllowedCIDRs)
	}

	// The all-lowercase keys survive, which is precisely why the broken
	// config boots rather than failing fast.
	if direct.Users == nil || direct.Users.File != fixtureUsersFile {
		t.Errorf("direct path: users.file = %+v, want %s to survive (key is all-lowercase)", direct.Users, fixtureUsersFile)
	}
	if len(direct.Agents) != fixtureAgents {
		t.Errorf("direct path: agents = %d, want %d to survive (key is all-lowercase)", len(direct.Agents), fixtureAgents)
	}
}

// TestLoadConfigAcceptsJSON: .json and YAML decode alike.
func TestLoadConfigAcceptsJSON(t *testing.T) {
	fromYAML, err := loadConfig(fixturePath)
	if err != nil {
		t.Fatalf("loadConfig(yaml): %v", err)
	}
	j, err := json.Marshal(fromYAML)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	jsonPath := filepath.Join(t.TempDir(), "config.json")
	if writeErr := os.WriteFile(jsonPath, j, 0o600); writeErr != nil {
		t.Fatalf("WriteFile: %v", writeErr)
	}

	fromJSON, err := loadConfig(jsonPath)
	if err != nil {
		t.Fatalf("loadConfig(json): %v", err)
	}
	again, err := json.Marshal(fromJSON)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if string(again) != string(j) {
		t.Error("json config path decoded to a different Config than the yaml path")
	}
}

// TestLoadConfigRejectsNonStringMappingKey: a number-like key must name the
// fix.
func TestLoadConfigRejectsNonStringMappingKey(t *testing.T) {
	const doc = `
providers:
  openai:
    type: openai
    apiKey: k
modelMeta:
  3.5:
    free: true
`
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(doc), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	_, err := loadConfig(p)
	if err == nil {
		t.Fatal("loadConfig accepted a numeric mapping key; want an error")
	}
	if !strings.Contains(err.Error(), "quote it") {
		t.Errorf("error does not explain the fix: %v", err)
	}
}

// TestLoadConfigMissingFile: a bad -config path fails loudly.
func TestLoadConfigMissingFile(t *testing.T) {
	_, err := loadConfig(filepath.Join(t.TempDir(), "nope.yaml"))
	if err == nil {
		t.Fatal("loadConfig accepted a missing file; want an error")
	}
	if !strings.Contains(err.Error(), "read config") {
		t.Errorf("error = %v, want it to name the read failure", err)
	}
}

// TestLoadConfigRejectsUnknownField: a misspelled key must fail startup
// (DisallowUnknownFields).
func TestLoadConfigRejectsUnknownField(t *testing.T) {
	const doc = `
providers:
  openai:
    type: openai
    apiKey: k
notARealConfigKey: true
`
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(doc), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	_, err := loadConfig(p)
	if err == nil {
		t.Fatal("loadConfig accepted an unknown top-level key; want an error")
	}
	if !strings.Contains(err.Error(), "notARealConfigKey") {
		t.Errorf("error = %v, want it to name the unknown field", err)
	}
}

// TestLoadConfigStillAcceptsRealFixture: the strict decoder accepts the real
// config.
func TestLoadConfigStillAcceptsRealFixture(t *testing.T) {
	if _, err := loadConfig(fixturePath); err != nil {
		t.Fatalf("loadConfig(fixturePath) = %v, want the real production fixture to still load under strict decoding", err)
	}
}

// TestMetricsCIDRWarning: warn exactly when metrics.allowedCIDRs is non-empty.
func TestMetricsCIDRWarning(t *testing.T) {
	cases := []struct {
		cfg  *traefikllmgateway.Config
		name string
		want bool
	}{
		{name: "nil metrics block", cfg: &traefikllmgateway.Config{}, want: false},
		{
			name: "metrics enabled, no allowedCIDRs",
			cfg:  &traefikllmgateway.Config{Metrics: &traefikllmgateway.MetricsConfig{Enabled: true}},
			want: false,
		},
		{
			name: "allowedCIDRs set",
			cfg:  &traefikllmgateway.Config{Metrics: &traefikllmgateway.MetricsConfig{AllowedCIDRs: []string{"10.42.0.0/16"}}},
			want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg, warn := metricsCIDRWarning(tc.cfg)
			if warn != tc.want {
				t.Fatalf("warn = %v, want %v", warn, tc.want)
			}
			if warn && !strings.Contains(msg, "BEHIND Traefik") {
				t.Errorf("message = %q, want it to explain the source address is Traefik's own", msg)
			}
			if !warn && msg != "" {
				t.Errorf("message = %q, want empty when warn is false", msg)
			}
		})
	}

	t.Run("real fixture triggers the warning", func(t *testing.T) {
		cfg, err := loadConfig(fixturePath)
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if _, warn := metricsCIDRWarning(cfg); !warn {
			t.Error("want the fixture's own metrics.allowedCIDRs to trigger the warning")
		}
	})
}

// TestTerminalHandlerEnvelope pins the copied 404 envelope to writeOAIError's
// shape.
func TestTerminalHandlerEnvelope(t *testing.T) {
	rec := httptest.NewRecorder()
	terminalHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/nope", nil))

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var got struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body is not the OpenAI error envelope: %v (%s)", err, rec.Body.String())
	}
	if got.Error.Message != "unknown route" || got.Error.Type != "invalid_request_error" || got.Error.Code != "404" {
		t.Errorf("envelope = %+v, want {unknown route invalid_request_error 404}", got.Error)
	}
}

// TestWithHealth covers both probe paths and, more importantly, that
// everything else is delegated with the URL untouched.
func TestWithHealth(t *testing.T) {
	var ready atomic.Bool
	var seenPath, seenEscaped string
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenEscaped = r.URL.EscapedPath()
	})
	h := withHealth(next, &ready, "/healthz", "/readyz")

	t.Run("liveness is unconditional", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		if rec.Code != http.StatusOK {
			t.Errorf("status = %d, want 200 even before ready", rec.Code)
		}
	})

	t.Run("readiness reflects the flag", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503 while not ready", rec.Code)
		}
		ready.Store(true)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if rec.Code != http.StatusOK {
			t.Errorf("status = %d, want 200 once ready", rec.Code)
		}
	})

	t.Run("a POST to the probe path is delegated", func(t *testing.T) {
		seenPath = ""
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/healthz", nil))
		if seenPath != "/healthz" {
			t.Errorf("POST /healthz was answered by the probe; want it delegated (saw %q)", seenPath)
		}
	})

	// No ServeMux: it cleans and redirects these paths, and passthrough needs
	// the raw EscapedPath.
	t.Run("paths reach the gateway unnormalized", func(t *testing.T) {
		for _, raw := range []string{"/v1//models", "/openai/a/../b", "/openai/a%2Fb"} {
			seenPath, seenEscaped = "", ""
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, raw, nil))
			if rec.Code == http.StatusMovedPermanently {
				t.Fatalf("%s was redirected; the wrapper must never path-clean", raw)
			}
			if seenEscaped != raw {
				t.Errorf("EscapedPath for %s = %q, want it delegated verbatim (Path was %q)", raw, seenEscaped, seenPath)
			}
		}
	})
}

// TestParseOptionsPrecedence: flag > env > default.
func TestParseOptionsPrecedence(t *testing.T) {
	t.Run("default when neither is set", func(t *testing.T) {
		o, err := parseOptions(nil, os.Stderr)
		if err != nil {
			t.Fatalf("parseOptions: %v", err)
		}
		if o.listenAddr != defaultListenAddr {
			t.Errorf("listen = %q, want %q", o.listenAddr, defaultListenAddr)
		}
		if o.configPath != defaultConfigPath {
			t.Errorf("config = %q, want %q", o.configPath, defaultConfigPath)
		}
	})

	t.Run("env supplies the default", func(t *testing.T) {
		t.Setenv("LLMGW_LISTEN", ":9999")
		t.Setenv("LLMGW_SHUTDOWN_TIMEOUT", "45s")
		o, err := parseOptions(nil, os.Stderr)
		if err != nil {
			t.Fatalf("parseOptions: %v", err)
		}
		if o.listenAddr != ":9999" {
			t.Errorf("listen = %q, want :9999 from env", o.listenAddr)
		}
		if o.shutdownWait.String() != "45s" {
			t.Errorf("shutdown-timeout = %s, want 45s from env", o.shutdownWait)
		}
	})

	t.Run("an explicit flag beats env", func(t *testing.T) {
		t.Setenv("LLMGW_LISTEN", ":9999")
		o, err := parseOptions([]string{"-listen", ":7777"}, os.Stderr)
		if err != nil {
			t.Fatalf("parseOptions: %v", err)
		}
		if o.listenAddr != ":7777" {
			t.Errorf("listen = %q, want :7777 from the flag", o.listenAddr)
		}
	})

	t.Run("an unparseable env duration falls back", func(t *testing.T) {
		t.Setenv("LLMGW_DRAIN_DELAY", "soon")
		o, err := parseOptions(nil, os.Stderr)
		if err != nil {
			t.Fatalf("parseOptions: %v", err)
		}
		if o.drainDelay != defaultDrainDelay {
			t.Errorf("drain-delay = %s, want the %s default", o.drainDelay, defaultDrainDelay)
		}
	})

	t.Run("identical probe paths are rejected", func(t *testing.T) {
		if _, err := parseOptions([]string{"-health-path", "/x", "-ready-path", "/x"}, os.Stderr); err == nil {
			t.Error("parseOptions accepted identical health and ready paths")
		}
	})
}

func TestYAMLTrailingDocuments(t *testing.T) {
	const doc = "providers:\n  openai:\n    type: openai\n    apiKey: k\n"
	for name, tail := range map[string]string{
		"bare marker":   "---\n",
		"null document": "---\nnull\n",
		"two markers":   "---\n# end\n---\n",
	} {
		if _, err := yamlToJSON([]byte(doc + tail)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, tail := range map[string]string{
		"second document":      "---\nproviders: {}\n",
		"third document":       "---\n---\nproviders: {}\n",
		"malformed after mark": "---\n: [\n",
	} {
		if _, err := yamlToJSON([]byte(doc + tail)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

type closeCounter struct {
	http.Handler
	closes *atomic.Int32
}

func (c closeCounter) Close() error {
	c.closes.Add(1)
	return nil
}

func TestReloaderDoesNotSwapAfterCancel(t *testing.T) {
	for name, force := range map[string]bool{"poll": false, "sighup": true} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("two"), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			var closes atomic.Int32
			build := func([]byte) (http.Handler, error) {
				cancel()
				return closeCounter{Handler: okHandler(), closes: &closes}, nil
			}
			sw := &swapHandler{}
			first := newGeneration(okHandler(), func() {})
			sw.cur.Store(first)
			r := newReloader(path, []byte("one"), build, sw, time.Hour, newLogger("error"))
			if !force {
				r.check(ctx, false)
			}
			r.check(ctx, force)
			if sw.cur.Load() != first {
				t.Error("a cancelled rebuild swapped the gateway")
			}
			if closes.Load() != 1 {
				t.Errorf("closes = %d, want 1 for the built gateway", closes.Load())
			}
		})
	}
}

const childConfigEnv = "LLMGW_TEST_CHILD_CONFIG"

// A SIGHUP that arrives while the first gateway is built must not end the process.
func TestSighupDuringStartupBuild(t *testing.T) {
	if cfg := os.Getenv(childConfigEnv); cfg != "" {
		os.Args = []string{"gateway", "-config", cfg, "-listen", "127.0.0.1:0", "-drain-delay", "0s", "-reload-interval", "0s"}
		if err := run(); err != nil {
			t.Fatal(err)
		}
		return
	}

	building, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(building) })
		select {
		case <-release:
		case <-r.Context().Done():
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"m"}]}`)
	}))
	defer upstream.Close()

	path := filepath.Join(t.TempDir(), "config.yaml")
	config := "providers:\n  p:\n    type: openai\n    baseUrl: " + upstream.URL + "\n    apiKey: k\n    discovery: true\n"
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSighupDuringStartupBuild$") // #nosec G204 G702 -- re-runs this test binary
	cmd.Env = append(os.Environ(), childConfigEnv+"="+path, "DO_NOT_TRACK=1")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(stderr)
	select {
	case <-building:
	case <-ctx.Done():
		t.Fatal("the build never called the upstream")
	}
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	// Give an unhandled signal time to end the child before the build finishes.
	time.Sleep(200 * time.Millisecond)
	close(release)

	reloaded := false
	for !reloaded && lines.Scan() {
		reloaded = strings.Contains(lines.Text(), "applied")
	}
	if !reloaded {
		t.Fatalf("no reload after the early SIGHUP: %v", cmd.Wait())
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, stderr)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("child: %v", err)
	}
}

func TestDecodeConfigRejectsTrailingDocuments(t *testing.T) {
	cases := []struct {
		name, path, doc string
		ok              bool
	}{
		{"json", "c.json", "{}\n", true},
		{"json second value", "c.json", `{}{"providers":{}}`, false},
		{"json garbage", "c.json", `{}]`, false},
		{"yaml", "c.yaml", "---\nproviders: {}\n", true},
		{"yaml empty", "c.yaml", "", true},
		{"yaml second document", "c.yaml", "providers: {}\n---\ngroups: {}\n", false},
		{"yaml broken second document", "c.yaml", "providers: {}\n---\n{\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := decodeConfig(c.path, []byte(c.doc))
			if (err == nil) != c.ok {
				t.Errorf("err = %v, want ok=%v", err, c.ok)
			}
		})
	}
}

// captureTelemetryStderr returns what fn writes to os.Stderr.
func captureTelemetryStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	fn()
	os.Stderr = old
	_ = w.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// setOptOutEnv clears every opt-out variable, then applies set.
func setOptOutEnv(t *testing.T, set map[string]string) {
	t.Helper()
	for _, k := range telemetryOptOutVars {
		t.Setenv(k, "")
	}
	for k, v := range set {
		t.Setenv(k, v)
	}
}

func TestLogTelemetryOptOut_NonTruthyValuesAreNotReportedAsOptedOut(t *testing.T) {
	for _, v := range []string{"y", "enabled", "0", "false", "disabled", "t"} {
		t.Run(v, func(t *testing.T) {
			setOptOutEnv(t, map[string]string{"DO_NOT_TRACK": v})
			out := captureTelemetryStderr(t, func() { logTelemetryOptOut(newLogger("info")) })
			if strings.Contains(out, "opted out via") {
				t.Errorf("value %q reported as an opt-out: %s", v, out)
			}
			if !strings.Contains(out, "not a recognised opt-out value") {
				t.Errorf("value %q got no warning: %s", v, out)
			}
			if !strings.Contains(out, "not opted out") {
				t.Errorf("value %q: missing the not-opted-out line: %s", v, out)
			}
		})
	}
}

func TestLogTelemetryOptOut_SkipsNonTruthyVariableToFindTruthyOne(t *testing.T) {
	setOptOutEnv(t, map[string]string{"DO_NOT_TRACK": "0", "OSS_TELEMETRY_DISABLED": "1"})
	out := captureTelemetryStderr(t, func() { logTelemetryOptOut(newLogger("info")) })
	if !strings.Contains(out, "opted out via OSS_TELEMETRY_DISABLED=1") {
		t.Errorf("the truthy variable was not reported: %s", out)
	}
	if strings.Contains(out, "DO_NOT_TRACK=0") {
		t.Errorf("a non-truthy variable was reported: %s", out)
	}
}

func TestLogTelemetryOptOut_TruthyValues(t *testing.T) {
	for _, v := range []string{"1", "true", "yes", "on", " TRUE ", "On"} {
		t.Run(v, func(t *testing.T) {
			setOptOutEnv(t, map[string]string{"TRAEFIK_LLMGATEWAY_DISABLE_TELEMETRY": v})
			out := captureTelemetryStderr(t, func() { logTelemetryOptOut(newLogger("info")) })
			if !strings.Contains(out, "opted out via TRAEFIK_LLMGATEWAY_DISABLE_TELEMETRY=") {
				t.Errorf("value %q not reported as an opt-out: %s", v, out)
			}
		})
	}
}

func TestLogTelemetryOptOut_UnsetIsSilentAboutValues(t *testing.T) {
	setOptOutEnv(t, nil)
	out := captureTelemetryStderr(t, func() { logTelemetryOptOut(newLogger("info")) })
	if strings.Contains(out, "WARN") || strings.Contains(out, "opted out via") {
		t.Errorf("unset environment produced an opt-out or a warning: %s", out)
	}
}

type recordingTransport struct{ n atomic.Int32 }

func (r *recordingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.n.Add(1)
	return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
}

// TestTelemetryPredicateMatchesVendoredClient runs the real client over a
// recording transport and checks that the logged opt-out matches whether
// anything was sent.
func TestTelemetryPredicateMatchesVendoredClient(t *testing.T) {
	rt := &recordingTransport{}
	old := http.DefaultTransport
	http.DefaultTransport = rt
	t.Cleanup(func() { http.DefaultTransport = old })

	for _, v := range []string{"1", "true", "yes", "on", " Yes ", "TRUE", "0", "false", "y", "t", "enabled", "disabled", "off", "2"} {
		for _, k := range telemetryOptOutVars {
			setOptOutEnv(t, map[string]string{k: v})
			before := rt.n.Load()
			telemetry.Send("traefik-llmgateway", "1.0.0")
			telemetry.Wait(2 * time.Second)
			sent := rt.n.Load() != before
			if got := !telemetryTruthy(v); sent != got {
				t.Errorf("%s=%q: client sent=%v, predicate says it sends=%v", k, v, sent, got)
			}
		}
	}
}
