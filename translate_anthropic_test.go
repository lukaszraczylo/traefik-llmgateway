package traefikllmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// goldenTestdataDir is where every fixture this file walks lives.
const goldenTestdataDir = "testdata/anthropic"

// goldenGatewayModel and goldenCreated are the fixed model/created values
// every response- and stream-translation golden fixture's "_want.json"
// bakes in — openAIResponseFromAnthropic and newAnthropicStreamState both
// take these as caller-supplied parameters (Anthropic's own wire formats
// carry neither), so the golden tests must supply the same fixed values
// the "_want.json" files were written against.
const (
	goldenGatewayModel = "gw-anthropic-model"
	goldenCreated      = int64(1734000000)
)

// normalizeJSON round-trips b through json.Unmarshal into a generic
// map[string]any (or []any), so a comparison via reflect.DeepEqual is not
// tripped up by Go-native numeric types (int64, e.g.) that differ from
// the float64 every JSON number decodes to — both v and w.json.Unmarshal
// output use the same generic decode, so both land on float64 either way.
func normalizeJSON(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("normalizeJSON: marshal: %v", err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("normalizeJSON: unmarshal: %v", err)
	}
	return out
}

// readGoldenJSON reads and json.Unmarshals name (relative to
// testdata/anthropic) into a fresh map[string]any.
func readGoldenJSON(t *testing.T, name string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(goldenTestdataDir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	return m
}

// wantErrFixture is the shape a "{name}_wanterr.json" fixture decodes
// into: a substring the produced *translateError.Error() must contain,
// and whether it must set notSupported.
type wantErrFixture struct {
	ErrContains  string `json:"errContains"`
	NotSupported bool   `json:"notSupported"`
}

// assertTranslateError asserts err is a *translateError matching want.
func assertTranslateError(t *testing.T, err error, want wantErrFixture) {
	t.Helper()
	if err == nil {
		t.Fatalf("want a *translateError containing %q, got nil", want.ErrContains)
	}
	var terr *translateError
	if !errors.As(err, &terr) {
		t.Fatalf("err = %v (%T), want *translateError", err, err)
	}
	if !strings.Contains(terr.Error(), want.ErrContains) {
		t.Errorf("error message = %q, want it to contain %q", terr.Error(), want.ErrContains)
	}
	if terr.notSupported != want.NotSupported {
		t.Errorf("notSupported = %v, want %v", terr.notSupported, want.NotSupported)
	}
}

// TestAnthropicRequestGolden walks every "chat_*_in.json" fixture under
// testdata/anthropic, translating it via anthropicRequestFromOpenAI, and
// asserts the result against the sibling "_want.json" fixture (a
// successful translation) or "_wanterr.json" fixture (a *translateError),
// whichever is present — exactly one of the two exists per fixture.
func TestAnthropicRequestGolden(t *testing.T) {
	entries, err := os.ReadDir(goldenTestdataDir)
	if err != nil {
		t.Fatalf("read testdata dir: %v", err)
	}

	var names []string
	for _, e := range entries {
		if n, ok := strings.CutSuffix(e.Name(), "_in.json"); ok && strings.HasPrefix(n, "chat_") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		t.Fatalf("no chat_*_in.json fixtures found under %s", goldenTestdataDir)
	}

	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			in := readGoldenJSON(t, name+"_in.json")

			got, err := anthropicRequestFromOpenAI(in)

			wantErrPath := filepath.Join(goldenTestdataDir, name+"_wanterr.json")
			if _, statErr := os.Stat(wantErrPath); statErr == nil {
				var want wantErrFixture
				b, rerr := os.ReadFile(wantErrPath)
				if rerr != nil {
					t.Fatalf("read %s: %v", wantErrPath, rerr)
				}
				if uerr := json.Unmarshal(b, &want); uerr != nil {
					t.Fatalf("decode %s: %v", wantErrPath, uerr)
				}
				assertTranslateError(t, err, want)
				return
			}

			if err != nil {
				t.Fatalf("anthropicRequestFromOpenAI: %v", err)
			}
			want := readGoldenJSON(t, name+"_want.json")
			gotN := normalizeJSON(t, got)
			wantN := normalizeJSON(t, want)
			if !reflect.DeepEqual(gotN, wantN) {
				gotB, _ := json.MarshalIndent(gotN, "", "  ")
				wantB, _ := json.MarshalIndent(wantN, "", "  ")
				t.Errorf("anthropicRequestFromOpenAI(%s) mismatch:\ngot:\n%s\nwant:\n%s", name, gotB, wantB)
			}
		})
	}
}

// TestAnthropicResponseGolden walks every "resp_*_in.json" fixture,
// translating it via openAIResponseFromAnthropic with the fixed
// goldenGatewayModel/goldenCreated, and asserts the result against the
// sibling "_want.json" fixture.
func TestAnthropicResponseGolden(t *testing.T) {
	entries, err := os.ReadDir(goldenTestdataDir)
	if err != nil {
		t.Fatalf("read testdata dir: %v", err)
	}

	var names []string
	for _, e := range entries {
		if n, ok := strings.CutSuffix(e.Name(), "_in.json"); ok && strings.HasPrefix(n, "resp_") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		t.Fatalf("no resp_*_in.json fixtures found under %s", goldenTestdataDir)
	}

	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			body, err := os.ReadFile(filepath.Join(goldenTestdataDir, name+"_in.json"))
			if err != nil {
				t.Fatalf("read %s_in.json: %v", name, err)
			}

			got, _, err := openAIResponseFromAnthropic(body, goldenGatewayModel, goldenCreated)
			if err != nil {
				t.Fatalf("openAIResponseFromAnthropic: %v", err)
			}

			want := readGoldenJSON(t, name+"_want.json")
			gotN := normalizeJSON(t, got)
			wantN := normalizeJSON(t, want)
			if !reflect.DeepEqual(gotN, wantN) {
				gotB, _ := json.MarshalIndent(gotN, "", "  ")
				wantB, _ := json.MarshalIndent(wantN, "", "  ")
				t.Errorf("openAIResponseFromAnthropic(%s) mismatch:\ngot:\n%s\nwant:\n%s", name, gotB, wantB)
			}
		})
	}
}

// streamUsageFixture is the shape a "{name}_usage.json" fixture decodes
// into: the prompt/completion totals anthropicStreamState.usage() must
// report once every event in the sibling ".sse" fixture has been
// translated.
type streamUsageFixture struct {
	Prompt     int64 `json:"prompt"`
	Completion int64 `json:"completion"`
}

// runStreamGolden translates every event in testdata/anthropic/{name}.sse
// through a fresh anthropicStreamState, in order, and asserts the
// flattened list of emitted chunks against "{name}_want.json" and the
// final usage() against "{name}_usage.json".
func runStreamGolden(t *testing.T, name string) {
	t.Helper()

	f, err := os.Open(filepath.Join(goldenTestdataDir, name+".sse"))
	if err != nil {
		t.Fatalf("open %s.sse: %v", name, err)
	}
	defer f.Close() //nolint:errcheck

	st := newAnthropicStreamState(goldenGatewayModel, goldenCreated)
	var got []any
	terminalErr := readSSE(f, func(ev sseEvent) error {
		chunks, terr := st.translate(ev)
		for _, c := range chunks {
			var v any
			if uerr := json.Unmarshal(c, &v); uerr != nil {
				t.Fatalf("translate(%s) produced invalid JSON: %v (%s)", ev.event, uerr, c)
			}
			got = append(got, v)
		}
		return terr
	})
	if terminalErr != nil {
		t.Fatalf("readSSE/translate(%s): %v", name, terminalErr)
	}

	wantBytes, err := os.ReadFile(filepath.Join(goldenTestdataDir, name+"_want.json"))
	if err != nil {
		t.Fatalf("read %s_want.json: %v", name, err)
	}
	var want []any
	if uerr := json.Unmarshal(wantBytes, &want); uerr != nil {
		t.Fatalf("decode %s_want.json: %v", name, uerr)
	}

	if !reflect.DeepEqual(got, want) {
		gotB, _ := json.MarshalIndent(got, "", "  ")
		wantB, _ := json.MarshalIndent(want, "", "  ")
		t.Errorf("translate(%s) chunk list mismatch:\ngot:\n%s\nwant:\n%s", name, gotB, wantB)
	}

	usageBytes, err := os.ReadFile(filepath.Join(goldenTestdataDir, name+"_usage.json"))
	if err != nil {
		t.Fatalf("read %s_usage.json: %v", name, err)
	}
	var wantUsage streamUsageFixture
	if err := json.Unmarshal(usageBytes, &wantUsage); err != nil {
		t.Fatalf("decode %s_usage.json: %v", name, err)
	}
	if gotUsage := st.usage(); gotUsage.prompt != wantUsage.Prompt || gotUsage.completion != wantUsage.Completion {
		t.Errorf("usage() = %+v, want {prompt:%d completion:%d}", gotUsage, wantUsage.Prompt, wantUsage.Completion)
	}
}

// TestAnthropicStreamGolden_Text covers a text-only stream: role chunk,
// two content deltas, a finish chunk mapped from end_turn, with a ping
// and a content_block_start/stop interspersed that must produce nothing.
func TestAnthropicStreamGolden_Text(t *testing.T) {
	runStreamGolden(t, "stream_text")
}

// TestAnthropicStreamGolden_ToolUse covers a tool_use stream: role chunk,
// a tool_calls-start chunk, two input_json_delta argument fragments, and
// a finish chunk mapped from tool_use.
func TestAnthropicStreamGolden_ToolUse(t *testing.T) {
	runStreamGolden(t, "stream_tooluse")
}

