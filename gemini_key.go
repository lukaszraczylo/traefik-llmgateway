package traefikllmgateway

import (
	"net/http"
	"net/url"
	"strings"
)

const (
	geminiKeyHeader = "X-Goog-Api-Key"
	geminiKeyParam  = "key"
)

// takeGeminiKey removes a gateway key that a Gemini client sent in
// x-goog-api-key or ?key=, and presents it as x-api-key when no other
// credential header is set. Both places carry a client credential on a Gemini
// passthrough path. On any other path only a configured key is touched, and
// ?key= is not accepted.
func (g *Gateway) takeGeminiKey(r *http.Request) *http.Request {
	if !g.cfg.geminiKeyHeaders() {
		return r
	}
	gemini := g.isGeminiPassthrough(r)
	candidate, stripHeader := "", false
	for _, v := range r.Header.Values(geminiKeyHeader) {
		v = strings.TrimSpace(v)
		if !gemini && (v == "" || !g.auth.knownKey(v)) {
			continue
		}
		stripHeader = true
		if candidate == "" {
			candidate = v
		}
	}
	query, queryKey, stripQuery := g.cutKeyParams(r.URL.RawQuery, gemini)
	if !stripHeader && !stripQuery {
		return r
	}
	out := r.Clone(r.Context())
	if stripHeader {
		out.Header.Del(geminiKeyHeader)
	}
	if stripQuery {
		out.URL.RawQuery = query
		out.RequestURI = out.URL.RequestURI()
	}
	if candidate == "" && gemini {
		candidate = queryKey
	}
	if candidate != "" && !hasCredentialHeader(out.Header) {
		out.Header.Set("x-api-key", candidate)
	}
	return out
}

func (g *Gateway) isGeminiPassthrough(r *http.Request) bool {
	name, _, ok := passthroughRoute(r.URL.EscapedPath())
	if !ok {
		return false
	}
	adapter, known := g.adapters[name]
	return known && adapter.typeName() == providerTypeGemini && providerPassthroughEnabled(g.cfg, name)
}

// cutKeyParams removes the key parameters from raw and keeps the others as
// sent: all of them when all is true, else those that hold a configured key.
// first is the first value removed.
func (g *Gateway) cutKeyParams(raw string, all bool) (rest, first string, cut bool) {
	if raw == "" {
		return raw, "", false
	}
	var kept []string
	for _, piece := range strings.Split(raw, "&") {
		drop := false
		// A server can also read ";" as a separator.
		for _, part := range strings.Split(piece, ";") {
			name, value, _ := strings.Cut(part, "=")
			if unescapeQuery(name) != geminiKeyParam {
				continue
			}
			value = strings.TrimSpace(unescapeQuery(value))
			if all || (value != "" && g.auth.knownKey(value)) {
				drop = true
				if first == "" {
					first = value
				}
			}
		}
		if drop {
			cut = true
		} else {
			kept = append(kept, piece)
		}
	}
	return strings.Join(kept, "&"), first, cut
}

func unescapeQuery(s string) string {
	if u, err := url.QueryUnescape(s); err == nil {
		return u
	}
	return s
}
