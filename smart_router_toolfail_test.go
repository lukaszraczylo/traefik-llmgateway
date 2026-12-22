package traefikllmgateway

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// toolOutput is one row of tools/router-train/tool_outputs.py; failed follows the exit code.
type toolOutput struct {
	Family  string `json:"family"`
	Part    string `json:"part"`
	Command string `json:"command"`
	Output  string `json:"output"`
	Failed  bool   `json:"failed"`
}

type toolScore struct{ falseMarks, misses int }

func toolOutputs(t *testing.T) []toolOutput {
	t.Helper()
	raw, err := os.ReadFile("testdata/tool_outputs.json")
	require.NoError(t, err)
	var rows []toolOutput
	require.NoError(t, json.Unmarshal(raw, &rows))
	require.GreaterOrEqual(t, len(rows), 120)
	return rows
}

func scoreToolRule(rows []toolOutput, part string, mark func(any) bool) toolScore {
	var s toolScore
	for _, r := range rows {
		if r.Part != part {
			continue
		}
		switch got := mark(r.Output); {
		case got && !r.Failed:
			s.falseMarks++
		case !got && r.Failed:
			s.misses++
		}
	}
	return s
}

func TestToolFailRecordedOutputs(t *testing.T) {
	rows := toolOutputs(t)
	for _, part := range []string{"dev", "held"} {
		old := scoreToolRule(rows, part, smartToolResultFailed)
		anchored := scoreToolRule(rows, part, smartToolResultFailedAnchored)
		var good, bad int
		for _, r := range rows {
			if r.Part == part && r.Failed {
				bad++
			} else if r.Part == part {
				good++
			}
		}
		t.Logf("%s: %d successful, %d failed. old: %d false marks, %d misses. anchored: %d false marks, %d misses",
			part, good, bad, old.falseMarks, old.misses, anchored.falseMarks, anchored.misses)
		assert.Less(t, anchored.falseMarks, old.falseMarks, part)
		assert.LessOrEqual(t, anchored.misses, old.misses, part)
	}
	if os.Getenv("TOOLFAIL_REPORT") == "" {
		return
	}
	for _, r := range rows {
		if got := smartToolResultFailedAnchored(r.Output); got != r.Failed && r.Part == os.Getenv("TOOLFAIL_REPORT") {
			t.Logf("wrong %s %s want=%v %q: %q", r.Part, r.Family, r.Failed, r.Command, smartCut(r.Output, 160))
		}
	}
}

func TestToolFailAnchoredForms(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, text string
		want       bool
	}{
		{"grep hit", "errors.go:42:\treturn fmt.Errorf(\"error: %w\", err)", false},
		{"grep hit on a shell message", "docs/a.md:3: bash: foo: command not found", false},
		{"commit subject", "a1b2c3d fix: command not found in CI", false},
		{"document prose", "Values: PASS, FAIL, SKIP.", false},
		{"summary with no failure", "Tests: 0 failed, 12 passed, 12 total", false},
		{"make target that prints FAIL", "FAIL count: 0", false},
		{"is not an error class", "class ConfigException(Exception):", false},
		{"empty", "", false},
		{"shell", "bash: line 1: foo: command not found", true},
		{"dash", "sh: 1: foo: not found", true},
		{"missing file", "cat: x.txt: No such file or directory", true},
		{"permission", "ls: closed: Permission denied", true},
		{"refused", "nc: connect to localhost port 9 (tcp) failed: Connection refused", true},
		{"git conflict", "Auto-merging a\nCONFLICT (content): Merge conflict in a", true},
		{"go test", "--- FAIL: TestX (0.00s)", true},
		{"go compile", "# m\n./m.go:3:23: undefined: x", true},
		{"compiler", "a.c:3:5: error: expected ';'", true},
		{"tsc", "a.ts(1,14): error TS2322: no", true},
		{"python", "  File \"a.py\", line 1\nKeyError: 'x'", true},
		{"pytest quiet", "1 failed, 41 passed in 1.30s", true},
		{"pytest banner", "===== 1 failed, 41 passed in 1.3s =====", true},
		{"exit code line", "Exit code 1", true},
		{"exit code zero", "Exit code 0", false},
		{"windows line end", "fatal: not a git repository\r\n", true},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, smartToolResultFailedAnchored(tt.text), tt.name)
	}
}