// TestAnthropicStreamGolden_TextThenTool covers a text block followed by
// a tool_use block (Anthropic content-block index 0 then 1) and proves
// the emitted tool_calls[0].index is the 0-based tool-call ordinal (0),
// not the raw Anthropic content-block index (1) — review fix: OpenAI's
// contract requires tool_calls[].index to be contiguous from 0 over the
// tool-call array, regardless of how many non-tool_use blocks preceded it.
func TestAnthropicStreamGolden_TextThenTool(t *testing.T) {
	runStreamGolden(t, "stream_text_then_tool")
}

// TestAnthropicStreamState_ErrorEvent proves an "error" SSE event
// translates to one OpenAI-shaped {"error":{...}} chunk and a non-nil
// terminal error, per the stream mapping table's error row — built
// inline rather than as a golden fixture since it is the one case
// runStreamGolden's readSSE-drives-to-completion harness cannot express
// (the whole point is that translation stops here).
func TestAnthropicStreamState_ErrorEvent(t *testing.T) {
	st := newAnthropicStreamState(goldenGatewayModel, goldenCreated)
	ev := sseEvent{
		event: "error",
		data:  []byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`),
	}

	chunks, err := st.translate(ev)
	if err == nil {
		t.Fatalf("translate(error event): want a terminal error, got nil")
	}
	if len(chunks) != 1 {
		t.Fatalf("translate(error event) returned %d chunks, want 1", len(chunks))
	}

	var payload map[string]any
	if uerr := json.Unmarshal(chunks[0], &payload); uerr != nil {
		t.Fatalf("emitted error chunk is not valid JSON: %v (%s)", uerr, chunks[0])
	}
	errObj, ok := payload["error"].(map[string]any)
	if !ok {
		t.Fatalf("emitted error chunk missing \"error\" object: %s", chunks[0])
	}
	if errObj["message"] != "Overloaded" {
		t.Errorf("error.message = %v, want %q", errObj["message"], "Overloaded")
	}
	if errObj["type"] != "overloaded_error" {
		t.Errorf("error.type = %v, want %q", errObj["type"], "overloaded_error")
	}
}

// TestAnthropicStreamState_MalformedEventReturnsError proves a malformed
// (invalid-JSON) data payload on each recognized event type returns an
// error wrapping errUpstream, rather than being swallowed as (nil, nil) —
// review fix: a dropped input_json_delta would otherwise silently corrupt
// the client's reassembled tool-call arguments. The "error" event type
// itself already returned an error before this fix and is covered by
// TestAnthropicStreamState_ErrorEvent, not repeated here.
func TestAnthropicStreamState_MalformedEventReturnsError(t *testing.T) {
	const corrupt = `{"type":"message_start","message":{`

	for _, event := range []string{"message_start", "content_block_start", "content_block_delta", "message_delta"} {
		t.Run(event, func(t *testing.T) {
			st := newAnthropicStreamState(goldenGatewayModel, goldenCreated)
			chunks, err := st.translate(sseEvent{event: event, data: []byte(corrupt)})
			if err == nil {
				t.Fatalf("translate(%s, corrupt data): want error, got nil (chunks=%v)", event, chunks)
			}
			if !errors.Is(err, errUpstream) {
				t.Errorf("translate(%s, corrupt data): err = %v, want errors.Is(err, errUpstream)", event, err)
			}
			if len(chunks) != 0 {
				t.Errorf("translate(%s, corrupt data): chunks = %v, want none", event, chunks)
			}
		})
	}
}

// TestAnthropicListModels_404NotSpeciallyHandled proves listModels
// returns a plain *providerHTTPError on a 404 (an older Anthropic API
// version that predates the Models endpoint) rather than any special
// fallback — the registry, not this adapter, decides what to do with a
// provider's explicitly configured models on a listModels failure.
func TestAnthropicListModels_404NotSpeciallyHandled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"message":"not found"}}`))
	}))
	defer srv.Close()

	a, err := newAnthropicAdapter("p1", srv.URL, "sk-test")
	if err != nil {
		t.Fatalf("newAnthropicAdapter: %v", err)
	}

	_, err = a.listModels(context.Background())
	if err == nil {
		t.Fatalf("listModels: want error on 404, got nil")
	}
	var httpErr *providerHTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("err = %v (%T), want *providerHTTPError", err, err)
	}
	if httpErr.status != http.StatusNotFound {
		t.Errorf("status = %d, want 404", httpErr.status)
	}
}

// TestAnthropicAdapter_Embeddings_NotSupported proves embeddings never
// makes an upstream request and always returns a *translateError with
// notSupported set — the caller (Task 12) maps that to HTTP 501.
func TestAnthropicAdapter_Embeddings_NotSupported(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	a, err := newAnthropicAdapter("p1", srv.URL, "sk-test")
	if err != nil {
		t.Fatalf("newAnthropicAdapter: %v", err)
	}

	_, err = a.embeddings(context.Background(), httptest.NewRecorder(), map[string]any{"model": "claude-opus-5", "input": "hi"})
	var terr *translateError
	if !errors.As(err, &terr) {
		t.Fatalf("err = %v (%T), want *translateError", err, err)
	}
	if !terr.notSupported {
		t.Errorf("notSupported = false, want true")
	}
	if called {
		t.Errorf("embeddings made an upstream request, want none")
	}
}

// TestNewAnthropicAdapter_KeylessIsAConstructorError proves ruling (c):
// an empty resolved API key is a constructor error for anthropic-type
// providers, unlike the openai-type keyless ruling.
func TestNewAnthropicAdapter_KeylessIsAConstructorError(t *testing.T) {
	if _, err := newAnthropicAdapter("p1", "https://api.anthropic.com", ""); err == nil {
		t.Fatalf("newAnthropicAdapter: want error for empty API key, got nil")
	}
}

// TestAnthropicAdapter_InjectAuth proves injectAuth sets both the
// x-api-key and anthropic-version headers unconditionally.
func TestAnthropicAdapter_InjectAuth(t *testing.T) {
	a, err := newAnthropicAdapter("p1", "https://api.anthropic.com", "sk-test")
	if err != nil {
		t.Fatalf("newAnthropicAdapter: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	a.injectAuth(req)

	if got := req.Header.Get("x-api-key"); got != "sk-test" {
		t.Errorf("x-api-key = %q, want %q", got, "sk-test")
	}
	if got := req.Header.Get("anthropic-version"); got != anthropicAPIVersion {
		t.Errorf("anthropic-version = %q, want %q", got, anthropicAPIVersion)
	}
}

// TestAnthropicRequestFromOpenAI_MaxCompletionTokensPrecedence proves
// max_completion_tokens takes precedence over max_tokens when an OpenAI
// request sends both — the newer field wins.
func TestAnthropicRequestFromOpenAI_MaxCompletionTokensPrecedence(t *testing.T) {
	req := map[string]any{
		"model":                 "claude-opus-5",
		"messages":              []any{map[string]any{"role": "user", "content": "hi"}},
		"max_tokens":            float64(100),
		"max_completion_tokens": float64(200),
	}
	got, err := anthropicRequestFromOpenAI(req)
	if err != nil {
		t.Fatalf("anthropicRequestFromOpenAI: %v", err)
	}
	if got["max_tokens"] != int64(200) {
		t.Errorf("max_tokens = %v, want 200 (max_completion_tokens takes precedence)", got["max_tokens"])
	}
}

// TestIsTruthy pins isTruthy's truthy-only semantics (per its own doc
// comment): only a present AND non-empty value counts as "the client
// actually asked for this" — nil, false, 0, "", and an empty map/slice
// must not trip a truthy-only unsupported-field check.
func TestIsTruthy(t *testing.T) {
	cases := []struct {
		v    any
		name string
		want bool
	}{
		{name: "nil is falsy", v: nil, want: false},
		{name: "bool true is truthy", v: true, want: true},
		{name: "bool false is falsy", v: false, want: false},
		{name: "nonzero float64 is truthy", v: float64(1.5), want: true},
		{name: "zero float64 is falsy", v: float64(0), want: false},
		{name: "nonempty string is truthy", v: "x", want: true},
		{name: "empty string is falsy", v: "", want: false},
		{name: "nonempty map is truthy", v: map[string]any{"a": 1}, want: true},
		{name: "empty map is falsy", v: map[string]any{}, want: false},
		{name: "nonempty slice is truthy", v: []any{1}, want: true},
		{name: "empty slice is falsy", v: []any{}, want: false},
		{name: "an unrecognized non-nil type is conservatively truthy", v: 42, want: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, isTruthy(c.v))
		})
	}
}

// TestToFloat64 covers every numeric shape toFloat64 accepts — the normal
// post-json.Unmarshal float64, plus the Go-native int/int64/float32 shapes
// a test or hand-built request can supply — and the fallback for anything
// else.
func TestToFloat64(t *testing.T) {
	cases := []struct {
		v      any
		name   string
		want   float64
		wantOK bool
	}{
		{name: "float64", v: float64(3.5), want: 3.5, wantOK: true},
		{name: "float32", v: float32(2.5), want: 2.5, wantOK: true},
		{name: "int", v: int(7), want: 7, wantOK: true},
		{name: "int64", v: int64(9), want: 9, wantOK: true},
		{name: "unsupported type returns ok=false", v: "7", want: 0, wantOK: false},
		{name: "nil returns ok=false", v: nil, want: 0, wantOK: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := toFloat64(c.v)
			assert.Equal(t, c.wantOK, ok)
			assert.Equal(t, c.want, got)
		})
	}
}

