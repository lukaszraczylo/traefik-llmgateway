package traefikllmgateway

import "unicode/utf8"

// smartRuneTail returns the last limit bytes of s, moved forward to a rune start.
func smartRuneTail(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	start := len(s) - limit
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// smartCapAsk cuts the ask prose to limit bytes: its head, or with tail its head and its end,
// because the question often follows pasted or injected text.
func smartCapAsk(prose string, limit int, tail bool) string {
	if len(prose) <= limit {
		return prose
	}
	if !tail {
		return smartRuneHead(prose, limit)
	}
	half := limit / 2
	return smartRuneHead(prose, half) + "\n" + smartRuneTail(prose, limit-half-1)
}

// smartIsNewAsk reports whether the request brings a new ask: its newest message, system messages
// aside, is user text and not a tool result.
func smartIsNewAsk(req map[string]any, strip []string) bool {
	msgs, _ := req["messages"].([]any)
	for i := len(msgs) - 1; i >= 0; i-- {
		var msg map[string]any
		var ok bool
		msg, ok = msgs[i].(map[string]any)
		if !ok {
			return false
		}
		var role string
		role, _ = msg["role"].(string)
		if role != "system" && role != "developer" {
			text, _, toolParts := smartContentText(msg["content"])
			return role == "user" && !toolParts && smartStripTags(text, strip) != ""
		}
	}
	return false
}
