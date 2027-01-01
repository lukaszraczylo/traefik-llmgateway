package traefikllmgateway

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// anthropicAPIVersion is the "anthropic-version" header value every request
// to Anthropic's Messages API must carry.
const anthropicAPIVersion = "2023-06-01"

const (
	anthropicMaxTemperature = 1.0
	droppedTemperature      = "temperature above 1 (clamped to 1)"
)

// anthropicDefaultMaxTokens is the value anthropicRequestFromOpenAI sends
// for "max_tokens" when the OpenAI request supplies neither "max_tokens"
// nor "max_completion_tokens" — Anthropic requires the field, OpenAI does
// not.
const anthropicDefaultMaxTokens = 4096

// chatCompletionIDPrefix is prepended to Anthropic's message id to form the
// OpenAI-shaped response "id" field, both for a non-streaming response and
// for every streaming chunk's "id".
const chatCompletionIDPrefix = "chatcmpl-"

// translateError is a client-facing translation failure: 400, or 501 when
// notSupported (the operation has no equivalent at all, such as embeddings).
// Return it bare, never wrapped: routes_unified.go matches it by type
// assertion, because errors.As panics under Yaegi on an interpreted pointer
// type.
type translateError struct {
	msg          string
	notSupported bool
}

// Error implements the error interface.
func (e *translateError) Error() string { return e.msg }

// unsupportedFieldError returns a *translateError for an OpenAI request
// field Anthropic's API has no equivalent for, per the request mapping
// table's "n>1, logit_bias, logprobs" row.
func unsupportedFieldError(field string) *translateError {
	return &translateError{msg: fmt.Sprintf("%s is not supported for anthropic models", field)}
}

// isTruthy reports whether v asks for the field: false, 0, "", empty {} or []
// and null do not, so such values do not 400. Shared with translate_gemini.go.
func isTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case float64:
		return t != 0
	case json.Number:
		f, err := t.Float64()
		return err != nil || f != 0
	case string:
		return t != ""
	case map[string]any:
		return len(t) > 0
	case []any:
		return len(t) > 0
	default:
		// An unrecognized-but-non-nil type: conservatively truthy, since
		// this translator has no basis to call it empty.
		return true
	}
}

// toFloat64 extracts a number from v: json.Number, float64, or a Go numeric
// type set by hand.
func toFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

// toInt64 is toFloat64 truncated to an integer, for fields (max_tokens)
// Anthropic's API requires as a JSON integer. A value outside the int64
// range saturates, because Go leaves that conversion implementation-defined;
// NaN is refused.
func toInt64(v any) (int64, bool) {
	if n, isNumber := v.(json.Number); isNumber {
		// Exact above 2^53. Fractions and out-of-range values fall through.
		if i, err := n.Int64(); err == nil {
			return i, true
		}
	}
	f, ok := toFloat64(v)
	if !ok || math.IsNaN(f) {
		return 0, false
	}
	switch {
	case f >= math.MaxInt64:
		return math.MaxInt64, true
	case f <= math.MinInt64:
		return math.MinInt64, true
	}
	return int64(f), true
}

// stopSequencesFrom maps OpenAI "stop" (string or array) to stop_sequences. An
// empty string gives nil, so the field is omitted.
func stopSequencesFrom(v any) ([]string, error) {
	switch s := v.(type) {
	case string:
		if s == "" {
			return nil, nil
		}
		return []string{s}, nil
	case []any:
		seqs := make([]string, 0, len(s))
		for _, e := range s {
			var str string
			var ok bool
			str, ok = e.(string)
			if !ok {
				return nil, &translateError{msg: "stop[] entries must be strings"}
			}
			seqs = append(seqs, str)
		}
		return seqs, nil
	default:
		return nil, nil
	}
}

// anthropicImageSourceFromDataURI parses a "data:<type>;base64,<data>" image
// URL into an Anthropic image source. Other URLs are a *translateError.
func anthropicImageSourceFromDataURI(uri string) (map[string]any, error) {
	rest, ok := strings.CutPrefix(uri, "data:")
	if !ok {
		return nil, &translateError{msg: "image_url must be a data: URI (http(s) image URLs are not supported for anthropic models)"}
	}
	header, data, ok := strings.Cut(rest, ",")
	if !ok {
		return nil, &translateError{msg: "malformed data: URI in image_url"}
	}
	// media_type stops at the first ";": extra parameters before ";base64"
	// would make Anthropic reject it.
	mediaType, rawParams, _ := strings.Cut(header, ";")
	if !dataURIHasBase64Param(rawParams) {
		return nil, &translateError{msg: "data: URI in image_url must be base64-encoded"}
	}
	return map[string]any{"type": "base64", "media_type": mediaType, "data": data}, nil
}

// anthropicContentBlockFromOpenAI maps one OpenAI content part. Unknown part
// types are dropped, not an error.
func anthropicContentBlockFromOpenAI(pm map[string]any) (map[string]any, error) {
	switch ptype, _ := pm["type"].(string); ptype {
	case "text":
		text, _ := pm["text"].(string)
		return map[string]any{"type": "text", "text": text}, nil
	case "refusal":
		text, _ := pm["refusal"].(string)
		return map[string]any{"type": "text", "text": text}, nil
	case "image_url":
		iu, _ := pm["image_url"].(map[string]any)
		url, _ := iu["url"].(string)
		src, err := anthropicImageSourceFromDataURI(url)
		if err != nil {
			return nil, err
		}
		return map[string]any{"type": "image", "source": src}, nil
	default:
		return nil, nil
	}
}

// anthropicToolUseBlockFromOpenAI maps one tool_calls[] entry to a tool_use
// block, parsing the arguments string into "input".
func anthropicToolUseBlockFromOpenAI(tc any) (map[string]any, error) {
	tm, ok := tc.(map[string]any)
	if !ok {
		return nil, &translateError{msg: "assistant tool_calls[] entry is malformed"}
	}
	id, _ := tm["id"].(string)
	fn, _ := tm["function"].(map[string]any)
	name, _ := fn["name"].(string)
	argsStr, _ := fn["arguments"].(string)

	input := any(map[string]any{})
	if argsStr != "" {
		if err := decodeJSONKeepNumbers([]byte(argsStr), &input); err != nil {
			return nil, &translateError{msg: "assistant tool_calls[].function.arguments is not valid JSON"}
		}
	}
	return map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}, nil
}

