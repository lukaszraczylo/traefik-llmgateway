package traefikllmgateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Target kinds handleTargetProxy and resolveTarget dispatch on, selecting
// which of Config.MCPServers/Config.Agents to consult and which of
// group.allowsMCP/group.allowsAgent authorizes the request.
const (
	targetKindMCP   = "mcp"
	targetKindAgent = "a2a"
)

// defaultAgentCardPath is the well-known A2A agent-card path used for a
// listed agent whose AgentConfig.Card is empty.
const defaultAgentCardPath = "/.well-known/agent-card.json"

// scopeKindAgent is the accounting and admin-API scope kind of an A2A agent,
// not targetKindAgent ("a2a"), which is the URL prefix. The kind is part of the
// counter key, so an MCP server, agent, user or group with the same name cannot
// share a counter.
const scopeKindAgent = "agent"

// targetScopeKind maps the routing kind to the scope kind: "a2a" becomes
// "agent".
func targetScopeKind(kind string) string {
	if kind == targetKindAgent {
		return scopeKindAgent
	}
	return kind
}

// mcpServerListing is one entry of GET /v1/mcp/servers: the configured
// name and the gateway-relative URL a client proxies requests to it
// through.
type mcpServerListing struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// agentListing is one entry of GET /v1/agents: the configured name, the
// gateway-relative proxy URL, and the gateway-relative agent-card URL.
type agentListing struct {
	Name string `json:"name"`
	URL  string `json:"url"`
	Card string `json:"card"`
}