// --- openAIRequestFromAnthropic / anthropicResponseFromOpenAI: the
// reverse-direction translators routes_messages.go uses (/v1/messages
// resolved to a non-anthropic-type provider) ---

// TestOpenAIRequestFromAnthropic_ToolResultBecomesToolMessage proves an
// assistant tool_use block becomes an OpenAI tool_calls[] entry (with its
// decoded "input" re-marshaled to a JSON string, matching OpenAI's
// arguments field) and a following user tool_result block becomes its
// own separate role:"tool" message — the mirror of
// anthropicRequestFromOpenAI's pendingToolResults collapse in the other
// direction.
func TestOpenAIRequestFromAnthropic_ToolResultBecomesToolMessage(t *testing.T) {
	req := map[string]any{
		"model": "claude-x",
		"messages": []any{
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": "call_1", "name": "get_weather", "input": map[string]any{"city": "London"}},
			}},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "call_1", "content": "sunny"},
			}},
		},
	}

	out, _, err := openAIRequestFromAnthropic(req)
	if err != nil {
		t.Fatalf("openAIRequestFromAnthropic: %v", err)
	}
	msgs, _ := out["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %v, want 2 (assistant tool_calls + tool result)", msgs)
	}
	assistant, _ := msgs[0].(map[string]any)
	toolCalls, _ := assistant["tool_calls"].([]any)
	if len(toolCalls) != 1 {
		t.Fatalf("assistant tool_calls = %v, want 1 entry", assistant["tool_calls"])
	}
	tc, _ := toolCalls[0].(map[string]any)
	fn, _ := tc["function"].(map[string]any)
	assert.Equal(t, "get_weather", fn["name"])
	assert.JSONEq(t, `{"city":"London"}`, fn["arguments"].(string))

	toolMsg, _ := msgs[1].(map[string]any)
	assert.Equal(t, "tool", toolMsg["role"])
	assert.Equal(t, "call_1", toolMsg["tool_call_id"])
	assert.Equal(t, "sunny", toolMsg["content"])
}

// TestOpenAIRequestFromAnthropic_SystemStringFoldedIntoMessages proves a
// plain-string Anthropic "system" field becomes a role:"system" message
// prepended ahead of the rest, and the Anthropic-only top-level "system"
// key never survives into the OpenAI-shaped output.
func TestOpenAIRequestFromAnthropic_SystemStringFoldedIntoMessages(t *testing.T) {
	req := map[string]any{
		"model":    "claude-x",
		"system":   "Be terse.",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}

	out, _, err := openAIRequestFromAnthropic(req)
	if err != nil {
		t.Fatalf("openAIRequestFromAnthropic: %v", err)
	}
	if _, ok := out["system"]; ok {
		t.Error(`out carries a "system" key; Anthropic's system field has no OpenAI equivalent and must be folded into messages[]`)
	}
	msgs, _ := out["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %v, want 2 (system + user)", msgs)
	}
	sysMsg, _ := msgs[0].(map[string]any)
	assert.Equal(t, "system", sysMsg["role"])
	assert.Equal(t, "Be terse.", sysMsg["content"])
}

// TestAnthropicResponseFromOpenAI_ToolCallsBecomeToolUseBlocks proves an
// OpenAI tool_calls[] entry becomes an Anthropic tool_use content block
// with its arguments STRING decoded back to a structured "input" value,
// stop_reason maps tool_calls -> tool_use, and the caller-supplied model
// (the client's own requested alias) is echoed into the response.
func TestAnthropicResponseFromOpenAI_ToolCallsBecomeToolUseBlocks(t *testing.T) {
	const body = `{"id":"chatcmpl-77","choices":[{"index":0,"message":{"content":null,"tool_calls":[{"id":"call_9","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`

	out, err := anthropicResponseFromOpenAI([]byte(body), "aliased/model")
	if err != nil {
		t.Fatalf("anthropicResponseFromOpenAI: %v", err)
	}
	assert.Equal(t, "aliased/model", out["model"])
	assert.Equal(t, "tool_use", out["stop_reason"])

	content, _ := out["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content = %v, want one tool_use block", out["content"])
	}
	block, _ := content[0].(map[string]any)
	assert.Equal(t, "tool_use", block["type"])
	assert.Equal(t, "get_weather", block["name"])
	assert.Equal(t, "call_9", block["id"])
	input, _ := block["input"].(map[string]any)
	assert.Equal(t, "Paris", input["city"])

	usageMap, _ := out["usage"].(map[string]any)
	assert.Equal(t, int64(3), usageMap["input_tokens"])
	assert.Equal(t, int64(2), usageMap["output_tokens"])
}

// TestAnthropicResponseFromOpenAI_PlainTextResponse proves the common
// case: a plain-text OpenAI response becomes a single Anthropic text
// content block with stop_reason "stop" -> "end_turn".
func TestAnthropicResponseFromOpenAI_PlainTextResponse(t *testing.T) {
	const body = `{"id":"chatcmpl-1","choices":[{"index":0,"message":{"content":"hi there"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`

	out, err := anthropicResponseFromOpenAI([]byte(body), "claude-x")
	if err != nil {
		t.Fatalf("anthropicResponseFromOpenAI: %v", err)
	}
	assert.Equal(t, "message", out["type"])
	assert.Equal(t, "assistant", out["role"])
	assert.Equal(t, "end_turn", out["stop_reason"])
	content, _ := out["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content = %v, want one text block", out["content"])
	}
	block, _ := content[0].(map[string]any)
	assert.Equal(t, "text", block["type"])
	assert.Equal(t, "hi there", block["text"])
}

// TestOpenAIContentPartFromAnthropicImage_RejectsNonBase64Source proves an
// Anthropic image block whose source is not base64-encoded (a URL-sourced
// image, which this translator does not support) returns a
// *translateError rather than silently dropping or mistranslating it.
func TestOpenAIContentPartFromAnthropicImage_RejectsNonBase64Source(t *testing.T) {
	_, err := openAIContentPartFromAnthropicImage(map[string]any{"source": map[string]any{"type": "url", "url": "https://example.com/x.png"}})
	if err == nil {
		t.Fatal("want an error for a non-base64 image source, got nil")
	}
	if _, ok := err.(*translateError); !ok {
		t.Errorf("err = %T, want *translateError", err)
	}
}

// TestOpenAIMessagesFromAnthropic_PreservesToolResultThenTextOrder is the
// regression for item 3 (IMPORTANT, 2026-08-22 review): a legal Anthropic
// user turn shaped [tool_result, text] must translate preserving that
// order — tool message first, then the content message — since OpenAI
// requires a role:"tool" message to directly follow the assistant
// message carrying the tool_calls it answers, with nothing in between.
// The previous version of this function always emitted every tool_result
// AFTER the combined content/tool_calls message regardless of its
// original position, which turned this exact shape into
// [assistant(tool_calls), user(text), tool(...)] — an OpenAI 400, since
// user(text) sits between the tool_calls and its answer.
func TestOpenAIMessagesFromAnthropic_PreservesToolResultThenTextOrder(t *testing.T) {
	content := []any{
		map[string]any{"type": "tool_result", "tool_use_id": "call_1", "content": "sunny"},
		map[string]any{"type": "text", "text": "thanks"},
	}

	out, _, err := openAIMessagesFromAnthropic("user", content)
	if err != nil {
		t.Fatalf("openAIMessagesFromAnthropic: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("messages = %v, want 2 (tool result, then text)", out)
	}

	first, _ := out[0].(map[string]any)
	if first["role"] != "tool" || first["tool_call_id"] != "call_1" {
		t.Errorf("messages[0] = %v, want the tool_result message FIRST, matching its original position", first)
	}

	second, _ := out[1].(map[string]any)
	if second["role"] != "user" {
		t.Errorf("messages[1] = %v, want the text-content message SECOND", second)
	}
	parts, _ := second["content"].([]any)
	if len(parts) != 1 {
		t.Fatalf("messages[1].content = %v, want one text part", second["content"])
	}
}

// TestOpenAIMessagesFromAnthropic_InterspersedToolResults proves the fix
// generalizes beyond one tool_result: [tool_result A, text, tool_result
// B] must translate to [tool(A), user(text), tool(B)] — each tool_result
// flushing whatever content/tool_calls had accumulated before it, not
// just the first one.
func TestOpenAIMessagesFromAnthropic_InterspersedToolResults(t *testing.T) {
	content := []any{
		map[string]any{"type": "tool_result", "tool_use_id": "call_A", "content": "a"},
		map[string]any{"type": "text", "text": "middle"},
		map[string]any{"type": "tool_result", "tool_use_id": "call_B", "content": "b"},
	}

	out, _, err := openAIMessagesFromAnthropic("user", content)
	if err != nil {
		t.Fatalf("openAIMessagesFromAnthropic: %v", err)
	}
	if len(out) != 3 {
		t.Fatalf("messages = %v, want 3 (tool A, text, tool B)", out)
	}
	m0, _ := out[0].(map[string]any)
	m1, _ := out[1].(map[string]any)
	m2, _ := out[2].(map[string]any)
	if m0["tool_call_id"] != "call_A" {
		t.Errorf("messages[0].tool_call_id = %v, want call_A", m0["tool_call_id"])
	}
	if m1["role"] != "user" {
		t.Errorf("messages[1].role = %v, want user (the interspersed text)", m1["role"])
	}
	if m2["tool_call_id"] != "call_B" {
		t.Errorf("messages[2].tool_call_id = %v, want call_B", m2["tool_call_id"])
	}
}

// TestOpenAIToolMessageFromAnthropic_PreservesIsError is the regression
// for item 11a and F4 (IMPORTANT/BLOCKING-adjacent, 2026-08-22/23
// review): Anthropic's tool_result.is_error has no native OpenAI
// tool-message field, so a prior version of this function silently
// dropped it — and a second prior version prefixed only a Go string,
// silently dropping the signal again for the array-content form Claude
// Code actually sends. All content shapes now normalize to a string
// (openAIToolResultContentString) before the "Error: " prefix applies,
// and an absent content becomes "" rather than the JSON null OpenAI
// rejects for a tool message.
func TestOpenAIToolMessageFromAnthropic_PreservesIsError(t *testing.T) {
	cases := []struct {
		content     any
		wantContent any
		name        string
		isError     bool
	}{
		{name: "string content with is_error prefixes Error:", content: "boom", isError: true, wantContent: "Error: boom"},
		{name: "string content without is_error is unchanged", content: "ok", isError: false, wantContent: "ok"},
		{name: "array-form content with is_error is normalized to a string and prefixed (F4)", content: []any{map[string]any{"type": "text", "text": "boom"}}, isError: true, wantContent: "Error: boom"},
		{name: "array-form content without is_error joins its text blocks (F4)", content: []any{map[string]any{"type": "text", "text": "part1"}, map[string]any{"type": "text", "text": "part2"}}, isError: false, wantContent: "part1part2"},
		{name: "absent content with is_error still prefixes onto an empty string, never null (F4)", content: nil, isError: true, wantContent: "Error: "},
		{name: "absent content without is_error is an empty string, never null (F4)", content: nil, isError: false, wantContent: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bm := map[string]any{"tool_use_id": "call_1", "is_error": tc.isError}
			if tc.content != nil {
				bm["content"] = tc.content
			}
			got := openAIToolMessageFromAnthropic(bm)
			assert.Equal(t, tc.wantContent, got["content"])
			if _, ok := got["content"].(string); !ok {
				t.Errorf("content = %#v (%T), want a string (OpenAI rejects a null/non-string tool message content)", got["content"], got["content"])
			}
		})
	}
}