// anthropicMessageFromOpenAI maps a user or assistant message. A plain string
// without tool_calls stays a string; otherwise content blocks.
func anthropicMessageFromOpenAI(msg map[string]any, role string) (map[string]any, error) {
	contentVal := msg["content"]

	var toolCalls []any
	if role == "assistant" {
		toolCalls, _ = msg["tool_calls"].([]any)
	}

	if s, ok := contentVal.(string); ok && len(toolCalls) == 0 && (s != "" || role != "assistant") {
		return map[string]any{"role": role, "content": s}, nil
	}

	var blocks []any
	switch c := contentVal.(type) {
	case string:
		if c != "" {
			blocks = append(blocks, map[string]any{"type": "text", "text": c})
		}
	case []any:
		for _, part := range c {
			var pm map[string]any
			var ok bool
			pm, ok = part.(map[string]any)
			if !ok {
				continue
			}
			block, err := anthropicContentBlockFromOpenAI(pm)
			if err != nil {
				return nil, err
			}
			if block != nil {
				blocks = append(blocks, block)
			}
		}
	}

	for _, tc := range toolCalls {
		block, err := anthropicToolUseBlockFromOpenAI(tc)
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, block)
	}

	if blocks == nil && role == "assistant" {
		refusal, _ := msg["refusal"].(string)
		if refusal == "" {
			// The API rejects an empty turn, so it is left out.
			return nil, nil
		}
		blocks = []any{map[string]any{"type": "text", "text": refusal}}
	}
	if blocks == nil {
		blocks = []any{}
	}
	return map[string]any{"role": role, "content": blocks}, nil
}

// anthropicToolResultBlock maps one role:"tool" message to a tool_result block.
// The caller merges consecutive ones into one user turn.
func anthropicToolResultBlock(msg map[string]any) map[string]any {
	toolCallID, _ := msg["tool_call_id"].(string)
	return map[string]any{
		"type":        "tool_result",
		"tool_use_id": toolCallID,
		"content":     msg["content"],
	}
}

// systemTextFromContentParts joins system text parts with "\n". A non-text part
// is a *translateError, not silently dropped.
func systemTextFromContentParts(parts []any) (string, error) {
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		var pm map[string]any
		var ok bool
		pm, ok = part.(map[string]any)
		if !ok {
			return "", &translateError{msg: "system message content[] entries must be objects"}
		}
		var ptype string
		ptype, _ = pm["type"].(string)
		if ptype != "text" {
			return "", &translateError{msg: fmt.Sprintf("system message content part type %q is not supported for anthropic models", ptype)}
		}
		var text string
		text, _ = pm["text"].(string)
		texts = append(texts, text)
	}
	return strings.Join(texts, "\n"), nil
}

// systemBlockFromPart builds a standard Anthropic text block from a
// validated system content part, keeping a client cache_control marker.
// The second result reports whether a marker was kept.
func systemBlockFromPart(pm map[string]any) (map[string]any, bool) {
	text, _ := pm["text"].(string)
	block := map[string]any{"type": "text", "text": text}
	cc, has := pm["cache_control"]
	if has && cc != nil {
		block["cache_control"] = cc
		return block, true
	}
	return block, false
}

// anthropicToolChoiceFromOpenAI maps tool_choice. For "none" it sends
// {"type":"none"} and asks to drop tools; the caller keeps them when the
// history has tool blocks, which Anthropic requires to stay defined.
func anthropicToolChoiceFromOpenAI(tc any) (choice map[string]any, dropTools bool) {
	switch t := tc.(type) {
	case string:
		switch t {
		case "none":
			return map[string]any{"type": "none"}, true
		case "auto":
			return map[string]any{"type": "auto"}, false
		case "required":
			return map[string]any{"type": "any"}, false
		}
	case map[string]any:
		if fn, ok := t["function"].(map[string]any); ok {
			if name, ok := fn["name"].(string); ok {
				return map[string]any{"type": "tool", "name": name}, false
			}
		}
	}
	return nil, false
}

// objectSchemaOr returns schema, or the empty object schema both APIs accept for a tool without parameters.
func objectSchemaOr(schema any) any {
	if schema == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return schema
}

// anthropicToolsFromOpenAI maps OpenAI's tools[].function{name,
// description, parameters} to Anthropic's tools[]{name, description,
// input_schema}, per the mapping table's tools row.
func anthropicToolsFromOpenAI(toolsRaw []any) []any {
	out := make([]any, 0, len(toolsRaw))
	for _, t := range toolsRaw {
		var tm map[string]any
		var ok bool
		tm, ok = t.(map[string]any)
		if !ok {
			continue
		}
		var fn map[string]any
		fn, _ = tm["function"].(map[string]any)
		entry := map[string]any{
			"name":         fn["name"],
			"input_schema": objectSchemaOr(fn["parameters"]),
		}
		var desc any
		desc, ok = fn["description"]
		if ok {
			entry["description"] = desc
		}
		out = append(out, entry)
	}
	return out
}

// disableParallelToolUse sets Anthropic's flag, which lives in tool_choice. The "none" type calls no tool.
func disableParallelToolUse(out map[string]any) {
	choice, ok := out["tool_choice"].(map[string]any)
	if !ok {
		choice = map[string]any{"type": "auto"}
		out["tool_choice"] = choice
	}
	if choice["type"] != "none" {
		choice["disable_parallel_tool_use"] = true
	}
}

// responseFormatFrom reads OpenAI's response_format. kind is "" for the default, else "json_object" or
// "json_schema". supported is false for any other value.
func responseFormatFrom(req map[string]any) (kind string, schema any, supported bool) {
	v := req["response_format"]
	if v == nil {
		return "", nil, true
	}
	format, _ := v.(map[string]any)
	switch format["type"] {
	case "text":
		return "", nil, true
	case "json_object":
		return "json_object", nil, true
	case "json_schema":
		js, _ := format["json_schema"].(map[string]any)
		return "json_schema", js["schema"], true
	}
	return "", nil, false
}

// anthropicDroppedFields names the request fields that anthropicRequestFromOpenAI leaves out or changes.
func anthropicDroppedFields(req map[string]any) []string {
	var fields []string
	if kind, schema, supported := responseFormatFrom(req); !supported || (kind != "" && schema == nil) {
		fields = append(fields, "response_format")
	}
	if temperatureAboveAnthropicMax(req["temperature"]) {
		fields = append(fields, droppedTemperature)
	}
	return fields
}

// temperatureAboveAnthropicMax is true for a value that OpenAI allows and Anthropic refuses.
func temperatureAboveAnthropicMax(v any) bool {
	t, ok := toFloat64(v)
	return ok && t > anthropicMaxTemperature
}

