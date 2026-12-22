package traefikllmgateway

import (
	"reflect"
	"strings"
	"testing"
)

// nonSecretConfigKeys lists every string-valued JSON key in Config reviewed as
// non-secret. A new key must be classified here or in the redaction sets.
var nonSecretConfigKeys = map[string]bool{
	"breakerProbeLease": true, "slowAfter": true,
	"agents": true, "anonymousGroup": true, "promptCache": true, "inject": true, "key": true, "thinking": true, "offBelowMaxTokens": true, "allowedCIDRs": true, "backoff": true, "cacheTTL": true, "maxDelay": true,
	"card": true, "discoveryInterval": true, "embeddingsDialect": true, "rerankDialect": true, "file": true, "group": true,
	"groups": true, "maxOpenDuration": true, "mcpServers": true,
	"kinds": true, "limitExemptKinds": true, "metadataPath": true, "modelAliases": true, "modelBaseUrls": true, "models": true, "name": true,
	"openDuration": true, "passthroughPaths": true, "path": true, "pathBaseUrls": true,
	"probeInterval": true, "providers": true, "requestTimeout": true,
	"ttl": true, "type": true, "askStripTags": true,
	"mathStrict":      true,
	"cachedInputPerM": true, "cacheWritePerM": true, "defaultTier": true, "toolsMinTier": true, "classifier": true, "shadowClassifier": true, "intentTiers": true, "keywords": true, "selection": true, "tier": true, "header": true, "mode": true, "firstByteTimeout": true, "provider": true, "timeout": true, "sharedState": true,
	"requestIdHeader": true, "maxTotalDuration": true, "bodyReadTimeout": true, "pingInterval": true, "expiresAt": true, "mcpTools": true,
	"identityClaim": true, "jwksRefresh": true, "oidcIdentity": true, "groupMap": true, "groupClaim": true, "audiences": true,
}

func collectStringKeys(t reflect.Type, seen map[reflect.Type]bool, out map[string]bool) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || seen[t] {
		return
	}
	seen[t] = true
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := strings.Split(f.Tag.Get("json"), ",")[0]
		if tag == "-" || !f.IsExported() {
			continue
		}
		if tag == "" {
			tag = f.Name
		}
		ft := f.Type
		for ft.Kind() == reflect.Pointer || ft.Kind() == reflect.Slice || ft.Kind() == reflect.Array || ft.Kind() == reflect.Map {
			ft = ft.Elem()
		}
		if ft.Kind() == reflect.String {
			out[tag] = true
		}
		collectStringKeys(ft, seen, out)
	}
}

func TestRedaction_EveryStringKeyClassified(t *testing.T) {
	keys := map[string]bool{}
	collectStringKeys(reflect.TypeOf(Config{}), map[reflect.Type]bool{}, keys)
	for k := range keys {
		if !redactedConfigKeys[k] && !hiddenConfigKeys[k] && !baseURLLikeConfigKeys[k] && !secretMapConfigKeys[k] && !nonSecretConfigKeys[k] {
			t.Errorf("Config string key %q is unclassified: add it to the redaction sets or nonSecretConfigKeys", k)
		}
	}
	for k := range nonSecretConfigKeys {
		if redactedConfigKeys[k] || hiddenConfigKeys[k] || baseURLLikeConfigKeys[k] || secretMapConfigKeys[k] {
			t.Errorf("key %q is both redacted and declared non-secret", k)
		}
	}
}