// The substring prefilter must give the verdict that a read of every line gives.
func TestToolFailPrefilterMatchesEveryLine(t *testing.T) {
	t.Parallel()
	everyLine := func(s string) bool {
		if len(s) > 2*smartToolResultEdge {
			s = s[:smartToolResultEdge] + "\n" + s[len(s)-smartToolResultEdge:]
		}
		for _, line := range strings.Split(s, "\n") {
			if smartFailureLine(strings.TrimSuffix(line, "\r")) {
				return true
			}
		}
		return false
	}
	lines := []string{"", "ok", "a error: b", "FAIL", "FAIL count: 0", "  --- FAIL: x", "\tat x.Y(z)", "Exit code 0", "Exit code 2",
		"goroutine 1 [running]:", "x goroutine 1 [", "grep: warning: y", "bash: warning: z", "Tests: 1 failed, 2 passed", "3 errors in 1s",
		"a.go:1:2: undefined: x", "vet: a.go:1:2: missing return", "a.c:1:2: fatal error: x", "a - error TS1: x", "pkg.BadException: y", "fatal: z\r"}
	for _, r := range toolOutputs(t) {
		lines = append(lines, strings.Split(r.Output, "\n")...)
	}
	for _, list := range [][]string{toolFailStarts, toolFailShells, toolFailEnds, toolFailCompiler} {
		for _, form := range list {
			lines = append(lines, form, form+" x", "p: q"+form, "a.go:1:2: "+form, "x "+form)
		}
	}
	marked := 0
	for i, line := range lines {
		for _, text := range []string{line, "ok\n" + line + "\nok", "ok\n" + line, lines[(i*7)%len(lines)] + "\n" + line} {
			want := everyLine(text)
			require.Equal(t, want, smartEdgeHasFailure(text), "%q", text)
			if want {
				marked++
			}
		}
	}
	assert.Positive(t, marked)
}

func TestToolFailIsError(t *testing.T) {
	t.Parallel()
	part := func(isError any, content string) []any {
		p := map[string]any{"type": "tool_result", "content": content}
		if isError != nil {
			p["is_error"] = isError
		}
		return []any{p}
	}
	assert.True(t, smartToolResultFailedAnchored(part(true, "all good")))
	assert.False(t, smartToolResultFailedAnchored(part(false, "panic: boom")), "is_error false is success")
	assert.True(t, smartToolResultFailedAnchored(part(nil, "panic: boom")))
	assert.True(t, smartToolResultFailedAnchored(append(part(false, "ok"), part(true, "no")...)), "one failed part is enough")
	assert.True(t, smartToolResultFailed(part(false, "panic: boom")), "the old rule reads the text")
}

// toolLoopTiers runs a tool loop that returns result at every step and lists the tier of each step.
func toolLoopTiers(t *testing.T, anchored *bool, result string) []int {
	t.Helper()
	gw, rt, _ := sessionGateway(t, func(rc *SmartRouterConfig) { rc.ToolFailAnchored = anchored })
	msgs := []any{map[string]any{"role": "user", "content": "list the files"}}
	var tiers []int
	for step := 1; step <= 7; step++ {
		id := "c" + strconv.Itoa(step)
		msgs = append(msgs,
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "g", "arguments": "{}"}}}},
			map[string]any{"role": "tool", "tool_call_id": id, "content": result})
		plan := planOf(t, gw, rt, map[string]any{"messages": msgs, "metadata": map[string]any{"user_id": "u"}})
		tiers = append(tiers, rt.rankOf(plan.startTier))
	}
	return tiers
}