// TestOpenAIRequestFromAnthropic_ThinkingFieldReportedAsDropped is the
// regression for item 11b (IMPORTANT, 2026-08-22 review): Anthropic's
// "thinking" (extended-thinking config) has no OpenAI equivalent.
// openAIRequestFromAnthropic must report it in its dropped-fields return
// rather than silently discarding it, so the caller (routes_messages.go's
// callTranslatedMessages) can log a warning instead of the drop being
// invisible.
func TestOpenAIRequestFromAnthropic_ThinkingFieldReportedAsDropped(t *testing.T) {
	req := map[string]any{
		"model":    "claude-x",
		"thinking": map[string]any{"type": "enabled", "budget_tokens": float64(1024)},
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}

	_, dropped, err := openAIRequestFromAnthropic(req)
	if err != nil {
		t.Fatalf("openAIRequestFromAnthropic: %v", err)
	}
	if len(dropped) != 1 || dropped[0] != "thinking" {
		t.Errorf("dropped = %v, want [\"thinking\"]", dropped)
	}
}

// TestOpenAIRequestFromAnthropic_ThinkingAbsent_NothingDropped proves the
// dropped-fields list stays empty for a request that never set
// "thinking" in the first place — the previous test's absence is not
// itself evidence of a bug.
func TestOpenAIRequestFromAnthropic_ThinkingAbsent_NothingDropped(t *testing.T) {
	req := map[string]any{
		"model":    "claude-x",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}

	_, dropped, err := openAIRequestFromAnthropic(req)
	if err != nil {
		t.Fatalf("openAIRequestFromAnthropic: %v", err)
	}
	if len(dropped) != 0 {
		t.Errorf("dropped = %v, want none", dropped)
	}
}

// TestOpenAIRequestFromAnthropic_TopKReportedAsDropped is the L9
// regression test: "top_k" has no OpenAI equivalent, and — unlike
// "thinking", already covered above — was previously discarded with no
// entry in the dropped-fields return at all.
func TestOpenAIRequestFromAnthropic_TopKReportedAsDropped(t *testing.T) {
	req := map[string]any{
		"model":    "claude-x",
		"top_k":    float64(40),
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}

	_, dropped, err := openAIRequestFromAnthropic(req)
	if err != nil {
		t.Fatalf("openAIRequestFromAnthropic: %v", err)
	}
	if len(dropped) != 1 || dropped[0] != "top_k" {
		t.Errorf("dropped = %v, want [\"top_k\"]", dropped)
	}
}

// TestOpenAIRequestFromAnthropic_ToolChoiceNoneReportedAsDropped is the
// L9 regression test for tool_choice: Anthropic's tool_choice
// {"type":"none"} has no OpenAI equivalent (openAIToolChoiceFromAnthropic
// simply omits the field), and was previously dropped with no entry in
// the dropped-fields return.
func TestOpenAIRequestFromAnthropic_ToolChoiceNoneReportedAsDropped(t *testing.T) {
	req := map[string]any{
		"model":       "claude-x",
		"tool_choice": map[string]any{"type": "none"},
		"messages":    []any{map[string]any{"role": "user", "content": "hi"}},
	}

	out, dropped, err := openAIRequestFromAnthropic(req)
	if err != nil {
		t.Fatalf("openAIRequestFromAnthropic: %v", err)
	}
	if _, hasToolChoice := out["tool_choice"]; hasToolChoice {
		t.Errorf(`out["tool_choice"] = %v, want absent (no OpenAI equivalent for Anthropic tool_choice:{type:none})`, out["tool_choice"])
	}
	if len(dropped) != 1 || dropped[0] != "tool_choice:none" {
		t.Errorf(`dropped = %v, want ["tool_choice:none"]`, dropped)
	}
}

// TestOpenAIRequestFromAnthropic_DroppedContentBlockTypesReported is the
// L9 regression test for the content-block half of the fix: a "thinking"
// block and a "document" block inside message content both have no
// OpenAI equivalent (translate_anthropic.go's openAIMessagesFromAnthropic
// switch has no case for either) and must be named in the dropped-fields
// return, not silently skipped the way they were before this fix.
func TestOpenAIRequestFromAnthropic_DroppedContentBlockTypesReported(t *testing.T) {
	req := map[string]any{
		"model": "claude-x",
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "hi"},
				map[string]any{"type": "document", "source": map[string]any{"type": "base64", "media_type": "application/pdf", "data": "AAAA"}},
			}},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "thinking", "thinking": "reasoning...", "signature": "sig"},
				map[string]any{"type": "text", "text": "the answer"},
			}},
		},
	}

	_, dropped, err := openAIRequestFromAnthropic(req)
	if err != nil {
		t.Fatalf("openAIRequestFromAnthropic: %v", err)
	}
	sort.Strings(dropped)
	want := []string{"document", "thinking"}
	if len(dropped) != len(want) || dropped[0] != want[0] || dropped[1] != want[1] {
		t.Errorf("dropped = %v, want %v", dropped, want)
	}
}

// TestOpenAIRequestFromAnthropic_DroppedFieldsDeduped proves repeated
// occurrences of the same dropped content-block type across several
// messages log once, not once per occurrence — a transcript with five
// "thinking" blocks must not flood the log with five identical warnings.
func TestOpenAIRequestFromAnthropic_DroppedFieldsDeduped(t *testing.T) {
	thinkingBlock := map[string]any{"type": "thinking", "thinking": "...", "signature": "sig"}
	req := map[string]any{
		"model": "claude-x",
		"messages": []any{
			map[string]any{"role": "assistant", "content": []any{thinkingBlock, thinkingBlock}},
			map[string]any{"role": "assistant", "content": []any{thinkingBlock}},
		},
	}

	_, dropped, err := openAIRequestFromAnthropic(req)
	if err != nil {
		t.Fatalf("openAIRequestFromAnthropic: %v", err)
	}
	if len(dropped) != 1 || dropped[0] != "thinking" {
		t.Errorf("dropped = %v, want exactly one [\"thinking\"] entry despite 3 occurrences", dropped)
	}
}

// TestOpenAIRequestFromAnthropic_ReasoningModel_UsesMaxCompletionTokens is
// the regression for item 10 (IMPORTANT, 2026-08-22 review): OpenAI's
// o-series and gpt-5-family reasoning models reject the "max_tokens"
// request field with a 400 and require "max_completion_tokens" instead.
// Every other model keeps using "max_tokens" as before.
func TestOpenAIRequestFromAnthropic_ReasoningModel_UsesMaxCompletionTokens(t *testing.T) {
	cases := []struct {
		model      string
		wantField  string
		wantOthers []string
	}{
		{"o3-mini", "max_completion_tokens", []string{"max_tokens"}},
		{"o1", "max_completion_tokens", []string{"max_tokens"}},
		{"o4-mini-2025-04-16", "max_completion_tokens", []string{"max_tokens"}},
		{"gpt-5", "max_completion_tokens", []string{"max_tokens"}},
		{"gpt-5.1-chat-latest", "max_completion_tokens", []string{"max_tokens"}},
		{"gpt-4o", "max_tokens", []string{"max_completion_tokens"}},
		{"gpt-4o-mini", "max_tokens", []string{"max_completion_tokens"}},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			req := map[string]any{
				"model":      tc.model,
				"max_tokens": float64(256),
				"messages":   []any{map[string]any{"role": "user", "content": "hi"}},
			}
			out, _, err := openAIRequestFromAnthropic(req)
			if err != nil {
				t.Fatalf("openAIRequestFromAnthropic: %v", err)
			}
			if _, ok := out[tc.wantField]; !ok {
				t.Errorf("out[%q] missing, want it set to 256", tc.wantField)
			}
			for _, other := range tc.wantOthers {
				if _, ok := out[other]; ok {
					t.Errorf("out[%q] present, want only %q set", other, tc.wantField)
				}
			}
		})
	}
}

