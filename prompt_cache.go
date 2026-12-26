package traefikllmgateway

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
)

// PromptCacheConfig holds a provider's opt-in prompt-caching body changes.
type PromptCacheConfig struct {
	// Inject adds Anthropic cache_control breakpoints. anthropic type only.
	Inject bool `json:"inject,omitempty"`
	// Key adds a hashed prompt_cache_key. openai type only.
	Key bool `json:"key,omitempty"`
}

// maxCacheBreakpoints is Anthropic's limit on cache_control markers per request.
const maxCacheBreakpoints = 4

// providerPromptCache returns the provider's promptCache config, or the
// zero value when the provider or the block is absent.
func (g *Gateway) providerPromptCache(name string) PromptCacheConfig {
	if g == nil || g.cfg == nil {
		return PromptCacheConfig{}
	}
	pc := g.cfg.Providers[name]
	if pc == nil || pc.PromptCache == nil {
		return PromptCacheConfig{}
	}
	return *pc.PromptCache
}

func validatePromptCache(name, providerType string, pc *PromptCacheConfig) error {
	if pc == nil {
		return nil
	}
	if pc.Inject && providerType != providerTypeAnthropic {
		return fmt.Errorf("llmgateway: provider %q: promptCache.inject is supported for type %q only", name, providerTypeAnthropic)
	}
	if pc.Key && providerType != providerTypeOpenAI {
		return fmt.Errorf("llmgateway: provider %q: promptCache.key is supported for type %q only", name, providerTypeOpenAI)
	}
	return nil
}

func newCacheMarker() map[string]any {
	return map[string]any{"type": "ephemeral"}
}

// hasCacheControl reports whether any map under v carries a cache_control key.
func hasCacheControl(v any) bool {
	switch t := v.(type) {
	case map[string]any:
		if _, ok := t["cache_control"]; ok {
			return true
		}
		for _, c := range t {
			if hasCacheControl(c) {
				return true
			}
		}
	case []any:
		for i := 0; i < len(t); i++ {
			if hasCacheControl(t[i]) {
				return true
			}
		}
	}
	return false
}

// markBlock returns a copy of block carrying a cache_control marker.
func markBlock(block any) (any, bool) {
	m, ok := block.(map[string]any)
	if !ok {
		return block, false
	}
	cp := make(map[string]any, len(m)+1)
	for k, v := range m {
		cp[k] = v
	}
	cp["cache_control"] = newCacheMarker()
	return cp, true
}

// markLastBlock returns a copy of blocks with the last non-empty entry marked;
// the API rejects a cache marker on an empty text block.
func markLastBlock(blocks []any) ([]any, bool) {
	idx := len(blocks) - 1
	for idx >= 0 && isEmptyTextBlock(blocks[idx]) {
		idx--
	}
	if idx < 0 {
		return blocks, false
	}
	marked, ok := markBlock(blocks[idx])
	if !ok {
		return blocks, false
	}
	cp := make([]any, len(blocks))
	copy(cp, blocks)
	cp[idx] = marked
	return cp, true
}

func isEmptyTextBlock(block any) bool {
	m, ok := block.(map[string]any)
	if !ok {
		return false
	}
	text, isStr := m["text"].(string)
	return m["type"] == "text" && isStr && text == ""
}

// markContent returns content (string or block list) with its last block marked.
func markContent(content any) (any, bool) {
	switch c := content.(type) {
	case string:
		if c == "" {
			return content, false
		}
		return []any{map[string]any{"type": "text", "text": c, "cache_control": newCacheMarker()}}, true
	case []any:
		out, ok := markLastBlock(c)
		return out, ok
	}
	return content, false
}

// markMessage returns a copy of messages with entry idx's last content block marked.
func markMessage(messages []any, idx int) ([]any, bool) {
	msg, ok := messages[idx].(map[string]any)
	if !ok {
		return messages, false
	}
	content, ok := markContent(msg["content"])
	if !ok {
		return messages, false
	}
	msgCopy := make(map[string]any, len(msg))
	for k, v := range msg {
		msgCopy[k] = v
	}
	msgCopy["content"] = content
	cp := make([]any, len(messages))
	copy(cp, messages)
	cp[idx] = msgCopy
	return cp, true
}