// handleMCPServers implements GET /v1/mcp/servers: grp's visible MCP
// servers, filtered by group.allowsMCP and sorted by name for a
// deterministic response.
func (g *Gateway) handleMCPServers(w http.ResponseWriter, grp *group) {
	g.maybeSweepTargetHealth()
	names := make([]string, 0, len(g.cfg.MCPServers))
	for name := range g.cfg.MCPServers {
		if grp.allowsMCP(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	servers := make([]mcpServerListing, len(names))
	for i, name := range names {
		servers[i] = mcpServerListing{Name: name, URL: "/mcp/" + name}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"servers": servers}) // headers already committed; nothing useful to do on encode failure
}

// handleAgents implements GET /v1/agents: grp's visible A2A agents,
// filtered by group.allowsAgent and sorted by name for a deterministic
// response. Each entry's card URL is the agent's own gateway-relative
// proxy URL plus its configured card path, defaulting to
// defaultAgentCardPath when AgentConfig.Card is empty.
func (g *Gateway) handleAgents(w http.ResponseWriter, grp *group) {
	g.maybeSweepTargetHealth()
	names := make([]string, 0, len(g.cfg.Agents))
	for name := range g.cfg.Agents {
		if grp.allowsAgent(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	agents := make([]agentListing, len(names))
	for i, name := range names {
		cardPath := g.cfg.Agents[name].Card
		if cardPath == "" {
			cardPath = defaultAgentCardPath
		}
		agents[i] = agentListing{Name: name, URL: "/a2a/" + name, Card: "/a2a/" + name + cardPath}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"agents": agents}) // headers already committed; nothing useful to do on encode failure
}

// targetRoute splits "/{prefix}/{name}/{rest...}" on the escaped path,
// traversal-safe. ok is false for another prefix or a missing name.
func targetRoute(path, prefix string) (name, rest string, ok bool) {
	first, remainder, matched := passthroughRoute(path)
	if !matched || first != prefix {
		return "", "", false
	}
	return passthroughRoute("/" + remainder)
}

// resolveTarget looks up name in the Gateway's MCP-server or agent
// registry, selected by kind (targetKindMCP or targetKindAgent). known is
// false when no such name is configured at all; allowed reports whether
// grp's glob patterns permit it, meaningful only when known is true.
func (g *Gateway) resolveTarget(kind, name string, grp *group) (targetURL string, allowed, known bool) {
	switch kind {
	case targetKindMCP:
		tc, ok := g.cfg.MCPServers[name]
		if !ok {
			return "", false, false
		}
		return tc.URL, grp.allowsMCP(name), true
	case targetKindAgent:
		ac, ok := g.cfg.Agents[name]
		if !ok {
			return "", false, false
		}
		return ac.URL, grp.allowsAgent(name), true
	default:
		return "", false, false
	}
}

// handleTargetProxy reverse-proxies "/mcp/{name}/..." and "/a2a/{name}/..." to
// the configured target URL through proxyUpstream. Only an MCP server with
// configured headers gets a credential; other targets trust the gateway's
// network position, though the URL itself can carry one.
//
// Order: unknown name 404, group 403, capability and path checks (501, 400),
// then rate limits, so a rejected request costs no quota. An admitted request
// is counted on the caller's scopes and the target's own scope, which has no
// limit. No token or cost usage is read from the reply.
func (g *Gateway) handleTargetProxy(w http.ResponseWriter, r *http.Request, u *user, grp *group, kind, name, rest string) {
	targetURL, allowed, known := g.resolveTarget(kind, name, grp)
	if !known {
		writeOAIError(w, http.StatusNotFound, "invalid_request_error", "unknown "+kind+" target")
		return
	}
	if !allowed {
		writeOAIError(w, http.StatusForbidden, "invalid_request_error", kind+" access denied")
		return
	}

	if !proxyMethodAllowed(w, r) {
		return
	}
	if r.Header.Get("Upgrade") != "" {
		writeOAIError(w, http.StatusNotImplemented, "invalid_request_error", "websocket/upgrade passthrough not supported")
		return
	}
	if hasTraversalSegment(rest) {
		writeOAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid path")
		return
	}

	// Before admission: a refused session id costs no quota.
	var session *mcpSessionBinding
	if kind == targetKindMCP && len(g.mcpSessionKey) > 0 {
		session = &mcpSessionBinding{key: g.mcpSessionKey, server: name, user: u.name}
		opened, ok := session.openRequest(r)
		if !ok {
			// 404 makes a Streamable HTTP client start a new session.
			writeOAIError(w, http.StatusNotFound, "invalid_request_error", "session not found")
			return
		}
		r = opened
	}

	var headers map[string]string
	var allow func(string) bool
	if kind == targetKindMCP {
		var headerErr error
		if headers, headerErr = g.mcpHeaders(name); headerErr != nil {
			g.errorf("mcp target (name %s): %v", name, headerErr)
			writeOAIError(w, http.StatusBadGateway, "server_error", "invalid target configuration")
			return
		}
		if g.mcpToolsRestricted(grp, name) {
			filtered, ok := g.restrictedMCPRequest(w, r, grp, u.name, name, targetURL, rest)
			if !ok {
				return
			}
			r = filtered
			allow = func(tool string) bool { return g.mcpToolAllowed(grp, name, tool) }
		}
	}

	scopes := withTotalScope(buildLimitScopes(u, grp))
	violation, gone := g.admitCounted(r.Context(), w, scopes, 0, false)
	if gone {
		return
	}
	if violation != nil {
		g.recordLimitEvent(scopes, kind, violation)
		writeLimitViolation(w, violation)
		return
	}
	// Last-seen is recorded for admitted requests only.
	g.limiter.recordLastSeen(scopes, g.limiter.now())
	// Target x caller (always-on-with-admin, DECISIONS): u.name identifies
	// the caller whose own credential authorized this proxy — see
	// countTargetRequestBy's own doc comment (limits.go) for the id shape
	// and admin-stats gating.
	g.limiter.countTargetRequestBy(u.name, targetScopeKind(kind), name)

	upstreamURL, err := buildUpstreamTargetURL(targetURL, rest, r.URL.RawQuery)
	if err != nil {
		// Defensive: validateTargetURLs already validated it.
		writeOAIError(w, http.StatusInternalServerError, "invalid_request_error", "invalid target configuration")
		return
	}

	// Passive target health, timed around the whole call.
	start := time.Now()
	var inject func(*http.Request)
	if len(headers) > 0 {
		inject = func(req *http.Request) { applyMCPHeaders(req, headers) }
	}
	// The reply is wrapped only for a configured key, so that the bytes stay
	// untouched otherwise.
	out := w
	var tagged *mcpSessionWriter
	if session != nil {
		tagged = &mcpSessionWriter{w: w, binding: session, isGet: r.Method == http.MethodGet}
		out = tagged
	}
	var reply *mcpReply
	if allow != nil || len(headers) > 0 {
		reply = &mcpReply{w: out, allow: allow, secrets: mcpSecrets(headers), id: mcpRequestID(r)}
		out = reply
	}
	result, ok := g.proxyUpstream(out, withConfiguredURL(r, targetURL), upstreamURL, g.targetClient, inject, nil, false, kind+" target (name "+name+")", g.targetTimeout, kind == targetKindMCP)
	if reply != nil {
		reply.finish()
	}
	if tagged != nil {
		tagged.finish()
	}
	g.recordTargetProxyHealth(kind, name, targetURL, result, ok, time.Since(start))
	g.recordProxyEvent(scopes, name, kind, result)
}

// buildUpstreamTargetURL joins targetURL and rest with JoinPath and merges both
// queries. A configured query or userinfo can carry a credential, so it must
// survive, and concatenation would corrupt it.
func buildUpstreamTargetURL(targetURL, rest, requestRawQuery string) (string, error) {
	base, err := url.Parse(targetURL)
	if err != nil {
		return "", errTargetURLUnparseable
	}
	joined := base
	if rest != "" {
		joined = base.JoinPath(rest) // #nosec G125 -- handleTargetProxy refuses a traversal segment first (hasTraversalSegment)
	}
	joined.RawQuery = mergeQueryStrings(joined.RawQuery, requestRawQuery)
	return joined.String(), nil
}

// mergeQueryStrings joins the configured query and the request's, dropping
// neither. An unparsable request query is dropped; the configured one, possibly
// a credential, never is.
func mergeQueryStrings(targetQuery, requestQuery string) string {
	if targetQuery == "" {
		return requestQuery
	}
	if requestQuery == "" {
		return targetQuery
	}
	merged, err := url.ParseQuery(targetQuery)
	if err != nil {
		// url.Parse accepts a query that ParseQuery rejects (a bare
		// semicolon); the configured credential still has to go upstream.
		return targetQuery + "&" + requestQuery
	}
	reqValues, err := url.ParseQuery(requestQuery)
	if err != nil {
		return targetQuery
	}
	for k, vs := range reqValues {
		for _, v := range vs {
			merged.Add(k, v)
		}
	}
	return merged.Encode()
}

// validateTargetURLs rejects at construction a nil entry, a bad name (same
// rules as providers) or a non-HTTP(S) URL.
func validateTargetURLs(cfg *Config) error {
	for name, tc := range cfg.MCPServers {
		if tc == nil {
			return fmt.Errorf("llmgateway: mcpServers %q: config must not be nil", name)
		}
		if err := validateConfigName("mcpServers", name); err != nil {
			return err
		}
		if err := validateTargetURL(tc.URL); err != nil {
			return fmt.Errorf("llmgateway: mcpServers %q: %w", name, err)
		}
	}
	for name, ac := range cfg.Agents {
		if ac == nil {
			return fmt.Errorf("llmgateway: agents %q: config must not be nil", name)
		}
		if err := validateConfigName("agents", name); err != nil {
			return err
		}
		if err := validateTargetURL(ac.URL); err != nil {
			return fmt.Errorf("llmgateway: agents %q: %w", name, err)
		}
		// A Card without a leading "/" would be glued onto the agent name.
		if ac.Card != "" && !strings.HasPrefix(ac.Card, "/") {
			return fmt.Errorf("llmgateway: agents %q: card %q must start with \"/\"", name, ac.Card)
		}
	}
	return nil
}

// validateTargetURL reports an error unless raw parses as a URL with an
// http or https scheme. The errors are fixed text: raw, its scheme and the
// parse error all echo a configured credential.
func validateTargetURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errTargetURLUnparseable
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errTargetURLScheme
	}
	return nil
}

