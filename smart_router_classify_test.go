package traefikllmgateway

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newClassifyTestRouter(t testing.TB, mut func(*SmartRouterConfig)) *smartRouter {
	t.Helper()
	cfg := &SmartRouterConfig{Tiers: smartTestTiers()}
	if mut != nil {
		mut(cfg)
	}
	rt, err := compileSmartRouter("smart/auto", cfg, nil)
	if err != nil {
		t.Fatalf("compileSmartRouter: %v", err)
	}
	return rt
}

func chatMsgs(msgs ...any) map[string]any {
	return map[string]any{"messages": msgs}
}

func msg(role string, content any) map[string]any {
	return map[string]any{"role": role, "content": content}
}

func part(typ, key, val string) map[string]any {
	return map[string]any{"type": typ, key: val}
}

const strongAsk = "Analyze the trade-off between kafka and postgres for a distributed architecture"

func TestClassifySmartRequest(t *testing.T) {
	t.Parallel()
	toolCall := map[string]any{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{"id": "c1"}}}
	toolResult := map[string]any{"role": "tool", "tool_call_id": "c1", "content": "ok"}
	anthropicToolUse := msg("assistant", []any{map[string]any{"type": "tool_use", "id": "c1", "name": "f"}})
	anthropicToolResult := msg("user", []any{map[string]any{"type": "tool_result", "tool_use_id": "c1", "content": "ok"}})

	tests := []struct {
		mut       func(*SmartRouterConfig)
		req       map[string]any
		name      string
		endpoint  string
		wantWhy   string
		wantText  string
		wantRank  int
		wantImage bool
	}{
		{
			name:     "trivial greeting stays cheapest",
			req:      chatMsgs(msg("user", "hello")),
			endpoint: cacheEndpointChat,
			wantRank: 0, wantWhy: smartReasonScore, wantText: "hello",
		},
		{
			name:     "code request scores mid tier",
			req:      chatMsgs(msg("user", "```python\ndef f(): pass\n```\nplease debug this exception and refactor it")),
			endpoint: cacheEndpointChat,
			wantRank: 1, wantWhy: smartReasonScore,
		},
		{
			name:     "two reasoning markers floor to top tier",
			req:      chatMsgs(msg("user", strongAsk)),
			endpoint: cacheEndpointChat,
			wantRank: 2, wantWhy: smartReasonFloor,
		},
		{
			name:     "long plain text only earns the length weight",
			req:      chatMsgs(msg("user", strings.Repeat("lorem ipsum ", 400))),
			endpoint: cacheEndpointChat,
			wantRank: 0, wantWhy: smartReasonScore,
		},
		{
			name:     "string content on anthropic messages",
			req:      map[string]any{"system": "be brief", "messages": []any{msg("user", "hello")}},
			endpoint: cacheEndpointMessages,
			wantRank: 0, wantWhy: smartReasonScore, wantText: "hello\nbe brief",
		},
		{
			name: "content parts on anthropic messages",
			req: map[string]any{"messages": []any{
				msg("user", []any{part("text", "text", strongAsk)}),
			}},
			endpoint: cacheEndpointMessages,
			wantRank: 2, wantWhy: smartReasonFloor,
		},
		{
			name: "anthropic top-level system is read only on the messages endpoint",
			req:  map[string]any{"system": "secret prompt", "messages": []any{msg("user", "hello")}},

			endpoint: cacheEndpointChat,
			wantRank: 0, wantWhy: smartReasonScore, wantText: "hello",
		},
		{
			name: "openai tool loop scores the earlier real ask",
			req: chatMsgs(
				msg("user", strongAsk), toolCall, toolResult,
			),
			endpoint: cacheEndpointChat,
			wantRank: 2, wantWhy: smartReasonFloor,
		},
		{
			name: "openai tool loop on a trivial ask stays low and scores that ask",
			req: chatMsgs(
				msg("user", "hello"), toolCall, toolResult,
			),
			endpoint: cacheEndpointChat,
			wantRank: 0, wantWhy: smartReasonScore, wantText: "hello",
		},
		{
			name: "anthropic tool_result-only trailing turn scores the earlier ask",
			req: map[string]any{"messages": []any{
				msg("user", strongAsk), anthropicToolUse, anthropicToolResult,
			}},
			endpoint: cacheEndpointMessages,
			wantRank: 2, wantWhy: smartReasonFloor,
		},
		{
			name:     "no user text uses the default tier",
			mut:      func(c *SmartRouterConfig) { c.DefaultTier = "mid" },
			req:      chatMsgs(msg("assistant", "hi there")),
			endpoint: cacheEndpointChat,
			wantRank: 1, wantWhy: smartReasonDefault,
		},
		{
			name:     "missing messages uses the first tier by default",
			req:      map[string]any{},
			endpoint: cacheEndpointChat,
			wantRank: 0, wantWhy: smartReasonDefault,
		},
		{
			name: "tools without toolsMinTier leave a no-text request on the default",
			req: map[string]any{
				"messages": []any{msg("assistant", "x")},
				"tools":    []any{map[string]any{"type": "function"}},
			},
			endpoint: cacheEndpointChat,
			wantRank: 0, wantWhy: smartReasonDefault,
		},
		{
			name: "toolsMinTier raises a no-text request above the default",
			mut:  func(c *SmartRouterConfig) { c.ToolsMinTier = "mid" },
			req: map[string]any{
				"messages": []any{msg("assistant", "x")},
				"tools":    []any{map[string]any{"type": "function"}},
			},
			endpoint: cacheEndpointChat,
			wantRank: 1, wantWhy: smartReasonFloor,
		},
		{
			name: "tools present keep a trivial ask on the low tier",
			req: map[string]any{
				"messages": []any{msg("user", "hello")},
				"tools":    []any{map[string]any{"type": "function"}},
			},
			endpoint: cacheEndpointChat,
			wantRank: 0, wantWhy: smartReasonScore,
		},
		{
			name: "toolsMinTier floors a trivial ask with tools",
			mut:  func(c *SmartRouterConfig) { c.ToolsMinTier = "mid" },
			req: map[string]any{
				"messages": []any{msg("user", "hello")},
				"tools":    []any{map[string]any{"type": "function"}},
			},
			endpoint: cacheEndpointChat,
			wantRank: 1, wantWhy: smartReasonFloor,
		},
		{
			name: "toolsMinTier floors a trivial ask with tool history only",
			mut:  func(c *SmartRouterConfig) { c.ToolsMinTier = "mid" },
			req: chatMsgs(msg("user", "hello"),
				map[string]any{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{"id": "c1"}}},
				map[string]any{"role": "tool", "tool_call_id": "c1", "content": "ok"}),
			endpoint: cacheEndpointChat,
			wantRank: 1, wantWhy: smartReasonFloor,
		},
		{
			name:     "toolsMinTier does not apply without tools",
			mut:      func(c *SmartRouterConfig) { c.ToolsMinTier = "mid" },
			req:      chatMsgs(msg("user", "hello")),
			endpoint: cacheEndpointChat,
			wantRank: 0, wantWhy: smartReasonScore,
		},
		{
			name: "reasoning floor beats toolsMinTier",
			mut:  func(c *SmartRouterConfig) { c.ToolsMinTier = "mid" },
			req: map[string]any{"messages": []any{msg("user", "hello")}, "reasoning_effort": "high",
				"tools": []any{map[string]any{"type": "function"}}},
			endpoint: cacheEndpointChat,
			wantRank: 2, wantWhy: smartReasonFloor,
		},
		{
			name:     "reasoning_effort high goes to top",
			req:      map[string]any{"messages": []any{msg("user", "hello")}, "reasoning_effort": "high"},
			endpoint: cacheEndpointChat,
			wantRank: 2, wantWhy: smartReasonFloor,
		},
		{
			name:     "reasoning_effort medium goes to top",
			req:      map[string]any{"messages": []any{msg("user", "hello")}, "reasoning_effort": "Medium"},
			endpoint: cacheEndpointChat,
			wantRank: 2, wantWhy: smartReasonFloor,
		},
		{
			name:     "reasoning_effort low does not floor",
			req:      map[string]any{"messages": []any{msg("user", "hello")}, "reasoning_effort": "low"},
			endpoint: cacheEndpointChat,
			wantRank: 0, wantWhy: smartReasonScore,
		},
		{
			name:     "thinking enabled goes to top",
			req:      map[string]any{"messages": []any{msg("user", "hello")}, "thinking": map[string]any{"type": "enabled", "budget_tokens": 1024}},
			endpoint: cacheEndpointMessages,
			wantRank: 2, wantWhy: smartReasonFloor,
		},
		{
			name:     "thinking disabled does not floor",
			req:      map[string]any{"messages": []any{msg("user", "hello")}, "thinking": map[string]any{"type": "disabled"}},
			endpoint: cacheEndpointMessages,
			wantRank: 0, wantWhy: smartReasonScore,
		},
		{
			name: "keyword rule raises to its tier, case-insensitively",
			mut: func(c *SmartRouterConfig) {
				c.KeywordRules = []SmartRouterKeywordRule{{Tier: "top", Keywords: []string{"GDPR"}}}
			},
			req:      chatMsgs(msg("user", "gdpr?")),
			endpoint: cacheEndpointChat,
			wantRank: 2, wantWhy: smartReasonKeyword,
		},
		{
			name: "highest matching keyword rule wins",
			mut: func(c *SmartRouterConfig) {
				c.KeywordRules = []SmartRouterKeywordRule{
					{Tier: "top", Keywords: []string{"audit"}},
					{Tier: "mid", Keywords: []string{"invoice"}},
				}
			},
			req:      chatMsgs(msg("user", "invoice audit")),
			endpoint: cacheEndpointChat,
			wantRank: 2, wantWhy: smartReasonKeyword,
		},
		{
			name: "keyword rule never lowers a higher score rank",
			mut: func(c *SmartRouterConfig) {
				c.KeywordRules = []SmartRouterKeywordRule{{Tier: "cheap", Keywords: []string{"debug"}}}
			},
			req:      chatMsgs(msg("user", "```go\nfunc f() {}\n```\ndebug this exception and refactor")),
			endpoint: cacheEndpointChat,
			wantRank: 1, wantWhy: smartReasonScore,
		},
		{
			name: "floor never lowers a top score",
			req: map[string]any{
				"messages": []any{msg("user", strongAsk+" step by step with a ```code``` sample to debug and implement")},
				"tools":    []any{map[string]any{"type": "function"}},
			},
			endpoint: cacheEndpointChat,
			wantRank: 2, wantWhy: smartReasonScore,
		},
		{
			name: "single-tier router clamps floors to its only tier",
			mut: func(c *SmartRouterConfig) {
				c.Tiers = c.Tiers[:1]
			},
			req:      map[string]any{"messages": []any{msg("user", "hello")}, "reasoning_effort": "high", "tools": []any{map[string]any{}}},
			endpoint: cacheEndpointChat,
			wantRank: 0, wantWhy: smartReasonScore,
		},
		{
			name: "openai image_url part sets hasImage",
			req: chatMsgs(msg("user", []any{
				part("text", "text", "what is in this picture"),
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AA"}},
			})),
			endpoint: cacheEndpointChat,
			wantRank: 0, wantWhy: smartReasonScore, wantImage: true,
		},
		{
			name: "anthropic image part sets hasImage",
			req: map[string]any{"messages": []any{msg("user", []any{
				map[string]any{"type": "image", "source": map[string]any{"type": "base64"}},
				part("text", "text", "describe"),
			})}},
			endpoint: cacheEndpointMessages,
			wantRank: 0, wantWhy: smartReasonScore, wantImage: true,
		},
		{
			name: "image-only user turn has no text and uses the default tier",
			req: chatMsgs(msg("user", []any{
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "u"}},
			})),
			endpoint: cacheEndpointChat,
			wantRank: 0, wantWhy: smartReasonDefault, wantImage: true,
		},
		{
			name: "image earlier in history still flags the request",
			req: chatMsgs(
				msg("user", []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "u"}}, part("text", "text", "look")}),
				msg("assistant", "a cat"),
				msg("user", "and now?"),
			),
			endpoint: cacheEndpointChat,
			wantRank: 0, wantWhy: smartReasonScore, wantImage: true,
		},
		{
			name: "malformed messages are skipped",
			req: map[string]any{"messages": []any{
				"not a map", nil, 42, map[string]any{"role": 7, "content": 7}, msg("user", "hello"),
			}},
			endpoint: cacheEndpointChat,
			wantRank: 0, wantWhy: smartReasonScore, wantText: "hello",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rt := newClassifyTestRouter(t, tt.mut)
			rank, why, text, img := classifySmartRequest(rt, tt.req, tt.endpoint)
			if rank != tt.wantRank || why != tt.wantWhy {
				t.Errorf("rank, reason = %d, %q; want %d, %q", rank, why, tt.wantRank, tt.wantWhy)
			}
			if img != tt.wantImage {
				t.Errorf("hasImage = %v, want %v", img, tt.wantImage)
			}
			if tt.wantText != "" && text != tt.wantText {
				t.Errorf("scoredText = %q, want %q", text, tt.wantText)
			}
		})
	}
}

