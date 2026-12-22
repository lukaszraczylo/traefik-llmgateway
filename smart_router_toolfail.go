package traefikllmgateway

import "strings"

const (
	// smartToolFailLines caps the lines examined in one result: each costs about 15 µs under Yaegi.
	smartToolFailLines = 64
	// smartToolBlockScan caps the blocks read from each end of a result.
	smartToolBlockScan = 32
)

// The anchored rule for a failed tool result. An is_error flag decides when present. Plain text
// counts only by a failure form at the start of a line or in a full known shape, so a search hit,
// a commit subject or prose that names an error does not count.

var (
	// toolFailStarts begin a failure line.
	toolFailStarts = []string{
		"error:", "Error:", "ERROR:", "ERROR ", "error[E", "error TS", "fatal:", "fatal error:", "panic:",
		"Traceback (most recent", "npm ERR!", "npm error", "exit status ", "WARNING: DATA RACE",
		"CONFLICT (", "Automatic merge failed", "git: '", "make: *** ", "FAIL\t", "FAILED", "E   ",
		"Exception in thread", "Uncaught ", "AssertionError", "Command timed out", "curl: (",
		"rg: ", "grep: ", "jq: error", "jq: parse error",
		// Lines that Go tools and contexts print bare.
		"undefined: ", "cannot use ", "context deadline exceeded", "test timed out after ",
	}
	// toolFailMarks begin the other lines that smartFailureLine reads by their start.
	toolFailMarks = []string{"FAIL", "\tat ", "Exit code ", "exit code: ", "goroutine "}
	// toolFailParts occur inside every other failure line, with toolFailEnds and toolFailCompiler.
	toolFailParts = []string{"--- FAIL", "Error: ", "Exception: ", ": error: ", ": fatal error: ", "error TS", " failed", " error"}
	// toolFailShells prefix a shell's own diagnostics.
	toolFailShells = []string{"bash: ", "sh: ", "zsh: ", "/bin/sh: "}
	// toolFailEnds close a "program: what: reason" line.
	toolFailEnds = []string{
		": command not found", ": not found", ": No such file or directory", ": Permission denied",
		": Operation not permitted", ": Is a directory", ": Not a directory", ": Connection refused",
	}
	// toolFailCompiler are Go compiler and vet messages, read after "file.go:line:col: ".
	toolFailCompiler = []string{
		"undefined: ", "cannot use ", "syntax error", "imported and not used", "declared and not used",
		"missing return", "too many ", "not enough ", "no required module", " of wrong type",
	}
)

// smartToolResultFailedAnchored judges a tool result, or the tool_result blocks of a user message.
// Text beside those blocks is the user's own words and is not read.
func smartToolResultFailedAnchored(content any) bool {
	switch c := content.(type) {
	case string:
		return smartEdgeHasFailure(c)
	case []any:
		for i := 0; i < len(c); i++ {
			if smartToolPartFailed(c[i]) {
				return true
			}
		}
	}
	return false
}

func smartToolPartFailed(v any) bool {
	part, ok := v.(map[string]any)
	if !ok {
		return false
	}
	if typ, _ := part["type"].(string); typ != "tool_result" {
		return false
	}
	if flag, present := part["is_error"].(bool); present {
		return flag
	}
	return smartToolOutputFailed(part["content"])
}

// smartToolOutputFailed judges the output of one tool: a string, or the text blocks of a list
// read as one text with the same head and tail edges.
func smartToolOutputFailed(content any) bool {
	blocks, ok := content.([]any)
	if !ok {
		return smartToolResultFailedAnchored(content)
	}
	var texts []string
	head, size := 0, 0
	for head < len(blocks) && head < smartToolBlockScan && size < smartToolResultEdge {
		if smartToolPartFailed(blocks[head]) {
			return true
		}
		if text := smartBlockText(blocks[head]); text != "" {
			texts = append(texts, text)
			size += len(text)
		}
		head++
	}
	var tail []string
	size = 0
	for i := len(blocks) - 1; i >= head && i >= len(blocks)-smartToolBlockScan && size < smartToolResultEdge; i-- {
		if smartToolPartFailed(blocks[i]) {
			return true
		}
		if text := smartBlockText(blocks[i]); text != "" {
			tail = append(tail, text)
			size += len(text)
		}
	}
	for i := len(tail) - 1; i >= 0; i-- {
		texts = append(texts, tail[i])
	}
	return smartEdgeHasFailure(strings.Join(texts, "\n"))
}

// smartBlockText returns the edges of a text block, "" for any other block.
func smartBlockText(v any) string {
	part, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	if typ, _ := part["type"].(string); typ != "text" {
		return ""
	}
	text, _ := part["text"].(string)
	return smartEdges(text)
}

// smartEdges keeps the head and the tail that smartEdgeHasLog reads.
func smartEdges(s string) string {
	if len(s) <= 2*smartToolResultEdge {
		return s
	}
	return s[:smartToolResultEdge] + "\n" + s[len(s)-smartToolResultEdge:]
}

