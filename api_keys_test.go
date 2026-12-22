package traefikllmgateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	legacyKey = "sk-legacy-MARKER"
	listKey   = "sk-list-MARKER"
	oldKey    = "sk-expired-MARKER"
)

var keyExpiry = time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)

func rotationConfig(users ...*UserConfig) *Config {
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: "openai", APIKey: "k", Models: []string{"m"}}}
	cfg.Groups = map[string]*GroupConfig{"eng": {}, "public": {}}
	cfg.Users = &UsersConfig{Inline: users}
	return cfg
}

func rotationUsers() []*UserConfig {
	expires := keyExpiry.Format(time.RFC3339)
	return []*UserConfig{
		{Name: "legacy", Group: "eng", APIKey: legacyKey},
		{Name: "list", Group: "eng", APIKeys: []*APIKeyConfig{{Key: listKey}, {Key: oldKey, ExpiresAt: expires}}},
		{Name: "both", Group: "eng", APIKey: "sk-both-a", Admin: true, APIKeys: []*APIKeyConfig{{Key: "sk-both-b", ExpiresAt: expires}}},
	}
}

func keyRequest(key string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	r.Header.Set("Authorization", "Bearer "+key)
	return r
}

// whoIs returns the user name a key resolves to, "" when it is refused.
func whoIs(a *authStore, key string) string {
	u, _, ok := a.identify(keyRequest(key))
	if !ok {
		return ""
	}
	return u.name
}

func TestAPIKeys_Matrix(t *testing.T) {
	t.Parallel()
	for _, anon := range []struct {
		name        string
		group       string
		unknownUser string
		anyKey      bool
	}{
		{"no anonymous", "", "", false},
		{"anonymousGroup", "public", "", false},
		{"anyKey", "public", "anonymous", true},
	} {
		cfg := rotationConfig(rotationUsers()...)
		cfg.Users.AnonymousGroup, cfg.Users.AnonymousAcceptAnyKey = anon.group, anon.anyKey
		a, err := newAuthStore(cfg)
		require.NoError(t, err, anon.name)
		log := &stubLogger{}
		a.log = log
		now := keyExpiry.Add(-time.Nanosecond)
		a.nowFn = func() time.Time { return now }

		assert.Equal(t, "legacy", whoIs(a, legacyKey), anon.name)
		assert.Equal(t, "list", whoIs(a, listKey), anon.name)
		assert.Equal(t, "list", whoIs(a, oldKey), anon.name+": before expiry")
		assert.Equal(t, "both", whoIs(a, "sk-both-a"), anon.name)
		assert.Equal(t, "both", whoIs(a, "sk-both-b"), anon.name)
		assert.Equal(t, anon.unknownUser, whoIs(a, "sk-unknown"), anon.name)
		_, _, ok := a.identifyKeyed(keyRequest("sk-both-b"))
		assert.True(t, ok, anon.name)

		for _, at := range []time.Time{keyExpiry, keyExpiry.Add(time.Hour)} {
			now = at
			assert.Empty(t, whoIs(a, oldKey), anon.name+": expired")
			_, _, status := a.authenticate(keyRequest(oldKey))
			assert.Equal(t, authUnauthorized, status, anon.name)
			_, _, ok = a.identifyKeyed(keyRequest("sk-both-b"))
			assert.False(t, ok, anon.name+": admin path")
			assert.Equal(t, "list", whoIs(a, listKey), anon.name+": the other key stays")
			assert.Equal(t, "both", whoIs(a, "sk-both-a"), anon.name)
		}
		logged := strings.Join(log.infos, "\n")
		assert.Contains(t, logged, `expired API key of user "list"`, anon.name)
		assert.NotContains(t, logged, "MARKER", anon.name)

		users, groups := a.snapshot()
		counts := map[string]int{}
		for _, u := range users {
			counts[u.name]++
		}
		assert.Equal(t, 1, counts["list"], anon.name)
		assert.Equal(t, 1, counts["both"], anon.name)
		assert.NotContains(t, fmt.Sprintf("%+v %+v", users, groups), "MARKER", anon.name)
		for _, g := range groups {
			if g.name == "eng" {
				assert.Equal(t, 3, g.memberCount, anon.name)
			}
		}
	}
}

