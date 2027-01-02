package traefikllmgateway

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"time"
)

// The routes of GET /admin/api/catalog and /admin/api/consumers.
const (
	adminCatalogPath   = "/admin/api/catalog"
	adminConsumersPath = "/admin/api/consumers"
)

// adminCatalogModel is one upstream model's row in GET /admin/api/catalog.
// ContextTokens is display metadata (buildAdminModelMetaView). InputPerMTokUSD,
// OutputPerMTokUSD and PriceSource all come from billingPriceSource, the price
// that a request is charged, never from the display layer. Both prices are nil
// for priceSourceFree and priceSourceUnpriced.
type adminCatalogModel struct {
	ContextTokens    *int     `json:"contextTokens,omitempty"`
	InputPerMTokUSD  *float64 `json:"inputPerMTokUsd,omitempty"`
	OutputPerMTokUSD *float64 `json:"outputPerMTokUsd,omitempty"`
	ID               string   `json:"id"`
	Model            string   `json:"model"`
	Kind             string   `json:"kind,omitempty"`
	PriceSource      string   `json:"priceSource"`
	Aliases          []string `json:"aliases,omitempty"`
	// Routers names the smart routers that list this model as a target.
	Routers     []string `json:"routers,omitempty"`
	DisplayFree bool     `json:"displayFree,omitempty"`
	// Endpoint marks a pseudo-model row for a pathBaseUrls key: shown in
	// the catalog, but never routable as a model and never priced.
	Endpoint bool `json:"endpoint,omitempty"`
}

// adminCatalogProvider is one provider's row in GET /admin/api/catalog: the
// identity and health fields of adminProviderView plus its models.
type adminCatalogProvider struct {
	LastRefresh      time.Time           `json:"lastRefresh"`
	OpenUntil        time.Time           `json:"openUntil"`
	Name             string              `json:"name"`
	Type             string              `json:"type"`
	HealthState      string              `json:"healthState"`
	Models           []adminCatalogModel `json:"models"`
	DiscoveryEnabled bool                `json:"discoveryEnabled"`
}

// adminCatalogResponse is the body of GET /admin/api/catalog. The UI fetches it
// on demand, unlike the polled overview, which stays compact.
type adminCatalogResponse struct {
	Providers []adminCatalogProvider `json:"providers"`
	Aliases   []adminAliasView       `json:"aliases"`
	Routers   []adminRouterView      `json:"routers"`
}

// buildAdminCatalog uses only configuration and the registry's discovery state,
// so it needs no limiter round trip.
func (g *Gateway) buildAdminCatalog() adminCatalogResponse {
	snaps := g.registry.snapshot()

	// Aliases are grouped by the canonical id that their target resolves to. An
	// alias with an unknown target attaches to no model.
	aliasViews := g.buildAdminAliasViews()
	aliasesByTarget := make(map[string][]string)
	for _, a := range aliasViews {
		if a.ResolvedTarget != "" {
			aliasesByTarget[a.ResolvedTarget] = append(aliasesByTarget[a.ResolvedTarget], a.Alias)
		}
	}

	routers := g.buildAdminRouterViews()
	routersFor := routersByTarget(routers)

	providers := make([]adminCatalogProvider, len(snaps))
	for i, s := range snaps {
		var kinds, pathBases map[string]string
		if pc := g.cfg.Providers[s.name]; pc != nil {
			kinds, pathBases = pc.Kinds, pc.PathBaseURLs
		}
		models := make([]adminCatalogModel, len(s.models), len(s.models)+len(pathBases))
		for j, model := range s.models {
			canonical := providerModelScopeID(s.name, model)
			metaView := buildAdminModelMetaView(g.registry.resolveMetaFor(s.name, model))
			source, price := billingPriceSource(canonical, model, g.cfg.Pricing, g.cfg.ModelMeta)
			displayFree := source == priceSourceUnpriced && strings.HasSuffix(model, freeTierSuffix)

			// Report the billing price, not metaView's display price. A nil
			// price renders as "—" in the UI, not as "$0.00".
			var inputPerM, outputPerM *float64
			if source != priceSourceFree && source != priceSourceUnpriced {
				in := price.InputPerM
				out := price.OutputPerM
				inputPerM = &in
				outputPerM = &out
			}

			var aliases []string
			if names := aliasesByTarget[canonical]; len(names) > 0 {
				aliases = append(aliases, names...)
				sort.Strings(aliases)
			}

			models[j] = adminCatalogModel{
				ID:               canonical,
				Model:            model,
				ContextTokens:    metaView.ContextTokens,
				InputPerMTokUSD:  inputPerM,
				OutputPerMTokUSD: outputPerM,
				PriceSource:      source,
				DisplayFree:      displayFree,
				Aliases:          aliases,
				Routers:          routerNamesFor(routersFor, canonical, model),
				Kind:             kinds[model],
			}
		}
		for _, path := range sortedKeys(pathBases) {
			models = append(models, adminCatalogModel{
				ID:          s.name + path, // path starts with "/", so no extra separator
				Model:       path,
				Kind:        kinds[path],
				PriceSource: priceSourceUnpriced,
				Endpoint:    true,
			})
		}
		providers[i] = adminCatalogProvider{
			Name:             s.name,
			Type:             s.typeName,
			LastRefresh:      s.lastRefresh,
			OpenUntil:        s.openUntil,
			HealthState:      s.health.String(),
			DiscoveryEnabled: s.discoveryEnabled,
			Models:           models,
		}
	}

	return adminCatalogResponse{Providers: providers, Aliases: aliasViews, Routers: routers}
}

