package traefikllmgateway

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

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
