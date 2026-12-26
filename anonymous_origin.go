package traefikllmgateway

import "net/http"

// refuseAnonymousOrigin answers 403 when a browser page drives the gateway
// with no user key. Any Origin is refused: a DNS rebinding page sends an
// Origin that equals the Host.
func (g *Gateway) refuseAnonymousOrigin(w http.ResponseWriter, r *http.Request, u *user, write func(http.ResponseWriter, int, string, string)) bool {
	anon := g.auth.anonymous
	if anon == nil || u != anon.user || len(r.Header.Values("Origin")) == 0 || isPassthroughPreflight(r) {
		return false
	}
	write(w, http.StatusForbidden, "invalid_request_error", "a browser origin needs an API key on this route")
	return true
}

// isPassthroughPreflight spares the preflight of a keyed browser app, which
// carries no key. A page cannot forge Access-Control-Request-Method. MCP and
// A2A routes refuse it too.
func isPassthroughPreflight(r *http.Request) bool {
	if r.Method != http.MethodOptions || r.Header.Get("Access-Control-Request-Method") == "" {
		return false
	}
	path := r.URL.EscapedPath()
	_, _, mcp := targetRoute(path, targetKindMCP)
	_, _, a2a := targetRoute(path, targetKindAgent)
	return !mcp && !a2a && r.URL.Path != federatedMCPPath
}