// anthropicRequestFromOpenAI maps an OpenAI chat request to Anthropic's
// Messages request. It returns a bare *translateError for n>1, truthy
// logit_bias or logprobs, and unmappable content. Consecutive tool messages
// become one user turn.
func anthropicRequestFromOpenAI(req map[string]any) (map[string]any, error) {
	if v, ok := req["n"]; ok {
		if n, ok2 := toFloat64(v); ok2 && n > 1 {
			return nil, unsupportedFieldError("n")
		}
	}
	if v, ok := req["logit_bias"]; ok && isTruthy(v) {
		return nil, unsupportedFieldError("logit_bias")
	}
	if v, ok := req["logprobs"]; ok && isTruthy(v) {
		return nil, unsupportedFieldError("logprobs")
	}

	out := map[string]any{}
	if model, ok := req["model"].(string); ok {
		out["model"] = model
	}

	msgsRaw, _ := withStrippedMessages(req, stripOpenAIMessageSignatures)["messages"].([]any)
	var systemParts []string
	var systemBlocks []any
	systemMarked := false
	anthMsgs := make([]any, 0, len(msgsRaw))
	// Anthropic rejects consecutive same-role turns, so the results of parallel
	// tool calls merge into one user turn.
	var pendingToolResults []any
	// Set when the history has tool_use or tool_result blocks; then tools must
	// stay even for tool_choice "none".
	historyHasToolBlocks := false
	flushPendingToolResults := func() {
		if len(pendingToolResults) == 0 {
			return
		}
		anthMsgs = append(anthMsgs, map[string]any{"role": "user", "content": pendingToolResults})
		pendingToolResults = nil
	}
	for _, m := range msgsRaw {
		var msg map[string]any
		var ok bool
		msg, ok = m.(map[string]any)
		if !ok {
			continue
		}
		var role string
		role, _ = msg["role"].(string)
		switch role {
		case "system", "developer":
			// "developer" is the newer name of "system".
			switch c := msg["content"].(type) {
			case string:
				systemParts = append(systemParts, c)
				if c != "" {
					systemBlocks = append(systemBlocks, map[string]any{"type": "text", "text": c})
				}
			case []any:
				text, err := systemTextFromContentParts(c)
				if err != nil {
					return nil, err
				}
				systemParts = append(systemParts, text)
				for _, part := range c {
					var pm map[string]any
					pm, _ = part.(map[string]any)
					block, marked := systemBlockFromPart(pm)
					if block["text"] != "" {
						if marked {
							systemMarked = true
						}
						systemBlocks = append(systemBlocks, block)
					}
				}
			}
		case "user", "assistant":
			flushPendingToolResults()
			if role == "assistant" {
				var tc []any
				tc, _ = msg["tool_calls"].([]any)
				if len(tc) > 0 {
					historyHasToolBlocks = true
				}
			}
			am, err := anthropicMessageFromOpenAI(msg, role)
			if err != nil {
				return nil, err
			}
			if am != nil {
				anthMsgs = append(anthMsgs, am)
			}
		case "tool":
			historyHasToolBlocks = true
			pendingToolResults = append(pendingToolResults, anthropicToolResultBlock(msg))
		}
	}
	flushPendingToolResults()
	if systemMarked {
		out["system"] = systemBlocks
	} else if len(systemParts) > 0 {
		out["system"] = strings.Join(systemParts, "\n\n")
	}
	out["messages"] = anthMsgs

	maxTokens := int64(anthropicDefaultMaxTokens)
	if n, ok := toInt64(req["max_completion_tokens"]); ok {
		maxTokens = n
	} else if n, ok := toInt64(req["max_tokens"]); ok {
		maxTokens = n
	}
	out["max_tokens"] = maxTokens

	if v, ok := req["temperature"]; ok {
		if temperatureAboveAnthropicMax(v) {
			v = anthropicMaxTemperature
		}
		out["temperature"] = v
	}
	if v, ok := req["top_p"]; ok {
		out["top_p"] = v
	}
	if v, ok := req["stop"]; ok {
		seqs, err := stopSequencesFrom(v)
		if err != nil {
			return nil, err
		}
		if len(seqs) > 0 {
			out["stop_sequences"] = seqs
		}
	}
	if v, ok := req["stream"]; ok {
		out["stream"] = v
	}

	toolsRaw, hasTools := req["tools"].([]any)
	dropTools := false
	if tc, ok := req["tool_choice"]; ok {
		var choice map[string]any
		choice, dropTools = anthropicToolChoiceFromOpenAI(tc)
		// Keep tools when the history uses them.
		if dropTools && historyHasToolBlocks {
			dropTools = false
		}
		// Anthropic rejects tool_choice without tools, so omit it when tools
		// are dropped.
		if choice != nil && !dropTools {
			out["tool_choice"] = choice
		}
	}
	if hasTools && !dropTools {
		out["tools"] = anthropicToolsFromOpenAI(toolsRaw)
		if req["parallel_tool_calls"] == false {
			disableParallelToolUse(out)
		}
	}

	// Anthropic's structured output needs a schema. A format without one is dropped
	// (anthropicDroppedFields), because such requests were always served.
	_, schema, _ := responseFormatFrom(req)
	if schema != nil {
		out["output_config"] = map[string]any{"format": map[string]any{"type": "json_schema", "schema": schema}}
	}

	if v, ok := req["user"]; ok {
		out["metadata"] = map[string]any{"user_id": v}
	}

	return out, nil
}

// anthropicContentBlock is the subset of one Anthropic response content
// block's JSON this translator reads: "text" blocks carry Text, "tool_use"
// blocks carry ID/Name/Input.
type anthropicContentBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text,omitempty"`
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
}

