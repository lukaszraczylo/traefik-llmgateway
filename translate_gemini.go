package traefikllmgateway

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strconv"
	"strings"
)

// geminiAPIPrefix is the path segment every Gemini generateContent-family
// and embedding-family URL is built under, followed by "{model}:{method}".
const geminiAPIPrefix = "/v1beta/models/"

// geminiUnsupportedFieldError is unsupportedFieldError with a message that
// names Gemini.
func geminiUnsupportedFieldError(field string) *translateError {
	return &translateError{msg: fmt.Sprintf("%s is not supported for gemini models", field)}
}

// geminiSystemTextFromContentParts joins system text parts with "\n". A
// non-text part is a *translateError, not silently dropped.
func geminiSystemTextFromContentParts(parts []any) (string, error) {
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
			return "", &translateError{msg: fmt.Sprintf("system message content part type %q is not supported for gemini models", ptype)}
		}
		var text string
		text, _ = pm["text"].(string)
		texts = append(texts, text)
	}
	return strings.Join(texts, "\n"), nil
}

// dataURIHasBase64Param reports a "base64" parameter anywhere in the
// ";"-separated parameters of a data: URI.
func dataURIHasBase64Param(rawParams string) bool {
	if rawParams == "" {
		return false
	}
	for _, p := range strings.Split(rawParams, ";") {
		if p == "base64" {
			return true
		}
	}
	return false
}

// geminiInlineDataFromDataURI turns a data: image URL into inlineData. The
// media type stops at the first ";". inlineData.data is always base64, so a URI
// without the base64 parameter is rejected: its raw text would be sent as
// base64. Other URLs are a *translateError.
func geminiInlineDataFromDataURI(uri string) (map[string]any, error) {
	rest, ok := strings.CutPrefix(uri, "data:")
	if !ok {
		return nil, &translateError{msg: "image_url must be a data: URI (http(s) image URLs are not supported for gemini models)"}
	}
	header, data, ok := strings.Cut(rest, ",")
	if !ok {
		return nil, &translateError{msg: "malformed data: URI in image_url"}
	}
	mimeType, rawParams, _ := strings.Cut(header, ";")
	if !dataURIHasBase64Param(rawParams) {
		return nil, &translateError{msg: "data: URI in image_url must be base64-encoded"}
	}
	return map[string]any{"mimeType": mimeType, "data": data}, nil
}

// geminiPartFromOpenAI maps one content part. Unknown part types are dropped,
// not an error.
func geminiPartFromOpenAI(pm map[string]any) (map[string]any, error) {
	switch ptype, _ := pm["type"].(string); ptype {
	case "text":
		text, _ := pm["text"].(string)
		return map[string]any{"text": text}, nil
	case "refusal":
		text, _ := pm["refusal"].(string)
		return map[string]any{"text": text}, nil
	case "image_url":
		iu, _ := pm["image_url"].(map[string]any)
		url, _ := iu["url"].(string)
		inline, err := geminiInlineDataFromDataURI(url)
		if err != nil {
			return nil, err
		}
		return map[string]any{"inlineData": inline}, nil
	default:
		return nil, nil
	}
}

// geminiFunctionCallPartFromOpenAI maps a tool_calls[] entry to a functionCall
// part and returns its id and name. The later tool message is matched by name,
// so the caller records id -> name.
func geminiFunctionCallPartFromOpenAI(tc any) (map[string]any, string, string, error) {
	tm, ok := tc.(map[string]any)
	if !ok {
		return nil, "", "", &translateError{msg: "assistant tool_calls[] entry is malformed"}
	}
	id, _ := tm["id"].(string)
	fn, _ := tm["function"].(map[string]any)
	name, _ := fn["name"].(string)
	argsStr, _ := fn["arguments"].(string)

	args := any(map[string]any{})
	if argsStr != "" {
		if err := decodeJSONKeepNumbers([]byte(argsStr), &args); err != nil {
			return nil, "", "", &translateError{msg: "assistant tool_calls[].function.arguments is not valid JSON"}
		}
	}
	part := map[string]any{"functionCall": map[string]any{"name": name, "args": args}}
	if _, signature := decodeToolCallID(id); signature != "" {
		part["thoughtSignature"] = signature
	}
	return part, id, name, nil
}

