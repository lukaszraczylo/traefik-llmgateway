package traefikllmgateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// cacheKeyPrefix prefixes every response-cache key.
const cacheKeyPrefix = "llmgw:cache:"

// Defaults of an enabled cache block.
const (
	defaultCacheTTL          = "5m"
	defaultCacheMaxBodyBytes = 1 << 20 // 1MiB
)

// maxCacheMaxBodyBytes is the highest accepted MaxBodyBytes.
const maxCacheMaxBodyBytes = 8 << 20 // 8MiB

// validateCacheConfig returns ttl and maxBodyBytes. It runs only for an enabled
// block.
func validateCacheConfig(cc CacheConfig) (time.Duration, int, error) {
	ttlStr := cc.TTL
	if ttlStr == "" {
		ttlStr = defaultCacheTTL
	}
	ttl, err := time.ParseDuration(ttlStr)
	if err != nil {
		return 0, 0, fmt.Errorf("llmgateway: cache.ttl: %w", err)
	}
	// A zero or negative ttl is accepted, with a warning in buildResponseCache,
	// so that an upgrade does not break a working config. setEx floors it to
	// 1s.

	maxBody := cc.MaxBodyBytes
	if maxBody == 0 {
		maxBody = defaultCacheMaxBodyBytes
	}
	if maxBody < 0 {
		return 0, 0, fmt.Errorf("llmgateway: cache.maxBodyBytes must be positive, got %d", maxBody)
	}
	if maxBody > maxCacheMaxBodyBytes {
		return 0, 0, fmt.Errorf("llmgateway: cache.maxBodyBytes must not exceed %d, got %d", maxCacheMaxBodyBytes, maxBody)
	}
	return ttl, maxBody, nil
}

// cacheStore is what responseCache needs from *respClient; tests stub it.
type cacheStore interface {
	setEx(key string, val []byte, ttl time.Duration) error
	getBytes(key string) ([]byte, bool, error)
}

// buildResponseCache returns the cache, or nil when caching is off. Invalid TTL
// or size is a construction error. Without Redis it is nil with one warning,
// not an error: per-replica memory caches would serve divergent responses.
func buildResponseCache(cc CacheConfig, client *respClient, logf, warnf, errorf func(format string, args ...any)) (*responseCache, error) {
	if !cc.Enabled {
		return nil, nil
	}
	ttl, maxBody, err := validateCacheConfig(cc)
	if err != nil {
		return nil, err
	}
	// Warn once, so that "0s" meant as "off" is noticed.
	if ttl <= 0 {
		warnf("cache: ttl %q is zero or negative; every cached entry will expire after 1 second (the store's own floor), not stay disabled — set cache.enabled=false to actually turn caching off", cc.TTL)
	}
	if client == nil {
		logf("cache: enabled but redis is not configured; response caching disabled")
		return nil, nil
	}
	c := newResponseCache(client, ttl, maxBody, logf, errorf)
	c.embeddings = cc.CacheEmbeddings
	return c, nil
}

// groupCacheEnabled applies the group override (nil inherits, which is on).
// Call it only when g.cache != nil.
func groupCacheEnabled(grp *group) bool {
	if grp.cache != nil {
		return *grp.cache
	}
	return true
}

// groupCacheTTL parses a group's cacheTTL; 0 inherits. Setting it without the
// global cache is a construction error.
func groupCacheTTL(name, raw string, cacheEnabled bool) (time.Duration, error) {
	if raw == "" {
		return 0, nil
	}
	if !cacheEnabled {
		return 0, fmt.Errorf("llmgateway: group %q sets cacheTTL but global cache is not configured", name)
	}
	ttl, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("llmgateway: group %q: cacheTTL: %w", name, err)
	}
	if ttl <= 0 {
		return 0, fmt.Errorf("llmgateway: group %q: cacheTTL must be positive, got %q", name, raw)
	}
	return ttl, nil
}