func TestClassifySmartRequest_OnlyScansTheNewestWindow(t *testing.T) {
	t.Parallel()
	rt := newClassifyTestRouter(t, func(c *SmartRouterConfig) { c.DefaultTier = "mid" })
	msgs := []any{msg("user", strongAsk)}
	for i := 0; i < smartHistoryWindow; i++ {
		msgs = append(msgs, msg("assistant", "ok"))
	}
	rank, why, _, _ := classifySmartRequest(rt, map[string]any{"messages": msgs}, cacheEndpointChat)
	if rank != 1 || why != smartReasonDefault {
		t.Errorf("rank, reason = %d, %q; want the default tier because the only user turn is outside the window", rank, why)
	}
}

func TestClassifySmartRequest_BoundsScoredText(t *testing.T) {
	t.Parallel()
	rt := newClassifyTestRouter(t, func(c *SmartRouterConfig) {
		c.KeywordRules = []SmartRouterKeywordRule{{Tier: "top", Keywords: []string{"needle"}}}
	})
	huge := strings.Repeat("a", 200000) + " needle"
	rank, why, text, _ := classifySmartRequest(rt, chatMsgs(msg("user", huge)), cacheEndpointChat)
	if len(text) > smartTextCap+1 {
		t.Errorf("scoredText length = %d, want at most %d", len(text), smartTextCap+1)
	}
	if rank != 2 || why != smartReasonKeyword {
		t.Errorf("rank, reason = %d, %q; want the keyword at the tail of a huge prompt to match", rank, why)
	}
}

