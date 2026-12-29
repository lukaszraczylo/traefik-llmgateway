package traefikllmgateway

import (
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// user is an authenticated principal.
type user struct {
	// limits is the EFFECTIVE limit set: the user's own limits merged with
	// member groups' memberLimits (effectiveUserLimits, member_limits.go).
	limits *LimitsConfig
	// limitSources maps each non-zero limits field to its origin.
	limitSources    map[string]string
	name, groupName string
	// oidcIdentity is the normalized token identity of an OIDC virtual
	// user; empty for keyed and anonymous users.
	oidcIdentity string
	// groupNames is all member groups in effective order; groupName is the
	// first.
	groupNames []string
	// admin grants the admin dashboard; limits and group rules still apply to
	// the user.
	admin bool
}

// group describes a group's access rules and default limits. Empty
// providers, models, mcpServers, or agents means all are allowed.
type group struct {
	limits *LimitsConfig
	// memberLimits are per-member defaults, folded into each member's limits.
	memberLimits *LimitsConfig
	// cache overrides the global cache setting; nil inherits.
	cache *bool
	// personalGrant is the last element of grants when the user has a personal
	// grant, else nil. It is kept apart so that it is not confused with a
	// member group's grant.
	personalGrant *grant
	name          string
	providers     []string
	models        []string
	mcpServers    []string
	agents        []string
	// passthroughPaths are glob patterns (allowsPassthroughPath).
	passthroughPaths []string
	// grants are the (providers, models) pairs of a multi-group or
	// personal-grant principal, personal last. nil for an ordinary group, which
	// is its own single grant.
	grants []grant
	// memberGroups are the real groups of a synthetic principal
	// (effectiveGroup), primary first; nil for an ordinary group.
	memberGroups []*group
	// cacheTTL is the TTL of entries that this group's requests write; 0
	// inherits. Entries are shared between groups.
	cacheTTL time.Duration
}

// grant is one (providers, models) pair. A request must match the providers and
// models of a single grant.
type grant struct {
	providers []string
	models    []string
}

// allowsProvider reports a provider glob match in any grant; an empty list
// allows all.
func (grp *group) allowsProvider(name string) bool {
	return matchesGlob(grp.providers, name)
}

// hasModelRestriction reports a non-empty Models list. handlePassthrough reads
// the request body only then.
func (grp *group) hasModelRestriction() bool {
	return len(grp.models) > 0
}

// grantCount is the number of grants, without allocating (request hot path).
func (grp *group) grantCount() int {
	if grp.grants != nil {
		return len(grp.grants)
	}
	return 1
}

// allowsProviderModel reports whether one single grant allows provider and one
// of ids. A provider of one grant must never combine with a model of another.
// The single-grant case avoids a slice allocation.
func (grp *group) allowsProviderModel(provider string, ids ...string) bool {
	if grp.grants == nil {
		if !matchesGlob(grp.providers, provider) {
			return false
		}
		for _, id := range ids {
			if matchesGlob(grp.models, id) {
				return true
			}
		}
		return false
	}
	for _, g := range grp.grants {
		if !matchesGlob(g.providers, provider) {
			continue
		}
		for _, id := range ids {
			if matchesGlob(g.models, id) {
				return true
			}
		}
	}
	return false
}

// allowsModelName matches model globs only: a smart router has no provider.
func (grp *group) allowsModelName(id string) bool {
	if grp.grants == nil {
		return matchesGlob(grp.models, id)
	}
	for _, g := range grp.grants {
		if matchesGlob(g.models, id) {
			return true
		}
	}
	return false
}

// memberScopeGroups returns the groups that each get a "group" limit scope: the
// member groups, or grp itself.
func (grp *group) memberScopeGroups() []*group {
	if grp.memberGroups != nil {
		return grp.memberGroups
	}
	return []*group{grp}
}

// writeLengthPrefixed writes "len:s". A separator can be spoofed by a name that
// contains it; a length prefix cannot.
func writeLengthPrefixed(b *strings.Builder, s string) {
	b.WriteString(strconv.Itoa(len(s)))
	b.WriteByte(':')
	b.WriteString(s)
}

// modelsCacheKey is the modelsCache key. It is a string, not the *group,
// because effectiveGroup allocates anew on each users reload. Equal memberships
// share a key. "g" and "s" prefixes separate real and synthetic groups, and
// every component is length-prefixed, so names cannot collide.
func (grp *group) modelsCacheKey() string {
	var b strings.Builder
	if grp.memberGroups == nil {
		b.WriteString("g")
		writeLengthPrefixed(&b, grp.name)
		return b.String()
	}
	b.WriteString("s")
	b.WriteString(strconv.Itoa(len(grp.memberGroups)))
	b.WriteByte(':')
	for _, m := range grp.memberGroups {
		writeLengthPrefixed(&b, m.name)
	}
	if grp.personalGrant == nil {
		b.WriteByte('N')
		return b.String()
	}
	b.WriteByte('Y')
	b.WriteString(strconv.Itoa(len(grp.personalGrant.providers)))
	b.WriteByte(':')
	for _, p := range grp.personalGrant.providers {
		writeLengthPrefixed(&b, p)
	}
	b.WriteString(strconv.Itoa(len(grp.personalGrant.models)))
	b.WriteByte(':')
	for _, mo := range grp.personalGrant.models {
		writeLengthPrefixed(&b, mo)
	}
	return b.String()
}

// allowsMCP reports an MCP server match; empty allows all.
func (grp *group) allowsMCP(name string) bool {
	return matchesGlob(grp.mcpServers, name)
}

// allowsAgent reports an agent match; empty allows all.
func (grp *group) allowsAgent(name string) bool {
	return matchesGlob(grp.agents, name)
}

// allowsPassthroughPath matches the path after the provider name in a
// passthrough request. An empty list allows all. "*" does not cross "/"
// (path.Match).
//
// Security: rest is escaped, and is unescaped before the match, else "v1/*"
// matches "v1/a%2Fb", which an upstream reads as a deeper path. A rest that
// does not unescape is denied.
func (grp *group) allowsPassthroughPath(rest string) bool {
	if len(grp.passthroughPaths) == 0 {
		return true
	}
	decoded, err := url.PathUnescape(rest)
	if err != nil {
		return false
	}
	return matchesGlob(grp.passthroughPaths, decoded)
}

// personalGrantAllowsPath: a personal grant has no paths of its own, so it uses
// those of the primary member group. False without a personal grant.
func (grp *group) personalGrantAllowsPath(path string) bool {
	if grp.personalGrant == nil || len(grp.memberGroups) == 0 {
		return false
	}
	return grp.memberGroups[0].allowsPassthroughPath(path)
}

// allowsPassthroughPathForProvider reports whether one member group allows both
// provider and path with its own lists, or the personal grant does
// (personalGrantAllowsPath). passthroughPaths is never unioned: a second group
// would remove the first one's path restriction. It does not check models.
func (grp *group) allowsPassthroughPathForProvider(provider, path string) bool {
	for _, m := range grp.memberScopeGroups() {
		if m.allowsProvider(provider) && m.allowsPassthroughPath(path) {
			return true
		}
	}
	if grp.personalGrant != nil && matchesGlob(grp.personalGrant.providers, provider) && grp.personalGrantAllowsPath(path) {
		return true
	}
	return false
}

// hasModelRestrictionForProviderPath reports whether every grant that allows
// provider and path restricts models. Multi-grant principals only.
func (grp *group) hasModelRestrictionForProviderPath(provider, path string) bool {
	for _, m := range grp.memberScopeGroups() {
		if m.allowsProvider(provider) && m.allowsPassthroughPath(path) && len(m.models) == 0 {
			return false
		}
	}
	if grp.personalGrant != nil && matchesGlob(grp.personalGrant.providers, provider) && grp.personalGrantAllowsPath(path) && len(grp.personalGrant.models) == 0 {
		return false
	}
	return true
}

// allowsPassthroughModelForPath requires provider, path and model from one same
// grant. Separate checks could each pass through a different grant. Multi-grant
// principals only.
func (grp *group) allowsPassthroughModelForPath(provider, path string, ids ...string) bool {
	for _, m := range grp.memberScopeGroups() {
		if !m.allowsProvider(provider) || !m.allowsPassthroughPath(path) {
			continue
		}
		for _, id := range ids {
			if matchesGlob(m.models, id) {
				return true
			}
		}
	}
	if grp.personalGrant != nil && matchesGlob(grp.personalGrant.providers, provider) && grp.personalGrantAllowsPath(path) {
		for _, id := range ids {
			if matchesGlob(grp.personalGrant.models, id) {
				return true
			}
		}
	}
	return false
}

// cloneStringSlice copies s and keeps nil, which the JSON omitempty relies on.
// Not slices.Clone: Yaegi does not support it.
func cloneStringSlice(s []string) []string {
	if s == nil {
		return nil
	}
	out := make([]string, len(s))
	copy(out, s)
	return out
}

// matchesGlob matches with path.Match; an empty list matches all; a bad pattern
// does not match.
func matchesGlob(patterns []string, candidate string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, p := range patterns {
		if ok, err := path.Match(p, candidate); ok && err == nil {
			return true
		}
	}
	return false
}

// authEntry is the record of one API-key digest.
type authEntry struct {
	user  *user
	group *group
	// expires is zero for a key that does not expire.
	expires time.Time
	// more holds further keys, on the entry that buildEntry returns. Not
	// []authEntry: Yaegi v0.16.1 cannot load a self-referencing slice here.
	more   []userKey
	digest [32]byte
}

// A source IP with authFailureLimit failures in authFailureWindow is
// "throttled" for logging only; no request is refused for it.
const (
	authFailureWindow = time.Minute
	authFailureLimit  = 20
	// authFailureLogEvery limits each of the two failed-auth log lines.
	authFailureLogEvery = storeErrorLogEvery
)

// authFailureMapCap bounds each generation of the failure tracker, so that many
// source IPs cannot grow memory without limit.
const authFailureMapCap = 50_000

// authFailureEntry is one IP's count, until expiry.
type authFailureEntry struct {
	expiry time.Time
	count  int64
}

// authFailureTracker counts failed attempts per IP in two generations. When
// current is full, it becomes previous (O(1), no scan under the lock), so at
// most 2 * authFailureMapCap entries. It is not memoryStore, which has no cap
// and sweeps everything.
type authFailureTracker struct {
	current  map[string]*authFailureEntry
	previous map[string]*authFailureEntry
	nowFn    func() time.Time
	mu       sync.Mutex
}

// newAuthFailureTracker calls nowFn on each use, so tests can swap the clock.
func newAuthFailureTracker(nowFn func() time.Time) *authFailureTracker {
	return &authFailureTracker{current: make(map[string]*authFailureEntry), nowFn: nowFn}
}

// get returns ip's count, 0 if unknown or expired.
func (t *authFailureTracker) get(ip string) int64 {
	now := t.nowFn()
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.current[ip]; ok && now.Before(e.expiry) {
		return e.count
	}
	if e, ok := t.previous[ip]; ok && now.Before(e.expiry) {
		return e.count
	}
	return 0
}

// increment counts one failure in ip's fixed window and returns the count.
func (t *authFailureTracker) increment(ip string) int64 {
	now := t.nowFn()
	t.mu.Lock()
	defer t.mu.Unlock()

	if e, ok := t.current[ip]; ok {
		if now.Before(e.expiry) {
			e.count++
			return e.count
		}
		e.count = 1
		e.expiry = now.Add(authFailureWindow)
		return 1
	}
	if len(t.current) >= authFailureMapCap {
		t.previous = t.current
		t.current = make(map[string]*authFailureEntry, authFailureMapCap)
	}
	t.current[ip] = &authFailureEntry{count: 1, expiry: now.Add(authFailureWindow)}
	return 1
}

// logGate allows one log line per authFailureLogEvery and counts the suppressed
// ones, so that many sources do not look like one. Routine and throttle lines
// have their own gate.
type logGate struct {
	lastLogAt  time.Time
	suppressed int64
	mu         sync.Mutex
}

func (g *logGate) shouldLog(now time.Time) (log bool, suppressed int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.lastLogAt.IsZero() && now.Sub(g.lastLogAt) < authFailureLogEvery {
		g.suppressed++
		return false, 0
	}
	suppressed = g.suppressed
	g.suppressed = 0
	g.lastLogAt = now
	return true, suppressed
}

// authStore resolves API keys to users. Only SHA-256 digests are kept.
//
// Locks: mu guards byDigest and fileUserCount; buildMu serializes a whole
// replaceFileUsers, including slow secret reads, and is never held together
// with mu; reloadMu serializes maybeReload. failures and the two log gates are
// observability only.
type authStore struct {
	lastModTime time.Time
	lastCheck   time.Time
	// Dedup of reload error logs: a broken users file is logged again only when
	// the error text or the file mtime changes. Only maybeReload touches these,
	// under its TryLock.
	lastReloadErrModTime time.Time
	log                  gatewayLogger
	// reloadState reports whether the latest users file change applied; nil in bare stores.
	reloadState func(failed bool)
	failures    *authFailureTracker
	shared      *sharedAuthFailures
	usersFile   *usersFile
	nowFn       func() time.Time
	groups      map[string]*group
	byDigest    map[[32]byte]*authEntry
	inline      map[[32]byte]*authEntry
	// anonymous is the principal for keyless requests; nil unless
	// UsersConfig.AnonymousGroup is set.
	anonymous *authEntry
	// oidc is the validated OIDC config; nil when Config.OIDC is unset.
	oidc *oidcSettings
	// oidcAuth verifies bearer tokens as OIDC virtual users; nil when off.
	oidcAuth *oidcAuthenticator
	// oidcRegistry shares seen virtual users through Redis; nil without
	// Redis or OIDC.
	oidcRegistry *oidcRegistry
	// oidcInline and oidcOverrides are the OIDC per-identity overrides,
	// keyed by normalizeIdentity: the inline set, and the live set
	// (inline merged with the users file), the latter guarded by mu.
	oidcInline       map[string]*oidcOverride
	oidcOverrides    map[string]*oidcOverride
	lastReloadErrMsg string
	failureLog       logGate
	throttleLog      logGate
	expiredLog       logGate
	fileUserCount    int
	// anonymousAnyKey admits an unknown key as anonymous instead of 401.
	anonymousAnyKey bool
	oidcEnabled     bool
	mu              sync.RWMutex
	buildMu         sync.Mutex
	reloadMu        sync.Mutex
}

// newAuthStore builds an authStore from cfg's groups and inline users. It
// errors if a user references an unknown group, if a user's resolved API
// key is empty, or if two users resolve to the same API key.
func newAuthStore(cfg *Config) (*authStore, error) {
	a := &authStore{
		groups:   make(map[string]*group, len(cfg.Groups)),
		inline:   make(map[[32]byte]*authEntry),
		byDigest: make(map[[32]byte]*authEntry),
		nowFn:    time.Now,
	}
	// Read a.nowFn on every call, so that tests can replace it later.
	a.failures = newAuthFailureTracker(func() time.Time { return a.nowFn() })
	for name, gc := range cfg.Groups {
		if gc == nil {
			return nil, fmt.Errorf("llmgateway: group %q: config must not be nil", name)
		}
		if err := gc.Limits.validate(); err != nil {
			return nil, fmt.Errorf("llmgateway: group %q: %w", name, err)
		}
		if gc.Limits != nil && gc.Limits.Pacing != nil {
			return nil, fmt.Errorf("llmgateway: group %q: pacing is not supported on a group's aggregate limits; set it in memberLimits or on a user", name)
		}
		if err := gc.MemberLimits.validate(); err != nil {
			return nil, fmt.Errorf("llmgateway: group %q memberLimits: %w", name, err)
		}
		// Cache: true needs the global cache block.
		if gc.Cache != nil && *gc.Cache && !cfg.Cache.Enabled {
			return nil, fmt.Errorf("llmgateway: group %q enables cache but global cache is not configured", name)
		}
		// CacheTTL also needs the global cache block.
		cacheTTL, err := groupCacheTTL(name, gc.CacheTTL, cfg.Cache.Enabled)
		if err != nil {
			return nil, err
		}
		a.groups[name] = &group{
			limits:           gc.Limits,
			memberLimits:     gc.MemberLimits,
			cache:            gc.Cache,
			cacheTTL:         cacheTTL,
			name:             name,
			providers:        gc.Providers,
			models:           gc.Models,
			mcpServers:       gc.MCPServers,
			agents:           gc.Agents,
			passthroughPaths: gc.PassthroughPaths,
		}
	}

	if cfg.Users != nil && cfg.Users.AnonymousGroup != "" {
		anon, err := a.anonymousEntry(cfg.Users.AnonymousGroup)
		if err != nil {
			return nil, err
		}
		a.anonymous = anon
		a.anonymousAnyKey = cfg.Users.AnonymousAcceptAnyKey
	} else if cfg.Users != nil && cfg.Users.AnonymousAcceptAnyKey {
		return nil, fmt.Errorf("llmgateway: users.anonymousAcceptAnyKey needs users.anonymousGroup")
	}

	if cfg.OIDC != nil {
		settings, err := parseOIDCConfig(cfg.OIDC, a.groups)
		if err != nil {
			return nil, err
		}
		a.oidc = settings
		a.oidcEnabled = true
		now := func() time.Time { return a.nowFn() }
		provider := newOIDCProvider(settings, &http.Client{Timeout: oidcHTTPTimeout}, now)
		a.oidcAuth = newOIDCAuthenticator(settings, provider, a.groups, now)
		// a.log is set after construction, so it is read per call.
		a.oidcAuth.logf = func(msg string) {
			if a.log != nil {
				a.log.errorf("%s", msg)
			}
		}
	}

	a.oidcInline = map[string]*oidcOverride{}
	if cfg.Users != nil {
		// Duplicate names are rejected within the inline set only; a file user
		// may override an inline one.
		set, err := a.buildUserSet(cfg.Users.Inline)
		if err != nil {
			return nil, err
		}
		keys, err := expandKeys(set.keyed)
		if err != nil {
			return nil, err
		}
		for digest, entry := range keys {
			a.inline[digest] = entry
			a.byDigest[digest] = entry
		}
		a.oidcInline = set.overrides
	}
	a.oidcOverrides = a.oidcInline
	return a, nil
}

// unionOrAll unions glob lists; one empty list means all, so the result is nil.
// Not for passthroughPaths, which are per provider.
func unionOrAll(lists ...[]string) []string {
	for _, l := range lists {
		if len(l) == 0 {
			return nil
		}
	}
	var out []string
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}

// effectiveGroupNames returns Group, then Groups, without duplicates.
func effectiveGroupNames(primary string, extra []string) []string {
	seen := make(map[string]bool, len(extra)+1)
	var names []string
	if primary != "" {
		seen[primary] = true
		names = append(names, primary)
	}
	for _, name := range extra {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

// effectiveGroup builds the principal of a user in several groups or with a
// personal grant. One group and no personal grant returns that group unchanged.
// Else it builds a synthetic group, named "a+b" for logs only. grants holds one
// pair per member, then the personal one; memberGroups is in effective order.
// passthroughPaths stays nil: allowsPassthroughPathForProvider reads
// memberGroups.
func effectiveGroup(members []*group, personal *grant) *group {
	if len(members) == 1 && personal == nil {
		return members[0]
	}

	names := make([]string, len(members))
	grants := make([]grant, 0, len(members)+1)
	var providerLists, modelLists, mcpLists, agentLists [][]string
	var sawCacheFalse, sawCacheTrue bool
	var minTTL time.Duration
	for i, m := range members {
		names[i] = m.name
		grants = append(grants, grant{providers: m.providers, models: m.models})
		providerLists = append(providerLists, m.providers)
		modelLists = append(modelLists, m.models)
		mcpLists = append(mcpLists, m.mcpServers)
		agentLists = append(agentLists, m.agents)
		if m.cache != nil {
			if *m.cache {
				sawCacheTrue = true
			} else {
				sawCacheFalse = true
			}
		}
		if m.cacheTTL > 0 && (minTTL == 0 || m.cacheTTL < minTTL) {
			minTTL = m.cacheTTL
		}
	}
	var personalGrant *grant
	if personal != nil {
		grants = append(grants, *personal)
		providerLists = append(providerLists, personal.providers)
		modelLists = append(modelLists, personal.models)
		personalGrant = personal
	}

	var cache *bool
	switch {
	case sawCacheFalse:
		f := false
		cache = &f
	case sawCacheTrue:
		t := true
		cache = &t
	}

	return &group{
		name:          strings.Join(names, "+"),
		providers:     unionOrAll(providerLists...),
		models:        unionOrAll(modelLists...),
		mcpServers:    unionOrAll(mcpLists...),
		agents:        unionOrAll(agentLists...),
		cache:         cache,
		cacheTTL:      minTTL,
		grants:        grants,
		memberGroups:  members,
		personalGrant: personalGrant,
	}
}

// buildEntry resolves a user's groups, personal grant and API key (env: and
// file: allowed). The name must not be empty: counters are keyed by name, so
// empty names would share counters. The name has no other character rule,
// because it is never a URL path segment.
func (a *authStore) buildEntry(uc *UserConfig) (*authEntry, error) {
	if uc == nil {
		return nil, fmt.Errorf("llmgateway: user config entry must not be nil")
	}
	if err := a.checkUserName(uc.Name); err != nil {
		return nil, err
	}
	groupNames := effectiveGroupNames(uc.Group, uc.Groups)
	if len(groupNames) == 0 {
		return nil, fmt.Errorf("llmgateway: user %q must belong to at least one group", uc.Name)
	}
	members := make([]*group, len(groupNames))
	for i, name := range groupNames {
		var grp *group
		var ok bool
		grp, ok = a.groups[name]
		if !ok {
			return nil, fmt.Errorf("llmgateway: user %q references unknown group %q", uc.Name, name)
		}
		members[i] = grp
	}
	// A personal grant exists only when a list is non-empty. Security: models
	// without providers is rejected, because empty providers means every
	// provider, also ones that no group of the user covers.
	var personal *grant
	if len(uc.Providers) > 0 || len(uc.Models) > 0 {
		if len(uc.Providers) == 0 {
			return nil, fmt.Errorf("llmgateway: user %q: personal \"models\" requires personal \"providers\"", uc.Name)
		}
		personal = &grant{providers: uc.Providers, models: uc.Models}
	}
	effective := effectiveGroup(members, personal)

	if err := uc.Limits.validate(); err != nil {
		return nil, fmt.Errorf("llmgateway: user %q: %w", uc.Name, err)
	}
	keys, err := resolveUserKeys(uc)
	if err != nil {
		return nil, err
	}
	effLimits, limitSources := effectiveUserLimits(uc.Limits, members)
	owner := &user{
		limits:       effLimits,
		limitSources: limitSources,
		groupNames:   groupNames,
		name:         uc.Name,
		groupName:    groupNames[0],
		admin:        uc.Admin,
	}
	return &authEntry{user: owner, group: effective, digest: keys[0].digest, expires: keys[0].expires, more: keys[1:]}, nil
}

// replaceFileUsers rebuilds the file-sourced users. A file user replaces an
// inline user of the same name; other inline users stay. On error the store is
// unchanged. buildMu is held for the whole rebuild and mu only for the swap, so
// identify does not wait for secret files.
func (a *authStore) replaceFileUsers(us []*UserConfig) error {
	a.buildMu.Lock()
	defer a.buildMu.Unlock()

	// The inline entries are checked with the whole config; a users file is not.
	if err := validateAPIKeys(&UsersConfig{Inline: us}); err != nil {
		return err
	}
	// buildUserSet rejects duplicate names within the file only: a file user
	// overriding an inline user of the same name is intended (doc above).
	set, err := a.buildUserSet(us)
	if err != nil {
		return err
	}
	next := make(map[[32]byte]*authEntry, len(a.inline)+len(set.keyed))
	for digest, entry := range a.inline {
		if set.names[entry.user.name] {
			continue // a file user of the same name overrides this inline user
		}
		next[digest] = entry
	}
	keys, err := expandKeys(set.keyed)
	if err != nil {
		return err
	}
	for digest, entry := range keys {
		if _, exists := next[digest]; exists {
			return fmt.Errorf("llmgateway: duplicate API key for user %q", entry.user.name)
		}
		next[digest] = entry
	}
	overrides := make(map[string]*oidcOverride, len(a.oidcInline)+len(set.overrides))
	for identity, ov := range a.oidcInline {
		if _, replaced := set.overrides[identity]; replaced || set.names[ov.name] {
			continue
		}
		overrides[identity] = ov
	}
	for identity, ov := range set.overrides {
		overrides[identity] = ov
	}

	a.mu.Lock()
	a.byDigest = next
	a.oidcOverrides = overrides
	a.fileUserCount = len(us)
	a.mu.Unlock()
	return nil
}

// clientIP is RemoteAddr without the port, never a client header such as
// X-Forwarded-For.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// authThrottled reports the threshold state, for logging only.
func (a *authStore) authThrottled(ip string) bool {
	n := a.failures.get(ip)
	if a.shared != nil {
		if f := a.shared.count(ip); f > n {
			n = f
		}
	}
	return n >= authFailureLimit
}

// recordAuthFailure counts one failure; it never changes an auth result.
func (a *authStore) recordAuthFailure(ip string) {
	a.failures.increment(ip)
	if a.shared != nil {
		a.shared.record(ip)
	}
}

// share adds the fleet-wide failure count (nil without shared state) to authThrottled. Call it before the store serves requests.
func (a *authStore) share(loop *sharedStateLoop) {
	if loop == nil {
		return
	}
	a.shared = newSharedAuthFailures(loop)
}

// shouldLogAuthFailure gates the routine failure line, so that unauthenticated
// callers cannot drive unlimited stderr writes.
func (a *authStore) shouldLogAuthFailure() (log bool, suppressed int64) {
	return a.failureLog.shouldLog(a.nowFn())
}

// shouldLogThrottleEngaged gates the throttle line separately.
func (a *authStore) shouldLogThrottleEngaged() (log bool, suppressed int64) {
	return a.throttleLog.shouldLog(a.nowFn())
}

// identify resolves the key in "Authorization: Bearer" or "x-api-key" (Bearer
// wins). The result never depends on the failure throttle.
//
// Security: verify the key before any throttle state. Behind a Service with
// SNAT, all external callers can share one RemoteAddr, so a throttle would let
// anyone lock out valid users. No constant-time compare is needed: the lookup
// is by SHA-256 digest of the key.
func (a *authStore) identify(r *http.Request) (*user, *group, bool) {
	u, g, st := a.authenticate(r)
	return u, g, st == authOK
}

// authenticate resolves r to a principal: a configured key first, then an
// OIDC bearer token, then the anonymous fallbacks. A valid OIDC token with
// no mapped group is authForbidden and never falls back to anonymous.
func (a *authStore) authenticate(r *http.Request) (*user, *group, authStatus) {
	u, g, st, _ := a.authenticateDetail(r)
	return u, g, st
}

// authenticateDetail is authenticate plus the OIDC refusal reason, which
// is safe to log.
func (a *authStore) authenticateDetail(r *http.Request) (*user, *group, authStatus, string) {
	if !hasCredentialHeader(r.Header) {
		if a.anonymous != nil {
			return a.anonymous.user, a.anonymous.group, authOK, ""
		}
		a.recordAuthFailure(clientIP(r))
		return nil, nil, authUnauthorized, ""
	}
	entry, ok, expired := a.lookupKey(r)
	if ok {
		return entry.user, entry.group, authOK, ""
	}
	// An expired key is not an unknown one: no OIDC or anonymous fallback.
	if expired {
		a.recordAuthFailure(clientIP(r))
		return nil, nil, authUnauthorized, ""
	}
	var reason string
	if token, ok := bearerToken(r.Header); ok && a.oidcAuth != nil {
		a.mu.RLock()
		overrides := a.oidcOverrides
		a.mu.RUnlock()
		var (
			entry *authEntry
			st    authStatus
		)
		entry, st, reason = a.oidcAuth.authenticate(r.Context(), token, overrides)
		switch st {
		case authOK:
			if a.oidcRegistry != nil {
				a.oidcRegistry.touch(entry.user.name, entry.user.oidcIdentity, entry.user.groupNames)
			}
			return entry.user, entry.group, authOK, ""
		case authForbidden:
			return nil, nil, authForbidden, reason
		}
	}
	if a.anonymous != nil && a.anonymousAnyKey {
		return a.anonymous.user, a.anonymous.group, authOK, ""
	}
	a.recordAuthFailure(clientIP(r))
	return nil, nil, authUnauthorized, reason
}

// identifyKeyed is identify without the anonymous fallback: the request
// must present a configured user's key. The admin API uses it.
func (a *authStore) identifyKeyed(r *http.Request) (*user, *group, bool) {
	if entry, ok, _ := a.lookupKey(r); ok {
		return entry.user, entry.group, true
	}
	a.recordAuthFailure(clientIP(r))
	return nil, nil, false
}

// lookupKey resolves r's presented key to a configured user. A miss records
// no auth failure; the caller decides whether it is one. expired is true when
// the key is configured but no longer valid.
func (a *authStore) lookupKey(r *http.Request) (found *authEntry, ok, expired bool) {
	key, ok := presentedKey(r)
	if !ok {
		return nil, false, false
	}
	digest := sha256.Sum256([]byte(key))
	a.mu.RLock()
	entry, known := a.byDigest[digest]
	a.mu.RUnlock()
	if !known {
		return nil, false, false
	}
	if entry.expiredAt(a.nowFn()) {
		a.noteExpiredKey(entry.user.name)
		return nil, false, true
	}
	return entry, true, false
}

// hasCredentialHeader reports whether h carries an Authorization or
// x-api-key header at all. Any such header, even a malformed or empty one,
// opts the request out of anonymous access, so a bad credential still
// gets a 401 instead of silently running as "anonymous".
func hasCredentialHeader(h http.Header) bool {
	return len(h.Values("Authorization")) > 0 || len(h.Values("x-api-key")) > 0
}

// anonymousUserName is the reserved name of the anonymous principal.
const anonymousUserName = "anonymous"

// anonymousEntry builds the anonymous principal: a member of groupName
// with that group's memberLimits as its per-user limits. It has no
// digest, so no presented key can ever resolve to it.
func (a *authStore) anonymousEntry(groupName string) (*authEntry, error) {
	grp, ok := a.groups[groupName]
	if !ok {
		return nil, fmt.Errorf("llmgateway: users.anonymousGroup references unknown group %q", groupName)
	}
	members := []*group{grp}
	limits, sources := effectiveUserLimits(nil, members)
	return &authEntry{
		user: &user{
			limits:       limits,
			limitSources: sources,
			groupNames:   []string{groupName},
			name:         anonymousUserName,
			groupName:    groupName,
		},
		group: effectiveGroup(members, nil),
	}, nil
}

// bearerToken returns the Authorization Bearer credential only: an OIDC
// token never arrives in x-api-key.
func bearerToken(h http.Header) (string, bool) {
	scheme, rest, found := strings.Cut(h.Get("Authorization"), " ")
	if !found || !strings.EqualFold(scheme, "bearer") {
		return "", false
	}
	token := strings.TrimSpace(rest)
	return token, token != ""
}

// presentedKey extracts the API key from r's Authorization Bearer header or
// its x-api-key header. Bearer takes priority when both are set.
func presentedKey(r *http.Request) (string, bool) {
	return presentedKeyFromHeader(r.Header)
}

// presentedKeyFromHeader is presentedKey over a bare header set.
func presentedKeyFromHeader(h http.Header) (string, bool) {
	if authz := h.Get("Authorization"); authz != "" {
		if scheme, rest, found := strings.Cut(authz, " "); found && strings.EqualFold(scheme, "bearer") {
			if key := strings.TrimSpace(rest); key != "" {
				return key, true
			}
		}
	}
	if key := strings.TrimSpace(h.Get("x-api-key")); key != "" {
		return key, true
	}
	return "", false
}

// userSummary and groupSummary are the admin listing: names, membership and
// limits, never keys or digests.
type userSummary struct {
	limits            *LimitsConfig
	limitSources      map[string]string
	name              string
	groupName         string
	source            string
	groups            []string
	personalProviders []string
	personalModels    []string
	admin             bool
}

// groupSummary is one group with its member count and configured lists (empty
// means all, not expanded). snapshot clones the lists, so that a caller cannot
// reorder the lists that authorization reads.
type groupSummary struct {
	limits           *LimitsConfig
	memberLimits     *LimitsConfig
	name             string
	providers        []string
	models           []string
	mcpServers       []string
	agents           []string
	passthroughPaths []string
	memberCount      int
}

// snapshot returns sorted copies. a.mu covers the byDigest walk only; a.groups
// never changes after construction.
func (a *authStore) snapshot() ([]userSummary, []groupSummary) {
	a.mu.RLock()
	users := make([]userSummary, 0, len(a.byDigest))
	memberCounts := make(map[string]int, len(a.groups))
	seen := make(map[*user]bool, len(a.byDigest))
	for digest, entry := range a.byDigest {
		if seen[entry.user] {
			continue
		}
		seen[entry.user] = true
		source := "file"
		if a.inline[digest] == entry {
			source = "inline"
		}
		var personalProviders, personalModels []string
		if entry.group.personalGrant != nil {
			personalProviders = cloneStringSlice(entry.group.personalGrant.providers)
			personalModels = cloneStringSlice(entry.group.personalGrant.models)
		}
		users = append(users, userSummary{
			limits:            entry.user.limits,
			limitSources:      entry.user.limitSources,
			name:              entry.user.name,
			groupName:         entry.user.groupName,
			groups:            cloneStringSlice(entry.user.groupNames),
			personalProviders: personalProviders,
			personalModels:    personalModels,
			source:            source,
			admin:             entry.user.admin,
		})
		// A multi-group user counts in each group.
		for _, name := range entry.user.groupNames {
			memberCounts[name]++
		}
	}
	if anon := a.anonymous; anon != nil {
		users = append(users, userSummary{
			limits:       anon.user.limits,
			limitSources: anon.user.limitSources,
			name:         anon.user.name,
			groupName:    anon.user.groupName,
			groups:       cloneStringSlice(anon.user.groupNames),
			source:       "anonymous",
		})
		for _, name := range anon.user.groupNames {
			memberCounts[name]++
		}
	}
	a.mu.RUnlock()
	// oidcSummaries takes a.mu itself, so it runs after the unlock.
	listed := make(map[string]bool, len(users))
	for _, u := range users {
		listed[u.name] = true
	}
	for _, s := range a.oidcSummaries(listed) {
		users = append(users, s)
		for _, name := range s.groups {
			memberCounts[name]++
		}
	}
	sort.Slice(users, func(i, j int) bool { return users[i].name < users[j].name })

	groups := make([]groupSummary, 0, len(a.groups))
	for name, grp := range a.groups {
		groups = append(groups, groupSummary{
			limits:           grp.limits,
			memberLimits:     grp.memberLimits,
			name:             name,
			providers:        cloneStringSlice(grp.providers),
			models:           cloneStringSlice(grp.models),
			mcpServers:       cloneStringSlice(grp.mcpServers),
			agents:           cloneStringSlice(grp.agents),
			passthroughPaths: cloneStringSlice(grp.passthroughPaths),
			memberCount:      memberCounts[name],
		})
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].name < groups[j].name })

	return users, groups
}