func TestAPIKeys_DuplicatesAreRefused(t *testing.T) {
	t.Parallel()
	past := "2000-01-01T00:00:00Z"
	for name, users := range map[string][]*UserConfig{
		"legacy and list of one user": {{Name: "a", Group: "eng", APIKey: "dup-MARKER", APIKeys: []*APIKeyConfig{{Key: "dup-MARKER"}}}},
		"twice in one list":           {{Name: "a", Group: "eng", APIKeys: []*APIKeyConfig{{Key: "dup-MARKER"}, {Key: "dup-MARKER"}}}},
		"across users": {
			{Name: "a", Group: "eng", APIKey: "dup-MARKER"},
			{Name: "b", Group: "eng", APIKeys: []*APIKeyConfig{{Key: "dup-MARKER"}}},
		},
		"expired key of another user": {
			{Name: "a", Group: "eng", APIKey: "x", APIKeys: []*APIKeyConfig{{Key: "dup-MARKER", ExpiresAt: past}}},
			{Name: "b", Group: "eng", APIKey: "dup-MARKER"},
		},
	} {
		_, err := newAuthStore(rotationConfig(users...))
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "duplicate API key", name)
		assert.NotContains(t, err.Error(), "MARKER", name)

		a, err := newAuthStore(rotationConfig())
		require.NoError(t, err)
		require.Error(t, a.replaceFileUsers(users), name+": file")
	}
	inline := &UserConfig{Name: "a", Group: "eng", APIKeys: []*APIKeyConfig{{Key: "dup-MARKER", ExpiresAt: past}}}
	a, err := newAuthStore(rotationConfig(inline))
	require.NoError(t, err)
	err = a.replaceFileUsers([]*UserConfig{{Name: "b", Group: "eng", APIKey: "dup-MARKER"}})
	require.Error(t, err, "across sources")
	assert.NotContains(t, err.Error(), "MARKER")
	// A file user of the same name replaces every inline key.
	require.NoError(t, a.replaceFileUsers([]*UserConfig{{Name: "a", Group: "eng", APIKey: "dup-MARKER"}}))
	assert.Equal(t, "a", whoIs(a, "dup-MARKER"))
}

func TestAPIKeys_UsersFileValidation(t *testing.T) {
	t.Parallel()
	cfg := rotationConfig()
	cfg.OIDC = &OIDCConfig{Issuer: "https://idp.example.com", Audiences: []string{"a"}, GroupClaim: "groups", GroupMap: map[string]string{"x": "eng"}}
	a, err := newAuthStore(cfg)
	require.NoError(t, err)
	for name, u := range map[string]*UserConfig{
		"beside oidcIdentity": {Name: "o", OIDCIdentity: "o@example.com", APIKeys: []*APIKeyConfig{{Key: "k-MARKER"}}},
		"empty key":           {Name: "a", Group: "eng", APIKey: "x-MARKER", APIKeys: []*APIKeyConfig{{}}},
		"nil entry":           {Name: "a", Group: "eng", APIKeys: []*APIKeyConfig{nil}},
		"bad time":            {Name: "a", Group: "eng", APIKeys: []*APIKeyConfig{{Key: "k-MARKER", ExpiresAt: "t-MARKER"}}},
		"no key at all":       {Name: "a", Group: "eng", APIKeys: []*APIKeyConfig{}},
	} {
		err := a.replaceFileUsers([]*UserConfig{u})
		require.Error(t, err, name)
		assert.NotContains(t, err.Error(), "MARKER", name)
	}
}