// TestAnthropicUsagePayload_TotalInputTokens_FoldsCacheCounters is the
// unit-level regression for item 6 (IMPORTANT, 2026-08-22 review):
// cache_creation_input_tokens and cache_read_input_tokens must fold into
// the billed prompt count alongside fresh input_tokens, not be dropped.
func TestAnthropicUsagePayload_TotalInputTokens_FoldsCacheCounters(t *testing.T) {
	p := anthropicUsagePayload{InputTokens: 4, CacheCreationInputTokens: 180000, CacheReadInputTokens: 20000}
	if got, want := p.totalInputTokens(), int64(200004); got != want {
		t.Errorf("totalInputTokens() = %d, want %d", got, want)
	}
}

// --- openAIToolsFromAnthropic / openAIToolChoiceFromAnthropic: the
// Anthropic tools[]/tool_choice request translators, on the newest,
// heaviest-traffic path (/v1/messages -> a non-anthropic provider). Claude
// Code sends a tools[] array on nearly every call. Both functions were
// previously ZERO-COVERED: every existing openAIRequestFromAnthropic test
// above never set "tools" or "tool_choice" on its request map. ---

// TestOpenAIToolsFromAnthropic_MapsFieldsAndSkipsMalformedEntries proves
// each Anthropic tool{name, description, input_schema} maps IN ORDER to
// an OpenAI {"type":"function","function":{"name","description",
// "parameters"}} entry, that "description" is OMITTED (not set to a zero
// value) when the source tool carries none, and that a non-map entry in
// toolsRaw is skipped rather than panicking or producing a garbage entry.
//
// MUTATION PROVEN: changing `"parameters": tm["input_schema"]` to
// `"parameters": tm["name"]` made this test fail (parameters carried the
// tool's name string instead of its JSON schema) — confirmed via `go test
// -run TestOpenAIToolsFromAnthropic`, then reverted with `git checkout --
// translate_anthropic.go`.
func TestOpenAIToolsFromAnthropic_MapsFieldsAndSkipsMalformedEntries(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}}
	toolsRaw := []any{
		map[string]any{"name": "get_weather", "description": "Get the weather", "input_schema": schema},
		map[string]any{"name": "no_desc_tool", "input_schema": map[string]any{"type": "object"}},
		"not a map", // malformed entry: must be skipped, not panic
		map[string]any{"name": "empty_schema_tool", "input_schema": map[string]any{}},
	}

	out, _ := openAIToolsFromAnthropic(toolsRaw)
	if len(out) != 3 {
		t.Fatalf("len(out) = %d, want 3 (the malformed entry must be skipped)", len(out))
	}

	first, _ := out[0].(map[string]any)
	if first["type"] != "function" {
		t.Errorf(`out[0]["type"] = %v, want "function"`, first["type"])
	}
	fn, _ := first["function"].(map[string]any)
	assert.Equal(t, "get_weather", fn["name"])
	assert.Equal(t, "Get the weather", fn["description"])
	assert.Equal(t, schema, fn["parameters"])

	second, _ := out[1].(map[string]any)
	fn2, _ := second["function"].(map[string]any)
	if _, hasDesc := fn2["description"]; hasDesc {
		t.Errorf(`function["description"] present (%v) for a tool with no description, want the key omitted`, fn2["description"])
	}

	third, _ := out[2].(map[string]any)
	fn3, _ := third["function"].(map[string]any)
	assert.Equal(t, "empty_schema_tool", fn3["name"])
	assert.Equal(t, map[string]any{}, fn3["parameters"])
}

// TestOpenAIToolChoiceFromAnthropic_AllForms proves each of Anthropic's
// tool_choice shapes maps to OpenAI's, per the function's own doc
// comment: "auto"->"auto", "any"->"required" (OpenAI's force-some-tool
// value), {"type":"tool","name":n}->{"type":"function","function":
// {"name":n}}, and an unrecognized type, an absent type, a non-map value,
// or nil all map to a Go nil — the signal openAIRequestFromAnthropic's own
// caller-side `if choice := ...; choice != nil` uses to decide whether to
// set "tool_choice" on the OpenAI request at all.
//
// MUTATION PROVEN: changing the "any" case to `return "auto"` (collapsing
// it into the "auto" case, so a forced tool call silently became merely
// advisory) made this test fail — confirmed, then reverted.
func TestOpenAIToolChoiceFromAnthropic_AllForms(t *testing.T) {
	cases := []struct {
		tc   any
		want any
		name string
	}{
		{name: "auto", tc: map[string]any{"type": "auto"}, want: "auto"},
		{name: "any becomes OpenAI's required", tc: map[string]any{"type": "any"}, want: "required"},
		{name: "tool-by-name", tc: map[string]any{"type": "tool", "name": "get_weather"}, want: map[string]any{"type": "function", "function": map[string]any{"name": "get_weather"}}},
		{name: "unrecognized type is nil", tc: map[string]any{"type": "bogus"}, want: nil},
		{name: "absent type is nil", tc: map[string]any{}, want: nil},
		{name: "non-map value is nil", tc: "auto", want: nil},
		{name: "nil value is nil", tc: nil, want: nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := openAIToolChoiceFromAnthropic(c.tc)
			assert.Equal(t, c.want, got)
		})
	}
}

// TestOpenAIRequestFromAnthropic_ToolsAndToolChoiceRoundTrip is the
// end-to-end regression for openAIToolsFromAnthropic and
// openAIToolChoiceFromAnthropic wired through their only real caller,
// openAIRequestFromAnthropic: an Anthropic /v1/messages request carrying a
// multi-tool tools[] array and a tool_choice forcing one specific tool
// translates to a request shape a real OpenAI chat-completions endpoint
// accepts, and the tool_calls[] such an endpoint would answer with
// translates back to Anthropic's own tool_use content-block shape — the
// full round trip Claude Code actually drives on this route.
func TestOpenAIRequestFromAnthropic_ToolsAndToolChoiceRoundTrip(t *testing.T) {
	req := map[string]any{
		"model": "claude-x",
		"tools": []any{
			map[string]any{"name": "get_weather", "description": "Get the weather for a city", "input_schema": map[string]any{
				"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}, "required": []any{"city"},
			}},
			map[string]any{"name": "get_time", "input_schema": map[string]any{"type": "object"}},
		},
		"tool_choice": map[string]any{"type": "tool", "name": "get_weather"},
		"messages":    []any{map[string]any{"role": "user", "content": "What's the weather in London?"}},
	}

	out, _, err := openAIRequestFromAnthropic(req)
	if err != nil {
		t.Fatalf("openAIRequestFromAnthropic: %v", err)
	}

	tools, _ := out["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf(`out["tools"] = %v, want 2 entries`, out["tools"])
	}
	firstFn, _ := tools[0].(map[string]any)["function"].(map[string]any)
	assert.Equal(t, "get_weather", firstFn["name"])
	secondFn, _ := tools[1].(map[string]any)["function"].(map[string]any)
	assert.Equal(t, "get_time", secondFn["name"])

	wantChoice := map[string]any{"type": "function", "function": map[string]any{"name": "get_weather"}}
	assert.Equal(t, wantChoice, out["tool_choice"])

	// A real OpenAI-shaped response answering that forced tool call...
	const body = `{"id":"chatcmpl-1","choices":[{"index":0,"message":{"content":null,"tool_calls":[{"id":"call_1","function":{"name":"get_weather","arguments":"{\"city\":\"London\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`
	anthropicOut, err := anthropicResponseFromOpenAI([]byte(body), "claude-x")
	if err != nil {
		t.Fatalf("anthropicResponseFromOpenAI: %v", err)
	}
	// ...must translate back to Anthropic's tool_use shape.
	assert.Equal(t, "tool_use", anthropicOut["stop_reason"])
	content, _ := anthropicOut["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content = %v, want one tool_use block", anthropicOut["content"])
	}
	block, _ := content[0].(map[string]any)
	assert.Equal(t, "get_weather", block["name"])
	input, _ := block["input"].(map[string]any)
	assert.Equal(t, "London", input["city"])
}

