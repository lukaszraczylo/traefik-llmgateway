package traefikllmgateway

import (
	"encoding/base64"
	"strings"
)

// toolSignatureMarker separates a tool call id from the Gemini thoughtSignature it carries.
const toolSignatureMarker = "__tsig__"

// maxToolCallBaseIDLen is the shortest tool call id limit reported for OpenAI-compatible servers.
const maxToolCallBaseIDLen = 40

// usableToolCallBaseID reports whether base is valid for every provider and keeps the marker unambiguous.
func usableToolCallBaseID(base string) bool {
	if base == "" || len(base) > maxToolCallBaseIDLen {
		return false
	}
	for i := 0; i < len(base); i++ {
		c := base[i]
		if c != '_' && c != '-' && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return strings.Index(base+toolSignatureMarker, toolSignatureMarker) == len(base)
}

// encodeToolCallID returns base, with signature appended when there is one.
func encodeToolCallID(base, signature string) string {
	if signature == "" {
		return base
	}
	return base + toolSignatureMarker + base64.RawURLEncoding.EncodeToString([]byte(signature))
}

// decodeToolCallID splits id. An id without a valid marker comes back unchanged.
func decodeToolCallID(id string) (base, signature string) {
	i := strings.Index(id, toolSignatureMarker)
	if i < 0 {
		return id, ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(id[i+len(toolSignatureMarker):])
	if err != nil || len(raw) == 0 {
		return id, ""
	}
	return id[:i], string(raw)
}

// copyMap returns a shallow copy of m.
func copyMap(m map[string]any) map[string]any {
	cp := make(map[string]any, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}

// stripIDField returns m with the signature removed from m[key], copying only on change.
func stripIDField(m map[string]any, key string) (map[string]any, bool) {
	id, _ := m[key].(string)
	base, signature := decodeToolCallID(id)
	if signature == "" {
		return m, false
	}
	cp := copyMap(m)
	cp[key] = base
	return cp, true
}

// stripEach applies strip to every object in list, copying the list only on change.
func stripEach(list []any, strip func(map[string]any) (map[string]any, bool)) ([]any, bool) {
	var out []any
	for i := 0; i < len(list); i++ {
		var m map[string]any
		var ok bool
		m, ok = list[i].(map[string]any)
		if !ok {
			continue
		}
		stripped, changed := strip(m)
		if !changed {
			continue
		}
		if out == nil {
			out = append([]any(nil), list...)
		}
		out[i] = stripped
	}
	if out == nil {
		return list, false
	}
	return out, true
}

func stripOpenAIMessageSignatures(msg map[string]any) (map[string]any, bool) {
	out, changed := stripIDField(msg, "tool_call_id")
	calls, _ := msg["tool_calls"].([]any)
	stripped, callsChanged := stripEach(calls, func(tc map[string]any) (map[string]any, bool) {
		return stripIDField(tc, "id")
	})
	if !callsChanged {
		return out, changed
	}
	if !changed {
		out = copyMap(msg)
	}
	out["tool_calls"] = stripped
	return out, true
}

func stripAnthropicBlockSignature(block map[string]any) (map[string]any, bool) {
	switch block["type"] {
	case "tool_use":
		return stripIDField(block, "id")
	case "tool_result":
		return stripIDField(block, "tool_use_id")
	}
	return block, false
}

func stripAnthropicMessageSignatures(msg map[string]any) (map[string]any, bool) {
	blocks, _ := msg["content"].([]any)
	stripped, changed := stripEach(blocks, stripAnthropicBlockSignature)
	if !changed {
		return msg, false
	}
	cp := copyMap(msg)
	cp["content"] = stripped
	return cp, true
}

// withStrippedMessages returns req, or a copy of it when strip changed a message.
func withStrippedMessages(req map[string]any, strip func(map[string]any) (map[string]any, bool)) map[string]any {
	msgs, _ := req["messages"].([]any)
	stripped, changed := stripEach(msgs, strip)
	if !changed {
		return req
	}
	cp := copyMap(req)
	cp["messages"] = stripped
	return cp
}