// anthropicUsagePayload is Anthropic's "usage", on replies and on message_start
// and message_delta. The cache counters are reported apart from input_tokens
// and must be billed.
type anthropicUsagePayload struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`

	CacheCreation anthropicCacheCreation `json:"cache_creation"`
}

// anthropicCacheCreation splits cache_creation_input_tokens by lifetime. The
// five-minute part is the rest of the total, so only the one-hour part is read.
type anthropicCacheCreation struct {
	Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
}

// totalInputTokens is fresh input plus both cache counters. Budgets track one
// prompt count, not per-tier prices.
func (p anthropicUsagePayload) totalInputTokens() int64 {
	return p.InputTokens + p.CacheCreationInputTokens + p.CacheReadInputTokens
}

// anthropicResponseBody is the subset of a non-streaming Anthropic
// Messages API response this translator reads.
type anthropicResponseBody struct {
	ID         string                  `json:"id"`
	StopReason string                  `json:"stop_reason"`
	Content    []anthropicContentBlock `json:"content"`
	Usage      anthropicUsagePayload   `json:"usage"`
}

// anthropicFinishReason maps stop_reason to finish_reason; unknown values are
// "stop".
func anthropicFinishReason(stopReason string) string {
	switch stopReason {
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		// A safety refusal must not look like a normal completion.
		return "content_filter"
	default:
		// OpenAI has no "paused" reason, so pause_turn also maps to "stop".
		return "stop"
	}
}

// openAIResponseFromAnthropic maps a non-streaming Anthropic reply to an OpenAI
// chat.completion. The caller supplies model and created.
func openAIResponseFromAnthropic(body []byte, model string, created int64) (map[string]any, usage, error) {
	var resp anthropicResponseBody
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, usage{}, fmt.Errorf("%w: decode anthropic response: %w", errUpstream, err)
	}

	var textParts []string
	var toolCalls []any
	for _, b := range resp.Content {
		switch b.Type {
		case "text":
			textParts = append(textParts, b.Text)
		case "tool_use":
			args, err := reMarshalToolInput(b.Input)
			if err != nil {
				return nil, usage{}, err
			}
			toolCalls = append(toolCalls, map[string]any{
				"id":   b.ID,
				"type": "function",
				"function": map[string]any{
					"name":      b.Name,
					"arguments": args,
				},
			})
		}
	}

	message := map[string]any{"role": "assistant"}
	if len(textParts) > 0 {
		message["content"] = strings.Join(textParts, "")
	} else {
		message["content"] = nil
	}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
	}

	finish := anthropicFinishReason(resp.StopReason)
	u := withAnswerFlags(usage{prompt: resp.Usage.totalInputTokens(), completion: resp.Usage.OutputTokens, cached: resp.Usage.CacheReadInputTokens, cacheWrite: resp.Usage.CacheCreationInputTokens, cacheWrite1h: resp.Usage.CacheCreation.Ephemeral1h}, finish, anthropicHasOutput(resp.Content))

	out := map[string]any{
		"id":      chatCompletionIDPrefix + resp.ID,
		"object":  "chat.completion",
		"created": created,
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finish,
		}},
		"usage": openAIUsageMap(u),
	}
	return out, u, nil
}

// reMarshalToolInput decodes a tool_use block's raw "input" JSON and
// re-marshals it to a compact JSON string, the shape OpenAI's
// tool_calls[].function.arguments field expects. An empty input decodes
// to "{}", matching a tool call with no arguments.
func reMarshalToolInput(raw json.RawMessage) (string, error) {
	parsed := any(map[string]any{})
	if len(raw) > 0 {
		if err := decodeJSONKeepNumbers(raw, &parsed); err != nil {
			return "", fmt.Errorf("%w: decode tool_use input: %w", errUpstream, err)
		}
	}
	b, err := json.Marshal(parsed)
	if err != nil {
		return "", fmt.Errorf("%w: re-marshal tool_use input: %w", errUpstream, err)
	}
	return string(b), nil
}

// anthropicStreamState translates one stream: create it per stream and call
// translate for each event in order.
type anthropicStreamState struct {
	// toolOrdinals maps a content-block index to the 0-based tool-call index,
	// which OpenAI requires to be contiguous; block indexes also count text
	// blocks.
	toolOrdinals map[int]int
	id           string
	model        string
	// finish is the mapped stop reason once message_delta arrived; hasOutput latches on the first text or tool call.
	finish          string
	content         contentChunker
	u               usage
	created         int64
	nextToolOrdinal int
	hasOutput       bool
	// complete latches once the upstream reported a stop reason or message_stop.
	complete bool
	// outBytes counts forwarded delta text, for the estimate when the stream aborts before message_delta.
	outBytes int64
	// input holds the highest input-side counts reported so far.
	input anthropicUsagePayload
}

// newAnthropicStreamState returns an anthropicStreamState for one
// streaming chat completion. model is the gateway-facing model id and
// created the response timestamp every emitted chunk carries — the
// adapter fixes both once, before the first upstream event arrives.
func newAnthropicStreamState(model string, created int64) *anthropicStreamState {
	st := &anthropicStreamState{model: model, created: created, toolOrdinals: map[int]int{}}
	st.content.set(chatCompletionIDPrefix, model, created)
	return st
}

// usage returns the prompt/completion token counts captured so far, from
// the message_start and message_delta events already translated.
func (st *anthropicStreamState) usage() usage {
	return withAnswerFlags(st.u, st.finish, st.hasOutput)
}

// usageOnAbort is usage() for a stream that ended in an error: with no
// reported completion it estimates one from the output already forwarded.
func (st *anthropicStreamState) usageOnAbort() usage {
	u := st.usage()
	if u.completion == 0 && st.outBytes > 0 {
		u.completion = estimateCompletionTokens(st.outBytes)
		u.estimated = true
	}
	return u
}

// chunk builds one OpenAI-shaped "chat.completion.chunk" payload carrying
// delta, and finishReason as its choices[0].finish_reason — nil for the
// JSON null every non-terminal chunk carries.
func (st *anthropicStreamState) chunk(delta map[string]any, finishReason *string) []byte {
	var fr any
	if finishReason != nil {
		fr = *finishReason
	}
	b, err := json.Marshal(map[string]any{
		"id":      chatCompletionIDPrefix + st.id,
		"object":  "chat.completion.chunk",
		"created": st.created,
		"model":   st.model,
		"choices": []any{map[string]any{
			"index":         0,
			"delta":         delta,
			"finish_reason": fr,
		}},
	})
	if err != nil {
		// delta is always built from this file's own map[string]any/string/
		// int64 literals — never a value that can fail to marshal.
		panic(fmt.Sprintf("llmgateway: anthropic stream chunk failed to marshal: %v", err))
	}
	return b
}

// contentChunkHead frames a text-delta chunk with the same alphabetical
// key order json.Marshal gives a map, so the bytes are identical to the
// chunk method's output for map[string]any{"content": text}.
const contentChunkHead = `{"choices":[{"delta":{"content":`

// contentChunker builds text-delta chunks without allocating the envelope
// maps a state's chunk method needs for arbitrary deltas.
type contentChunker struct {
	// tail is the per-stream suffix after the delta text, rebuilt by set.
	tail []byte
}

// set fixes the envelope fields every later chunk carries; call it again
// whenever the stream id changes.
func (c *contentChunker) set(id, model string, created int64) {
	idb, ierr := json.Marshal(id)
	mb, merr := json.Marshal(model)
	if ierr != nil || merr != nil {
		panic("llmgateway: stream chunk failed to marshal id or model")
	}
	t := append([]byte(nil), `},"finish_reason":null,"index":0}],"created":`...)
	t = strconv.AppendInt(t, created, 10)
	t = append(t, `,"id":`...)
	t = append(t, idb...)
	t = append(t, `,"model":`...)
	t = append(t, mb...)
	t = append(t, `,"object":"chat.completion.chunk"}`...)
	c.tail = t
}

func (c *contentChunker) build(text string) []byte {
	out := make([]byte, 0, len(contentChunkHead)+len(text)+len(text)/8+2+len(c.tail))
	out = append(out, contentChunkHead...)
	out = appendJSONString(out, text)
	return append(out, c.tail...)
}

const jsonHex = "0123456789abcdef"

// appendJSONString appends s as a quoted JSON string using
// encoding/json's default escaping (HTML characters, U+2028/U+2029 and
// invalid UTF-8 included), so its output equals json.Marshal(s).
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' && b != '<' && b != '>' && b != '&' {
				i++
				continue
			}
			dst = append(dst, s[start:i]...)
			switch b {
			case '"', '\\':
				dst = append(dst, '\\', b)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', jsonHex[b>>4], jsonHex[b&0xF])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			dst = append(dst, s[start:i]...)
			dst = append(dst, "\xef\xbf\xbd"...)
			i += size
			start = i
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			dst = append(dst, s[start:i]...)
			dst = append(dst, '\\', 'u', '2', '0', '2', jsonHex[r&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}

// usageChunk is the final usage-only chunk, as with
// stream_options.include_usage. Anthropic sends none, so the adapter emits it
// only when the client asked.
func (st *anthropicStreamState) usageChunk() []byte {
	b, err := json.Marshal(map[string]any{
		"id":      chatCompletionIDPrefix + st.id,
		"object":  "chat.completion.chunk",
		"created": st.created,
		"model":   st.model,
		"choices": []any{},
		"usage":   openAIUsageMap(st.u),
	})
	if err != nil {
		// Built entirely from this file's own map[string]any/string/int64
		// literals plus st.u's int64 fields — never a value that can fail
		// to marshal.
		panic(fmt.Sprintf("llmgateway: anthropic stream usage chunk failed to marshal: %v", err))
	}
	return b
}

// anthropicMessageStartPayload is the "message_start" event's data shape.
type anthropicMessageStartPayload struct {
	Message struct {
		ID    string                `json:"id"`
		Usage anthropicUsagePayload `json:"usage"`
	} `json:"message"`
}

// anthropicContentBlockStartPayload is the "content_block_start" event's
// data shape.
type anthropicContentBlockStartPayload struct {
	ContentBlock struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`
	Index int `json:"index"`
}