func TestClassifySmartRequest_Deterministic(t *testing.T) {
	t.Parallel()
	rt := newClassifyTestRouter(t, nil)
	req := chatMsgs(msg("user", strongAsk))
	r1, w1, t1, i1 := classifySmartRequest(rt, req, cacheEndpointChat)
	r2, w2, t2, i2 := classifySmartRequest(rt, req, cacheEndpointChat)
	if r1 != r2 || w1 != w2 || t1 != t2 || i1 != i2 {
		t.Errorf("classification is not deterministic: (%d,%q,%q,%v) vs (%d,%q,%q,%v)", r1, w1, t1, i1, r2, w2, t2, i2)
	}
}

func TestClassifySmartRequest_WeightOverrides(t *testing.T) {
	t.Parallel()
	zero := 0
	boosted := 900
	req := chatMsgs(msg("user", "```go\nfunc f() {}\n```\ndebug this exception"))
	if rank, _, _, _ := classifySmartRequest(newClassifyTestRouter(t, func(c *SmartRouterConfig) {
		c.Weights = &SmartRouterWeights{Code: &zero}
	}), req, cacheEndpointChat); rank != 0 {
		t.Errorf("code weight 0: rank = %d, want 0", rank)
	}
	if rank, _, _, _ := classifySmartRequest(newClassifyTestRouter(t, func(c *SmartRouterConfig) {
		c.Weights = &SmartRouterWeights{Code: &boosted}
	}), req, cacheEndpointChat); rank != 2 {
		t.Errorf("code weight 900: rank = %d, want 2", rank)
	}
}

func BenchmarkClassifySmartRequest(b *testing.B) {
	rt := newClassifyTestRouter(b, func(c *SmartRouterConfig) {
		c.KeywordRules = []SmartRouterKeywordRule{{Tier: "top", Keywords: []string{"gdpr", "hipaa", "soc2"}}}
	})
	body := strings.Repeat("Please review this service and explain how the request path handles retries. ", 60)
	req := map[string]any{
		"messages": []any{
			msg("system", "You are a helpful assistant."),
			msg("user", "Earlier question about deployment."),
			msg("assistant", "Sure, here is how it works."),
			msg("user", []any{part("text", "text", body+"```go\nfunc main() {}\n```")}),
		},
		"tools": []any{map[string]any{"type": "function"}},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		classifySmartRequest(rt, req, cacheEndpointChat)
	}
}

