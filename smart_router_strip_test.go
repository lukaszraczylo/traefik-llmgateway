package traefikllmgateway

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	stripTag = "system-reminder"
	// stripInjected stands for the project rules and skill lists an agent client injects next to the ask.
	stripInjected = "Codebase and user instructions are shown below. Follow the architecture and the design approach of the project.\n" +
		"```go\nfunc handler(w http.ResponseWriter, r *http.Request) { /* concurrency, mutex, goroutine */ }\n```\n" +
		"1. Refactor the module. 2. Optimize the query. 3. Analyze the migration and the latency. 4. Add tests.\n"
)

func TestSmartStripTags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
		tags []string
	}{
		{"no tags configured", "a <system-reminder>x</system-reminder> b", "a <system-reminder>x</system-reminder> b", nil},
		{"one block", "<system-reminder>x</system-reminder>fix it", "fix it", []string{stripTag}},
		{"block in the middle", "fix <system-reminder>x</system-reminder>it", "fix it", []string{stripTag}},
		{"two blocks", "<system-reminder>a</system-reminder>go<system-reminder>b</system-reminder>", "go", []string{stripTag}},
		{"attributes", "<system-reminder kind=\"x\">a</system-reminder>go", "go", []string{stripTag}},
		{"unclosed block stays", "fix <system-reminder>x", "fix <system-reminder>x", []string{stripTag}},
		{"longer tag name stays", "<system-reminder-x>a</system-reminder-x>go", "<system-reminder-x>a</system-reminder-x>go", []string{stripTag}},
		{"other tag stays", "<note>a</note>go", "<note>a</note>go", []string{stripTag}},
		{"two tags", "<a>1</a>x<b>2</b>", "x", []string{"a", "b"}},
		{"empty text", "", "", []string{stripTag}},
		{"only a block", "<system-reminder>x</system-reminder>", "", []string{stripTag}},
		{"block then a line break", "<system-reminder>x</system-reminder>\nfix it\n", "fix it\n", []string{stripTag}},
		{"opening at the end", "go <system-reminder", "go <system-reminder", []string{stripTag}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, smartStripTags(tc.in, tc.tags))
		})
	}
}

func TestCompileAskStripTags(t *testing.T) {
	t.Parallel()
	tooMany := make([]string, maxAskStripTags+1)
	for i := range tooMany {
		tooMany[i] = "t"
	}
	tests := []struct {
		name    string
		tags    []string
		wantErr bool
	}{
		{"none", nil, false},
		{"valid", []string{"system-reminder", "ide_opened_file", "ns:tag", "a1"}, false},
		{"empty name", []string{""}, true},
		{"leading digit", []string{"1a"}, true},
		{"angle bracket", []string{"<a>"}, true},
		{"space", []string{"a b"}, true},
		{"too long", []string{strings.Repeat("a", maxAskStripTagName+1)}, true},
		{"too many", tooMany, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := compileAskStripTags("r", tc.tags)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Len(t, got, len(tc.tags))
		})
	}
}

// stripWrap puts the injected block before the newest user text, the way an agent client does.
func stripWrap(req map[string]any) map[string]any {
	msgs, _ := req["messages"].([]any)
	for i := len(msgs) - 1; i >= 0; i-- {
		m, ok := msgs[i].(map[string]any)
		if !ok || m["role"] != "user" {
			continue
		}
		block := "<" + stripTag + ">\n" + stripInjected + "</" + stripTag + ">"
		switch c := m["content"].(type) {
		case string:
			m["content"] = block + "\n" + c
		case []any:
			hasText := false
			for _, p := range c {
				if pm, isMap := p.(map[string]any); isMap && (pm["type"] == "text" || pm["type"] == "input_text") {
					hasText = true
				}
			}
			if !hasText {
				return req
			}
			m["content"] = append([]any{map[string]any{"type": "text", "text": block}}, c...)
		}
		return req
	}
	return req
}

