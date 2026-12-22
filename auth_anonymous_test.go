package traefikllmgateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func anonAuthCfg() *Config {
	return &Config{
		Providers: map[string]*ProviderConfig{"openai": {Type: "openai", APIKey: "k"}},
		Groups: map[string]*GroupConfig{
			"eng":    {},
			"public": {Models: []string{"gpt-5-mini"}, MemberLimits: &LimitsConfig{RequestsPerMinute: 7}},
		},
		Users: &UsersConfig{
			AnonymousGroup: "public",
			Inline:         []*UserConfig{{Name: "a", Group: "eng", APIKey: "sk-secret"}},
		},
	}
}

func TestIdentify_AnonymousMode(t *testing.T) {
	a, err := newAuthStore(anonAuthCfg())
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		headers   map[string]string
		name      string
		wantUser  string
		wantGroup string
		wantOK    bool
	}{
		{name: "no credentials", wantOK: true, wantUser: anonymousUserName, wantGroup: "public"},
		{name: "valid bearer", headers: map[string]string{"Authorization": "Bearer sk-secret"}, wantOK: true, wantUser: "a", wantGroup: "eng"},
		{name: "valid x-api-key", headers: map[string]string{"x-api-key": "sk-secret"}, wantOK: true, wantUser: "a", wantGroup: "eng"},
		{name: "wrong bearer", headers: map[string]string{"Authorization": "Bearer sk-wrong"}},
		{name: "wrong x-api-key", headers: map[string]string{"x-api-key": "sk-wrong"}},
		{name: "non-bearer scheme", headers: map[string]string{"Authorization": "Basic dXNlcjpwYXNz"}},
		{name: "empty bearer", headers: map[string]string{"Authorization": "Bearer "}},
		{name: "blank x-api-key", headers: map[string]string{"x-api-key": "   "}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			u, grp, ok := a.identify(r)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if u.name != tc.wantUser || grp.name != tc.wantGroup {
				t.Fatalf("got user %q group %q, want %q %q", u.name, grp.name, tc.wantUser, tc.wantGroup)
			}
		})
	}
}