func TestClassifySmartRequest_ImageScanCoversWholeHistoryAndToolResults(t *testing.T) {
	t.Parallel()
	rt := newClassifyTestRouter(t, nil)
	img := map[string]any{"type": "image_url", "image_url": map[string]any{"url": "u"}}

	old := []any{msg("user", []any{img, part("text", "text", "look")})}
	for i := 0; i < smartHistoryWindow+5; i++ {
		old = append(old, msg("assistant", "ok"))
	}
	if _, _, _, got := classifySmartRequest(rt, map[string]any{"messages": old}, cacheEndpointChat); !got {
		t.Error("image older than the text window must still set hasImage")
	}

	toolResult := map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": []any{
		part("text", "text", "screenshot"),
		map[string]any{"type": "image", "source": map[string]any{"type": "base64"}},
	}}
	req := map[string]any{"messages": []any{msg("user", []any{toolResult})}}
	if _, _, _, got := classifySmartRequest(rt, req, cacheEndpointMessages); !got {
		t.Error("image inside tool_result content must set hasImage")
	}

	textOnly := map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": "plain"}
	if _, _, _, got := classifySmartRequest(rt, map[string]any{"messages": []any{msg("user", []any{textOnly})}}, cacheEndpointMessages); got {
		t.Error("text-only tool_result must not set hasImage")
	}
}

const (
	askShapeTrivial = "what is the capital of France?"
	askShapeDesign  = "Design the distributed architecture for a multi-region consensus service and compare the tradeoffs."
	askShapeFiller  = "The weather was pleasant and we walked along the river for a while. "
)

func askShapeTools() []any {
	return []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}}
}

func askShapeRouter(t *testing.T, mut func(*SmartRouterConfig)) *smartRouter {
	t.Helper()
	cfg := &SmartRouterConfig{
		Classifier: smartClassifierV2,
		Tiers: []SmartRouterTier{
			{Name: "cheap", Models: []string{"a/x"}},
			{Name: "mid", MinScore: 150, Models: []string{"a/y"}},
			{Name: "top", MinScore: 350, Models: []string{"a/z"}},
		},
	}
	if mut != nil {
		mut(cfg)
	}
	rt, err := compileSmartRouter("smart/auto", cfg, nil)
	require.NoError(t, err)
	return rt
}

func askShapeLongAsk() string {
	return strings.Repeat(askShapeFiller, 8000/len(askShapeFiller)) + askShapeDesign
}

func TestSmartMaxTokensHintsOff(t *testing.T) {
	t.Parallel()
	off, on := false, true
	tests := []struct {
		extra      map[string]any
		hints      *bool
		name       string
		ask        string
		sameAsBare bool
	}{
		{name: "off ignores a large max_tokens", hints: &off, ask: askShapeTrivial, extra: map[string]any{"max_tokens": 32000, "tools": askShapeTools()}, sameAsBare: true},
		{name: "off ignores max_completion_tokens", hints: &off, ask: askShapeTrivial, extra: map[string]any{"max_completion_tokens": 32000}, sameAsBare: true},
		{name: "unset keeps the max_tokens points", ask: askShapeTrivial, extra: map[string]any{"max_tokens": 32000, "tools": askShapeTools()}},
		{name: "true keeps the max_tokens points", hints: &on, ask: askShapeTrivial, extra: map[string]any{"max_tokens": 32000}},
		{name: "off without max_tokens is unchanged", hints: &off, ask: askShapeTrivial, extra: nil, sameAsBare: true},
		{name: "off with a small max_tokens is unchanged", hints: &off, ask: askShapeTrivial, extra: map[string]any{"max_tokens": 64}, sameAsBare: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt := askShapeRouter(t, func(c *SmartRouterConfig) { c.MaxTokensHints = tc.hints })
			bare := askShapeRouter(t, nil)
			tools := map[string]any{}
			if v, ok := tc.extra["tools"]; ok {
				tools["tools"] = v
			}
			got := classifySmart(rt, floorCauseRequest(tc.ask, tc.extra), cacheEndpointChat)
			base := classifySmart(bare, floorCauseRequest(tc.ask, tools), cacheEndpointChat)
			if tc.sameAsBare {
				assert.Equal(t, base.score, got.score)
				assert.Equal(t, base.rank, got.rank)
				return
			}
			assert.Greater(t, got.score, base.score)
		})
	}
}

func TestSmartAskShapeKeysOffEqualUnset(t *testing.T) {
	t.Parallel()
	on := true
	for _, l := range evalLayouts {
		for _, s := range topSets(t) {
			t.Run(l.name+"/"+s.name, func(t *testing.T) {
				t.Parallel()
				for _, classifier := range []string{smartClassifierV1, smartClassifierV2} {
					mut := func(c *SmartRouterConfig) {
						c.Classifier = classifier
						c.MaxTokensHints = &on
						c.AskTextCap = 0
					}
					legacy := askShapeRouter(t, func(c *SmartRouterConfig) { c.Classifier = classifier })
					keyed := askShapeRouter(t, mut)
					for _, fx := range s.fixtures {
						want := classifySmart(legacy, fx.Request, fx.endpoint())
						got := classifySmart(keyed, fx.Request, fx.endpoint())
						assert.Equal(t, want.score, got.score, "%s %s score", classifier, fx.ID)
						assert.Equal(t, want.rank, got.rank, "%s %s rank", classifier, fx.ID)
					}
				}
			})
		}
	}
}