// geminiMessageFromOpenAI maps a user or assistant message (geminiRole "user"
// or "model") and records tool call ids in toolNameByID.
func geminiMessageFromOpenAI(msg map[string]any, geminiRole string, toolNameByID map[string]string) (map[string]any, error) {
	var parts []any
	switch c := msg["content"].(type) {
	case string:
		if c != "" {
			parts = append(parts, map[string]any{"text": c})
		}
	case []any:
		for _, p := range c {
			var pm map[string]any
			var ok bool
			pm, ok = p.(map[string]any)
			if !ok {
				continue
			}
			part, err := geminiPartFromOpenAI(pm)
			if err != nil {
				return nil, err
			}
			if part != nil {
				parts = append(parts, part)
			}
		}
	}

	if geminiRole == "model" {
		toolCalls, _ := msg["tool_calls"].([]any)
		for _, tc := range toolCalls {
			part, id, name, err := geminiFunctionCallPartFromOpenAI(tc)
			if err != nil {
				return nil, err
			}
			if id != "" {
				toolNameByID[id] = name
			}
			parts = append(parts, part)
		}
	}

	if parts == nil && geminiRole == "model" {
		refusal, _ := msg["refusal"].(string)
		if refusal == "" {
			// The API rejects an empty turn, so it is left out.
			return nil, nil
		}
		parts = []any{map[string]any{"text": refusal}}
	}
	if parts == nil {
		parts = []any{}
	}
	return map[string]any{"role": geminiRole, "parts": parts}, nil
}

// geminiFunctionResponsePart maps a role:"tool" message to a functionResponse
// part. An unknown tool_call_id is a *translateError.
func geminiFunctionResponsePart(msg map[string]any, toolNameByID map[string]string) (map[string]any, error) {
	toolCallID, _ := msg["tool_call_id"].(string)
	name, ok := toolNameByID[toolCallID]
	if !ok {
		return nil, &translateError{msg: fmt.Sprintf("role:tool message references unknown tool_call_id %q", toolCallID)}
	}
	return map[string]any{
		"functionResponse": map[string]any{
			"name":     name,
			"response": map[string]any{"content": msg["content"]},
		},
	}, nil
}

// geminiSkipSignature is Google's documented value for a function call that has no signature.
const geminiSkipSignature = "skip_thought_signature_validator"

// skipMissingSignatures marks unsigned calls of the current turn. Gemini validates the first call of each step only.
func skipMissingSignatures(contents []any) {
	for i := len(contents) - 1; i >= 0; i-- {
		var content map[string]any
		content, _ = contents[i].(map[string]any)
		var parts []any
		parts, _ = content["parts"].([]any)
		if content["role"] == "user" {
			if !isFunctionResponseContent(parts) {
				return
			}
			continue
		}
		signFirstCall(parts)
	}
}

func isFunctionResponseContent(parts []any) bool {
	if len(parts) == 0 {
		return false
	}
	first, _ := parts[0].(map[string]any)
	_, ok := first["functionResponse"]
	return ok
}

func signFirstCall(parts []any) {
	for i := 0; i < len(parts); i++ {
		var part map[string]any
		part, _ = parts[i].(map[string]any)
		if _, ok := part["functionCall"]; !ok {
			continue
		}
		if _, signed := part["thoughtSignature"]; !signed {
			part["thoughtSignature"] = geminiSkipSignature
		}
		return
	}
}

// geminiToolsFromOpenAI maps tools to functionDeclarations.
func geminiToolsFromOpenAI(toolsRaw []any) []any {
	decls := make([]any, 0, len(toolsRaw))
	for _, t := range toolsRaw {
		var tm map[string]any
		var ok bool
		tm, ok = t.(map[string]any)
		if !ok {
			continue
		}
		var fn map[string]any
		fn, _ = tm["function"].(map[string]any)
		entry := map[string]any{"name": fn["name"]}
		var desc any
		desc, ok = fn["description"]
		if ok {
			entry["description"] = desc
		}
		// parametersJsonSchema takes plain JSON Schema. A function without parameters omits it.
		if params := fn["parameters"]; params != nil {
			entry["parametersJsonSchema"] = params
		}
		decls = append(decls, entry)
	}
	return []any{map[string]any{"functionDeclarations": decls}}
}