func TestToolFailLoop(t *testing.T) {
	const hit = "errors.go:42:\treturn fmt.Errorf(\"error: %w\", err)"
	assert.Equal(t, []int{0, 0, 0, 0, 0, 0, 0}, toolLoopTiers(t, nil, hit), "a repeated grep hit stays on its tier")
	assert.Equal(t, []int{1, 1, 2, 2, 2, 2, 2}, toolLoopTiers(t, new(bool), hit), "the key off restores the old climb")
	assert.Equal(t, []int{1, 1, 2, 2, 2, 2, 2}, toolLoopTiers(t, nil, "bash: line 1: foo: command not found"), "real failures still climb")
}

func textBlocks(texts ...string) []any {
	out := []any{}
	for _, s := range texts {
		out = append(out, map[string]any{"type": "text", "text": s})
	}
	return out
}

// toolStep extracts the features of a loop step whose newest message is last.
func toolStep(anchored bool, last map[string]any) smartFeatures {
	req := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "list the files"}, last}}
	f := smartFeatures{anchoredFail: anchored}
	f.findAsk(req["messages"].([]any), nil)
	return f
}

func TestToolFailTextBlocks(t *testing.T) {
	const failure, fine = "bash: line 1: foo: command not found", "a.go\nb.go"
	openAI := func(content []any) map[string]any {
		return map[string]any{"role": "tool", "tool_call_id": "c", "content": content}
	}
	anthropic := func(isError any, content []any, beside ...any) map[string]any {
		part := map[string]any{"type": "tool_result", "tool_use_id": "c", "content": content}
		if isError != nil {
			part["is_error"] = isError
		}
		return map[string]any{"role": "user", "content": append([]any{part}, beside...)}
	}
	image := map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:x"}}
	many := func(n, at int) []any {
		texts := make([]string, n)
		for i := range texts {
			texts[i] = fine
		}
		texts[at] = failure
		return textBlocks(texts...)
	}
	tests := []struct {
		msg  map[string]any
		name string
		want bool
	}{
		{openAI(textBlocks(fine, failure)), "openai failed", true},
		{openAI(textBlocks(fine)), "openai successful", false},
		{anthropic(nil, textBlocks(failure)), "anthropic failed", true},
		{anthropic(nil, textBlocks(fine)), "anthropic successful", false},
		{anthropic(false, textBlocks(failure)), "is_error false beats the text", false},
		{anthropic(true, textBlocks(fine)), "is_error true beats the text", true},
		{anthropic(nil, textBlocks(fine), textBlocks("error: why does this happen?")...), "the user's words beside a result", false},
		{openAI(append([]any{image}, textBlocks(failure)...)), "image block", true},
		{openAI([]any{image}), "image only", false},
		{openAI(many(500, 0)), "failure in the first of many blocks", true},
		{openAI(many(500, 499)), "failure in the last of many blocks", true},
		{openAI(many(500, 250)), "the middle of many blocks is not read", false},
		{openAI(textBlocks(strings.Repeat("ok\n", 5000), failure)), "long first block keeps the tail block", true},
		{openAI(textBlocks("ok", "fatal: x")), "a line starts in each block", true},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, toolStep(true, tt.msg).toolErr, tt.name)
		old := smartToolResultFailed(tt.msg["content"])
		assert.Equal(t, old, toolStep(false, tt.msg).toolErr, "key off: "+tt.name)
	}
}

// The line budget keeps a result full of near misses cheap under Yaegi.
func TestToolFailLineBudget(t *testing.T) {
	decoys := func(n int) string { return strings.Repeat("x error\n", n) }
	assert.True(t, smartEdgeHasFailure(decoys(smartToolFailLines-1)+"a error: b\nbash: a: command not found"))
	assert.False(t, smartEdgeHasFailure(decoys(smartToolFailLines)+"cat: y: Permission denied"), "past the budget nothing is proven")
	assert.True(t, smartEdgeHasFailure(decoys(400)+"fatal: x"), "a line-start form is read first")
}
