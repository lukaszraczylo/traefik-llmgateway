package traefikllmgateway

import (
	"encoding/json"
	"net/http"
	"strings"
)

// adminConfigPath is the route of GET /admin/api/config.
const adminConfigPath = "/admin/api/config"

// redactedSecretPlaceholder replaces a literal secret. An "env:" or "file:"
// reference is kept.
const redactedSecretPlaceholder = "[redacted]"

// adminConfigResponse is the body of GET /admin/api/config: the live Config
// redacted by redactConfig, so that no secret leaves the process, plus the
// warnings and features that other admin endpoints send.
type adminConfigResponse struct {
	Config   map[string]any    `json:"config"`
	Version  string            `json:"version"`
	Warnings []string          `json:"warnings"`
	Features adminFeaturesView `json:"features"`
}

// redactedConfigKeys names JSON keys whose string value is a secret. The match
// is by key name alone, so a new field with one of these tags is redacted
// automatically.
var redactedConfigKeys = map[string]bool{
	"apiKey":   true,
	"password": true,
}

// hiddenConfigKeys names JSON keys whose non-empty value is always replaced:
// RedisConfig.Address can embed credentials in a redis:// URL. UsersConfig.File
// stays visible, because a path shows where user keys live without holding one.
var hiddenConfigKeys = map[string]bool{
	"address": true,
}

// secretMapConfigKeys names JSON keys whose object values are all secrets
// (TargetConfig.Headers). An array under the same key holds header names.
var secretMapConfigKeys = map[string]bool{
	"headers": true,
}

// apiKeyListConfigKey names UserConfig.APIKeys, whose "key" entries are
// secrets while other "key" fields are not.
const apiKeyListConfigKey = "apiKeys"

// baseURLLikeConfigKeys names JSON keys whose value is a URL. A URL can embed a
// secret in its userinfo or query, so redactConfig passes it through
// sanitizeBaseURL.
var baseURLLikeConfigKeys = map[string]bool{
	"baseUrl": true,
	"url":     true,
	"issuer":  true,
}

// redactConfig returns a redacted map view of cfg for GET /admin/api/config. It
// walks the marshaled JSON, so a new Config field is redacted by key name
// alone. The JSON round trip is not expected to fail, but its error is
// returned.
func redactConfig(cfg *Config) (map[string]any, error) {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	redactValue(m)
	return m, nil
}

// redactValue redacts v in place at every depth.
func redactValue(v any) {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			var m map[string]any
			var ok bool
			m, ok = val.(map[string]any)
			if ok && secretMapConfigKeys[k] {
				redactAllStrings(m)
				continue
			}
			var list []any
			list, ok = val.([]any)
			if ok && k == apiKeyListConfigKey {
				redactAPIKeyList(list)
				continue
			}
			var s string
			var isString bool
			s, isString = val.(string)
			switch {
			case redactedConfigKeys[k] && isString:
				t[k] = redactSecretString(s)
			case hiddenConfigKeys[k] && isString:
				if s != "" {
					t[k] = redactedSecretPlaceholder
				}
			case baseURLLikeConfigKeys[k] && isString:
				t[k] = sanitizeBaseURL(s)
			default:
				redactValue(val)
			}
		}
	case []any:
		for _, item := range t {
			redactValue(item)
		}
	}
}

// redactAllStrings redacts every string at any depth, so an object that only
// shares its name with a secret map (a server called "headers") leaks nothing.
func redactAllStrings(m map[string]any) {
	for k, val := range m {
		var s string
		var ok bool
		s, ok = val.(string)
		if ok {
			m[k] = redactSecretString(s)
			continue
		}
		var child map[string]any
		child, ok = val.(map[string]any)
		if ok {
			redactAllStrings(child)
		}
	}
}

func redactAPIKeyList(list []any) {
	for _, item := range list {
		var entry map[string]any
		var ok bool
		entry, ok = item.(map[string]any)
		if !ok {
			continue
		}
		var s string
		s, ok = entry["key"].(string)
		if ok {
			entry["key"] = redactSecretString(s)
		}
	}
}

// redactSecretString keeps "" and "env:" or "file:" references and replaces any
// other value with redactedSecretPlaceholder. The prefix check must match
// resolveSecret, so that a kept value is never a literal secret.
func redactSecretString(s string) string {
	switch {
	case s == "":
		return s
	case strings.HasPrefix(s, "env:"), strings.HasPrefix(s, "file:"):
		return s
	default:
		return redactedSecretPlaceholder
	}
}

// buildAdminConfig assembles the response. A redaction failure gives an empty
// config map and a warning, not a 500.
func (g *Gateway) buildAdminConfig() adminConfigResponse {
	warnings, _ := g.configWarningsSnapshot()
	redacted, err := redactConfig(g.cfg)
	if err != nil {
		redacted = map[string]any{}
		warnings = append(warnings, "config redaction failed: "+err.Error())
	}
	return adminConfigResponse{
		Config:   redacted,
		Warnings: warnings,
		Features: g.buildAdminFeatures(),
		Version:  pluginVersion,
	}
}

// serveAdminConfig writes buildAdminConfig's result as JSON.
func (g *Gateway) serveAdminConfig(w http.ResponseWriter) {
	setAdminJSONHeaders(w)
	_ = json.NewEncoder(w).Encode(g.buildAdminConfig())
}