// geminiToolConfigFromOpenAI maps tool_choice to functionCallingConfig; Gemini
// has a real NONE mode. An unknown shape returns nil and the field is omitted.
func geminiToolConfigFromOpenAI(tc any) map[string]any {
	switch t := tc.(type) {
	case string:
		switch t {
		case "none":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "NONE"}}
		case "auto":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "AUTO"}}
		case "required":
			return map[string]any{"functionCallingConfig": map[string]any{"mode": "ANY"}}
		}
	case map[string]any:
		if fn, ok := t["function"].(map[string]any); ok {
			if name, ok := fn["name"].(string); ok {
				return map[string]any{"functionCallingConfig": map[string]any{
					"mode":                 "ANY",
					"allowedFunctionNames": []any{name},
				}}
			}
		}
	}
	return nil
}

// geminiRequestFromOpenAI maps an OpenAI chat request to Gemini's
// generateContent body. It returns a bare *translateError for n>1, truthy
// logit_bias or logprobs, and unmappable content or tool ids. Consecutive tool
// messages become one "user" entry. It never reads "model": the model goes in
// the URL.
func geminiRequestFromOpenAI(req map[string]any) (map[string]any, error) {
	if v, ok := req["n"]; ok {
		if n, ok2 := toFloat64(v); ok2 && n > 1 {
			return nil, geminiUnsupportedFieldError("n")
		}
	}
	if v, ok := req["logit_bias"]; ok && isTruthy(v) {
		return nil, geminiUnsupportedFieldError("logit_bias")
	}
	if v, ok := req["logprobs"]; ok && isTruthy(v) {
		return nil, geminiUnsupportedFieldError("logprobs")
	}

	out := map[string]any{}

	msgsRaw, _ := req["messages"].([]any)
	var systemParts []string
	contents := make([]any, 0, len(msgsRaw))
	toolNameByID := map[string]string{}

	// The results of parallel tool calls go into one contents entry.
	var pendingFuncResponses []any
	flushPending := func() {
		if len(pendingFuncResponses) == 0 {
			return
		}
		contents = append(contents, map[string]any{"role": "user", "parts": pendingFuncResponses})
		pendingFuncResponses = nil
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
			case []any:
				text, err := geminiSystemTextFromContentParts(c)
				if err != nil {
					return nil, err
				}
				systemParts = append(systemParts, text)
			}
		case "user":
			flushPending()
			gm, err := geminiMessageFromOpenAI(msg, "user", toolNameByID)
			if err != nil {
				return nil, err
			}
			contents = append(contents, gm)
		case "assistant":
			flushPending()
			gm, err := geminiMessageFromOpenAI(msg, "model", toolNameByID)
			if err != nil {
				return nil, err
			}
			if gm != nil {
				contents = append(contents, gm)
			}
		case "tool":
			part, err := geminiFunctionResponsePart(msg, toolNameByID)
			if err != nil {
				return nil, err
			}
			pendingFuncResponses = append(pendingFuncResponses, part)
		}
	}
	flushPending()

	skipMissingSignatures(contents)
	if len(systemParts) > 0 {
		out["systemInstruction"] = map[string]any{"parts": []any{map[string]any{"text": strings.Join(systemParts, "\n\n")}}}
	}
	out["contents"] = contents

	genConfig := map[string]any{}
	var maxTokens int64
	var hasMaxTokens bool
	// Two statements, not one multi-value assignment: Yaegi panics on mixing a
	// variable and a literal in one.
	if n, ok := toInt64(req["max_completion_tokens"]); ok {
		maxTokens = n
		hasMaxTokens = true
	} else if v, ok := req["max_tokens"]; ok {
		if n, ok2 := toInt64(v); ok2 {
			maxTokens = n
			hasMaxTokens = true
		}
	}
	if hasMaxTokens {
		genConfig["maxOutputTokens"] = maxTokens
	}
	if v, ok := req["temperature"]; ok {
		genConfig["temperature"] = v
	}
	if v, ok := req["top_p"]; ok {
		genConfig["topP"] = v
	}
	if v, ok := req["stop"]; ok {
		seqs, err := stopSequencesFrom(v)
		if err != nil {
			return nil, err
		}
		if len(seqs) > 0 {
			genConfig["stopSequences"] = seqs
		}
	}
	kind, schema, supported := responseFormatFrom(req)
	if !supported {
		return nil, geminiUnsupportedFieldError("response_format")
	}
	if kind != "" {
		genConfig["responseMimeType"] = "application/json"
	}
	if schema != nil {
		genConfig["responseJsonSchema"] = schema
	}
	if len(genConfig) > 0 {
		out["generationConfig"] = genConfig
	}

	if toolsRaw, ok := req["tools"].([]any); ok && len(toolsRaw) > 0 {
		out["tools"] = geminiToolsFromOpenAI(toolsRaw)
	}
	if tc, ok := req["tool_choice"]; ok {
		if toolConfig := geminiToolConfigFromOpenAI(tc); toolConfig != nil {
			out["toolConfig"] = toolConfig
		}
	}

	return out, nil
}

