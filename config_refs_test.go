package traefikllmgateway

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWarnConfigReferences(t *testing.T) {
	t.Parallel()
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"alpha": {Type: "openai", APIKey: "sk-provider-MARKER", Models: []string{"m1"}},
		"beta":  {Type: "openai", APIKey: "k", Models: []string{"m2"}},
	}
	cfg.ModelAliases = map[string]string{"fast": "alpha/m1"}
	cfg.Groups = map[string]*GroupConfig{
		"typo": {Providers: []string{"alpha", "gamma"}},
		"fine": {Providers: []string{"al*", "-none-"}},
	}
	cfg.SmartRouters = map[string]*SmartRouterConfig{"auto": {Tiers: []SmartRouterTier{
		{Name: "low", Models: []string{"fast", "beta/m2", "m1"}},
		{Name: "high", MinScore: 50, Models: []string{"alpha/absent"}},
	}}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "u", APIKey: "sk-user-MARKER", Group: "typo"}}} // #nosec G101 -- test marker

	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "x")
	require.NoError(t, err)
	g, ok := h.(*Gateway)
	require.True(t, ok)
	warnings, _ := g.configWarningsSnapshot()
	all := strings.Join(warnings, "\n")

	assert.Contains(t, all, `groups "typo": providers "gamma" matches no provider; the configured providers are alpha, beta`)
	assert.Contains(t, all, `tier "high" model "alpha/absent" is served by no provider`)
	assert.NotContains(t, all, `groups "fine"`)
	assert.NotContains(t, all, `tier "low"`)
	assert.NotContains(t, all, "MARKER")
}
