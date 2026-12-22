package traefikllmgateway

import (
	"crypto/sha256"
	"fmt"
	"time"
)

// resolveUserEntries returns one authEntry per key of uc, apiKey first, each
// with its digest and expiry only. Errors never contain a key.
func resolveUserEntries(uc *UserConfig) ([]*authEntry, error) {
	var out []*authEntry
	if uc.APIKey != "" || len(uc.APIKeys) == 0 {
		entry, err := keyEntry(uc.Name, uc.APIKey, time.Time{})
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	for i, k := range uc.APIKeys {
		if k == nil {
			return nil, fmt.Errorf("llmgateway: user %q: apiKeys[%d].key is empty; set a key or remove the entry", uc.Name, i)
		}
		expires, err := k.expiry()
		if err != nil {
			return nil, fmt.Errorf("llmgateway: user %q: apiKeys[%d].%w", uc.Name, i, err)
		}
		entry, err := keyEntry(uc.Name, k.Key, expires)
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, nil
}

func keyEntry(userName, configured string, expires time.Time) (*authEntry, error) {
	key, err := resolveSecret(configured)
	if err != nil {
		return nil, fmt.Errorf("llmgateway: user %q: %w", userName, err)
	}
	if key == "" {
		return nil, fmt.Errorf("llmgateway: user %q has an empty API key", userName)
	}
	return &authEntry{digest: sha256.Sum256([]byte(key)), expires: expires}, nil
}

// expandKeys indexes every key of every user. A digest is unique across all
// of them, expired keys included.
func expandKeys(users map[[32]byte]*authEntry) (map[[32]byte]*authEntry, error) {
	out := make(map[[32]byte]*authEntry, len(users))
	for _, primary := range users {
		entries := append([]*authEntry{primary}, primary.more...)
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

// noteExpiredKey logs the refusal reason, rate-limited like other failures.
func (a *authStore) noteExpiredKey(userName string) {
	if a.log == nil {
		return
	}
	if log, suppressed := a.expiredLog.shouldLog(a.nowFn()); log {
		a.log.logf("auth refused: expired API key of user %q%s", userName, suppressedSuffix(suppressed))
	}
}
