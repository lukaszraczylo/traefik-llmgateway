package traefikllmgateway

import "net/http"

// refuseAnonymousOrigin answers 403 when a browser page drives an MCP or A2A
// route with no user key. Any Origin is refused: a DNS rebinding page sends an
// Origin that equals the Host.
func (g *Gateway) refuseAnonymousOrigin(w http.ResponseWriter, r *http.Request, u *user) bool {
	anon := g.auth.anonymous
	if anon == nil || u != anon.user || len(r.Header.Values("Origin")) == 0 {
		return false
	}
	writeOAIError(w, http.StatusForbidden, "invalid_request_error", "a browser origin needs an API key on this route")
	return true
}