// smartEdgeHasFailure reads the head and the tail that smartEdgeHasLog reads. Only a line that holds a
// trigger is examined: the substring search is native, a walk over every line is slow under Yaegi.
// The line-start lists run first, so the line budget does not hide their forms.
func smartEdgeHasFailure(s string) bool {
	s = "\n" + smartEdges(s)
	seen := map[int]bool{}
	return smartAnyLineFails(s, "\n", toolFailStarts, seen) || smartAnyLineFails(s, "\n", toolFailMarks, seen) ||
		smartAnyLineFails(s, "\n", toolFailShells, seen) || smartAnyLineFails(s, "", toolFailParts, seen) ||
		smartAnyLineFails(s, "", toolFailEnds, seen) || smartAnyLineFails(s, "", toolFailCompiler, seen)
}

// smartAnyLineFails examines each line that holds lead plus one of the triggers. seen holds the
// lines already found clean, by their start.
func smartAnyLineFails(s, lead string, triggers []string, seen map[int]bool) bool {
	for i := 0; i < len(triggers); i++ {
		trigger := lead + triggers[i]
		from := 0
		for {
			at := strings.Index(s[from:], trigger)
			if at < 0 {
				break
			}
			at += from + len(lead)
			start := strings.LastIndexByte(s[:at], '\n') + 1
			end := strings.IndexByte(s[at:], '\n')
			if end < 0 {
				end = len(s)
			} else {
				end += at
			}
			if !seen[start] && len(seen) < smartToolFailLines {
				if smartFailureLine(strings.TrimSuffix(s[start:end], "\r")) {
					return true
				}
				seen[start] = true
			}
			from = end
		}
	}
	return false
}

func smartHasAnyPrefix(s string, prefixes []string) bool {
	for i := 0; i < len(prefixes); i++ {
		if strings.HasPrefix(s, prefixes[i]) {
			return true
		}
	}
	return false
}

func smartFailureLine(line string) bool {
	if line == "" {
		return false
	}
	if line == "FAIL" || smartHasAnyPrefix(line, toolFailStarts) {
		return !strings.HasPrefix(line, "grep: warning") && !strings.HasPrefix(line, "rg: warning")
	}
	// Subtests and nested reports are indented.
	if strings.HasPrefix(strings.TrimLeft(line, " \t"), "--- FAIL") || strings.HasPrefix(line, "\tat ") {
		return true
	}
	if smartHasAnyPrefix(line, toolFailShells) {
		return !strings.Contains(line, "warning:")
	}
	if strings.HasPrefix(line, "Exit code ") || strings.HasPrefix(line, "exit code: ") {
		return !strings.HasSuffix(line, " 0")
	}
	return smartExceptionLine(line) || smartProgramFailure(line) || smartCompilerLine(line) ||
		smartTestSummary(line) || strings.HasPrefix(line, "goroutine ") && strings.Contains(line, " [")
}

// smartExceptionLine matches "KeyError: 'x'" and "pkg.BadException: text".
func smartExceptionLine(line string) bool {
	colon := strings.Index(line, ": ")
	if colon <= 0 {
		return false
	}
	name := line[:colon]
	return !strings.ContainsAny(name, " \t/\\(\"'") &&
		(strings.HasSuffix(name, "Error") || strings.HasSuffix(name, "Exception"))
}

// smartProgramFailure matches "cat: x: No such file or directory". A search hit has a line number
// after its first colon.
func smartProgramFailure(line string) bool {
	colon := strings.Index(line, ": ")
	if colon <= 0 || strings.ContainsAny(line[:colon], " \t:") {
		return false
	}
	rest := line[colon:]
	if at := strings.LastIndex(rest, " (os error "); at >= 0 {
		rest = rest[:at]
	}
	for i := 0; i < len(toolFailEnds); i++ {
		if strings.HasSuffix(rest, toolFailEnds[i]) {
			return true
		}
	}
	return strings.HasPrefix(rest, ": error: ")
}

func smartDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// smartCompilerLine matches "file:line:col: error: text", a Go compiler message and tsc.
func smartCompilerLine(line string) bool {
	if strings.Contains(line, "): error TS") || strings.Contains(line, " - error TS") {
		return true
	}
	line = strings.TrimPrefix(line, "vet: ")
	parts := strings.SplitN(line, ":", 4)
	if len(parts) != 4 || strings.ContainsAny(parts[0], " \t") || !smartDigits(parts[1]) || !smartDigits(parts[2]) {
		return false
	}
	msg := parts[3]
	if strings.HasPrefix(msg, " error: ") || strings.HasPrefix(msg, " fatal error: ") {
		return true
	}
	return strings.HasSuffix(parts[0], ".go") && strings.HasPrefix(msg, " ") && containsAnySmart(msg, toolFailCompiler)
}

// smartTestSummary matches a pytest or jest summary that counts at least one failure.
func smartTestSummary(line string) bool {
	if strings.HasPrefix(line, "Tests:") || strings.HasPrefix(line, "Test Suites:") {
		return smartCountsFailure(line)
	}
	if line[0] != '=' && (line[0] < '0' || line[0] > '9') {
		return false
	}
	return strings.Contains(line, " in ") && smartCountsFailure(line)
}

func smartCountsFailure(line string) bool {
	fields := strings.Fields(line)
	for i := 1; i < len(fields); i++ {
		word := strings.TrimRight(fields[i], ",")
		if (word == "failed" || word == "errors" || word == "error") && smartDigits(fields[i-1]) && fields[i-1] != "0" {
			return true
		}
	}
	return false
}