func TestSmartAskStripRoutesOnTheAsk(t *testing.T) {
	t.Parallel()
	for _, classifier := range []string{smartClassifierV1, smartClassifierV2} {
		for _, l := range evalLayouts {
			plain := evalRouter(t, l.mins, classifier)
			strip := evalRouter(t, l.mins, classifier)
			strip.askStrip = []string{stripTag}
			ask := "Fix the typo in README.md"
			want := classifySmart(plain, floorCauseRequest(ask, nil), cacheEndpointChat)
			wrapped := stripWrap(floorCauseRequest(ask, nil))
			off := classifySmart(plain, wrapped, cacheEndpointChat)
			on := classifySmart(strip, wrapped, cacheEndpointChat)
			assert.Equal(t, want.rank, on.rank, "%s %s: stripped rank equals the bare ask", classifier, l.name)
			assert.Equal(t, want.score, on.score, "%s %s: stripped score equals the bare ask", classifier, l.name)
			assert.GreaterOrEqual(t, off.rank, on.rank, "%s %s: the wrapper never lowers the rank when off", classifier, l.name)
		}
	}
}

func TestSmartAskStripKeepsRealAsk(t *testing.T) {
	t.Parallel()
	rt := evalRouter(t, evalLayouts[0].mins, smartClassifierV2)
	rt.askStrip = []string{stripTag}
	reminderOnly := map[string]any{"model": "smart/auto", "messages": []any{
		map[string]any{"role": "user", "content": "Design a distributed consensus protocol with proofs of safety and liveness."},
		map[string]any{"role": "assistant", "content": "ok"},
		map[string]any{"role": "user", "content": "<" + stripTag + ">" + stripInjected + "</" + stripTag + ">"},
	}}
	f := extractSmartV2Strip(reminderOnly, cacheEndpointChat, rt.askStrip)
	assert.True(t, f.found)
	assert.Contains(t, f.ask, "consensus", "a message that only holds a block is skipped, so the earlier ask stays")
	unclosed := floorCauseRequest("Explain <"+stripTag+"> handling in the parser", nil)
	g := extractSmartV2Strip(unclosed, cacheEndpointChat, rt.askStrip)
	assert.Contains(t, g.ask, stripTag, "an unclosed tag in the user's own words stays")
}

func TestRouterAskStripEval(t *testing.T) {
	t.Parallel()
	for _, l := range evalLayouts {
		t.Run(l.name, func(t *testing.T) {
			var b strings.Builder
			for _, s := range topSets(t) {
				base := evalRouter(t, l.mins, smartClassifierV2)
				strip := evalRouter(t, l.mins, smartClassifierV2)
				strip.askStrip = []string{stripTag}
				var n, topBase, topWrapped, topStrip, mismatch int
				for _, fx := range s.fixtures {
					if strings.Contains(fx.Notes, evalSessionNote) {
						continue
					}
					n++
					b0 := classifySmart(base, fx.Request, fx.endpoint())
					wrapped := stripWrap(topCloneRequest(t, fx.Request))
					b1 := classifySmart(base, wrapped, fx.endpoint())
					b2 := classifySmart(strip, wrapped, fx.endpoint())
					topBase += boolInt(b0.rank == topRank)
					topWrapped += boolInt(b1.rank == topRank)
					topStrip += boolInt(b2.rank == topRank)
					if b2.rank != b0.rank {
						mismatch++
						t.Errorf("%s %s: stripped rank %d, bare rank %d", s.name, fx.ID, b2.rank, b0.rank)
					}
				}
				fmt.Fprintf(&b, "  %-9s n=%-3d top: bare=%-3d wrapped=%-3d wrapped+strip=%-3d rankMismatch=%d\n", s.name, n, topBase, topWrapped, topStrip, mismatch)
			}
			t.Logf("layout %v ask-strip eval:\n%s", l.mins, b.String())
		})
	}
}
