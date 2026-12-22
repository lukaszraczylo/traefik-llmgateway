package traefikllmgateway

import (
	"encoding/json"
	"net/http"
	"strings"
)

const (
	// errorLogMaxBody is the largest error body that the request log decodes.
	errorLogMaxBody = 64 << 10
	// errorParamMaxParts bounds the parts of a parameter path.
	errorParamMaxParts = 8
	// errorValueOther replaces each value that the lists below do not hold.
	errorValueOther = "other"
)

// requestLogUpstreamError tells why a provider refused an attempt. A provider can repeat the prompt
// or a key anywhere in its error, so each string here comes from a fixed list.
type requestLogUpstreamError struct {
	Provider string `json:"provider"`
	Type     string `json:"type,omitempty"`
	Code     string `json:"code,omitempty"`
	Param    string `json:"param,omitempty"`
	Cause    string `json:"cause,omitempty"`
	Status   int    `json:"status"`
}

// knownErrorValues are the error types and codes that the log can show.
var knownErrorValues = map[string]bool{
	"api_error": true, "authentication_error": true, "billing_error": true, "invalid_request_error": true,
	"not_found_error": true, "overloaded_error": true, "permission_error": true, "rate_limit_error": true,
	"request_too_large": true, "server_error": true, "timeout_error": true, "upstream_error": true,
	"context_length_exceeded": true, "exceed_context_size_error": true, "insufficient_quota": true,
	"invalid_api_key": true, "invalid_value": true, "missing_required_parameter": true,
	"model_not_found": true, "rate_limit_exceeded": true, "string_above_max_length": true,
	"tokens": true, "requests": true, "unknown_parameter": true, "unsupported_parameter": true,
	"unsupported_value": true,
	"BadRequestError":   true, "InternalServerError": true, "NotFoundError": true,
	"DEADLINE_EXCEEDED": true, "FAILED_PRECONDITION": true, "INTERNAL": true, "INVALID_ARGUMENT": true,
	"NOT_FOUND": true, "PERMISSION_DENIED": true, "RESOURCE_EXHAUSTED": true, "UNAUTHENTICATED": true,
	"UNAVAILABLE": true,
}

// knownErrorParams are the request fields that a parameter path can name.
var knownErrorParams = map[string]bool{
	"content": true, "effort": true, "frequency_penalty": true, "function": true, "image_url": true,
	"input": true, "input_schema": true, "logprobs": true, "max_completion_tokens": true,
	"max_tokens": true, "messages": true, "metadata": true, "model": true, "n": true, "name": true,
	"parallel_tool_calls": true, "parameters": true, "presence_penalty": true, "reasoning_effort": true,
	"response_format": true, "role": true, "seed": true, "stop": true, "stream": true,
	"stream_options": true, "system": true, "temperature": true, "text": true, "thinking": true,
	"tool_call_id": true, "tool_calls": true, "tool_choice": true, "tools": true, "top_k": true,
	"top_logprobs": true, "top_p": true, "type": true,
}

type errorCause struct {
	fragment string
	cause    string
}

// errorCauses maps lowercase fragments of a provider's message to a cause. The first match wins.
var errorCauses = []errorCause{
	{"system message must be", "systemOrder"},
	{"roles must alternate", "roleOrder"},
	{"no user query", "noUserMessage"},
	{"tool choice", "toolChoice"},
	{"tool_choice", "toolChoice"},
	{"response_format", "responseFormat"},
	{"max_completion_tokens", "maxTokens"},
	{"max_tokens", "maxTokens"},
	{"chat template", "chatTemplate"},
	{"chat_template", "chatTemplate"},
}

// setUpstreamError keeps what the log can show when provider refused an attempt.
func (rec *requestRecord) setUpstreamError(provider string, err error) {
	perr, ok := err.(*providerHTTPError)
	if rec == nil || !ok {
		return
	}
	rec.upstreamError = describeUpstreamError(provider, perr)
}

func describeUpstreamError(provider string, perr *providerHTTPError) *requestLogUpstreamError {
	out := &requestLogUpstreamError{Provider: provider, Status: perr.status}
	if len(perr.body) > errorLogMaxBody {
		return out
	}
	var body map[string]any
	if json.Unmarshal(perr.body, &body) != nil {
		return out
	}
	kind := body["type"]
	if inner, ok := body["error"].(map[string]any); ok {
		body = inner
		kind = body["type"]
		if kind == nil {
			// Gemini names the type "status".
			kind = body["status"]
		}
	}
	out.Type = knownErrorValue(kind)
	out.Code = knownErrorValue(body["code"])
	out.Param = knownErrorParam(body["param"])
	message, _ := body["message"].(string)
	out.Cause = upstreamErrorCause(perr.status, message)
	return out
}

// upstreamErrorCause reads the cause from the message of a refused request. Other statuses use the
// same words for something else, for example "too many tokens" for a rate limit.
func upstreamErrorCause(status int, message string) string {
	if status != http.StatusBadRequest && status != http.StatusRequestEntityTooLarge && status != http.StatusUnprocessableEntity {
		return ""
	}
	if isContextOverflowBody([]byte(message)) {
		return "contextOverflow"
	}
	if len(message) > contextOverflowScanBytes {
		message = message[:contextOverflowScanBytes]
	}
	lower := strings.ToLower(message)
	for i := 0; i < len(errorCauses); i++ {
		if strings.Contains(lower, errorCauses[i].fragment) {
			return errorCauses[i].cause
		}
	}
	return ""
}

func knownErrorValue(v any) string {
	s, _ := v.(string)
	if s == "" || knownErrorValues[s] {
		return s
	}
	return errorValueOther
}

// knownErrorParam returns the path of a parameter without its indexes. A part that is not a known
// request field becomes "other", because a client chooses names such as those of its tools.
func knownErrorParam(v any) string {
	s, _ := v.(string)
	if s == "" {
		return ""
	}
	parts := strings.Split(s, ".")
	if len(parts) > errorParamMaxParts {
		return errorValueOther
	}
	for i := 0; i < len(parts); i++ {
		if at := strings.IndexByte(parts[i], '['); at > 0 {
			parts[i] = parts[i][:at]
		}
		if !knownErrorParams[parts[i]] {
			parts[i] = errorValueOther
		}
	}
	return strings.Join(parts, ".")
}