// anthropicContentBlockDeltaPayload is the "content_block_delta" event's
// data shape: Delta.Type distinguishes "text_delta" (Delta.Text) from
// "input_json_delta" (Delta.PartialJSON).
type anthropicContentBlockDeltaPayload struct {
	Delta struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		Thinking    string `json:"thinking"`
	} `json:"delta"`
	Index int `json:"index"`
}

// anthropicMessageDeltaPayload is the "message_delta" event's data shape.
type anthropicMessageDeltaPayload struct {
	Delta struct {
		StopReason string `json:"stop_reason"`
	} `json:"delta"`
	Usage anthropicUsagePayload `json:"usage"`
}

// anthropicErrorEventPayload is the "error" event's data shape.
type anthropicErrorEventPayload struct {
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

// mergeInputUsage keeps the highest value of each input count: message_delta repeats them cumulatively,
// and an absent one decodes to 0.
func (st *anthropicStreamState) mergeInputUsage(p anthropicUsagePayload) {
	if p.InputTokens > st.input.InputTokens {
		st.input.InputTokens = p.InputTokens
	}
	if p.CacheCreationInputTokens > st.input.CacheCreationInputTokens {
		st.input.CacheCreationInputTokens = p.CacheCreationInputTokens
	}
	if p.CacheReadInputTokens > st.input.CacheReadInputTokens {
		st.input.CacheReadInputTokens = p.CacheReadInputTokens
	}
	if p.CacheCreation.Ephemeral1h > st.input.CacheCreation.Ephemeral1h {
		st.input.CacheCreation.Ephemeral1h = p.CacheCreation.Ephemeral1h
	}
	st.u.prompt = st.input.totalInputTokens()
	st.u.cached = st.input.CacheReadInputTokens
	st.u.cacheWrite = st.input.CacheCreationInputTokens
	st.u.cacheWrite1h = st.input.CacheCreation.Ephemeral1h
}

// translate maps one Anthropic SSE event to zero or more OpenAI chunks. The
// adapter writes "[DONE]" itself, at message_stop or a clean EOF. An "error"
// event returns a chunk to forward and a non-nil error: stop reading. Unknown
// events are ignored. Malformed data on a known event wraps errUpstream,
// because a dropped argument fragment would corrupt a tool call silently.
func (st *anthropicStreamState) translate(ev sseEvent) ([][]byte, error) {
	switch ev.event {
	case "message_start":
		var p anthropicMessageStartPayload
		if err := json.Unmarshal(ev.data, &p); err != nil {
			return nil, fmt.Errorf("%w: decode anthropic message_start event: %w", errUpstream, err)
		}
		st.id = p.Message.ID
		st.content.set(chatCompletionIDPrefix+st.id, st.model, st.created)
		st.mergeInputUsage(p.Message.Usage)
		return [][]byte{st.chunk(map[string]any{"role": "assistant"}, nil)}, nil

	case "content_block_start":
		var p anthropicContentBlockStartPayload
		if err := json.Unmarshal(ev.data, &p); err != nil {
			return nil, fmt.Errorf("%w: decode anthropic content_block_start event: %w", errUpstream, err)
		}
		if p.ContentBlock.Type != "tool_use" {
			return nil, nil
		}
		st.hasOutput = true
		ordinal := st.nextToolOrdinal
		st.toolOrdinals[p.Index] = ordinal
		st.nextToolOrdinal++
		delta := map[string]any{"tool_calls": []any{map[string]any{
			"index": ordinal,
			"id":    p.ContentBlock.ID,
			"type":  "function",
			"function": map[string]any{
				"name":      p.ContentBlock.Name,
				"arguments": "",
			},
		}}}
		return [][]byte{st.chunk(delta, nil)}, nil

	case "content_block_delta":
		var p anthropicContentBlockDeltaPayload
		if err := json.Unmarshal(ev.data, &p); err != nil {
			return nil, fmt.Errorf("%w: decode anthropic content_block_delta event: %w", errUpstream, err)
		}
		switch p.Delta.Type {
		case "text_delta":
			st.outBytes += int64(len(p.Delta.Text))
			if p.Delta.Text != "" {
				st.hasOutput = true
			}
			return [][]byte{st.content.build(p.Delta.Text)}, nil
		case "thinking_delta":
			st.outBytes += int64(len(p.Delta.Thinking))
			return nil, nil
		case "input_json_delta":
			st.outBytes += int64(len(p.Delta.PartialJSON))
			ordinal, ok := st.toolOrdinals[p.Index]
			if !ok {
				// A delta for an unknown block: use its own index rather than
				// lose the fragment.
				ordinal = p.Index
			}
			delta := map[string]any{"tool_calls": []any{map[string]any{
				"index":    ordinal,
				"function": map[string]any{"arguments": p.Delta.PartialJSON},
			}}}
			return [][]byte{st.chunk(delta, nil)}, nil
		default:
			return nil, nil
		}

	case "message_delta":
		var p anthropicMessageDeltaPayload
		if err := json.Unmarshal(ev.data, &p); err != nil {
			return nil, fmt.Errorf("%w: decode anthropic message_delta event: %w", errUpstream, err)
		}
		st.mergeInputUsage(p.Usage)
		st.u.completion = p.Usage.OutputTokens
		reason := anthropicFinishReason(p.Delta.StopReason)
		st.finish = reason
		if p.Delta.StopReason != "" {
			st.complete = true
		}
		return [][]byte{st.chunk(map[string]any{}, &reason)}, nil

	case "message_stop":
		st.complete = true
		return nil, nil

	case "error":
		var p anthropicErrorEventPayload
		if err := json.Unmarshal(ev.data, &p); err != nil {
			return nil, fmt.Errorf("%w: decode anthropic error event: %w", errUpstream, err)
		}
		chunk, err := json.Marshal(map[string]any{
			"error": map[string]any{"message": p.Error.Message, "type": p.Error.Type},
		})
		if err != nil {
			return nil, fmt.Errorf("%w: marshal anthropic error chunk: %w", errUpstream, err)
		}
		return [][]byte{chunk}, fmt.Errorf("llmgateway: anthropic stream error: %s", p.Error.Message)

	default:
		// ping, content_block_stop, and anything unrecognized.
		return nil, nil
	}
}

// --- Anthropic -> OpenAI translation, for /v1/messages requests that resolve
// to another provider type ---

// anthropicSystemToText maps "system" (a string or text blocks) to plain text.
// Other types give "".
func anthropicSystemToText(sys any) (string, error) {
	switch s := sys.(type) {
	case string:
		return s, nil
	case []any:
		return systemTextFromContentParts(s)
	default:
		return "", nil
	}
}

// openAIContentPartFromAnthropicImage maps a base64 image block to an image_url
// data: URI. Other source types are a *translateError.
func openAIContentPartFromAnthropicImage(bm map[string]any) (map[string]any, error) {
	src, _ := bm["source"].(map[string]any)
	srcType, _ := src["type"].(string)
	if srcType != "base64" {
		return nil, &translateError{msg: fmt.Sprintf("image source type %q is not supported for this provider", srcType)}
	}
	mediaType, _ := src["media_type"].(string)
	data, _ := src["data"].(string)
	url := "data:" + mediaType + ";base64," + data
	return map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}}, nil
}