func TestSmartAskTextCap(t *testing.T) {
	t.Parallel()
	long := askShapeLongAsk()
	require.Greater(t, len(long), 8000)
	tests := []struct {
		name      string
		ask       string
		cap       int
		wantCut   bool
		wantRunes bool
	}{
		{name: "design word past the cap is not read", ask: long, cap: 1024, wantCut: true},
		{name: "design word under the cap is unchanged", ask: askShapeDesign, cap: 1024},
		{name: "cap at the minimum", ask: long, cap: minSmartAskTextCap, wantCut: true},
		{name: "cap larger than the ask is unchanged", ask: long, cap: smartTextCap},
		{name: "multibyte prose is cut on a rune boundary", ask: strings.Repeat("é", 2000), cap: 257, wantRunes: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			capped := askShapeRouter(t, func(c *SmartRouterConfig) { c.AskTextCap, c.AskTextTail = tc.cap, new(bool) })
			plain := askShapeRouter(t, nil)
			req := floorCauseRequest(tc.ask, nil)
			cf := capped.extractV2(req, cacheEndpointChat)
			pf := plain.extractV2(req, cacheEndpointChat)
			if tc.wantRunes {
				assert.LessOrEqual(t, len(cf.prose), tc.cap)
				assert.True(t, strings.ToValidUTF8(cf.prose, "") == cf.prose, "cut prose stays valid UTF-8")
				return
			}
			got := classifySmart(capped, req, cacheEndpointChat)
			want := classifySmart(plain, req, cacheEndpointChat)
			if !tc.wantCut {
				assert.Equal(t, pf.intent, cf.intent)
				assert.Equal(t, want.score, got.score)
				return
			}
			assert.LessOrEqual(t, len(cf.prose), tc.cap)
			assert.Equal(t, smartIntentDesign, pf.intent, "the uncapped ask reads as design")
			assert.NotEqual(t, smartIntentDesign, cf.intent, "the capped ask no longer reads the design wording")
			assert.Less(t, got.score, want.score)
			assert.Equal(t, len(tc.ask), cf.askBytes, "askBytes is the raw ask length, not the capped one")
		})
	}
}

func TestSmartAskTextCapValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		wantErr string
		cap     int
	}{
		{name: "unset", cap: 0},
		{name: "minimum", cap: minSmartAskTextCap},
		{name: "default", cap: smartTextCap},
		{name: "below the minimum", cap: minSmartAskTextCap - 1, wantErr: "askTextCap must be 0 or between"},
		{name: "above the default", cap: smartTextCap + 1, wantErr: "askTextCap must be 0 or between"},
		{name: "negative", cap: -1, wantErr: "askTextCap must be 0 or between"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := &SmartRouterConfig{AskTextCap: tc.cap, Tiers: []SmartRouterTier{{Name: "a", Models: []string{"a/x"}}}}
			rt, err := compileSmartRouter("smart/auto", cfg, nil)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.cap, rt.askTextCap)
		})
	}
}

func TestSmartAskShapeCompile(t *testing.T) {
	t.Parallel()
	off := false
	rt := askShapeRouter(t, func(c *SmartRouterConfig) { c.MaxTokensHints = &off })
	assert.True(t, rt.ignoreMaxTokens)
	assert.False(t, askShapeRouter(t, nil).ignoreMaxTokens)
}

func TestSmartAskSize(t *testing.T) {
	t.Parallel()
	tests := []struct {
		want string
		n    int
	}{
		{"lt200", 0},
		{"lt200", 199},
		{"lt1k", 200},
		{"lt1k", 999},
		{"lt4k", 1000},
		{"lt4k", 3999},
		{"lt16k", 4000},
		{"lt16k", 15999},
		{"ge16k", 16000},
		{"ge16k", 1 << 30},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%d", tc.n), func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, smartAskSize(tc.n))
		})
	}
}

func TestSmartAskIntentLabel(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "none", smartAskIntent(""))
	for _, name := range smartIntentNames {
		assert.Equal(t, name, smartAskIntent(name))
	}
}

func TestSmartClassifyAskShape(t *testing.T) {
	t.Parallel()
	strip := askShapeRouter(t, func(c *SmartRouterConfig) { c.AskStripTags = []string{stripTag} })
	v1 := askShapeRouter(t, func(c *SmartRouterConfig) { c.Classifier = smartClassifierV1 })
	wrapped := floorCauseRequest("<"+stripTag+">"+strings.Repeat("x", 500)+"</"+stripTag+">fix the bug in parse.go", nil)
	tests := []struct {
		rt         *smartRouter
		req        map[string]any
		name       string
		wantIntent string
		wantBytes  int
	}{
		{name: "v2 counts the ask after stripping", rt: strip, req: wrapped, wantIntent: "debug", wantBytes: len("fix the bug in parse.go")},
		{name: "v2 without strip counts the wrapper", rt: askShapeRouter(t, nil), req: wrapped, wantIntent: "debug", wantBytes: len("<"+stripTag+">") + 500 + len("</"+stripTag+">fix the bug in parse.go")},
		{name: "v1 has no intent", rt: v1, req: floorCauseRequest(askShapeTrivial, nil), wantIntent: "", wantBytes: len(askShapeTrivial)},
		{name: "no user text has no ask", rt: strip, req: map[string]any{"messages": []any{}}, wantIntent: "", wantBytes: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := classifySmart(tc.rt, tc.req, cacheEndpointChat)
			assert.Equal(t, tc.wantIntent, got.intent)
			assert.Equal(t, tc.wantBytes, got.askBytes)
		})
	}
}

func TestRouterAskMetric(t *testing.T) {
	t.Parallel()
	s := newRouterStats()
	var nilStats *routerStats
	nilStats.addAsk(routerAskKey{})
	assert.Empty(t, nilStats.askSnapshot())
	assert.Empty(t, s.askSnapshot(), "no series before the first attempt")
	k := routerAskKey{router: "auto", tier: "mid", intent: "edit", size: "lt1k"}
	s.addAsk(k)
	s.addAsk(k)
	assert.Equal(t, int64(2), s.askSnapshot()[k])
}