// geminiFunctionCall is a "functionCall" part. ID is optional in Gemini, so one
// is synthesized: OpenAI requires it.
type geminiFunctionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// geminiPart is the subset of one Gemini response content part's JSON this
// translator reads: a text part carries Text, a function-call part carries
// FunctionCall.
type geminiPart struct {
	FunctionCall     *geminiFunctionCall `json:"functionCall,omitempty"`
	Text             string              `json:"text,omitempty"`
	ThoughtSignature string              `json:"thoughtSignature,omitempty"`
}

// geminiContent is a Gemini response candidate's "content" object.
type geminiContent struct {
	Role  string       `json:"role"`
	Parts []geminiPart `json:"parts"`
}

// geminiCandidate is one entry of a Gemini response's "candidates" array.
type geminiCandidate struct {
	FinishReason string        `json:"finishReason"`
	Content      geminiContent `json:"content"`
}

// geminiUsageMetadata is "usageMetadata". ThoughtsTokenCount is billed as
// output but not included in CandidatesTokenCount.
type geminiUsageMetadata struct {
	PromptTokenCount     int64 `json:"promptTokenCount"`
	CandidatesTokenCount int64 `json:"candidatesTokenCount"`
	ThoughtsTokenCount   int64 `json:"thoughtsTokenCount"`
	// CachedContentTokenCount is the cache-read share of PromptTokenCount.
	CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
}

// geminiGenerateContentResponse is a reply or one stream chunk. UsageMetadata
// is a pointer to tell no usage from zero usage.
type geminiGenerateContentResponse struct {
	ResponseID string `json:"responseId"`
	// Error is set when a stream fails after it started.
	Error          json.RawMessage      `json:"error"`
	UsageMetadata  *geminiUsageMetadata `json:"usageMetadata"`
	PromptFeedback geminiPromptFeedback `json:"promptFeedback"`
	Candidates     []geminiCandidate    `json:"candidates"`
}

// geminiPromptFeedback reports a blocked prompt: BlockReason set and no
// candidates.
type geminiPromptFeedback struct {
	BlockReason string `json:"blockReason"`
}

// geminiDroppedFields names the request fields that geminiRequestFromOpenAI leaves out.
// Gemini has no switch for parallel calls, and without tools there is nothing to disable.
func geminiDroppedFields(req map[string]any) []string {
	if tools, _ := req["tools"].([]any); len(tools) > 0 && req["parallel_tool_calls"] == false {
		return []string{"parallel_tool_calls"}
	}
	return nil
}

// geminiFinishReason maps finishReason to finish_reason; safety reasons are
// "content_filter". Gemini has no tool-call reason, so "stop" becomes
// "tool_calls" when hasFunctionCall.
func geminiFinishReason(reason string, hasFunctionCall bool) string {
	switch reason {
	case "MAX_TOKENS", "CONTINUATION":
		return "length"
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "LANGUAGE", "ESCALATION",
		"IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION":
		return "content_filter"
	default:
		if hasFunctionCall {
			return "tool_calls"
		}
		return "stop"
	}
}

// geminiFailedFinish reports a failed generation, which OpenAI's finish reasons cannot express.
func geminiFailedFinish(reason string) bool {
	switch reason {
	case "MALFORMED_FUNCTION_CALL", "UNEXPECTED_TOOL_CALL", "TOO_MANY_TOOL_CALLS", "MISSING_THOUGHT_SIGNATURE",
		"MALFORMED_RESPONSE", "OTHER", "IMAGE_OTHER", "NO_IMAGE", "PUP_LIMITED_DISABLED":
		return true
	}
	return false
}

func errGeminiFailedFinish(reason string) error {
	return fmt.Errorf("%w: gemini stopped with %s", errUpstream, reason)
}