var (
	errTargetURLUnparseable = errors.New(errInvalidURLText)
	errTargetURLScheme      = errors.New("url must use the http or https scheme")
)

// queryAddedByGateway reports whether upstreamURL's query holds a pair that
// the client's own query lacks, which means the gateway added it from config.
func queryAddedByGateway(upstreamURL, clientRawQuery string) bool {
	i := strings.Index(upstreamURL, "?")
	if i < 0 || i == len(upstreamURL)-1 {
		return false
	}
	have := make(map[string]bool)
	for _, p := range strings.Split(clientRawQuery, "&") {
		have[p] = true
	}
	for _, p := range strings.Split(upstreamURL[i+1:], "&") {
		if p != "" && !have[p] {
			return true
		}
	}
	return false
}

// configuredURLKey must differ in size from every other context key: Yaegi
// matches zero-size struct keys across types (see latencyRecorderCtxKey).
type configuredURLKey struct{ _ [3]byte }

// withConfiguredURL records the operator-configured URL behind a proxied
// request, so error scrubbing never derives secrets from client text.
func withConfiguredURL(r *http.Request, raw string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), configuredURLKey{}, raw))
}

// configuredURLOf returns the URL withConfiguredURL recorded, or "" (no
// components to scrub) when a caller recorded none.
func configuredURLOf(r *http.Request) string {
	v, _ := r.Context().Value(configuredURLKey{}).(string)
	return v
}