func TestRouterAskMetricExposition(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		plan     *routerPlan
		want     string
		wantNone bool
		attempt  int
	}{
		{name: "first attempt counts", plan: askMetricPlan("edit", "lt1k"), want: `llmgateway_router_ask_total{router="r",tier="t0",intent="edit",size="lt1k"} 1`},
		{name: "intent none", plan: askMetricPlan("none", "ge16k"), want: `llmgateway_router_ask_total{router="r",tier="t0",intent="none",size="ge16k"} 1`},
		{name: "later attempt counts nothing", plan: askMetricPlan("edit", "lt1k"), attempt: 1, wantNone: true},
		{name: "tierless router has no ask", plan: askMetricPlan("", ""), wantNone: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			g := newDecisionFixture(t, 3, "", okHandler).g
			g.cfg.Metrics = &MetricsConfig{Enabled: true}
			assert.NotContains(t, scrape(g), "llmgateway_router_ask_total", "no series before the first attempt")
			g.recordRouterAttempt(tc.plan, tc.attempt, cacheEndpointChat, nil)
			out := scrape(g)
			if tc.wantNone {
				assert.NotContains(t, out, "llmgateway_router_ask_total{")
				return
			}
			assert.Contains(t, out, tc.want)
			assert.NotContains(t, out, `llmgateway_router_ask_total{router="r",tier="t0",reason`)
			for _, line := range strings.Split(out, "\n") {
				if strings.HasPrefix(line, "llmgateway_router_ask_total{") {
					assert.NotContains(t, line, "reason=")
				}
			}
		})
	}
}

func askMetricPlan(intent, size string) *routerPlan {
	return &routerPlan{router: "r", reason: "score", startTier: "t0", askIntent: intent, askSize: size,
		entries: []routerPlanEntry{{tier: "t0"}, {tier: "t1"}}}
}

func TestAdminRouterAskShapeView(t *testing.T) {
	t.Parallel()
	off := false
	cfg := adminRouterTestConfig()
	cfg.SmartRouters["auto"].MaxTokensHints = &off
	cfg.SmartRouters["auto"].AskTextCap = 1024
	cfg.SmartRouters["auto"].MathStrict = true
	_, gw := newAdminGatewayHandle(t, cfg)
	views := gw.buildAdminRouterViews()
	require.Len(t, views, 2)
	var changed, plain int
	for _, v := range views {
		if !v.MaxTokensHints {
			changed++
			assert.Equal(t, 1024, v.AskTextCap)
			assert.True(t, v.MathStrict)
			continue
		}
		plain++
		assert.Zero(t, v.AskTextCap)
		assert.False(t, v.MathStrict)
	}
	assert.Equal(t, 1, changed)
	assert.Equal(t, 1, plain)
}

// jointLiveLongShare is the lower bound of the live requests whose ask is over askTextCap 1024:
// the ge16k size bucket alone, 1375 of 2960 on the busiest pod.
const jointLiveLongShare = 1375.0 / 2960.0

type jointCount struct{ n, t0, t1, t2, under, over, lost float64 }

func (c *jointCount) add(rank, minTier, maxTier, base int, weight float64) {
	c.n += weight
	switch rank {
	case 0:
		c.t0 += weight
	case 1:
		c.t1 += weight
	default:
		c.t2 += weight
	}
	if rank < minTier {
		c.under += weight
	}
	if rank > maxTier {
		c.over += weight
	}
	if rank < base {
		c.lost += weight
	}
}

func (c jointCount) row() string {
	pct := func(v float64) float64 { return 100 * v / c.n }
	return fmt.Sprintf("n=%-6.0f tiers=%4.1f/%4.1f/%4.1f under=%4.1f%% over=%4.1f%% belowOffOff=%4.1f%%",
		c.n, pct(c.t0), pct(c.t1), pct(c.t2), pct(c.under), pct(c.over), pct(c.lost))
}

var jointClasses = []string{"all turns", "new ask", "easy follow-up", "hard follow-up"}

func jointClassesOf(turn pinTurn) []string {
	switch {
	case turn.kind == "ask":
		return []string{"all turns", "new ask"}
	case turn.kind == "followup" && turn.minTier == 2:
		return []string{"all turns", "hard follow-up"}
	case turn.kind == "followup":
		return []string{"all turns", "easy follow-up"}
	}
	return []string{"all turns"}
}

// jointWrapped puts each ask beside filler, on alternating sides, so it is over the live cap.
func jointWrapped(asks []pinAsk) []pinAsk {
	out := make([]pinAsk, len(asks))
	for i, a := range asks {
		filler := longAskFillers[i%len(longAskFillers)].text
		if i%2 == 0 {
			a.text = filler + a.text
		} else {
			a.text = a.text + "\n\n" + filler
		}
		out[i] = a
	}
	return out
}

func jointLongAsks(t *testing.T) []pinAsk {
	t.Helper()
	var out []pinAsk
	for _, fx := range loadRouterFixturesGlob(t, evalLongAskGlob) {
		msgs, _ := fx.Request["messages"].([]any)
		require.Len(t, msgs, 1)
		msg, _ := msgs[0].(map[string]any)
		text, ok := msg["content"].(string)
		require.True(t, ok)
		out = append(out, pinAsk{text: text, minTier: fx.MinTier, maxTier: fx.MaxTier})
	}
	return out
}

type jointArm struct{ tail, pin bool }

var jointArms = []jointArm{{false, false}, {true, false}, {false, true}, {true, true}}

func jointReplay(t *testing.T, mins [3]int, arm jointArm, convs [][]pinTurn) []smartClassification {
	t.Helper()
	rt := pinRouter(t, mins, func(c *SmartRouterSessionConfig) { c.PinIgnoresMargin = &arm.pin })
	rt.askTextCap, rt.askTextTail = longAskLiveCap, arm.tail
	var out []smartClassification
	for _, conv := range convs {
		ranks, _ := pinReplay(rt, conv)
		out = append(out, ranks...)
	}
	return out
}