// geminiToolCallID returns a synthesized tool_calls[].id: tag is random per response, so ids never repeat across turns.
func geminiToolCallID(tag string, ordinal int) string {
	return "call_" + tag + "_" + strconv.Itoa(ordinal)
}

func newToolCallTag() string {
	return strconv.FormatUint(rand.Uint64(), 36) // #nosec G404 -- uniqueness only, not a secret
}

// geminiClientToolCallID is the id the client receives, carrying the part's thoughtSignature.
func geminiClientToolCallID(p geminiPart, tag string, ordinal int) string {
	id := p.FunctionCall.ID
	if !usableToolCallBaseID(id) {
		id = geminiToolCallID(tag, ordinal)
	}
	return encodeToolCallID(id, p.ThoughtSignature)
}

// geminiResponseIDOrFallback returns responseID, else an id from created,
// because Gemini does not always send one.
func geminiResponseIDOrFallback(responseID string, created int64) string {
	if responseID != "" {
		return responseID
	}
	return fmt.Sprintf("gemini-%d", created)
}

// openAIResponseFromGemini maps candidates[0] of a non-streaming reply; the
// caller supplies model and created. A blocked prompt is "content_filter" with
// null content, not an empty "stop".
func openAIResponseFromGemini(body []byte, model string, created int64) (map[string]any, usage, error) {
	var resp geminiGenerateContentResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, usage{}, fmt.Errorf("%w: decode gemini response: %w", errUpstream, err)
	}

	var textParts []string
	var toolCalls []any
	var finishReasonRaw string
	if len(resp.Candidates) > 0 {
		c := resp.Candidates[0]
		finishReasonRaw = c.FinishReason
		ordinal := 0
		tag := newToolCallTag()
		for _, p := range c.Content.Parts {
			switch {
			case p.FunctionCall != nil:
				args, err := reMarshalToolInput(p.FunctionCall.Args)
				if err != nil {
					return nil, usage{}, err
				}
				id := geminiClientToolCallID(p, tag, ordinal)
				toolCalls = append(toolCalls, map[string]any{
					"id":   id,
					"type": "function",
					"function": map[string]any{
						"name":      p.FunctionCall.Name,
						"arguments": args,
					},
				})
				ordinal++
			case p.Text != "":
				textParts = append(textParts, p.Text)
			}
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

	finishReason := geminiFinishReason(finishReasonRaw, len(toolCalls) > 0)
	promptBlocked := len(resp.Candidates) == 0 && resp.PromptFeedback.BlockReason != ""
	if promptBlocked {
		finishReason = "content_filter"
		message["content"] = nil
	}

	u := withAnswerFlags(usage{prompt: resp.UsageMetadata.safePrompt(), completion: resp.UsageMetadata.safeCompletion(), cached: resp.UsageMetadata.safeCached()}, finishReason, len(textParts) > 0 || len(toolCalls) > 0)

	if geminiFailedFinish(finishReasonRaw) {
		return nil, u, errGeminiFailedFinish(finishReasonRaw)
	}

	out := map[string]any{
		"id":      chatCompletionIDPrefix + geminiResponseIDOrFallback(resp.ResponseID, created),
		"object":  "chat.completion",
		"created": created,
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finishReason,
		}},
		"usage": openAIUsageMap(u),
	}
	return out, u, nil
}

// safePrompt returns m.PromptTokenCount, or 0 when m is nil (no
// usageMetadata was present on the response at all).
func (m *geminiUsageMetadata) safePrompt() int64 {
	if m == nil {
		return 0
	}
	return m.PromptTokenCount
}

// safeCached returns m.CachedContentTokenCount, or 0 when m is nil.
func (m *geminiUsageMetadata) safeCached() int64 {
	if m == nil {
		return 0
	}
	return m.CachedContentTokenCount
}

// safeCompletion is candidates plus thoughts tokens, or 0 for nil.
func (m *geminiUsageMetadata) safeCompletion() int64 {
	if m == nil {
		return 0
	}
	return m.CandidatesTokenCount + m.ThoughtsTokenCount
}

// geminiStreamState translates one stream: create it per stream and call
// translate for each event in order.
type geminiStreamState struct {
	id    string
	model string
	// finish is the mapped finish reason once a chunk carried one; hasOutput latches on the first text or tool call.
	finish string
	// toolTag makes this stream's synthesized call ids unique.
	toolTag string
	content contentChunker
	u       usage
	created int64
	// nextToolOrdinal is the per-stream contiguous tool-call counter lesson
	// (a) requires.
	nextToolOrdinal int
	startedRole     bool
	// Latches: the finish chunk usually arrives later without the functionCall
	// part, and its reason is "STOP" either way.
	sawFunctionCall bool
	hasOutput       bool
}

