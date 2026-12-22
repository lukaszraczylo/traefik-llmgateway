package traefikllmgateway

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func wave2Config() *Config {
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: "openai", APIKey: "k"}}
	return cfg
}

func TestWave2_Defaults(t *testing.T) {
	var cfg Config
	if !cfg.RequestLog.enabled() || len(cfg.RequestLog.headers()) != 0 {
		t.Error("requestLog: want enabled with no headers")
	}
	if got := cfg.requestIDHeader(); got != "X-Request-Id" {
		t.Errorf("requestIDHeader = %q", got)
	}
	if d, err := cfg.maxTotalDuration(); err != nil || d != 0 {
		t.Errorf("maxTotalDuration = %v, %v", d, err)
	}
	if d, err := cfg.bodyReadTimeout(); err != nil || d != 5*time.Minute {
		t.Errorf("bodyReadTimeout = %v, %v", d, err)
	}
	for global, want := range map[int]int{1: 1, 3: 3, 7: 7, 8: 4, 9: 4, 24: 12} {
		if got := cfg.bodySlotsPerUser(global); got != want {
			t.Errorf("bodySlotsPerUser(%d) = %d, want %d", global, got, want)
		}
	}
	if !cfg.Messages.countTokensEnabled() {
		t.Error("countTokens: want true")
	}
	if d, err := cfg.Messages.pingInterval(); err != nil || d != 15*time.Second {
		t.Errorf("pingInterval = %v, %v", d, err)
	}
	if !cfg.geminiKeyHeaders() {
		t.Error("geminiKeyHeaders: want true")
	}
	var target *TargetConfig
	if h, err := target.resolvedHeaders(); err != nil || len(h) != 0 {
		t.Errorf("resolvedHeaders = %v, %v", h, err)
	}
	var group *GroupConfig
	if globs, restricted := group.mcpToolGlobs("fs"); restricted || globs != nil {
		t.Errorf("mcpToolGlobs = %v, %v", globs, restricted)
	}
	var key *APIKeyConfig
	if at, err := key.expiry(); err != nil || !at.IsZero() {
		t.Errorf("expiry = %v, %v", at, err)
	}
}

func TestWave2_ExplicitValues(t *testing.T) {
	off := false
	cfg := &Config{
		RequestLog:          &RequestLogConfig{Enabled: &off, Headers: []string{"User-Agent"}},
		RequestIDHeader:     "off",
		MaxTotalDuration:    "10m",
		BodyReadTimeout:     "0",
		MaxBodySlotsPerUser: 3,
		Messages:            &MessagesConfig{CountTokens: &off, PingInterval: "0"},
		GeminiKeyHeaders:    &off,
	}
	if cfg.RequestLog.enabled() || !reflect.DeepEqual(cfg.RequestLog.headers(), []string{"User-Agent"}) {
		t.Error("requestLog: explicit values ignored")
	}
	if got := cfg.requestIDHeader(); got != "" {
		t.Errorf("requestIDHeader off = %q", got)
	}
	cfg.RequestIDHeader = "X-Correlation-Id"
	if got := cfg.requestIDHeader(); got != "X-Correlation-Id" {
		t.Errorf("requestIDHeader = %q", got)
	}
	if d, err := cfg.maxTotalDuration(); err != nil || d != 10*time.Minute {
		t.Errorf("maxTotalDuration = %v, %v", d, err)
	}
	if d, err := cfg.bodyReadTimeout(); err != nil || d != 0 {
		t.Errorf("bodyReadTimeout = %v, %v", d, err)
	}
	if got := cfg.bodySlotsPerUser(8); got != 3 {
		t.Errorf("bodySlotsPerUser = %d", got)
	}
	if got := (&Config{MaxBodySlotsPerUser: 1}).bodySlotsPerUser(3); got != 1 {
		t.Errorf("explicit 1 of 3 = %d", got)
	}
	if got := cfg.bodySlotsPerUser(2); got != 2 {
		t.Errorf("bodySlotsPerUser above global = %d", got)
	}
	if cfg.Messages.countTokensEnabled() {
		t.Error("countTokens: want false")
	}
	if d, err := cfg.Messages.pingInterval(); err != nil || d != 0 {
		t.Errorf("pingInterval = %v, %v", d, err)
	}
	if cfg.geminiKeyHeaders() {
		t.Error("geminiKeyHeaders: want false")
	}

	t.Setenv("WAVE2_TOKEN", "tok")
	target := &TargetConfig{Headers: map[string]string{"authorization": "env:WAVE2_TOKEN", "X-Team": "a"}}
	h, err := target.resolvedHeaders()
	if err != nil || !reflect.DeepEqual(h, map[string]string{"Authorization": "tok", "X-Team": "a"}) {
		t.Errorf("resolvedHeaders = %v, %v", h, err)
	}
	group := &GroupConfig{MCPTools: map[string][]string{"fs": {"read_*"}}}
	if globs, restricted := group.mcpToolGlobs("fs"); !restricted || !reflect.DeepEqual(globs, []string{"read_*"}) {
		t.Errorf("mcpToolGlobs(fs) = %v, %v", globs, restricted)
	}
	if _, restricted := group.mcpToolGlobs("other"); restricted {
		t.Error("mcpToolGlobs(other): want unrestricted")
	}
	key := &APIKeyConfig{Key: "k", ExpiresAt: "2027-01-02T03:04:05Z"}
	if at, err := key.expiry(); err != nil || !at.Equal(time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Errorf("expiry = %v, %v", at, err)
	}
}