// injectCacheControl adds up to four cache breakpoints to an Anthropic-format
// body: last tool, last system block, and the last two user messages. It
// never mutates req; touched nodes are copied. A body that already carries
// any cache_control is returned unchanged.
func injectCacheControl(req map[string]any) (map[string]any, int) {
	if req["cache_control"] != nil || hasCacheControl(req["tools"]) || hasCacheControl(req["system"]) || hasCacheControl(req["messages"]) {
		return req, 0
	}
	out := make(map[string]any, len(req))
	for k, v := range req {
		out[k] = v
	}
	added := 0

	if tools, ok := req["tools"].([]any); ok {
		if marked, done := markLastBlock(tools); done {
			out["tools"] = marked
			added++
		}
	}
	if system, done := markContent(req["system"]); done {
		out["system"] = system
		added++
	}
	if messages, ok := req["messages"].([]any); ok {
		users := make([]int, 0, 2)
		for i := len(messages) - 1; i >= 0 && len(users) < 2; i-- {
			var m map[string]any
			var isMap bool
			m, isMap = messages[i].(map[string]any)
			if isMap && m["role"] == "user" {
				users = append(users, i)
			}
		}
		cur := messages
		for _, idx := range users {
			if marked, done := markMessage(cur, idx); done {
				cur = marked
				added++
			}
		}
		out["messages"] = cur
	}
	if added > maxCacheBreakpoints {
		return req, 0
	}
	return out, added
}

const (
	promptCacheKeyField = "prompt_cache_key"
	// gatewayPromptCacheKey carries the gateway-computed key on an Anthropic-format
	// body, where translation would drop prompt_cache_key itself.
	gatewayPromptCacheKey = "_llmgw_prompt_cache_key"
	promptCacheKeyTag     = "pck\x00"
	promptCacheKeyBytes   = 16
	promptCacheSep        = "\x1f"
	promptCacheUserCap    = 2048
)

// promptCacheSystemText returns the system prompt of an OpenAI or Anthropic body.
func promptCacheSystemText(req map[string]any) string {
	if text, _, _ := smartContentText(req["system"]); text != "" {
		return text
	}
	msgs, _ := req["messages"].([]any)
	for i := 0; i < len(msgs); i++ {
		var msg map[string]any
		var ok bool
		msg, ok = msgs[i].(map[string]any)
		if !ok {
			continue
		}
		var role string
		role, _ = msg["role"].(string)
		if role != "system" && role != "developer" {
			continue
		}
		if text, _, _ := smartContentText(msg["content"]); text != "" {
			return text
		}
	}
	return ""
}

// promptCacheSessionID names one conversation: the client's own id, else its
// system prompt plus first user message, both stable across turns.
func promptCacheSessionID(req map[string]any, hdr http.Header) string {
	if id := smartSessionClientID(req, hdr, ""); id != "" {
		return id
	}
	return smartCut(promptCacheSystemText(req), sessionDerivedSys) + promptCacheSep + smartCut(smartFirstUserText(req, nil), promptCacheUserCap)
}

// hashPromptCacheKey hashes caller and session so the upstream never sees a raw id.
func hashPromptCacheKey(callerID, sessionID string) string {
	sum := sha256.Sum256([]byte(promptCacheKeyTag + callerID + "\x00" + sessionID))
	return hex.EncodeToString(sum[:promptCacheKeyBytes])
}

// promptCacheKeyForRequest returns the key to send, or "" when the client chose
// its own prompt_cache_key (even an empty one) or no candidate provider opted in.
func (g *Gateway) promptCacheKeyForRequest(req map[string]any, hdr http.Header, scopes []limitScope, candidates []resolveCandidate) string {
	if _, has := req[promptCacheKeyField]; has {
		return ""
	}
	wanted := false
	for i := 0; i < len(candidates); i++ {
		if g.providerPromptCache(candidates[i].providerName).Key {
			wanted = true
			break
		}
	}
	if !wanted {
		return ""
	}
	return hashPromptCacheKey(smartCallerID(scopes, hdr), promptCacheSessionID(req, hdr))
}

// applyPromptCacheKey sets key on attemptReq when the candidate's provider opted in.
func (g *Gateway) applyPromptCacheKey(attemptReq map[string]any, endpoint, providerName, key string) {
	if key == "" || !g.providerPromptCache(providerName).Key {
		return
	}
	if endpoint == cacheEndpointMessages {
		attemptReq[gatewayPromptCacheKey] = key
		return
	}
	attemptReq[promptCacheKeyField] = key
}

// applyTranslatedPromptCacheKey sets the upstream key on a translated request for an
// opted-in provider. A client key wins over the gateway one; otherwise nothing is added.
func (g *Gateway) applyTranslatedPromptCacheKey(openaiReq, req map[string]any, providerName string) {
	if !g.providerPromptCache(providerName).Key {
		return
	}
	if client, ok := req[promptCacheKeyField]; ok {
		openaiReq[promptCacheKeyField] = client
		return
	}
	if key, ok := req[gatewayPromptCacheKey].(string); ok && key != "" {
		openaiReq[promptCacheKeyField] = key
	}
}