// sortedKeys returns m's keys in ascending order, nil for an empty map.
func sortedKeys(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// serveAdminCatalog writes buildAdminCatalog's result as JSON.
func (g *Gateway) serveAdminCatalog(w http.ResponseWriter) {
	setAdminJSONHeaders(w)
	_ = json.NewEncoder(w).Encode(g.buildAdminCatalog())
}

// adminConsumerUser is one active API-key holder's read-only row in GET
// /admin/api/consumers — Source/Admin/Providers/Models sourced from
// userSummary's own new fields (auth.go's doc comment has the full
// source/personal-grant contract).
type adminConsumerUser struct {
	Limits *LimitsConfig `json:"limits,omitempty"`
	// LimitSources names the origin of each set limits field ("user" or
	// "memberLimits:<group>").
	LimitSources map[string]string `json:"limitSources,omitempty"`
	Name         string            `json:"name"`
	Source       string            `json:"source"` // inline|file
	Groups       []string          `json:"groups"`
	Providers    []string          `json:"providers,omitempty"`
	Models       []string          `json:"models,omitempty"`
	Admin        bool              `json:"admin,omitempty"`
}

// adminModelAccessCount is one group's tally for one provider: the catalogued
// models that allowsProviderModel authorizes, out of all of them.
type adminModelAccessCount struct {
	Allowed int `json:"allowed"`
	Total   int `json:"total"`
}

// adminVisibleModel is one name a group can request. Kind is "router", "alias"
// or "model"; Provider is empty for a router.
type adminVisibleModel struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Provider string `json:"provider,omitempty"`
}

// visibleModelsFor is the /v1/models listing of grp, classified.
func (m *modelRegistry) visibleModelsFor(grp *group) []adminVisibleModel {
	entries := m.listFor(grp)
	out := make([]adminVisibleModel, len(entries))
	for i, e := range entries {
		out[i] = m.visibleModel(e)
	}
	return out
}

// visibleModel stays out of the caller's loop: Yaegi mishandles a comma-ok := there.
func (m *modelRegistry) visibleModel(entry map[string]any) adminVisibleModel {
	id, _ := entry["id"].(string)
	owner, _ := entry["owned_by"].(string)
	if _, ok := m.routers[id]; ok {
		return adminVisibleModel{ID: id, Kind: "router"}
	}
	if _, ok := m.aliases[id]; ok {
		return adminVisibleModel{ID: id, Kind: "alias", Provider: owner}
	}
	return adminVisibleModel{ID: id, Kind: "model", Provider: owner}
}