func TestIdentify_AnonymousPrincipalCarriesGroupGrantAndLimits(t *testing.T) {
	a, err := newAuthStore(anonAuthCfg())
	if err != nil {
		t.Fatal(err)
	}
	u, grp, ok := a.identify(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	if !ok {
		t.Fatal("want anonymous principal")
	}
	if u.admin {
		t.Fatal("anonymous principal must never be admin")
	}
	if u.limits == nil || u.limits.RequestsPerMinute != 7 {
		t.Fatalf("limits = %+v, want the group's memberLimits (RequestsPerMinute 7)", u.limits)
	}
	if !grp.allowsProviderModel("openai", "gpt-5-mini") || grp.allowsProviderModel("openai", "gpt-5") {
		t.Fatal("anonymous principal must carry exactly the public group's grant")
	}
}

func TestIdentifyKeyed_NeverAnonymous(t *testing.T) {
	a, err := newAuthStore(anonAuthCfg())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := a.identifyKeyed(httptest.NewRequest(http.MethodGet, adminOverviewPath, nil)); ok {
		t.Fatal("identifyKeyed must not admit a keyless request")
	}
	r := httptest.NewRequest(http.MethodGet, adminOverviewPath, nil)
	r.Header.Set("Authorization", "Bearer sk-secret")
	if u, _, ok := a.identifyKeyed(r); !ok || u.name != "a" {
		t.Fatalf("identifyKeyed with a valid key: user %v ok %v", u, ok)
	}
}

func TestNewAuthStore_AnonymousGroupValidation(t *testing.T) {
	t.Run("unknown group", func(t *testing.T) {
		cfg := anonAuthCfg()
		cfg.Users.AnonymousGroup = "nope"
		_, err := newAuthStore(cfg)
		if err == nil || !strings.Contains(err.Error(), `anonymousGroup references unknown group "nope"`) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("inline user named anonymous", func(t *testing.T) {
		cfg := anonAuthCfg()
		cfg.Users.Inline = append(cfg.Users.Inline, &UserConfig{Name: anonymousUserName, Group: "eng", APIKey: "sk-other"})
		_, err := newAuthStore(cfg)
		if err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("name allowed when mode off", func(t *testing.T) {
		cfg := anonAuthCfg()
		cfg.Users.AnonymousGroup = ""
		cfg.Users.Inline = append(cfg.Users.Inline, &UserConfig{Name: anonymousUserName, Group: "eng", APIKey: "sk-other"})
		if _, err := newAuthStore(cfg); err != nil {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("file user named anonymous", func(t *testing.T) {
		a, err := newAuthStore(anonAuthCfg())
		if err != nil {
			t.Fatal(err)
		}
		err = a.replaceFileUsers([]*UserConfig{{Name: anonymousUserName, Group: "eng", APIKey: "sk-file"}})
		if err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestGateway_AnonymousMode(t *testing.T) {
	cfg := newAdminTestConfig()
	cfg.Groups["public"] = &GroupConfig{Models: []string{"a-model-1"}}
	cfg.Users.AnonymousGroup = "public"
	cfg.Metrics = &MetricsConfig{Enabled: true}
	h, _ := newAdminGatewayHandle(t, cfg)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, "/v1/models", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models without a key: status %d, body %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "a-model-1") || strings.Contains(body, "z-model") {
		t.Fatalf("/v1/models must list only the anonymous group's models: %s", body)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, "/v1/models", "sk-wrong"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/v1/models with a wrong key: status %d, want 401", rec.Code)
	}

	for _, p := range []string{adminOverviewPath, adminUsagePath, adminTargetsPath, metricsPath(cfg)} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, adminRequest(http.MethodGet, p, ""))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without a key: status %d, want 401", p, rec.Code)
		}
	}
}

func TestGateway_AnonymousModeOffKeepsKeyRequired(t *testing.T) {
	h, _ := newAdminGatewayHandle(t, newAdminTestConfig())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, "/v1/models", ""))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", rec.Code)
	}
}

func TestIdentify_AnonymousAcceptAnyKey(t *testing.T) {
	cfg := anonAuthCfg()
	cfg.Users.AnonymousAcceptAnyKey = true
	a, err := newAuthStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		headers   map[string]string
		name      string
		wantUser  string
		wantGroup string
	}{
		{name: "no credentials", wantUser: anonymousUserName, wantGroup: "public"},
		{name: "valid bearer", headers: map[string]string{"Authorization": "Bearer sk-secret"}, wantUser: "a", wantGroup: "eng"},
		{name: "valid x-api-key", headers: map[string]string{"x-api-key": "sk-secret"}, wantUser: "a", wantGroup: "eng"},
		{name: "dummy bearer", headers: map[string]string{"Authorization": "Bearer sk-dummy"}, wantUser: anonymousUserName, wantGroup: "public"},
		{name: "dummy x-api-key", headers: map[string]string{"x-api-key": "sk-dummy"}, wantUser: anonymousUserName, wantGroup: "public"},
		{name: "non-bearer scheme", headers: map[string]string{"Authorization": "Basic dXNlcjpwYXNz"}, wantUser: anonymousUserName, wantGroup: "public"},
		{name: "empty bearer", headers: map[string]string{"Authorization": "Bearer "}, wantUser: anonymousUserName, wantGroup: "public"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			u, grp, ok := a.identify(r)
			if !ok {
				t.Fatal("want a principal")
			}
			if u.name != tc.wantUser || grp.name != tc.wantGroup {
				t.Fatalf("got user %q group %q, want %q %q", u.name, grp.name, tc.wantUser, tc.wantGroup)
			}
		})
	}
}

func TestIdentify_AnonymousAcceptAnyKeyRecordsNoFailures(t *testing.T) {
	cfg := anonAuthCfg()
	cfg.Users.AnonymousAcceptAnyKey = true
	a, err := newAuthStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.Header.Set("Authorization", "Bearer sk-dummy")
	for range authFailureLimit + 1 {
		a.identify(r)
	}
	if a.authThrottled(clientIP(r)) {
		t.Fatal("a dummy key admitted as anonymous must not count as an auth failure")
	}
}

func TestNewAuthStore_AnonymousAcceptAnyKeyNeedsGroup(t *testing.T) {
	cfg := anonAuthCfg()
	cfg.Users.AnonymousGroup = ""
	cfg.Users.AnonymousAcceptAnyKey = true
	_, err := newAuthStore(cfg)
	if err == nil || !strings.Contains(err.Error(), "anonymousAcceptAnyKey needs users.anonymousGroup") {
		t.Fatalf("err = %v", err)
	}
}

func TestGateway_AnonymousAcceptAnyKey(t *testing.T) {
	cfg := newAdminTestConfig()
	cfg.Groups["public"] = &GroupConfig{Models: []string{"a-model-1"}}
	cfg.Users.AnonymousGroup = "public"
	cfg.Users.AnonymousAcceptAnyKey = true
	cfg.Metrics = &MetricsConfig{Enabled: true}
	h, _ := newAdminGatewayHandle(t, cfg)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, "/v1/models", "sk-dummy"))
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models with a dummy key: status %d, body %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "a-model-1") || strings.Contains(body, "z-model") {
		t.Fatalf("/v1/models must list only the anonymous group's models: %s", body)
	}

	for _, p := range []string{adminOverviewPath, adminUsagePath, adminTargetsPath, metricsPath(cfg)} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, adminRequest(http.MethodGet, p, "sk-dummy"))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s with a dummy key: status %d, want 401", p, rec.Code)
		}
	}
}