// newGeminiStreamState starts with an id from created, so all chunks share one
// stable id if the first chunk has no responseId.
func newGeminiStreamState(model string, created int64) *geminiStreamState {
	st := &geminiStreamState{model: model, created: created, id: geminiResponseIDOrFallback("", created), toolTag: newToolCallTag()}
	st.content.set(chatCompletionIDPrefix+st.id, model, created)
	return st
}

// usage returns the prompt/completion token counts captured so far, from
// whichever chunk's usageMetadata was translated most recently.
func (st *geminiStreamState) usage() usage {
	return withAnswerFlags(st.u, st.finish, st.hasOutput)
}

// chunk builds one OpenAI-shaped "chat.completion.chunk" payload carrying
// delta, and finishReason as its choices[0].finish_reason — nil for the
// JSON null every non-terminal chunk carries.
func (st *geminiStreamState) chunk(delta map[string]any, finishReason *string) []byte {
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
		panic(fmt.Sprintf("llmgateway: gemini stream chunk failed to marshal: %v", err))
	}
	return b
}

// usageChunk is the final usage-only chunk, as with
// stream_options.include_usage. Gemini sends none, so the adapter emits it only
// when the client asked.
func (st *geminiStreamState) usageChunk() []byte {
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
		panic(fmt.Sprintf("llmgateway: gemini stream usage chunk failed to marshal: %v", err))
	}
	return b
}

// translate maps one Gemini SSE event, a full GenerateContentResponse, to zero
// or more OpenAI chunks: a role delta first, then text, tool call and
// finish_reason deltas. The last usageMetadata wins. Malformed data wraps
// errUpstream.
func (st *geminiStreamState) translate(ev sseEvent) ([][]byte, error) {
	var resp geminiGenerateContentResponse
	if err := json.Unmarshal(ev.data, &resp); err != nil {
		return nil, fmt.Errorf("%w: decode gemini stream chunk: %w", errUpstream, err)
	}

	if len(resp.Error) > 0 && string(resp.Error) != "null" {
		return nil, fmt.Errorf("%w: gemini stream error: %s", errUpstream, resp.Error)
	}

	// The id is fixed on the first chunk; a later responseId is ignored.
	isFirstChunk := !st.startedRole
	if isFirstChunk && resp.ResponseID != "" {
		st.id = resp.ResponseID
		st.content.set(chatCompletionIDPrefix+st.id, st.model, st.created)
	}

	if resp.UsageMetadata != nil {
		st.u = usage{prompt: resp.UsageMetadata.safePrompt(), completion: resp.UsageMetadata.safeCompletion(), cached: resp.UsageMetadata.safeCached()}
	}

	var chunks [][]byte
	if isFirstChunk {
		st.startedRole = true
		chunks = append(chunks, st.chunk(map[string]any{"role": "assistant"}, nil))
	}

	if len(resp.Candidates) == 0 {
		// A blocked prompt has no candidates, so emit content_filter here or
		// the stream ends with no finish_reason.
		if resp.PromptFeedback.BlockReason != "" {
			reason := "content_filter"
			st.finish = reason
			chunks = append(chunks, st.chunk(map[string]any{}, &reason))
		}
		return chunks, nil
	}
	c := resp.Candidates[0]

	for _, p := range c.Content.Parts {
		switch {
		case p.FunctionCall != nil:
			st.sawFunctionCall = true
			args, err := reMarshalToolInput(p.FunctionCall.Args)
			if err != nil {
				return chunks, err
			}
			id := geminiClientToolCallID(p, st.toolTag, st.nextToolOrdinal)
			delta := map[string]any{"tool_calls": []any{map[string]any{
				"index": st.nextToolOrdinal,
				"id":    id,
				"type":  "function",
				"function": map[string]any{
					"name":      p.FunctionCall.Name,
					"arguments": args,
				},
			}}}
			st.nextToolOrdinal++
			st.hasOutput = true
			chunks = append(chunks, st.chunk(delta, nil))
		case p.Text != "":
			st.hasOutput = true
			chunks = append(chunks, st.content.build(p.Text))
		}
	}

	if geminiFailedFinish(c.FinishReason) {
		return chunks, errGeminiFailedFinish(c.FinishReason)
	}
	if c.FinishReason != "" {
		reason := geminiFinishReason(c.FinishReason, st.sawFunctionCall)
		st.finish = reason
		chunks = append(chunks, st.chunk(map[string]any{}, &reason))
	}

	return chunks, nil
}

