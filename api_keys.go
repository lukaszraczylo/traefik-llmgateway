package traefikllmgateway

import (
	"crypto/sha256"
	"fmt"
	"time"
)

// userKey is one resolved key of a user.
type userKey struct {
	expires time.Time
	digest  [32]byte
}

// resolveUserKeys returns the keys of uc, apiKey first. Errors never contain a
// key.
func resolveUserKeys(uc *UserConfig) ([]userKey, error) {
	var out []userKey
	if uc.APIKey != "" || len(uc.APIKeys) == 0 {
		key, err := resolveUserKey(uc.Name, uc.APIKey, time.Time{})
		if err != nil {
			return nil, err
		}
		out = append(out, key)
	}
	for i, k := range uc.APIKeys {
		if k == nil {
			return nil, fmt.Errorf("llmgateway: user %q: apiKeys[%d].key is empty; set a key or remove the entry", uc.Name, i)
		}
		expires, err := k.expiry()
		if err != nil {
			return nil, fmt.Errorf("llmgateway: user %q: apiKeys[%d].%w", uc.Name, i, err)
		}
		key, err := resolveUserKey(uc.Name, k.Key, expires)
		if err != nil {
			return nil, err
		}
		out = append(out, key)
	}
	return out, nil
}

func resolveUserKey(userName, configured string, expires time.Time) (userKey, error) {
	key, err := resolveSecret(configured)
	if err != nil {
		return userKey{}, fmt.Errorf("llmgateway: user %q: %w", userName, err)
	}
	if key == "" {
		return userKey{}, fmt.Errorf("llmgateway: user %q has an empty API key", userName)
	}
	return userKey{digest: sha256.Sum256([]byte(key)), expires: expires}, nil
}

// expandKeys indexes every key of every user. A digest is unique across all
// of them, expired keys included.
func expandKeys(users map[[32]byte]*authEntry) (map[[32]byte]*authEntry, error) {
	out := make(map[[32]byte]*authEntry, len(users))
	for _, primary := range users {
		entries := []*authEntry{primary}
		for _, k := range primary.more {
			entries = append(entries, &authEntry{user: primary.user, group: primary.group, digest: k.digest, expires: k.expires})
		}
		for _, entry := range entries {
			if _, dup := out[entry.digest]; dup {
				return nil, fmt.Errorf("llmgateway: duplicate API key for user %q", entry.user.name)
			}
			out[entry.digest] = entry
		}
	}
	return out, nil
}

// expiredAt reports whether the key is refused at now: the expiry instant is
// already refused.
func (e *authEntry) expiredAt(now time.Time) bool {
	return !e.expires.IsZero() && !now.Before(e.expires)
}

// knownKey reports whether key is a configured one, live or expired.
func (a *authStore) knownKey(key string) bool {
	digest := sha256.Sum256([]byte(key))
	a.mu.RLock()
	defer a.mu.RUnlock()
	_, ok := a.byDigest[digest]
	return ok
}

// noteExpiredKey logs the refusal reason, rate-limited like other failures.
func (a *authStore) noteExpiredKey(userName string) {
	if a.log == nil {
		return
	}
	if log, suppressed := a.expiredLog.shouldLog(a.nowFn()); log {
		a.log.logf("auth refused: expired API key of user %q%s", userName, suppressedSuffix(suppressed))
	}
}

// usersFileReloadWarning names no file content: an error can quote an entry.
const usersFileReloadWarning = "users file: the latest reload failed, so its access changes are not applied and the previous users stay active; see the log"

// setReloadWarning adds or removes the admin warning. It bypasses the
// construction-only collection and the cap, because it describes live access.
func (g *Gateway) setReloadWarning(failed bool) {
	g.warnMu.Lock()
	defer g.warnMu.Unlock()
	kept := make([]string, 0, len(g.configWarnings)+1)
	for _, w := range g.configWarnings {
		if w != usersFileReloadWarning {
			kept = append(kept, w)
		}
	}
	if failed {
		kept = append(kept, usersFileReloadWarning)
	}
	g.configWarnings = kept
}