// TestOpenAIRequestFromAnthropic_NoTools_OmitsToolsAndToolChoiceFields
// proves a request that never set Anthropic's "tools"/"tool_choice"
// fields produces an OpenAI request with NEITHER key present at all — not
// an empty "tools":[] array, which some OpenAI-compatible upstreams treat
// differently from the field's outright absence.
//
// MUTATION PROVEN: changing `if toolsRaw, ok := req["tools"].([]any); ok`
// to always assign `out["tools"] = openAIToolsFromAnthropic(toolsRaw)`
// regardless of ok made this test fail (an empty "tools" key appeared) —
// confirmed, then reverted.
func TestOpenAIRequestFromAnthropic_NoTools_OmitsToolsAndToolChoiceFields(t *testing.T) {
	req := map[string]any{
		"model":    "claude-x",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	out, _, err := openAIRequestFromAnthropic(req)
	if err != nil {
		t.Fatalf("openAIRequestFromAnthropic: %v", err)
	}
	if _, ok := out["tools"]; ok {
		t.Errorf(`out["tools"] = %v, want the key absent when no tools were requested`, out["tools"])
	}
	if _, ok := out["tool_choice"]; ok {
		t.Errorf(`out["tool_choice"] = %v, want the key absent when no tool_choice was requested`, out["tool_choice"])
	}
}

// sameJSON reports whether got and want encode the same value. Invalid UTF-8
// input is escaped as \ufffd by encoding/json before Go 1.26 and written as
// the raw replacement rune after, so those inputs compare semantically.
func sameJSON(t *testing.T, input string, got, want []byte) bool {
	t.Helper()
	if bytes.Equal(got, want) {
		return true
	}
	if utf8.ValidString(input) {
		return false
	}
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		return false
	}
	if err := json.Unmarshal(want, &w); err != nil {
		return false
	}
	return reflect.DeepEqual(g, w)
}

func TestContentChunkerMatchesChunk(t *testing.T) {
	texts := []string{"", "Hello", "a \"quoted\" <b>&amp;</b>", "line\nbreak\ttab", "unicode é 日本 \u2028\u2029", "bad\xffutf8"}
	for _, id := range []string{"", "msg_01", "we\"ird"} {
		ast := newAnthropicStreamState("gw-model", 1734000000)
		ast.id = id
		ast.content.set(chatCompletionIDPrefix+id, ast.model, ast.created)
		gst := newGeminiStreamState("gw-model", 1734000000)
		gst.id = id
		gst.content.set(chatCompletionIDPrefix+id, gst.model, gst.created)
		for _, text := range texts {
			gotA := ast.content.build(text)
			if want := ast.chunk(map[string]any{"content": text}, nil); !sameJSON(t, text, gotA, want) {
				t.Errorf("anthropic id=%q text=%q:\n got %s\nwant %s", id, text, gotA, want)
			}
			gotG := gst.content.build(text)
			if want := gst.chunk(map[string]any{"content": text}, nil); !sameJSON(t, text, gotG, want) {
				t.Errorf("gemini id=%q text=%q:\n got %s\nwant %s", id, text, gotG, want)
			}
		}
	}
}

func TestAppendJSONStringMatchesMarshal(t *testing.T) {
	var cases []string
	for r := rune(0); r < 0x250; r++ {
		cases = append(cases, string(r), "a"+string(r)+"b")
	}
	cases = append(cases, "\u2028", "\u2029", "x\u2028y\u2029z", "bad\xffutf8", "\xc3", "\xe2\x80", "\U0001F600 emoji", "", "<script>alert('&')</script>")
	for _, s := range cases {
		want, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("Marshal(%q): %v", s, err)
		}
		if got := appendJSONString(nil, s); !sameJSON(t, s, got, want) {
			t.Errorf("appendJSONString(%q) = %s, want %s", s, got, want)
		}
	}
}

// TestToInt64_Saturates pins toInt64's defined behaviour for out-of-range
// and non-finite floats, which Go otherwise leaves implementation-defined.
func TestToInt64_Saturates(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in     any
		name   string
		want   int64
		wantOK bool
	}{
		{name: "fraction truncates toward zero", in: 42.9, want: 42, wantOK: true},
		{name: "negative fraction truncates toward zero", in: -3.7, want: -3, wantOK: true},
		{name: "zero", in: 0.0, want: 0, wantOK: true},
		{name: "int passes through", in: 7, want: 7, wantOK: true},
		{name: "huge positive saturates", in: 1e300, want: math.MaxInt64, wantOK: true},
		{name: "huge negative saturates", in: -1e300, want: math.MinInt64, wantOK: true},
		{name: "just above int64 saturates", in: 9.3e18, want: math.MaxInt64, wantOK: true},
		{name: "positive infinity saturates", in: math.Inf(1), want: math.MaxInt64, wantOK: true},
		{name: "negative infinity saturates", in: math.Inf(-1), want: math.MinInt64, wantOK: true},
		{name: "NaN is refused", in: math.NaN(), want: 0, wantOK: false},
		{name: "string is refused", in: "5", want: 0, wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, ok := toInt64(tt.in)
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("toInt64(%v) = (%d, %v), want (%d, %v)", tt.in, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestAnthropicResponseFormatWithoutATypeIsDropped(t *testing.T) {
	for _, v := range []any{map[string]any{}, "json_object"} {
		req := map[string]any{"model": "m", "messages": []any{}, "response_format": v}
		out, err := anthropicRequestFromOpenAI(req)
		if err != nil {
			t.Fatalf("response_format %v: %v", v, err)
		}
		if _, ok := out["output_config"]; ok {
			t.Errorf("response_format %v: output_config sent", v)
		}
		if got := anthropicDroppedFields(req); len(got) != 1 || got[0] != "response_format" {
			t.Errorf("response_format %v: dropped = %v", v, got)
		}
	}
}

func TestTranslateSystemKeepsCacheControl(t *testing.T) {
	cc := map[string]any{"type": "ephemeral"}
	req := map[string]any{
		"model": "claude-x",
		"messages": []any{
			map[string]any{"role": "system", "content": []any{
				map[string]any{"type": "text", "text": "A"},
				map[string]any{"type": "text", "text": "B", "cache_control": cc},
			}},
			map[string]any{"role": "user", "content": "hi"},
		},
	}
	out, err := anthropicRequestFromOpenAI(req)
	if err != nil {
		t.Fatal(err)
	}
	want := []any{
		map[string]any{"type": "text", "text": "A"},
		map[string]any{"type": "text", "text": "B", "cache_control": map[string]any{"type": "ephemeral"}},
	}
	if !reflect.DeepEqual(out["system"], want) {
		t.Fatalf("system = %#v, want %#v", out["system"], want)
	}
	if _, ok := req["messages"].([]any)[0].(map[string]any)["content"].([]any)[1].(map[string]any)["cache_control"]; !ok {
		t.Fatal("input mutated")
	}
}

func TestTranslateSystemNoMarkersUnchanged(t *testing.T) {
	req := map[string]any{
		"model": "claude-x",
		"messages": []any{
			map[string]any{"role": "system", "content": "A"},
			map[string]any{"role": "developer", "content": "B"},
			map[string]any{"role": "user", "content": "hi"},
		},
	}
	out, err := anthropicRequestFromOpenAI(req)
	if err != nil {
		t.Fatal(err)
	}
	if out["system"] != "A\n\nB" {
		t.Fatalf("system = %#v", out["system"])
	}
}

func systemReq(parts ...any) map[string]any {
	return map[string]any{
		"model": "claude-x",
		"messages": []any{
			map[string]any{"role": "system", "content": parts},
			map[string]any{"role": "user", "content": "hi"},
		},
	}
}

func TestTranslateSystemEmptyMarkedPartKeepsString(t *testing.T) {
	cc := map[string]any{"type": "ephemeral"}
	out, err := anthropicRequestFromOpenAI(systemReq(
		map[string]any{"type": "text", "text": "", "cache_control": cc}))
	if err != nil {
		t.Fatal(err)
	}
	if out["system"] != "" {
		t.Fatalf("system = %#v, want empty string", out["system"])
	}
}

func TestTranslateSystemEmptyMarkedPartWithOthers(t *testing.T) {
	cc := map[string]any{"type": "ephemeral"}
	out, err := anthropicRequestFromOpenAI(systemReq(
		map[string]any{"type": "text", "text": "A"},
		map[string]any{"type": "text", "text": "", "cache_control": cc},
		map[string]any{"type": "text", "text": "B"}))
	if err != nil {
		t.Fatal(err)
	}
	if out["system"] != "A\n\nB" {
		t.Fatalf("system = %#v", out["system"])
	}
}

func TestAnthropicTemperatureClamp(t *testing.T) {
	tests := []struct {
		name    string
		in      any
		want    any
		dropped []string
	}{
		{"above one", 1.5, anthropicMaxTemperature, []string{droppedTemperature}},
		{"above one as json.Number", json.Number("2"), anthropicMaxTemperature, []string{droppedTemperature}},
		{"exactly one", json.Number("1"), json.Number("1"), nil},
		{"below one", 0.3, 0.3, nil},
		{"not a number", "hot", "hot", nil},
		{"null", nil, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := withField("temperature", tt.in)
			out, err := anthropicRequestFromOpenAI(req)
			require.NoError(t, err)
			assert.Equal(t, tt.want, out["temperature"])
			assert.Equal(t, tt.dropped, anthropicDroppedFields(req))
		})
	}
}

func TestOpenAITemperatureUntouched(t *testing.T) {
	out, _, err := openAIRequestFromAnthropic(map[string]any{"model": "m", "messages": []any{}, "temperature": 1.5})
	require.NoError(t, err)
	assert.Equal(t, 1.5, out["temperature"])
}

// dropGateway fronts an upstream that records each body and refuses one with output_config when strict.
func dropGateway(t *testing.T, providerType, model, reply string, strict bool) (*Gateway, *[]string) {
	t.Helper()
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		w.Header().Set("Content-Type", "application/json")
		if strict && strings.Contains(string(b), "output_config") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"output_config.format.schema: unsupported"}}`)
			return
		}
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return newStreamBillingGateway(t, providerType, srv.URL, model), &bodies
}

const (
	anthropicOKReply = `{"id":"m1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	geminiOKReply    = `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}`
)

func postJSON(t *testing.T, gw *Gateway, path string, body map[string]any) (*httptest.ResponseRecorder, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	log := captureStderr(t, func() { gw.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, path, "sk-alice", body)) })
	return rec, log
}

