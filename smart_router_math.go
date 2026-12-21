package traefikllmgateway

import "strings"

// smartMathSymbol is a formula symbol that marks the math intent; label names it in the math marker counter.
type smartMathSymbol struct {
	needle, label string
	// wordStart requires that the symbol does not continue an identifier, so "f(x" does not match "if(x".
	wordStart bool
}

var smartMathSymbols = []smartMathSymbol{
	{needle: "$$", label: "sym_dollar"},
	{needle: "\\frac", label: "sym_frac"},
	{needle: "\\sum", label: "sym_sum"},
	{needle: "∀", label: "sym_forall"},
	{needle: "∃", label: "sym_exists"},
	{needle: "≤", label: "sym_leq"},
	{needle: "f(x", label: "sym_fx", wordStart: true},
	{needle: "f(f(", label: "sym_ffx", wordStart: true},
}

// smartMathWeakMarkers are common in ordinary engineering prose, so strict mode needs a second marker.
var smartMathWeakMarkers = []string{" derive", " converge", "complexity of"}

// containsSmartMathSymbol reports any formula symbol in s, with no word-start rule.
func containsSmartMathSymbol(s string) bool {
	for _, sym := range smartMathSymbols {
		if strings.Contains(s, sym.needle) {
			return true
		}
	}
	return false
}

// hasSymbolAt reports whether s holds needle at an index that passes the word-start rule.
func hasSymbolAt(s string, sym smartMathSymbol) bool {
	from := 0
	for {
		i := strings.Index(s[from:], sym.needle)
		if i < 0 {
			return false
		}
		i += from
		if !sym.wordStart || i == 0 || !isSmartIdentByte(s[i-1]) {
			return true
		}
		from = i + 1
	}
}

func isSmartIdentByte(b byte) bool {
	return b == '_' || b == '.' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// smartMathSymbolHits lists the labels of the formula symbols in text. With strict set, symbols need a word start.
func smartMathSymbolHits(text string, strict bool) []string {
	var hits []string
	for _, sym := range smartMathSymbols {
		if strict && hasSymbolAt(text, sym) || !strict && strings.Contains(text, sym.needle) {
			hits = append(hits, sym.label)
		}
	}
	return hits
}

// smartMathHits lists the math markers in padded, the lowercased ask with a leading space, then the symbol labels.
func smartMathHits(padded string, symbols []string) []string {
	var hits []string
	for _, marker := range smartMathMarkers {
		if strings.Contains(padded, marker) {
			hits = append(hits, strings.TrimSpace(marker))
		}
	}
	return append(hits, symbols...)
}

// smartWeakMathHit reports whether the only math evidence is one weak marker.
func smartWeakMathHit(hits []string) bool {
	if len(hits) != 1 {
		return false
	}
	for _, weak := range smartMathWeakMarkers {
		if strings.TrimSpace(weak) == hits[0] {
			return true
		}
	}
	return false
}