// adminConsumerGroup is one group's row in GET /admin/api/consumers: its
// configured access lists, plus AllowedProviders and ModelAccess, resolved
// against the live catalog.
type adminConsumerGroup struct {
	Limits           *LimitsConfig                    `json:"limits,omitempty"`
	MemberLimits     *LimitsConfig                    `json:"memberLimits,omitempty"`
	ModelAccess      map[string]adminModelAccessCount `json:"modelAccess"`
	Name             string                           `json:"name"`
	Providers        []string                         `json:"providers,omitempty"`
	Models           []string                         `json:"models,omitempty"`
	MCPServers       []string                         `json:"mcpServers,omitempty"`
	Agents           []string                         `json:"agents,omitempty"`
	PassthroughPaths []string                         `json:"passthroughPaths,omitempty"`
	// AllowedProviders is never nil, so a group with no provider encodes as [],
	// not null.
	AllowedProviders []string `json:"allowedProviders"`
	// VisibleModels is what a member of this group alone sees at /v1/models; never nil.
	VisibleModels []adminVisibleModel `json:"visibleModels"`
	MemberCount   int                 `json:"memberCount"`
}

// adminConsumersResponse is the body of GET /admin/api/consumers. It carries
// the users file path only, never its contents.
type adminConsumersResponse struct {
	UsersFile string               `json:"usersFile,omitempty"`
	Users     []adminConsumerUser  `json:"users"`
	Groups    []adminConsumerGroup `json:"groups"`
}

// buildAdminConsumers calls the group's allowsProvider and allowsProviderModel
// directly, the request path's own check, so this view cannot differ from it.
func (g *Gateway) buildAdminConsumers() adminConsumersResponse {
	userSummaries, groupSummaries := g.auth.snapshot()
	snaps := g.registry.snapshot()

	users := make([]adminConsumerUser, len(userSummaries))
	for i, us := range userSummaries {
		users[i] = adminConsumerUser{
			Limits:       us.limits,
			LimitSources: us.limitSources,
			Name:         us.name,
			Source:       us.source,
			Groups:       us.groups,
			Providers:    us.personalProviders,
			Models:       us.personalModels,
			Admin:        us.admin,
		}
	}

	groups := make([]adminConsumerGroup, len(groupSummaries))
	for i, gs := range groupSummaries {
		grp := g.auth.groups[gs.name]
		allowedProviders := make([]string, 0, len(snaps))
		modelAccess := make(map[string]adminModelAccessCount, len(snaps))
		for _, s := range snaps {
			allowed := 0
			for _, model := range s.models {
				if grp != nil && grp.allowsProviderModel(s.name, model, providerModelScopeID(s.name, model)) {
					allowed++
				}
			}
			modelAccess[s.name] = adminModelAccessCount{Allowed: allowed, Total: len(s.models)}
			if grp != nil && grp.allowsProvider(s.name) {
				allowedProviders = append(allowedProviders, s.name)
			}
		}
		sort.Strings(allowedProviders)
		visible := []adminVisibleModel{}
		if grp != nil {
			visible = g.registry.visibleModelsFor(grp)
		}
		groups[i] = adminConsumerGroup{
			Limits:           gs.limits,
			MemberLimits:     gs.memberLimits,
			Name:             gs.name,
			Providers:        gs.providers,
			Models:           gs.models,
			MCPServers:       gs.mcpServers,
			Agents:           gs.agents,
			PassthroughPaths: gs.passthroughPaths,
			AllowedProviders: allowedProviders,
			VisibleModels:    visible,
			ModelAccess:      modelAccess,
			MemberCount:      gs.memberCount,
		}
	}

	var usersFile string
	if g.cfg.Users != nil {
		usersFile = g.cfg.Users.File
	}

	return adminConsumersResponse{Users: users, Groups: groups, UsersFile: usersFile}
}

// serveAdminConsumers writes buildAdminConsumers's result as JSON.
func (g *Gateway) serveAdminConsumers(w http.ResponseWriter) {
	setAdminJSONHeaders(w)
	_ = json.NewEncoder(w).Encode(g.buildAdminConsumers())
}

// routerNamesFor returns the routers that target a model by canonical id or bare name.
func routerNamesFor(by map[string][]string, canonical, model string) []string {
	names := append(append([]string{}, by[canonical]...), by[model]...)
	if len(names) == 0 {
		return nil
	}
	sort.Strings(names)
	out := names[:1]
	for _, n := range names[1:] {
		if n != out[len(out)-1] {
			out = append(out, n)
		}
	}
	return out
}