func TestUnsupportedFieldsAreDroppedWithAWarning(t *testing.T) {
	chat := func(extra string, v any) map[string]any {
		return map[string]any{"model": "claude-x", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
			"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "f"}}}, extra: v}
	}
	t.Run("anthropic json_object", func(t *testing.T) {
		gw, bodies := dropGateway(t, providerTypeAnthropic, "claude-x", anthropicOKReply, false)
		rec, log := postJSON(t, gw, "/v1/chat/completions", chat("response_format", map[string]any{"type": "json_object"}))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.NotContains(t, (*bodies)[0], "output_config")
		assert.Contains(t, log, `"response_format"`)
	})
	t.Run("anthropic refuses the schema", func(t *testing.T) {
		gw, bodies := dropGateway(t, providerTypeAnthropic, "claude-x", anthropicOKReply, true)
		rec, log := postJSON(t, gw, "/v1/chat/completions", chat("response_format", testJSONSchemaFormat))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Len(t, *bodies, 2)
		assert.Contains(t, (*bodies)[0], "output_config")
		assert.NotContains(t, (*bodies)[1], "output_config")
		assert.Contains(t, log, `"response_format"`)
	})
	t.Run("gemini parallel_tool_calls", func(t *testing.T) {
		gw, _ := dropGateway(t, providerTypeGemini, "gemini-x", geminiOKReply, false)
		body := chat("parallel_tool_calls", false)
		body["model"] = "gemini-x"
		rec, log := postJSON(t, gw, "/v1/chat/completions", body)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, log, `"parallel_tool_calls"`)
	})
	messages := func(model string) map[string]any {
		return map[string]any{"model": model, "max_tokens": 5, "messages": []any{map[string]any{"role": "user", "content": "hi"}},
			"tools":       []any{map[string]any{"name": "f", "input_schema": testSchema}},
			"tool_choice": map[string]any{"type": "auto", "disable_parallel_tool_use": true}}
	}
	t.Run("messages to gemini", func(t *testing.T) {
		gw, _ := dropGateway(t, providerTypeGemini, "gemini-x", geminiOKReply, false)
		rec, log := postJSON(t, gw, "/v1/messages", messages("gemini-x"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, log, `"parallel_tool_calls"`)
	})
	t.Run("messages to openai honours it", func(t *testing.T) {
		gw, bodies := dropGateway(t, providerTypeOpenAI, "gpt-x", `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`, false)
		rec, _ := postJSON(t, gw, "/v1/messages", messages("gpt-x"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, (*bodies)[0], `"parallel_tool_calls":false`)
	})
}

func TestGeminiFailureFinishReasons(t *testing.T) {
	for _, reason := range []string{"MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL", "TOO_MANY_TOOL_CALLS", "MISSING_THOUGHT_SIGNATURE",
		"MALFORMED_RESPONSE", "OTHER", "IMAGE_OTHER", "NO_IMAGE", "PUP_LIMITED_DISABLED"} {
		t.Run(reason, func(t *testing.T) {
			gw, _ := dropGateway(t, providerTypeGemini, "gemini-x", strings.Replace(geminiOKReply, "STOP", reason, 1), false)
			rec, _ := postJSON(t, gw, "/v1/chat/completions", map[string]any{"model": "gemini-x", "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
			assert.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
		})
	}
	for reason, want := range map[string]string{
		"CONTINUATION": "length", "LANGUAGE": "content_filter", "IMAGE_SAFETY": "content_filter",
		"IMAGE_PROHIBITED_CONTENT": "content_filter", "IMAGE_RECITATION": "content_filter", "ESCALATION": "content_filter",
		"A_FUTURE_VALUE": "stop",
	} {
		assert.Equal(t, want, geminiFinishReason(reason, false), reason)
	}
}

func TestMediaJSONKeepsLargeIntegers(t *testing.T) {
	gw, bodies := dropGateway(t, providerTypeOpenAI, "img", `{"data":[]}`, false)
	req := httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"img","prompt":"p","seed":9007199254740993}`))
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, (*bodies)[0], "9007199254740993")
}

func toJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

const emptyObjectSchema = `{"properties":{},"type":"object"}`

func TestToolWithoutParametersGetsObjectSchema(t *testing.T) {
	for _, fn := range []map[string]any{{"name": "f"}, {"name": "f", "parameters": nil}} {
		tools := []any{map[string]any{"type": "function", "function": fn}}
		assert.Contains(t, toJSON(t, anthropicToolsFromOpenAI(tools)), `"input_schema":`+emptyObjectSchema)
		assert.NotContains(t, toJSON(t, geminiToolsFromOpenAI(tools)), "parameters")
	}
	out, dropped := openAIToolsFromAnthropic([]any{map[string]any{"name": "f"}})
	assert.Empty(t, dropped)
	assert.Contains(t, toJSON(t, out), `"parameters":`+emptyObjectSchema)
}

func TestGeminiSendsParametersJSONSchema(t *testing.T) {
	out := toJSON(t, geminiToolsFromOpenAI([]any{map[string]any{"function": map[string]any{
		"name": "f", "parameters": map[string]any{"type": "object", "additionalProperties": false},
	}}}))
	assert.Contains(t, out, `"parametersJsonSchema":{"additionalProperties":false,"type":"object"}`)
	assert.NotContains(t, out, `"parameters":`)
}

func TestAnthropicServerToolsDropped(t *testing.T) {
	req := map[string]any{
		"model": "gpt-test", "messages": []any{},
		"tools": []any{
			map[string]any{"type": "web_search_20250305", "name": "web_search"},
			map[string]any{"type": "custom", "name": "a"},
			map[string]any{"name": "b"},
		},
		"tool_choice": map[string]any{"type": "tool", "name": "web_search"},
	}
	out, dropped, err := openAIRequestFromAnthropic(req)
	require.NoError(t, err)
	assert.Len(t, out["tools"], 2)
	assert.NotContains(t, out, "tool_choice")
	assert.ElementsMatch(t, []string{"tool type web_search_20250305", "tool_choice:web_search"}, dropped)

	req["tools"] = []any{map[string]any{"type": "code_execution_20250825", "name": "code_execution"}}
	req["tool_choice"] = map[string]any{"type": "any"}
	out, dropped, err = openAIRequestFromAnthropic(req)
	require.NoError(t, err)
	assert.NotContains(t, out, "tools")
	assert.NotContains(t, out, "tool_choice")
	assert.Contains(t, dropped, "tool type code_execution_20250825")
}

func TestToolsThatRunOnTheClientAreForwardedByName(t *testing.T) {
	object := map[string]any{"type": "object", "properties": map[string]any{}}
	for _, kind := range []string{"bash_20250124", "text_editor_20250728", "computer_20251124", "memory_20250818", "future_tool_20300101"} {
		out, dropped := openAIToolsFromAnthropic([]any{map[string]any{"type": kind, "name": "n"}})
		assert.Equal(t, []any{map[string]any{"type": "function", "function": map[string]any{"name": "n", "parameters": object}}}, out, kind)
		assert.Empty(t, dropped, kind)
	}
	for _, kind := range []string{"web_search_20250305", "web_fetch_20250910", "code_execution_20250825", "advisor_20260301", "tool_search_tool_regex_20251119", "mcp_toolset", "computer_toolset_20260801"} {
		tool := map[string]any{"type": kind, "name": "n"}
		if kind == "computer_toolset_20260801" {
			delete(tool, "name")
		}
		out, dropped := openAIToolsFromAnthropic([]any{tool})
		assert.Empty(t, out, kind)
		assert.Equal(t, []string{"tool type " + kind}, dropped, kind)
	}
}

func TestToolResultImagesFollowAllToolMessages(t *testing.T) {
	image := map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "AA"}}
	result := func(id string) map[string]any {
		return map[string]any{"type": "tool_result", "tool_use_id": id, "content": []any{map[string]any{"type": "text", "text": id}, image}}
	}
	part := `{"image_url":{"url":"data:image/png;base64,AA"},"type":"image_url"}`
	tools := `{"content":"a","role":"tool","tool_call_id":"a"},{"content":"b","role":"tool","tool_call_id":"b"}`

	out, _, err := openAIMessagesFromAnthropic("user", []any{result("a"), result("b")})
	require.NoError(t, err)
	assert.Equal(t, `[`+tools+`,{"content":[`+part+`,`+part+`],"role":"user"}]`, toJSON(t, out))

	out, _, err = openAIMessagesFromAnthropic("user", []any{result("a"), result("b"), map[string]any{"type": "text", "text": "look"}})
	require.NoError(t, err)
	assert.Equal(t, `[`+tools+`,{"content":[`+part+`,`+part+`,{"text":"look","type":"text"}],"role":"user"}]`, toJSON(t, out))
}

func TestLengthWithPartialArgumentsIsMaxTokens(t *testing.T) {
	body := `{"choices":[{"finish_reason":"length","message":{"content":"x","tool_calls":[{"id":"a","function":{"name":"f","arguments":"{\"a\":"}}]}}]}`
	out, err := anthropicResponseFromOpenAI([]byte(body), "m")
	require.NoError(t, err)
	assert.Equal(t, "max_tokens", out["stop_reason"])
	assert.Equal(t, `[{"text":"x","type":"text"}]`, toJSON(t, out["content"]))

	_, err = anthropicResponseFromOpenAI([]byte(strings.Replace(body, "length", "tool_calls", 1)), "m")
	assert.Error(t, err, "partial arguments are only expected on a length stop")
}

func TestStopReasonMaps(t *testing.T) {
	assert.Equal(t, "length", anthropicFinishReason("model_context_window_exceeded"))
	assert.Equal(t, "refusal", anthropicStopReasonFromOpenAI("content_filter"))
}

func TestGeminiMalformedFunctionCallFails(t *testing.T) {
	body := `{"candidates":[{"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":7}}`
	_, u, err := openAIResponseFromGemini([]byte(body), "m", 1)
	assert.True(t, errors.Is(err, errUpstream), "%v", err)
	assert.Equal(t, int64(7), u.prompt, "the provider billed the tokens")

	rec := httptest.NewRecorder()
	u, err = (&geminiAdapter{}).forwardStream(rec, strings.NewReader("data: "+body+"\n\n"), "m", false)
	assert.True(t, errors.Is(err, errUpstream), "%v", err)
	assert.Equal(t, int64(7), u.prompt)
	assert.NotContains(t, rec.Body.String(), `"stop"`)
}

func TestAssistantTurnWithoutContent(t *testing.T) {
	req := func(assistant map[string]any) map[string]any {
		assistant["role"] = "assistant"
		return map[string]any{"messages": []any{map[string]any{"role": "user", "content": "q"}, assistant}}
	}
	for _, refused := range []map[string]any{
		{"content": nil, "refusal": "no"},
		{"content": "", "refusal": "no"},
		{"content": []any{map[string]any{"type": "refusal", "refusal": "no"}}},
	} {
		a, err := anthropicRequestFromOpenAI(req(refused))
		require.NoError(t, err)
		assert.Contains(t, toJSON(t, a), `{"content":[{"text":"no","type":"text"}],"role":"assistant"}`)
		g, err := geminiRequestFromOpenAI(req(refused))
		require.NoError(t, err)
		assert.Contains(t, toJSON(t, g), `{"parts":[{"text":"no"}],"role":"model"}`)
	}

	a, err := anthropicRequestFromOpenAI(req(map[string]any{"content": nil}))
	require.NoError(t, err)
	assert.Len(t, a["messages"], 1)
	g, err := geminiRequestFromOpenAI(req(map[string]any{"content": nil}))
	require.NoError(t, err)
	assert.Len(t, g["contents"], 1)
}

func withField(k string, v any) map[string]any {
	return map[string]any{"model": "m", "messages": []any{}, "tools": []any{map[string]any{"function": map[string]any{"name": "f"}}}, k: v}
}

var testSchema = map[string]any{"type": "object"}

var testJSONSchemaFormat = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "x", "schema": testSchema}}

func TestGeminiResponseFormat(t *testing.T) {
	out, err := geminiRequestFromOpenAI(withField("response_format", testJSONSchemaFormat))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"responseMimeType": "application/json", "responseJsonSchema": testSchema}, out["generationConfig"])

	out, err = geminiRequestFromOpenAI(withField("response_format", map[string]any{"type": "json_object"}))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"responseMimeType": "application/json"}, out["generationConfig"])
}

func TestAnthropicResponseFormat(t *testing.T) {
	out, err := anthropicRequestFromOpenAI(withField("response_format", testJSONSchemaFormat))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"format": map[string]any{"type": "json_schema", "schema": testSchema}}, out["output_config"])

	object := withField("response_format", map[string]any{"type": "json_object"})
	out, err = anthropicRequestFromOpenAI(object)
	require.NoError(t, err)
	assert.NotContains(t, out, "output_config")
	assert.Equal(t, []string{"response_format"}, anthropicDroppedFields(object))
}

func TestDefaultAndUnknownResponseFormat(t *testing.T) {
	for _, v := range []any{nil, map[string]any{"type": "text"}} {
		a, err := anthropicRequestFromOpenAI(withField("response_format", v))
		require.NoError(t, err)
		assert.NotContains(t, a, "output_config")
		g, err := geminiRequestFromOpenAI(withField("response_format", v))
		require.NoError(t, err)
		assert.NotContains(t, g, "generationConfig")
	}
	bad := withField("response_format", map[string]any{"type": "xml"})
	a, err := anthropicRequestFromOpenAI(bad)
	require.NoError(t, err)
	assert.NotContains(t, a, "output_config")
	assert.Equal(t, []string{"response_format"}, anthropicDroppedFields(bad))
	_, err = geminiRequestFromOpenAI(bad)
	assert.IsType(t, &translateError{}, err)
}

func TestParallelToolCalls(t *testing.T) {
	out, err := anthropicRequestFromOpenAI(withField("parallel_tool_calls", false))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"type": "auto", "disable_parallel_tool_use": true}, out["tool_choice"])

	req := withField("parallel_tool_calls", false)
	req["tool_choice"] = "required"
	out, err = anthropicRequestFromOpenAI(req)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"type": "any", "disable_parallel_tool_use": true}, out["tool_choice"])

	_, err = geminiRequestFromOpenAI(withField("parallel_tool_calls", false))
	require.NoError(t, err)
	assert.Equal(t, []string{"parallel_tool_calls"}, geminiDroppedFields(withField("parallel_tool_calls", false)))

	for _, v := range []any{true, nil} {
		out, err = anthropicRequestFromOpenAI(withField("parallel_tool_calls", v))
		require.NoError(t, err)
		assert.NotContains(t, out, "tool_choice")
		_, err = geminiRequestFromOpenAI(withField("parallel_tool_calls", v))
		require.NoError(t, err)
	}
	noTools := map[string]any{"messages": []any{}, "parallel_tool_calls": false}
	_, err = geminiRequestFromOpenAI(noTools)
	require.NoError(t, err)
	out, err = anthropicRequestFromOpenAI(noTools)
	require.NoError(t, err)
	assert.NotContains(t, out, "tool_choice")
}

func TestNullMaxCompletionTokensFallsBack(t *testing.T) {
	req := map[string]any{"messages": []any{}, "max_completion_tokens": nil, "max_tokens": 100.0}
	a, err := anthropicRequestFromOpenAI(req)
	require.NoError(t, err)
	assert.Equal(t, int64(100), a["max_tokens"])
	g, err := geminiRequestFromOpenAI(req)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"maxOutputTokens": int64(100)}, g["generationConfig"])
	assert.Equal(t, int64(100), requestedOutputTokens(req, cacheEndpointChat))
}

// 2^53+1 is the first integer a float64 cannot hold.
const bigIntLiteral = "9007199254740993"

func TestLargeIntegersSurviveRoutes(t *testing.T) {
	var got string
	srv := captureBody(t, &got)
	gw := newMessagesTestGateway(t, srv.URL, srv.URL)

	send := func(path, body string) string {
		got = ""
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(body)))
		req.Header.Set("Authorization", "Bearer sk-alice")
		gw.ServeHTTP(httptest.NewRecorder(), req)
		return got
	}
	toolUse := `{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"f","input":{"n":` + bigIntLiteral + `}}]}`
	toolCall := `{"role":"assistant","tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":"{\"n\":` + bigIntLiteral + `}"}}]}`

	assert.Contains(t, send("/v1/messages", `{"model":"claude-test","max_tokens":5,"messages":[`+toolUse+`]}`), `"n":`+bigIntLiteral)
	assert.Contains(t, send("/v1/messages", `{"model":"gpt-test","max_tokens":5,"messages":[`+toolUse+`]}`), `\"n\":`+bigIntLiteral)
	assert.Contains(t, send("/v1/chat/completions", `{"model":"claude-test","messages":[`+toolCall+`]}`), `"n":`+bigIntLiteral)
	assert.Contains(t, send("/v1/chat/completions", `{"model":"gpt-test","seed":`+bigIntLiteral+`,"messages":[]}`), `"seed":`+bigIntLiteral)
	assert.Empty(t, send("/v1/chat/completions", `{"model":"gpt-test","messages":[]} x`), "trailing data is still invalid")
}

