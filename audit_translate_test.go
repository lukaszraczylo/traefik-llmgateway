package traefikllmgateway

import (
	"encoding/json"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func auditJSON(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(s), &m))
	return m
}

func TestAuditMergeToolRunsAllocatesLinearly(t *testing.T) {
	const n = 20000
	const msg = `{"role":"user","content":[{"type":"tool_result"}]}`
	req := auditJSON(t, `{"messages":[`+strings.Repeat(msg+",", n-1)+msg+`]}`)
	msgs, _ := req["messages"].([]any)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	out := mergeToolRuns(msgs)
	runtime.ReadMemStats(&after)

	require.Len(t, out, 1)
	merged, _ := out[0].(map[string]any)
	assert.Len(t, merged["content"], n)
	// A copy per merge allocates gigabytes here; one copy per run stays in a few MiB.
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(64<<20))
}

func TestAuditMergeToolRunsLeavesClientRequestUnchanged(t *testing.T) {
	result := func(id string) any { return map[string]any{"type": "tool_result", "tool_use_id": id} }
	// Spare capacity makes an append into a client slice visible.
	spare := func(id string) []any { return append(make([]any, 0, 8), result(id)) }
	text := map[string]any{"role": "assistant", "content": "between"}

	var msgs []any
	var contents [][]any
	for _, id := range []string{"a", "b", "c", "", "d", "e", "f"} {
		if id == "" {
			msgs = append(msgs, text)
			continue
		}
		c := spare(id)
		contents = append(contents, c)
		msgs = append(msgs, map[string]any{"role": "user", "content": c})
	}

	ids := func(out []any) []string {
		var got []string
		for _, m := range out {
			msg, _ := m.(map[string]any)
			blocks, _ := msg["content"].([]any)
			s := ""
			for _, b := range blocks {
				block, _ := b.(map[string]any)
				id, _ := block["tool_use_id"].(string)
				s += id
			}
			got = append(got, s)
		}
		return got
	}

	first := mergeToolRuns(msgs)
	second := mergeToolRuns(msgs)
	assert.Equal(t, []string{"abc", "", "def"}, ids(first))
	assert.Equal(t, []string{"abc", "", "def"}, ids(second))
	for _, c := range contents {
		require.Len(t, c, 1)
		assert.Nil(t, c[:2][1], "appended into a client slice")
	}
	for _, m := range msgs {
		msg, _ := m.(map[string]any)
		if msg["role"] == "user" {
			assert.Len(t, msg["content"], 1)
		}
	}
}

func TestAuditToolChoiceNameNotAString(t *testing.T) {
	for _, name := range []string{`{}`, `[]`, `5`, `null`} {
		req := auditJSON(t, `{"model":"x","messages":[],"tools":[{"name":`+name+`}],"tool_choice":{"type":"tool","name":`+name+`}}`)
		var out map[string]any
		var dropped []string
		require.NotPanics(t, func() {
			var err error
			out, dropped, err = openAIRequestFromAnthropic(req)
			require.NoError(t, err)
		}, name)
		assert.Len(t, out["tools"], 1, "the tool itself is still sent")
		assert.NotContains(t, out, "tool_choice", name)
		assert.Contains(t, dropped, "tool_choice:", name)
	}
}

func TestAuditDroppedFieldNamesAreShortened(t *testing.T) {
	long := strings.Repeat("k", 100_000)
	req := auditJSON(t, `{"model":"x","tools":[{"type":"`+long+`"}],"tool_choice":{"type":"tool","name":"`+long+`"},`+
		`"messages":[{"role":"user","content":[{"type":"`+long+`"},`+
		`{"type":"tool_result","content":[{"type":"image","source":{"type":"`+long+`"}}]}]}]}`)
	_, dropped, err := openAIRequestFromAnthropic(req)
	require.NoError(t, err)
	require.Len(t, dropped, 4)
	for _, field := range dropped {
		assert.LessOrEqual(t, len(field), maxRefusedModelChars+len("..."))
	}
}

// dribbleReader returns at most step bytes on each Read.
type dribbleReader struct {
	s    string
	step int
}

func (r *dribbleReader) Read(p []byte) (int, error) {
	if r.s == "" {
		return 0, io.EOF
	}
	n := min(r.step, len(r.s), len(p))
	copy(p, r.s[:n])
	r.s = r.s[n:]
	return n, nil
}

func TestAuditReadSSEDribbledLineEndings(t *testing.T) {
	const stream = "data: one\r\ndata: two\r\rdata: three\n\nevent: e\rdata: four\r\n\r\ndata: five\r"
	for step := 1; step <= len(stream); step++ {
		var got []string
		err := readSSE(&dribbleReader{stream, step}, func(ev sseEvent) error {
			got = append(got, ev.event+"|"+string(ev.data))
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, []string{"|one\ntwo", "|three", "e|four", "|five"}, got, "step %d", step)
	}
}

func TestAuditReadSSEDribbledLongLineIsLinear(t *testing.T) {
	line := "data: " + strings.Repeat("a", 1<<20) + "\n\n"
	start := time.Now()
	size := 0
	require.NoError(t, readSSE(&dribbleReader{line, 16}, func(ev sseEvent) error {
		size = len(ev.data)
		return nil
	}))
	assert.Equal(t, 1<<20, size)
	// A rescan from the start on each read takes over 8s here.
	assert.Less(t, time.Since(start), 3*time.Second)
}
