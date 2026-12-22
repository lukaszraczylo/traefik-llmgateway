package traefikllmgateway

import (
	"context"
	"sort"
	"strings"
)

// denyAllPattern is the documented pattern that matches no name on purpose.
const denyAllPattern = "-none-"

// Sized on purpose: Yaegi treats distinct empty struct types as one context key.
type checkContextKey struct{ _ [9]byte }

// CheckContext marks a construction that contacts no upstream, so no model is discovered.
func CheckContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, checkContextKey{}, true)
}

// warnConfigReferences reports names that refer to nothing. It only warns: a
// provider can appear later, and a model can be discovered later.
func (g *Gateway) warnConfigReferences(ctx context.Context) {
	checkOnly := ctx.Value(checkContextKey{}) != nil
	// Sorted, so that the warnings keep one order between restarts.
	var providers, groups, routers []string
	for name := range g.cfg.Providers {
		providers = append(providers, name)
	}
	for name := range g.cfg.Groups {
		groups = append(groups, name)
	}
	for name := range g.registry.routers {
		routers = append(routers, name)
	}
	sort.Strings(providers)
	sort.Strings(groups)
	sort.Strings(routers)
	for _, name := range groups {
		gc := g.cfg.Groups[name]
		if gc == nil {
			continue
		}
		for _, pattern := range gc.Providers {
			if pattern == denyAllPattern || matchesAny(pattern, providers) {
				continue
			}
			g.warnf("config: groups %q: providers %q matches no provider; the configured providers are %s", name, pattern, strings.Join(providers, ", "))
		}
	}
	// A group with empty lists allows everything, so only existence decides.
	everything := &group{}
	for _, name := range routers {
		for _, tier := range g.registry.routers[name].tiers {
			for _, model := range tier.models {
				if checkOnly {
					if !g.namesConfiguredProvider(model) {
						g.warnf("config: smartRouters %q: tier %q model %q names no configured provider", name, tier.name, model)
					}
					continue
				}
				if _, _, _, err := g.registry.resolve(model, everything); err != nil {
					g.warnf("config: smartRouters %q: tier %q model %q is served by no provider after startup discovery", name, tier.name, model)
				}
			}
		}
	}
}

// namesConfiguredProvider judges a model by its prefix alone. A bare id can belong to any provider.
func (g *Gateway) namesConfiguredProvider(model string) bool {
	if target, ok := g.cfg.ModelAliases[model]; ok {
		model = target
	}
	i := strings.IndexByte(model, '/')
	return i < 0 || g.cfg.Providers[model[:i]] != nil
}

func matchesAny(pattern string, names []string) bool {
	for _, n := range names {
		if matchesGlob([]string{pattern}, n) {
			return true
		}
	}
	return false
}