func TestLargeIntegersSurviveTranslators(t *testing.T) {
	args := `{"n":` + bigIntLiteral + `}`

	out, err := reMarshalToolInput(json.RawMessage(args))
	require.NoError(t, err)
	assert.Equal(t, args, out)

	input, err := anthropicToolInputFromOpenAI(args)
	require.NoError(t, err)
	b, err := json.Marshal(input)
	require.NoError(t, err)
	assert.Equal(t, args, string(b))

	part, _, _, err := geminiFunctionCallPartFromOpenAI(map[string]any{"id": "a", "function": map[string]any{"name": "f", "arguments": args}})
	require.NoError(t, err)
	b, err = json.Marshal(part)
	require.NoError(t, err)
	assert.Contains(t, string(b), args)
}

func TestNumericHelpersReadJSONNumber(t *testing.T) {
	n, ok := toInt64(json.Number(bigIntLiteral))
	assert.True(t, ok)
	assert.Equal(t, int64(9007199254740993), n)
	n, ok = toInt64(json.Number("1.5e1"))
	assert.True(t, ok)
	assert.Equal(t, int64(15), n)
	n, ok = toInt64(json.Number("99999999999999999999"))
	assert.True(t, ok)
	assert.Equal(t, int64(math.MaxInt64), n)
	f, ok := toFloat64(json.Number("2"))
	assert.True(t, ok)
	assert.Equal(t, 2.0, f)
	assert.False(t, isTruthy(json.Number("0")))
	assert.False(t, isTruthy(json.Number("0.0")))
	assert.True(t, isTruthy(json.Number("1")))
}