// TestRouterJointTailPinReport logs the four on/off pairs of askTextTail and session.pinIgnoresMargin.
// It replays 600 conversations per set, so it runs only with ROUTER_JOINT_REPORT set.
func TestRouterJointTailPinReport(t *testing.T) {
	t.Parallel()
	if os.Getenv("ROUTER_JOINT_REPORT") == "" {
		t.Skip("set ROUTER_JOINT_REPORT=1 for the report")
	}
	older := pinAsks(t)
	sets := []struct {
		name  string
		convs [][]pinTurn
	}{
		{"short asks", pinConversationsFrom(older, 600)},
		{"wrapped asks", pinConversationsFrom(jointWrapped(older), 600)},
		{"long-ask set", pinConversationsFrom(jointLongAsks(t), 600)},
	}
	weights := map[string]float64{"short asks": 1 - jointLiveLongShare, "wrapped asks": jointLiveLongShare}
	for _, l := range evalLayouts {
		var b strings.Builder
		weighted := map[jointArm]map[string]*jointCount{}
		for _, set := range sets {
			var turns []pinTurn
			for _, conv := range set.convs {
				turns = append(turns, conv...)
			}
			base := jointReplay(t, l.mins, jointArms[0], set.convs)
			for _, arm := range jointArms {
				got := jointReplay(t, l.mins, arm, set.convs)
				require.Len(t, got, len(turns))
				tally := map[string]*jointCount{}
				if weighted[arm] == nil {
					weighted[arm] = map[string]*jointCount{}
				}
				for i, turn := range turns {
					for _, name := range jointClassesOf(turn) {
						if tally[name] == nil {
							tally[name] = &jointCount{}
						}
						tally[name].add(got[i].rank, turn.minTier, turn.maxTier, base[i].rank, 1)
						if w, ok := weights[set.name]; ok {
							if weighted[arm][name] == nil {
								weighted[arm][name] = &jointCount{}
							}
							weighted[arm][name].add(got[i].rank, turn.minTier, turn.maxTier, base[i].rank, w)
						}
					}
				}
				for _, name := range jointClasses {
					require.NotNil(t, tally[name], name)
					fmt.Fprintf(&b, "  %-13s tail=%-5t pin=%-5t %-15s %s\n", set.name, arm.tail, arm.pin, name, tally[name].row())
				}
			}
		}
		for _, arm := range jointArms {
			for _, name := range jointClasses {
				fmt.Fprintf(&b, "  %-13s tail=%-5t pin=%-5t %-15s %s\n", "live-weighted", arm.tail, arm.pin, name, weighted[arm][name].row())
			}
		}
		t.Logf("layout %s:\n%s", l.name, b.String())
	}
}

const shadowCodeAsk = "```go\nfunc f() {}\n```\ndebug this exception and refactor"

func zeroCodeShadow() *SmartRouterWeights {
	zero := 0
	return &SmartRouterWeights{Code: &zero}
}

func TestClassifySmart_ShadowRank(t *testing.T) {
	t.Parallel()
	live := newClassifyTestRouter(t, nil)
	if c := classifySmart(live, chatMsgs(msg("user", shadowCodeAsk)), cacheEndpointChat); c.shadowRank != -1 || c.rank != 1 {
		t.Errorf("no shadowWeights: rank=%d shadow=%d, want 1 and -1", c.rank, c.shadowRank)
	}

	rt := newClassifyTestRouter(t, func(c *SmartRouterConfig) { c.ShadowWeights = zeroCodeShadow() })
	c := classifySmart(rt, chatMsgs(msg("user", shadowCodeAsk)), cacheEndpointChat)
	if c.rank != 1 || c.shadowRank != 0 {
		t.Errorf("rank=%d shadow=%d, want live 1 and shadow 0", c.rank, c.shadowRank)
	}

	c = classifySmart(rt, chatMsgs(msg("user", strongAsk)), cacheEndpointChat)
	if c.rank != 2 || c.shadowRank != 2 {
		t.Errorf("reasoning floor must apply to the shadow: rank=%d shadow=%d, want 2 and 2", c.rank, c.shadowRank)
	}

	c = classifySmart(rt, map[string]any{"messages": []any{msg("assistant", "x")}}, cacheEndpointChat)
	if c.shadowRank != c.rank {
		t.Errorf("no user text: shadow=%d, want it equal to rank %d", c.shadowRank, c.rank)
	}
}

func TestClassifySmart_ShadowKeepsLiveResultIdentical(t *testing.T) {
	t.Parallel()
	plain := newClassifyTestRouter(t, nil)
	shadowed := newClassifyTestRouter(t, func(c *SmartRouterConfig) { c.ShadowWeights = zeroCodeShadow() })
	for _, text := range []string{shadowCodeAsk, strongAsk, "hello", ""} {
		req := chatMsgs(msg("user", text))
		r1, w1, t1, i1 := classifySmartRequest(plain, req, cacheEndpointChat)
		r2, w2, t2, i2 := classifySmartRequest(shadowed, req, cacheEndpointChat)
		if r1 != r2 || w1 != w2 || t1 != t2 || i1 != i2 {
			t.Errorf("text %q: live result changed with shadowWeights: (%d,%s,%v) vs (%d,%s,%v)", text, r1, w1, i1, r2, w2, i2)
		}
	}
}

func TestCompileSmartRouter_ShadowWeightsValidated(t *testing.T) {
	t.Parallel()
	tooBig := 5000
	_, err := compileSmartRouter("auto", &SmartRouterConfig{Tiers: smartTestTiers(), ShadowWeights: &SmartRouterWeights{Code: &tooBig}}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "shadowWeights")
}