// A file with an expired entry loads, a removed key stops at the reload, and a
// failed reload shows in the admin warnings until one succeeds.
func TestAPIKeys_Reload(t *testing.T) {
	t.Parallel()
	for _, anyKey := range []bool{false, true} {
		fp := writeUsersFile(t, t.TempDir(), "users.json", []*UserConfig{
			{Name: "f", Group: "eng", APIKey: "old-MARKER", APIKeys: []*APIKeyConfig{{Key: "gone-MARKER", ExpiresAt: "2000-01-01T00:00:00Z"}}},
		})
		cfg := rotationConfig()
		cfg.Users.File = fp
		if anyKey {
			cfg.Users.AnonymousGroup, cfg.Users.AnonymousAcceptAnyKey = "public", true
		}
		h, err := New(context.Background(), http.NotFoundHandler(), cfg, "x")
		require.NoError(t, err)
		g, ok := h.(*Gateway)
		require.True(t, ok)
		assert.Equal(t, "f", whoIs(g.auth, "old-MARKER"))
		assert.Empty(t, whoIs(g.auth, "gone-MARKER"))

		clock := &fakeClock{now: time.Now()}
		g.auth.nowFn = clock.Now
		reload := func(body string, age time.Duration) {
			require.NoError(t, os.WriteFile(fp, []byte(body), 0o600))
			stamp := time.Now().Add(age)
			require.NoError(t, os.Chtimes(fp, stamp, stamp))
			clock.Advance(reloadEvery + time.Second)
			g.auth.maybeReload()
		}
		warnings := func() string {
			w, _ := g.configWarningsSnapshot()
			return strings.Join(w, "\n")
		}
		dup := `{"users":[{"name":"f","group":"eng","apiKey":"d-MARKER","apiKeys":[{"key":"d-MARKER"}]}]}`
		reload(dup, time.Hour)
		reload(dup, 2*time.Hour)
		assert.Equal(t, 1, strings.Count(warnings(), usersFileReloadWarning), "one warning")
		assert.NotContains(t, warnings(), "MARKER")
		assert.Equal(t, "f", whoIs(g.auth, "old-MARKER"), "the previous set stays")

		reload(`{"users":[{"name":"f","group":"eng","apiKeys":[{"key":"new-MARKER"}]}]}`, 3*time.Hour)
		assert.NotContains(t, warnings(), usersFileReloadWarning)
		assert.Equal(t, "f", whoIs(g.auth, "new-MARKER"))
		want := ""
		if anyKey {
			want = "anonymous"
		}
		assert.Equal(t, want, whoIs(g.auth, "old-MARKER"), "removed key")
	}
}

// No key value reaches the upstream, the admin views, the metrics or a response.
func TestAPIKeys_NoLeak(t *testing.T) {
	var sent []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sent = append(sent, fmt.Sprintf("%s %v %s", r.URL, r.Header, b))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(up.Close)
	cfg := rotationConfig(append(rotationUsers(), &UserConfig{Name: "boss", Group: "eng", Admin: true, APIKeys: []*APIKeyConfig{{Key: "sk-boss-MARKER"}}})...)
	cfg.Providers["openai"].BaseURL = up.URL
	cfg.Admin = &AdminConfig{Enabled: true}
	cfg.Metrics = &MetricsConfig{Enabled: true}
	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "x")
	require.NoError(t, err)

	var got []string
	stderr := captureStderrStart()
	do := func(method, path, key string, want int) {
		r := httptest.NewRequest(method, path, strings.NewReader(`{"model":"openai/m","messages":[]}`))
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		assert.Equal(t, want, w.Code, path+" "+w.Body.String())
		got = append(got, fmt.Sprintf("%v %s", w.Header(), w.Body.String()))
	}
	do(http.MethodPost, "/openai/v1/chat/completions", listKey, 200)
	do(http.MethodPost, "/openai/v1/chat/completions", "sk-wrong-MARKER", 401)
	for _, path := range []string{"/admin/api/config", "/admin/api/overview", "/admin/api/usage", "/admin/api/consumers", "/metrics"} {
		do(http.MethodGet, path, "sk-boss-MARKER", 200)
	}
	got = append(got, captureStderrStop(stderr))
	assert.NotContains(t, strings.Join(got, "\n"), "MARKER")
	require.Len(t, sent, 1)
	assert.NotContains(t, sent[0], "MARKER")
}