// openAIToolCallFromAnthropic maps a tool_use block to a tool_calls[] entry,
// re-encoding input as a JSON string.
func openAIToolCallFromAnthropic(bm map[string]any) (map[string]any, error) {
	id, _ := bm["id"].(string)
	name, _ := bm["name"].(string)
	input := bm["input"]
	if input == nil {
		input = map[string]any{}
	}
	argsBytes, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal tool_use input: %w", errUpstream, err)
	}
	return map[string]any{
		"id":   id,
		"type": "function",
		"function": map[string]any{
			"name":      name,
			"arguments": string(argsBytes),
		},
	}, nil
}

// openAIToolMessageFromAnthropic maps a tool_result block to a role:"tool"
// message. OpenAI has no error flag, so is_error becomes an "Error: " prefix.
func openAIToolMessageFromAnthropic(bm map[string]any) map[string]any {
	toolUseID, _ := bm["tool_use_id"].(string)
	content := openAIToolResultContentString(bm["content"])
	if isErr, _ := bm["is_error"].(bool); isErr {
		content = "Error: " + content
	}
	return map[string]any{"role": "tool", "tool_call_id": toolUseID, "content": content}
}

// openAIToolResultContentString turns tool_result content (string, block array
// or absent) into the string OpenAI requires: null content is rejected.
func openAIToolResultContentString(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, block := range c {
			var bm map[string]any
			var ok bool
			bm, ok = block.(map[string]any)
			if !ok {
				continue
			}
			var text string
			text, ok = bm["text"].(string)
			if ok {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "")
	default:
		return ""
	}
}

// openAIImagesFromToolResult returns a tool_result's images, which an OpenAI tool message cannot carry.
// An image that is not base64 is left out and named in dropped.
func openAIImagesFromToolResult(content any) ([]any, []string) {
	var images []any
	var dropped []string
	blocks, _ := content.([]any)
	for _, block := range blocks {
		var bm map[string]any
		var ok bool
		bm, ok = block.(map[string]any)
		if !ok || bm["type"] != "image" {
			continue
		}
		part, err := openAIContentPartFromAnthropicImage(bm)
		if err != nil {
			// Yaegi keeps the last value when := misses in a loop, so declare first.
			var src map[string]any
			var srcType string
			src, _ = bm["source"].(map[string]any)
			srcType, _ = src["type"].(string)
			dropped = append(dropped, "tool_result image source "+srcType)
			continue
		}
		images = append(images, part)
	}
	return images, dropped
}

// insertToolResultImages puts images in one user message after the last tool message,
// joining the user message that already follows it.
func insertToolResultImages(msgs, images []any) []any {
	if len(images) == 0 {
		return msgs
	}
	at := len(msgs)
	for at > 0 {
		var m map[string]any
		m, _ = msgs[at-1].(map[string]any)
		if m["role"] == "tool" {
			break
		}
		at--
	}
	if at < len(msgs) {
		next, _ := msgs[at].(map[string]any)
		if parts, ok := next["content"].([]any); ok && next["role"] == "user" {
			next["content"] = append(images, parts...)
			return msgs
		}
	}
	out := append([]any{}, msgs[:at]...)
	out = append(out, map[string]any{"role": "user", "content": images})
	return append(out, msgs[at:]...)
}