func TestWave2_CacheWrite1hPrice(t *testing.T) {
	write, oneHour := 2.0, 3.0
	p := &ModelPricing{InputPerM: 1}
	if got := p.cacheWrite1hPerM(); got != 1 {
		t.Errorf("input fallback = %v", got)
	}
	p.CacheWritePerM = &write
	if got := p.cacheWrite1hPerM(); got != 2 {
		t.Errorf("cacheWrite fallback = %v", got)
	}
	p.CacheWrite1hPerM = &oneHour
	if got := p.cacheWrite1hPerM(); got != 3 {
		t.Errorf("explicit = %v", got)
	}
}

// The keys must survive the JSON decode that Traefik and the binary use.
func TestWave2_JSONKeys(t *testing.T) {
	raw := `{"requestLog":{"enabled":false,"headers":["User-Agent"]},"requestIdHeader":"off",
	"maxTotalDuration":"1m","bodyReadTimeout":"0","maxBodySlotsPerUser":2,
	"messages":{"countTokens":false,"pingInterval":"0"},"geminiKeyHeaders":false,
	"mcpServers":{"fs":{"url":"http://fs.invalid","headers":{"X-A":"b"}}},
	"groups":{"g":{"mcpTools":{"fs":["read_*"]}}},
	"users":{"inline":[{"name":"u","group":"g","apiKey":"a","apiKeys":[{"key":"b","expiresAt":"2027-01-02T03:04:05Z"}]}]},
	"pricing":{"m":{"inputPerM":1,"outputPerM":2,"cacheWrite1hPerM":3}}}`
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	cfg := wave2Config()
	if err := dec.Decode(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := New(context.Background(), http.NotFoundHandler(), cfg, "t"); err != nil {
		t.Fatal(err)
	}
}

func TestWave2_Validation(t *testing.T) {
	const secret = "sk-must-not-appear" // #nosec G101 -- test fixture, not a real secret
	price := func(v float64) *Config {
		return &Config{Pricing: map[string]*ModelPricing{"m": {CacheWrite1hPerM: &v}}}
	}
	user := func(u *UserConfig) *Config {
		return &Config{Users: &UsersConfig{Inline: []*UserConfig{u}}}
	}
	target := func(h map[string]string) *Config {
		return &Config{MCPServers: map[string]*TargetConfig{"fs": {URL: "http://fs.invalid", Headers: h}}}
	}
	tools := func(m map[string][]string) *Config {
		cfg := target(nil)
		cfg.Groups = map[string]*GroupConfig{"g": {MCPTools: m}}
		return cfg
	}
	tests := []struct {
		name string
		cfg  *Config
		want string
	}{
		{"log header name", &Config{RequestLog: &RequestLogConfig{Headers: []string{"bad header"}}}, "requestLog.headers"},
		{"log credential header", &Config{RequestLog: &RequestLogConfig{Headers: []string{"authorization"}}}, "requestLog.headers"},
		{"request id header", &Config{RequestIDHeader: "a b"}, "requestIdHeader"},
		{"total duration", &Config{MaxTotalDuration: "soon"}, "maxTotalDuration"},
		{"total duration negative", &Config{MaxTotalDuration: "-1s"}, "maxTotalDuration"},
		{"body read timeout", &Config{BodyReadTimeout: "-1s"}, "bodyReadTimeout"},
		{"body slots", &Config{MaxBodySlotsPerUser: -1}, "maxBodySlotsPerUser"},
		{"ping interval", &Config{Messages: &MessagesConfig{PingInterval: "x"}}, "messages.pingInterval"},
		{"header name", target(map[string]string{"X: " + secret: "v"}), "mcpServers \"fs\": headers"},
		{"header twice", target(map[string]string{"x-a": secret, "X-A": secret}), "X-A"},
		{"header newline", target(map[string]string{"X-A": secret + "\r\nX-B: 1"}), "X-A"},
		{"header empty", target(map[string]string{"X-A": ""}), "X-A"},
		{"header env", target(map[string]string{"X-A": "env:WAVE2_UNSET"}), "WAVE2_UNSET"},
		{"tools unknown server", tools(map[string][]string{"nope": {"a"}}), "mcpTools"},
		{"tools empty list", tools(map[string][]string{"fs": {}}), "mcpTools"},
		{"tools bad glob", tools(map[string][]string{"fs": {"["}}), "mcpTools"},
		{"tools empty glob", tools(map[string][]string{"fs": {""}}), "mcpTools"},
		{"api key nil", user(&UserConfig{Name: "u", APIKeys: []*APIKeyConfig{nil}}), "apiKeys[0]"},
		{"api key empty", user(&UserConfig{Name: "u", APIKeys: []*APIKeyConfig{{}}}), "apiKeys[0]"},
		{"api key env", user(&UserConfig{Name: "u", APIKeys: []*APIKeyConfig{{Key: "env:WAVE2_UNSET"}}}), "WAVE2_UNSET"},
		{"api key expiry", user(&UserConfig{Name: "u", APIKeys: []*APIKeyConfig{{Key: secret, ExpiresAt: secret}}}), "apiKeys[0].expiresAt"},
		{"api key on oidc entry", user(&UserConfig{Name: "u", OIDCIdentity: "x", APIKeys: []*APIKeyConfig{{Key: secret}}}), "oidcIdentity"},
		{"price negative", price(-1), "cacheWrite1hPerM"},
		{"price NaN", price(math.NaN()), "cacheWrite1hPerM"},
		{"price infinite", price(math.Inf(1)), "cacheWrite1hPerM"},
		{"price nil entry", &Config{Pricing: map[string]*ModelPricing{"m": nil}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateWave2Config(tt.cfg)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to name %q", err, tt.want)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaks a secret: %v", err)
			}
		})
	}
}

func TestRedisSlowAfter(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  time.Duration
		bad   bool
	}{{"", defaultStoreSlowAfter, false}, {"0s", 0, false}, {"2s", 2 * time.Second, false}, {"-1s", 0, true}, {"soon", 0, true}} {
		cfg := &Config{Redis: &RedisConfig{Address: "127.0.0.1:1", SlowAfter: tc.value}}
		err := validateWave2Config(cfg)
		if (err != nil) != tc.bad {
			t.Fatalf("%q: err = %v", tc.value, err)
		}
		if tc.bad {
			continue
		}
		client, err := buildRedisClient(cfg.Redis)
		if err != nil {
			t.Fatalf("%q: %v", tc.value, err)
		}
		if got := newConfiguredLimiter(cfg, client).slowAfter; got != tc.want {
			t.Errorf("%q: slowAfter = %v, want %v", tc.value, got, tc.want)
		}
	}
}
