package traefikllmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
)

// mcpHeadersKey must differ in size from every other context key: Yaegi
// matches zero-size struct keys across types (see latencyRecorderCtxKey).
type mcpHeadersKey struct{ _ [5]byte }

// mcpPublicHeaders name headers whose values are protocol text, which a
// reply legitimately contains.
var mcpPublicHeaders = map[string]bool{
	"Accept":               true,
	"Content-Type":         true,
	"Mcp-Protocol-Version": true,
	"User-Agent":           true,
}

var mcpAuthSchemes = map[string]bool{"apikey": true, "basic": true, "bearer": true, "token": true}

// mcpHeaders returns the configured headers of MCP server name.
func (g *Gateway) mcpHeaders(name string) (map[string]string, error) {
	return g.cfg.MCPServers[name].resolvedHeaders()
}

func withMCPHeaders(ctx context.Context, headers map[string]string) context.Context {
	if len(headers) == 0 {
		return ctx
	}
	return context.WithValue(ctx, mcpHeadersKey{}, headers)
}

func mcpHeadersOf(ctx context.Context) map[string]string {
	h, _ := ctx.Value(mcpHeadersKey{}).(map[string]string)
	return h
}

// applyMCPHeaders sets the configured headers over whatever req carries.
func applyMCPHeaders(req *http.Request, headers map[string]string) {
	for name, value := range headers {
		switch name {
		case "Host":
			req.Host = value
		case "Accept-Encoding":
			// A compressed reply cannot be scrubbed or filtered.
		default:
			req.Header.Set(name, value)
		}
	}
}

// mcpDo sends req to an MCP server with the headers its context carries.
// targetClient follows no redirect, so they reach that server only.
func (g *Gateway) mcpDo(req *http.Request) (*http.Response, error) {
	applyMCPHeaders(req, mcpHeadersOf(req.Context()))
	return g.targetClient.Do(req)
}

// mcpSecrets lists every text form of the header values that must not leave
// the gateway, longest first.
func mcpSecrets(headers map[string]string) []string {
	var out []string
	for name, value := range headers {
		if mcpPublicHeaders[name] {
			continue
		}
		parts := []string{value}
		for _, field := range strings.Fields(value) {
			if !mcpAuthSchemes[strings.ToLower(field)] {
				parts = append(parts, field)
			}
		}
		for _, part := range parts {
			if len(part) < secretMinBytes || commonURLWords[part] {
				continue
			}
			out = append(out, textRenderings(part)...)
			if quoted, err := json.Marshal(part); err == nil {
				out = append(out, string(quoted[1:len(quoted)-1]))
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return len(out[i]) > len(out[j]) })
	return out
}

func redactSecrets(s string, secrets []string) string {
	for _, secret := range secrets {
		s = strings.ReplaceAll(s, secret, secretRedaction)
	}
	return s
}

// redactJSON redacts secrets from the decoded strings of raw, so that an
// escaped copy is found too. raw stays untouched when it holds no secret.
func redactJSON(raw []byte, secrets []string) []byte {
	if len(secrets) == 0 || len(raw) == 0 {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return []byte(redactSecrets(string(raw), secrets))
	}
	clean, changed := redactStrings(value, secrets)
	if !changed {
		return raw
	}
	out, err := json.Marshal(clean)
	if err != nil {
		return []byte(`null`)
	}
	return out
}

func redactStrings(value any, secrets []string) (any, bool) {
	switch v := value.(type) {
	case string:
		clean := redactSecrets(v, secrets)
		return clean, clean != v
	case []any:
		changed := false
		for i := range v {
			item, did := redactStrings(v[i], secrets)
			v[i] = item
			changed = changed || did
		}
		return v, changed
	case map[string]any:
		changed := false
		out := make(map[string]any, len(v))
		for key, item := range v {
			cleanKey := redactSecrets(key, secrets)
			cleanItem, did := redactStrings(item, secrets)
			out[cleanKey] = cleanItem
			changed = changed || did || cleanKey != key
		}
		return out, changed
	}
	return value, false
}

// redactResponse removes the header values that an MCP server echoes back.
func redactResponse(resp *jsonrpcResponse, headers map[string]string) {
	secrets := mcpSecrets(headers)
	if len(secrets) == 0 {
		return
	}
	resp.Result = redactJSON(resp.Result, secrets)
	resp.ID = redactJSON(resp.ID, secrets)
	if resp.Error != nil {
		resp.Error.Message = redactSecrets(resp.Error.Message, secrets)
	}
}