// openAIMessagesFromAnthropic maps one Anthropic message to OpenAI messages,
// keeping the block order: each tool_result becomes its own role:"tool" message
// where it stood. OpenAI rejects a tool message that does not directly follow
// its tool_calls. It also returns the block types it dropped (document,
// thinking and so on).
func openAIMessagesFromAnthropic(role string, content any) ([]any, []string, error) {
	if s, ok := content.(string); ok {
		return []any{map[string]any{"role": role, "content": s}}, nil, nil
	}

	blocksRaw, ok := content.([]any)
	if !ok {
		// Missing content is an empty message, not an error.
		return []any{map[string]any{"role": role, "content": ""}}, nil, nil
	}

	var out []any
	var dropped []string
	var pendingContent []any
	var pendingToolCalls []any
	var resultImages []any
	flushPending := func() {
		if len(pendingContent) == 0 && len(pendingToolCalls) == 0 {
			return
		}
		m := map[string]any{"role": role}
		if len(pendingContent) > 0 {
			m["content"] = pendingContent
		} else {
			m["content"] = nil
		}
		if len(pendingToolCalls) > 0 {
			m["tool_calls"] = pendingToolCalls
		}
		out = append(out, m)
		pendingContent = nil
		pendingToolCalls = nil
	}

	for _, b := range blocksRaw {
		var bm map[string]any
		var ok bool
		bm, ok = b.(map[string]any)
		if !ok {
			continue
		}
		var bt string
		bt, _ = bm["type"].(string)
		switch bt {
		case "text":
			var text string
			text, _ = bm["text"].(string)
			pendingContent = append(pendingContent, map[string]any{"type": "text", "text": text})
		case "image":
			part, err := openAIContentPartFromAnthropicImage(bm)
			if err != nil {
				return nil, nil, err
			}
			pendingContent = append(pendingContent, part)
		case "tool_use":
			tc, err := openAIToolCallFromAnthropic(bm)
			if err != nil {
				return nil, nil, err
			}
			pendingToolCalls = append(pendingToolCalls, tc)
		case "tool_result":
			flushPending()
			out = append(out, openAIToolMessageFromAnthropic(bm))
			images, skipped := openAIImagesFromToolResult(bm["content"])
			dropped = append(dropped, skipped...)
			resultImages = append(resultImages, images...)
		default:
			// A block without "type" is malformed, not unsupported, so it is
			// not reported.
			if bt != "" {
				dropped = append(dropped, bt)
			}
		}
	}
	flushPending()
	return insertToolResultImages(out, resultImages), dropped, nil
}

// openAIToolsFromAnthropic maps tools to OpenAI functions. Server tools (run by
// Anthropic) and nameless tools are skipped and reported.
func openAIToolsFromAnthropic(toolsRaw []any) ([]any, []string) {
	out := make([]any, 0, len(toolsRaw))
	var dropped []string
	for _, t := range toolsRaw {
		var tm map[string]any
		var ok bool
		tm, ok = t.(map[string]any)
		if !ok {
			continue
		}
		// Yaegi keeps the last value when := misses in a loop, so declare first.
		var name, kind string
		name, _ = tm["name"].(string)
		kind, _ = tm["type"].(string)
		if kind != "" && kind != "custom" && (isAnthropicServerTool(kind) || name == "") {
			dropped = append(dropped, "tool type "+kind)
			continue
		}
		fn := map[string]any{"name": tm["name"], "parameters": objectSchemaOr(tm["input_schema"])}
		var desc any
		desc, ok = tm["description"]
		if ok {
			fn["description"] = desc
		}
		out = append(out, map[string]any{"type": "function", "function": fn})
	}
	return out, dropped
}

// anthropicServerTools are the type prefixes of the tools that Anthropic runs, from
// platform.claude.com/docs/en/agents-and-tools/tool-use/tool-reference. Every other kind runs on the client.
var anthropicServerTools = []string{"web_search_", "web_fetch_", "code_execution_", "advisor_", "tool_search_tool_", "mcp_toolset"}

func isAnthropicServerTool(kind string) bool {
	for _, prefix := range anthropicServerTools {
		if strings.HasPrefix(kind, prefix) {
			return true
		}
	}
	return false
}

// openAIToolsHaveName reports whether tools defines the function name.
func openAIToolsHaveName(tools []any, name any) bool {
	// Comparing two any values that both hold an object panics.
	want, ok := name.(string)
	if !ok {
		return false
	}
	for _, t := range tools {
		var tm map[string]any
		tm, _ = t.(map[string]any)
		var fn map[string]any
		fn, _ = tm["function"].(map[string]any)
		var got string
		var ok bool
		got, ok = fn["name"].(string)
		if ok && got == want {
			return true
		}
	}
	return false
}

// openAIToolChoiceFromAnthropic maps tool_choice. "none" is reported as dropped
// by the caller.
func openAIToolChoiceFromAnthropic(tc any) any {
	tm, ok := tc.(map[string]any)
	if !ok {
		return nil
	}
	switch t, _ := tm["type"].(string); t {
	case "auto":
		return "auto"
	case "any":
		return "required"
	case "tool":
		name, _ := tm["name"].(string)
		return map[string]any{"type": "function", "function": map[string]any{"name": name}}
	default:
		return nil
	}
}

// openAIResponseFormatFromOutputConfig maps output_config.format of type json_schema to response_format, and
// names what it cannot map. "strict" stays off: OpenAI then refuses schemas with optional properties.
func openAIResponseFormatFromOutputConfig(v any) (map[string]any, []string) {
	config, ok := v.(map[string]any)
	if !ok {
		return nil, []string{"output_config"}
	}
	var responseFormat map[string]any
	var unmapped []string
	for key, value := range config {
		if value == nil {
			continue
		}
		if key != "format" {
			unmapped = append(unmapped, "output_config."+key)
			continue
		}
		var format map[string]any
		format, _ = value.(map[string]any)
		var schema map[string]any
		schema, _ = format["schema"].(map[string]any)
		if format["type"] != "json_schema" || schema == nil {
			unmapped = append(unmapped, "output_config.format")
			continue
		}
		// OpenAI requires a name; Anthropic has none.
		responseFormat = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "response", "schema": schema}}
	}
	sort.Strings(unmapped)
	return responseFormat, unmapped
}

// openAIReasoningModelPrefixes are model ids that reject "max_tokens" with 400
// and need "max_completion_tokens". Case-sensitive.
var openAIReasoningModelPrefixes = []string{"o1", "o3", "o4", "gpt-5"}

// isOpenAIReasoningModel matches the bare id, after any "provider/" prefix.
func isOpenAIReasoningModel(model string) bool {
	if _, rest, ok := strings.Cut(model, "/"); ok {
		model = rest
	}
	for _, prefix := range openAIReasoningModelPrefixes {
		if strings.HasPrefix(model, prefix) {
			return true
		}
	}
	return false
}