// effectiveTTL is the group's cacheTTL, else the global TTL.
func effectiveTTL(c *responseCache, grp *group) time.Duration {
	if grp.cacheTTL > 0 {
		return grp.cacheTTL
	}
	return c.ttl
}

// cachedResponse is the stored JSON value, replayed verbatim.
type cachedResponse struct {
	// ContentType is upstream-chosen and replayed verbatim on a hit.
	ContentType string `json:"contentType"`
	Body        []byte `json:"body"`
	Status      int    `json:"status"`
}

// responseCache is the Redis cache for non-streaming chat, embeddings and
// rerank responses. Call sites check g.cache != nil. Identical concurrent
// misses are not merged: that costs extra upstream calls, never a wrong answer.
type responseCache struct {
	// client is an interface so that tests can stub it.
	client cacheStore
	// logf is for routine notices.
	logf func(format string, args ...any)
	// errorf is for Redis failures (logCacheError).
	errorf func(format string, args ...any)
	nowFn  func() time.Time // injected for tests; defaults to time.Now
	// lastLogAt limits logs to one per storeErrorLogEvery. lastFailure opens
	// the down latch: for storeDownLatchFor after a GET or SET error the
	// network is skipped, so an outage costs no timeout per request.
	lastLogAt    time.Time
	lastFailure  time.Time
	ttl          time.Duration
	maxBodyBytes int
	embeddings   bool // CacheConfig.CacheEmbeddings
	logMu        sync.Mutex
}

// newResponseCache returns a cache that stores for ttl and skips larger bodies.
func newResponseCache(client cacheStore, ttl time.Duration, maxBodyBytes int, logf, errorf func(format string, args ...any)) *responseCache {
	return &responseCache{client: client, ttl: ttl, maxBodyBytes: maxBodyBytes, logf: logf, errorf: errorf, nowFn: time.Now}
}

// logCacheError logs err at most once per storeErrorLogEvery.
func (c *responseCache) logCacheError(err error) {
	now := c.nowFn()
	c.logMu.Lock()
	shouldLog := now.Sub(c.lastLogAt) >= storeErrorLogEvery
	if shouldLog {
		c.lastLogAt = now
	}
	c.logMu.Unlock()
	if shouldLog {
		c.errorf("response cache: redis error: %v", err)
	}
}

// latched reports whether the down latch is open.
func (c *responseCache) latched() bool {
	c.logMu.Lock()
	defer c.logMu.Unlock()
	return !c.lastFailure.IsZero() && c.nowFn().Sub(c.lastFailure) < storeDownLatchFor
}

// recordFailure logs err and opens the latch. Pass only transport errors: a
// corrupt entry must not latch the cache.
func (c *responseCache) recordFailure(err error) {
	c.logCacheError(err)
	c.logMu.Lock()
	c.lastFailure = c.nowFn()
	c.logMu.Unlock()
}

// lookup returns the cached response. A miss, an open latch, a Redis error
// (which latches) and a corrupt value (no latch) all return false: the cache
// never fails a request.
func (c *responseCache) lookup(key string) (*cachedResponse, bool) {
	if c.latched() {
		return nil, false
	}

	raw, found, err := c.client.getBytes(key)
	if err != nil {
		c.recordFailure(err)
		return nil, false
	}
	if !found {
		return nil, false
	}

	var cr cachedResponse
	if err := json.Unmarshal(raw, &cr); err != nil {
		c.logCacheError(fmt.Errorf("decode cached value for %q: %w", key, err))
		return nil, false
	}
	return &cr, true
}

// store writes the response with ttl. Too large a body, an open latch or a
// Redis error skip it; the request already succeeded.
func (c *responseCache) store(key string, status int, contentType string, body []byte, ttl time.Duration) {
	if len(body) > c.maxBodyBytes {
		// Format first: Yaegi v0.16.1 panics on a variadic func field called
		// with 2 or more variadic arguments.
		msg := fmt.Sprintf("response cache: skipping store for %q: body %d bytes exceeds maxBodyBytes %d", key, len(body), c.maxBodyBytes)
		c.logf("%s", msg)
		return
	}
	if c.latched() {
		return
	}

	val, err := json.Marshal(cachedResponse{Status: status, ContentType: contentType, Body: body})
	if err != nil {
		// cachedResponse always marshals; a failure is a programming error.
		panic(fmt.Sprintf("llmgateway: cache store: marshal cached response: %v", err))
	}

	if err := c.client.setEx(key, val, ttl); err != nil {
		c.recordFailure(err)
	}
}