func anonSnapshotGateway(t *testing.T, anonGroup string) (http.Handler, *Gateway) {
	t.Helper()
	return memberLimitsGateway(t,
		map[string]*GroupConfig{"friends": {}, "public": {}},
		[]*UserConfig{{Name: "a", Group: "friends", APIKey: "sk-a", Admin: true}},
		func(c *Config) {
			c.Users.AnonymousGroup = anonGroup
			c.Metrics = &MetricsConfig{Enabled: true}
		},
	)
}

func TestSnapshot_IncludesAnonymousPrincipal(t *testing.T) {
	a, err := newAuthStore(anonAuthCfg())
	require.NoError(t, err)
	users, groups := a.snapshot()

	var anon []userSummary
	for _, u := range users {
		if u.name == anonymousUserName {
			anon = append(anon, u)
		}
	}
	require.Len(t, anon, 1)
	assert.Equal(t, "anonymous", anon[0].source)
	assert.False(t, anon[0].admin)
	assert.Equal(t, "public", anon[0].groupName)
	assert.Equal(t, []string{"public"}, anon[0].groups)
	for _, g := range groups {
		if g.name == "public" {
			assert.Equal(t, 1, g.memberCount)
		}
	}
}

func TestSnapshot_NoAnonymousWhenUnset(t *testing.T) {
	cfg := anonAuthCfg()
	cfg.Users.AnonymousGroup = ""
	a, err := newAuthStore(cfg)
	require.NoError(t, err)
	users, _ := a.snapshot()
	for _, u := range users {
		assert.NotEqual(t, anonymousUserName, u.name)
	}
}

func TestAdminUsage_ListsAnonymousUser(t *testing.T) {
	h, gw := anonSnapshotGateway(t, "public")
	rec := memberLimitsChat(t, h, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	e := findUsageEntry(t, gw.buildAdminUsage().Users, anonymousUserName)
	assert.NotZero(t, e.RequestsPerDay)
}

func TestScopeExists_AnonymousUser(t *testing.T) {
	h, _ := anonSnapshotGateway(t, "public")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageHistoryPath+"?scope=user:anonymous&metric=req&window=hour", "sk-a"))
	assert.NotEqual(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

func TestPruneRejectionsAfterReload_KeepsAnonymous(t *testing.T) {
	_, gw := anonSnapshotGateway(t, "public")
	gw.limiter.rejections.increment("user", anonymousUserName)
	gw.pruneRejectionsAfterReload()

	var kept bool
	for _, s := range gw.limiter.rejections.snapshot() {
		if s.kind == "user" && s.id == anonymousUserName {
			kept = true
		}
	}
	assert.True(t, kept, "anonymous rejection counter must survive a users-file reload")
}

func TestUsageMetrics_ExportAnonymousUser(t *testing.T) {
	h, _ := anonSnapshotGateway(t, "public")
	require.Equal(t, http.StatusOK, memberLimitsChat(t, h, "").Code)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, metricsRequest(http.MethodGet, metricsPathDefault, "sk-a"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, samples := parsePrometheusText(t, rec.Body.Bytes())
	var found bool
	for _, s := range samples {
		if s.name == "llmgateway_requests_total" && s.labels["scope_kind"] == "user" && s.labels["scope_id"] == anonymousUserName {
			found = true
		}
	}
	assert.True(t, found)
}

// The values mirror the README "Anonymous access" example.
func TestReadmeAnonymousExample_DeniesTargets(t *testing.T) {
	cfg := &Config{
		Providers: map[string]*ProviderConfig{"openai": {Type: "openai", APIKey: "k"}},
		Groups: map[string]*GroupConfig{
			"public": {
				Providers:        []string{"openai"},
				Models:           []string{"gpt-5-mini"},
				MCPServers:       []string{"-none-"},
				Agents:           []string{"-none-"},
				PassthroughPaths: []string{"-none-"},
				Limits:           &LimitsConfig{RequestsPerDay: 5000},
				MemberLimits:     &LimitsConfig{RequestsPerMinute: 30},
			},
		},
		Users: &UsersConfig{AnonymousGroup: "public"},
	}
	a, err := newAuthStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, grp, ok := a.identify(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	if !ok {
		t.Fatal("anonymous request not identified")
	}
	if grp.allowsMCP("docs") || grp.allowsAgent("planner") || grp.allowsPassthroughPath("v1/files") {
		t.Fatal("README anonymous example allows an MCP server, agent or passthrough path")
	}
	if !grp.allowsProvider("openai") {
		t.Fatal("README anonymous example denies its own provider")
	}
}