func TestPlanSmartRouter_ShadowNeverChangesRouting(t *testing.T) {
	withShadow, rtShadow := planTestGateway(t, func(c *Config) { c.SmartRouters[routerName].ShadowWeights = zeroCodeShadow() })
	without, rtPlain := planTestGateway(t, nil)
	for _, text := range []string{shadowCodeAsk, strongAsk, "hello"} {
		a, err := withShadow.planSmartRouter(context.Background(), rtShadow, userReq(text), cacheEndpointChat, nil, &group{}, nil)
		require.NoError(t, err)
		b, err := without.planSmartRouter(context.Background(), rtPlain, userReq(text), cacheEndpointChat, nil, &group{}, nil)
		require.NoError(t, err)
		assert.Equal(t, b.startTier, a.startTier, text)
		assert.Equal(t, b.reason, a.reason, text)
		require.Len(t, a.entries, len(b.entries), text)
		for i := range a.entries {
			assert.Equal(t, b.entries[i].cand.canonical, a.entries[i].cand.canonical, text)
			assert.Equal(t, b.entries[i].tier, a.entries[i].tier, text)
		}
	}
	p, err := withShadow.planSmartRouter(context.Background(), rtShadow, userReq(shadowCodeAsk), cacheEndpointChat, nil, &group{}, nil)
	require.NoError(t, err)
	assert.Equal(t, "t1", p.startTier)
	assert.Equal(t, "t0", p.shadowTier)
}

func shadowTestGateway(t *testing.T, statuses [3]int, redisAddr string) (func(string) int, *Gateway) {
	t.Helper()
	cfg, closeAll := routerSharedConfig(statuses, redisAddr, true)
	t.Cleanup(closeAll)
	cfg.SmartRouters[routerName].ShadowWeights = zeroCodeShadow()
	return syncRouterGateway(t, cfg)
}

func TestRouterShadow_MatrixCountsAgreementAndDisagreement(t *testing.T) {
	chat, gw := shadowTestGateway(t, [3]int{200, 200, 200}, "")
	require.Equal(t, 200, chat("hello"))
	require.Equal(t, 200, chat("hello"))
	require.Equal(t, 200, chat(shadowCodeAsk))

	v := routerView(t, gw)
	assert.True(t, v.ShadowEnabled)
	assert.Equal(t, statsScopeInstance, v.Stats.Scope)
	assert.Equal(t, []adminRouterShadowView{
		{Live: "t0", Shadow: "t0", Count: 2},
		{Live: "t1", Shadow: "t0", Count: 1},
	}, v.Stats.Shadow)
}

func TestRouterShadow_NoShadowConfiguredRecordsNothing(t *testing.T) {
	cfg, closeAll := routerSharedConfig([3]int{200, 200, 200}, "", true)
	defer closeAll()
	chat, gw := syncRouterGateway(t, cfg)
	require.Equal(t, 200, chat(shadowCodeAsk))

	v := routerView(t, gw)
	assert.False(t, v.ShadowEnabled)
	assert.Empty(t, v.Stats.Shadow)
	assert.Empty(t, gw.routerStats.shadow)
}

func TestRouterOutcomes_OkEscalatedError(t *testing.T) {
	chat, gw := shadowTestGateway(t, [3]int{200, 200, 200}, "")
	require.Equal(t, 200, chat("hello"))
	assert.Equal(t, []adminRouterOutcomeView{{Tier: "t0", Reason: "score", Outcome: "ok", Count: 1}}, routerView(t, gw).Stats.Outcomes)

	chat, gw = shadowTestGateway(t, [3]int{503, 200, 200}, "")
	require.Equal(t, 200, chat("hello"))
	assert.Equal(t, []adminRouterOutcomeView{{Tier: "t0", Reason: "score", Outcome: "escalated", Count: 1}}, routerView(t, gw).Stats.Outcomes)

	chat, gw = shadowTestGateway(t, [3]int{503, 503, 503}, "")
	require.NotEqual(t, 200, chat("hello"))
	assert.Equal(t, []adminRouterOutcomeView{{Tier: "t0", Reason: "score", Outcome: "error", Count: 1}}, routerView(t, gw).Stats.Outcomes)
}

func TestRouterOutcomes_NonRetryableClientErrorCountsAsError(t *testing.T) {
	chat, gw := shadowTestGateway(t, [3]int{400, 200, 200}, "")
	require.NotEqual(t, 200, chat("hello"))
	assert.Equal(t, []adminRouterOutcomeView{{Tier: "t0", Reason: "score", Outcome: "error", Count: 1}}, routerView(t, gw).Stats.Outcomes)
}

func TestRouterShadowAndOutcomes_SharedAcrossInstances(t *testing.T) {
	ln := newBehavioralRedisServer(t)
	chatA, _ := shadowTestGateway(t, [3]int{200, 503, 200}, ln.Addr().String())
	_, gwB := shadowTestGateway(t, [3]int{200, 200, 200}, ln.Addr().String())
	require.Equal(t, 200, chatA(shadowCodeAsk))

	v := routerView(t, gwB)
	assert.Equal(t, statsScopeShared, v.Stats.Scope)
	assert.Equal(t, []adminRouterShadowView{{Live: "t1", Shadow: "t0", Count: 1}}, v.Stats.Shadow)
	assert.Equal(t, []adminRouterOutcomeView{{Tier: "t1", Reason: "score", Outcome: "escalated", Count: 1}}, v.Stats.Outcomes)
}

func BenchmarkClassifySmart_Shadow(b *testing.B) {
	body := strings.Repeat("Please review this service and explain how the request path handles retries. ", 60)
	req := map[string]any{
		"messages": []any{
			msg("system", "You are a helpful assistant."),
			msg("user", "Earlier question about deployment."),
			msg("assistant", "Sure, here is how it works."),
			msg("user", []any{part("text", "text", body+"```go\nfunc main() {}\n```")}),
		},
		"tools": []any{map[string]any{"type": "function"}},
	}
	for _, shadow := range []bool{false, true} {
		name := "shadow_off"
		if shadow {
			name = "shadow_on"
		}
		b.Run(name, func(b *testing.B) {
			rt := newClassifyTestRouter(b, func(c *SmartRouterConfig) {
				if shadow {
					c.ShadowWeights = zeroCodeShadow()
				}
			})
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				classifySmart(rt, req, cacheEndpointChat)
			}
		})
	}
}