// cachedUsage reads "usage" from a cached body, to value the cost that a hit
// avoids (recordCacheHit). Without it, the hit counts with zero saving.
func cachedUsage(body []byte) usage {
	// OpenAI names on chat bodies, Anthropic names on /v1/messages bodies.
	var parsed struct {
		Usage *struct {
			Prompt     int64 `json:"prompt_tokens"`
			Completion int64 `json:"completion_tokens"`
			Input      int64 `json:"input_tokens"`
			Output     int64 `json:"output_tokens"`
			CacheRead  int64 `json:"cache_read_input_tokens"`
			CacheWrite int64 `json:"cache_creation_input_tokens"`

			CacheCreation anthropicCacheCreation `json:"cache_creation"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || parsed.Usage == nil {
		return usage{}
	}
	p := parsed.Usage
	u := usage{prompt: p.Prompt, completion: p.Completion}
	if u.prompt == 0 {
		u.prompt = p.Input + p.CacheRead + p.CacheWrite
		u.cached = p.CacheRead
		u.cacheWrite = p.CacheWrite
		u.cacheWrite1h = p.CacheCreation.Ephemeral1h
	}
	if u.completion == 0 {
		u.completion = p.Output
	}
	return u
}

// cachedHitUsage is cachedUsage; tests set g.parseHitUsage to count parses.
func (g *Gateway) cachedHitUsage(body []byte) usage {
	if g.parseHitUsage != nil {
		return g.parseHitUsage(body)
	}
	return cachedUsage(body)
}

// Endpoint component of cacheKey, so that routes never share an entry.
const (
	cacheEndpointChat       = "chat"
	cacheEndpointEmbeddings = "embeddings"
	cacheEndpointRerank     = "rerank"
)

// cacheKey is SHA-256 over provider, upstream model, requestedModel, endpoint
// and the canonical JSON of req without stream_options and user, NUL-separated.
// requestedModel is needed because translating adapters write the client's
// alias into the response "model" field. req is not mutated. Pass req before
// gatewayAliasKey is injected. json.Marshal sorts map keys.
func cacheKey(provider, upstreamModel, requestedModel, endpoint string, req map[string]any) string {
	stripped := make(map[string]any, len(req))
	for k, v := range req {
		if k == "stream_options" || k == "user" {
			continue
		}
		stripped[k] = v
	}

	canonical, err := json.Marshal(stripped)
	if err != nil {
		// Decoded JSON values always marshal; a failure is a programming error.
		panic(fmt.Sprintf("llmgateway: cacheKey: marshal stripped request: %v", err))
	}

	h := sha256.New() // hash.Hash.Write never returns an error, per its doc
	_, _ = h.Write([]byte(provider))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(upstreamModel))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(requestedModel))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(endpoint))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(canonical)
	return cacheKeyPrefix + hex.EncodeToString(h.Sum(nil))
}

// normalizeBetaSet turns anthropic-beta values into one sorted, unique comma
// list; names keep their case. "" when none.
func normalizeBetaSet(values []string) string {
	var parts []string
	for _, v := range values {
		for _, f := range strings.Split(v, ",") {
			f = strings.TrimSpace(f)
			if f != "" {
				parts = append(parts, f)
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	out := parts[:1]
	for _, f := range parts[1:] {
		if f != out[len(out)-1] {
			out = append(out, f)
		}
	}
	return strings.Join(out, ",")
}

// cacheKeyWithVary adds a forwarded-header set to the key.
func cacheKeyWithVary(key, vary string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(key))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(vary))
	return cacheKeyPrefix + hex.EncodeToString(h.Sum(nil))
}