// openAIRequestFromAnthropic maps an Anthropic Messages request to an OpenAI
// chat request. It returns a bare *translateError for unmappable content, plus
// the recognized fields and block types it dropped (deduplicated); the caller
// logs them, so this stays free of *Gateway.
func openAIRequestFromAnthropic(req map[string]any) (map[string]any, []string, error) {
	out := map[string]any{}
	modelStr, _ := req["model"].(string)
	if modelStr != "" {
		out["model"] = modelStr
	}

	// Each dropped name is logged once per request.
	var dropped []string
	droppedSeen := map[string]bool{}
	addDropped := func(name string) {
		// Most names carry client text, and each one is logged.
		name = shortenRefusedText(name)
		if !droppedSeen[name] {
			droppedSeen[name] = true
			dropped = append(dropped, name)
		}
	}

	msgs := make([]any, 0, 1)
	if sys, ok := req["system"]; ok {
		text, err := anthropicSystemToText(sys)
		if err != nil {
			return nil, nil, err
		}
		if text != "" {
			msgs = append(msgs, map[string]any{"role": "system", "content": text})
		}
	}

	msgsRaw, _ := req["messages"].([]any)
	for _, m := range mergeToolRuns(msgsRaw) {
		var msg map[string]any
		var ok bool
		msg, ok = m.(map[string]any)
		if !ok {
			continue
		}
		var role string
		role, _ = msg["role"].(string)
		converted, droppedBlocks, err := openAIMessagesFromAnthropic(role, msg["content"])
		if err != nil {
			return nil, nil, err
		}
		msgs = append(msgs, converted...)
		for _, bt := range droppedBlocks {
			addDropped(bt)
		}
	}
	out["messages"] = msgs

	if v, ok := req["max_tokens"]; ok {
		if n, ok2 := toInt64(v); ok2 {
			// Reasoning models reject "max_tokens".
			if isOpenAIReasoningModel(modelStr) {
				out["max_completion_tokens"] = n
			} else {
				out["max_tokens"] = n
			}
		}
	}
	if v, ok := req["temperature"]; ok {
		out["temperature"] = v
	}
	if v, ok := req["top_p"]; ok {
		out["top_p"] = v
	}
	if seqs, ok := req["stop_sequences"].([]any); ok && len(seqs) > 0 {
		out["stop"] = seqs
	}
	if isStreamingRequested(req) {
		out["stream"] = true
	}

	var tools []any
	allToolsDropped := false
	if toolsRaw, ok := req["tools"].([]any); ok {
		converted, droppedTools := openAIToolsFromAnthropic(toolsRaw)
		for _, name := range droppedTools {
			addDropped(name)
		}
		tools = converted
		// OpenAI rejects an empty tools array, so none is sent when every tool was dropped.
		allToolsDropped = len(tools) == 0 && len(droppedTools) > 0
		if !allToolsDropped {
			out["tools"] = tools
		}
	}
	if tc, ok := req["tool_choice"]; ok {
		tm, _ := tc.(map[string]any)
		if tm["type"] == "tool" && !openAIToolsHaveName(tools, tm["name"]) && req["tools"] != nil {
			name, _ := tm["name"].(string)
			addDropped("tool_choice:" + name)
		} else if allToolsDropped {
			addDropped("tool_choice")
		} else if choice := openAIToolChoiceFromAnthropic(tc); choice != nil {
			out["tool_choice"] = choice
		} else if tm, ok := tc.(map[string]any); ok && tm["type"] == "none" {
			// OpenAI has no equivalent: report it.
			addDropped("tool_choice:none")
		}
	}

	if tm, ok := req["tool_choice"].(map[string]any); ok && tm["disable_parallel_tool_use"] == true && out["tools"] != nil {
		out["parallel_tool_calls"] = false
	}

	if meta, ok := req["metadata"].(map[string]any); ok {
		if uid, ok := meta["user_id"]; ok {
			out["user"] = uid
		}
	}

	if _, ok := req["thinking"]; ok {
		addDropped("thinking")
	}
	// OpenAI has no top_k: report it.
	if _, ok := req["top_k"]; ok {
		addDropped("top_k")
	}
	if v := req["output_config"]; v != nil {
		responseFormat, unmapped := openAIResponseFormatFromOutputConfig(v)
		if responseFormat != nil {
			out["response_format"] = responseFormat
		}
		for _, name := range unmapped {
			addDropped(name)
		}
	}

	return out, dropped, nil
}

// openAIChatResponseBody is the part of a non-streaming chat.completion read
// here. A pointer Content tells null (tool calls only) from "".
type openAIChatResponseBody struct {
	ID      string `json:"id"`
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			Content   *string `json:"content"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Usage chatStreamUsage `json:"usage"`
}

// anthropicToolInputFromOpenAI decodes an OpenAI tool_calls[].function.
// arguments JSON string into a generic Go value for Anthropic's
// tool_use.input field, the mirror of reMarshalToolInput above (which
// goes the other way: a decoded value re-marshaled to a string). An empty
// arguments string decodes to an empty object, matching a tool call with
// no arguments.
func anthropicToolInputFromOpenAI(argsStr string) (any, error) {
	input := any(map[string]any{})
	if argsStr != "" {
		if err := decodeJSONKeepNumbers([]byte(argsStr), &input); err != nil {
			return nil, fmt.Errorf("%w: decode tool_calls[].function.arguments: %w", errUpstream, err)
		}
	}
	return input, nil
}

// anthropicStopReasonFromOpenAI maps finish_reason to stop_reason.
// stop_sequence cannot be reported: OpenAI does not say which string matched.
func anthropicStopReasonFromOpenAI(finishReason string) string {
	switch finishReason {
	case "length":
		return "max_tokens"
	case "tool_calls":
		return "tool_use"
	case "content_filter":
		return "refusal"
	default:
		return "end_turn"
	}
}

// anthropicMessageIDFromOpenAI turns "chatcmpl-x" into "msg_x".
func anthropicMessageIDFromOpenAI(id string) string {
	return "msg_" + strings.TrimPrefix(id, chatCompletionIDPrefix)
}

// anthropicResponseFromOpenAI maps a non-streaming chat.completion to an
// Anthropic reply; model is the client's requested alias.
func anthropicResponseFromOpenAI(body []byte, model string) (map[string]any, error) {
	var resp openAIChatResponseBody
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("%w: decode openai response: %w", errUpstream, err)
	}

	var content []any
	stopReason := "end_turn"
	if len(resp.Choices) > 0 {
		choice := resp.Choices[0]
		if choice.Message.Content != nil && *choice.Message.Content != "" {
			content = append(content, map[string]any{"type": "text", "text": *choice.Message.Content})
		}
		for _, tc := range choice.Message.ToolCalls {
			input, err := anthropicToolInputFromOpenAI(tc.Function.Arguments)
			if err != nil {
				// A length stop cuts the arguments short. stop_reason max_tokens reports it.
				if choice.FinishReason == "length" {
					continue
				}
				return nil, err
			}
			content = append(content, map[string]any{
				"type":  "tool_use",
				"id":    tc.ID,
				"name":  tc.Function.Name,
				"input": input,
			})
		}
		stopReason = anthropicStopReasonFromOpenAI(choice.FinishReason)
	}
	if content == nil {
		content = []any{}
	}

	out := map[string]any{
		"id":            anthropicMessageIDFromOpenAI(resp.ID),
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       content,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage": anthropicUsageMap(resp.Usage.PromptTokens,
			cachedPromptTokens(resp.Usage.PromptDetails.CachedTokens, resp.Usage.PromptCacheHitTokens),
			resp.Usage.CompletionTokens),
	}
	return out, nil
}