// geminiEmbeddingValues is the "embedding" or one "embeddings[]" entry's
// JSON shape on a Gemini embedContent/batchEmbedContents response.
type geminiEmbeddingValues struct {
	Values []float64 `json:"values"`
}

// geminiEmbedContentResponse is the response body shape for Gemini's
// :embedContent endpoint (the OpenAI single-string-input case).
type geminiEmbedContentResponse struct {
	Embedding geminiEmbeddingValues `json:"embedding"`
}

// geminiBatchEmbedContentsResponse is the response body shape for Gemini's
// :batchEmbedContents endpoint (the OpenAI array-input case).
type geminiBatchEmbedContentsResponse struct {
	Embeddings []geminiEmbeddingValues `json:"embeddings"`
}

// geminiEmbedContentRequest builds the :embedContent request body for a
// single OpenAI embeddings input string, per the embeddings mapping table.
func geminiEmbedContentRequest(text string) map[string]any {
	return map[string]any{
		"content": map[string]any{"parts": []any{map[string]any{"text": text}}},
	}
}

// geminiBatchEmbedContentsRequest builds :batchEmbedContents. model is the bare
// id; each entry needs the "models/" prefix.
func geminiBatchEmbedContentsRequest(model string, texts []string) map[string]any {
	requests := make([]any, 0, len(texts))
	for _, text := range texts {
		requests = append(requests, map[string]any{
			"model":   "models/" + model,
			"content": map[string]any{"parts": []any{map[string]any{"text": text}}},
		})
	}
	return map[string]any{"requests": requests}
}

// geminiEmbeddingInputTexts returns "input" as strings, and whether it was a
// single string, which selects :embedContent over :batchEmbedContents.
func geminiEmbeddingInputTexts(input any) ([]string, bool, error) {
	switch v := input.(type) {
	case string:
		return []string{v}, true, nil
	case []any:
		texts := make([]string, 0, len(v))
		for _, e := range v {
			var s string
			var ok bool
			s, ok = e.(string)
			if !ok {
				return nil, false, &translateError{msg: "input[] entries must be strings"}
			}
			texts = append(texts, s)
		}
		return texts, false, nil
	default:
		return nil, false, &translateError{msg: "input must be a string or an array of strings"}
	}
}

// estimatedEmbeddingTokens estimates ceil(characters/4): Gemini embedding
// endpoints report no usage.
func estimatedEmbeddingTokens(texts []string) int64 {
	var chars int64
	for _, t := range texts {
		chars += int64(len(t))
	}
	return (chars + 3) / 4
}

// openAIEmbeddingResponseFromGemini maps an embed reply (single selects the
// shape) to an OpenAI embeddings list. usage reports estimatedTokens and is
// marked estimated.
func openAIEmbeddingResponseFromGemini(body []byte, single bool, model string, estimatedTokens int64) (map[string]any, usage, error) {
	var vectors [][]float64
	if single {
		var resp geminiEmbedContentResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, usage{}, fmt.Errorf("%w: decode gemini embedContent response: %w", errUpstream, err)
		}
		vectors = [][]float64{resp.Embedding.Values}
	} else {
		var resp geminiBatchEmbedContentsResponse
		if err := json.Unmarshal(body, &resp); err != nil {
			return nil, usage{}, fmt.Errorf("%w: decode gemini batchEmbedContents response: %w", errUpstream, err)
		}
		vectors = make([][]float64, len(resp.Embeddings))
		for i, e := range resp.Embeddings {
			vectors[i] = e.Values
		}
	}

	data := make([]any, len(vectors))
	for i, v := range vectors {
		data[i] = map[string]any{"object": "embedding", "index": i, "embedding": v}
	}

	u := usage{prompt: estimatedTokens, estimated: true}
	out := map[string]any{
		"object": "list",
		"data":   data,
		"model":  model,
		"usage": map[string]any{
			"prompt_tokens": u.prompt,
			"total_tokens":  u.prompt,
		},
	}
	return out, u, nil
}
