package traefikllmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync/atomic"
	"time"
)

// maxPassthroughBytes caps a client passthrough request body. It is larger than
// maxRequestBytes so that native multimodal payloads fit.
const maxPassthroughBytes = 32 << 20

// maxAccountingTeeBytes caps how much of a non-streaming JSON reply is copied
// for usage accounting. The client still receives the whole reply, unbuffered.
const maxAccountingTeeBytes = 4 << 20

// maxAccountingTeeTotalBytes caps the bytes all concurrent accounting tees
// may retain together. A response that cannot reserve room is accounted
// from the truncated-body estimate instead of its parsed usage.
const maxAccountingTeeTotalBytes = 256 << 20

// sseAccountingTailBytes is the rolling tail kept of a reply or event that is
// too large to decode whole, so that a trailing usage object stays readable.
const sseAccountingTailBytes = 64 << 10

var sseDataMarker = []byte("data:")

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// maxModelPeekBytes caps how much of a passthrough body peekPassthroughModel
// reads to find the top-level "model" field. The rest streams to the upstream
// unread.
//
// Operator contract: for a group with a non-empty Models list, a request whose
// path names no model and whose "model" field is not within this window is
// denied with 403 (fail closed).
const maxModelPeekBytes = 64 << 10

// maxRefusedModelChars bounds caller-supplied model text in a refusal's
// log line, event and 402 body.
const maxRefusedModelChars = 128

// undeterminedModelLabel stands in for the model of a refusal whose body
// did not yield one.
const undeterminedModelLabel = "(undetermined)"

// shortenRefusedText cuts caller-supplied text to maxRefusedModelChars
// bytes on a rune boundary, marking the cut.
func shortenRefusedText(s string) string {
	if len(s) <= maxRefusedModelChars {
		return s
	}
	return strings.ToValidUTF8(s[:maxRefusedModelChars], "") + "..."
}

// passthroughBinaryContentTypePrefixes lists the Content-Types that
// peekPassthroughModel never reads, because they carry no JSON "model" field.
//
// It must stay a skip-list. Content-Type is client-controlled, so an allow-list
// lets a client avoid model enforcement by omitting or changing it.
var passthroughBinaryContentTypePrefixes = []string{
	"multipart/",
	"audio/",
	"image/",
	"video/",
	"application/octet-stream",
}

// isPassthroughBinaryContentType reports whether contentType matches one
// of passthroughBinaryContentTypePrefixes, case-insensitively.
func isPassthroughBinaryContentType(contentType string) bool {
	ct := strings.ToLower(contentType)
	for _, prefix := range passthroughBinaryContentTypePrefixes {
		if strings.HasPrefix(ct, prefix) {
			return true
		}
	}
	return false
}

// hopByHopHeaders lists the RFC 7230 6.1 hop-by-hop headers, stripped from the
// upstream request and from the reply.
var hopByHopHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
	"Proxy-Authorization": true,
	"Proxy-Connection":    true,
	"Te":                  true,
	"Trailer":             true,
}

// gatewayCredentialHeaders are the client's gateway-authentication headers, as
// auth.go's presentedKey reads them. They are stripped so the client's gateway
// key never reaches a provider.
var gatewayCredentialHeaders = map[string]bool{
	"Authorization": true,
	"X-Api-Key":     true,
}

// clientNegotiationHeaders are stripped from the upstream request only.
// http.Transport decompresses a reply only when it added Accept-Encoding
// itself, so a forwarded one leaves gzip bytes that usage accounting cannot
// parse.
var clientNegotiationHeaders = map[string]bool{
	"Accept-Encoding": true,
}

// dangerousClientHeaders are client headers stripped on both proxy paths
// (provider passthrough and MCP/A2A target proxy). They assert an identity that
// a target must not trust from a tenant: the target trusts the gateway's
// network position, and auth.identify already set the caller.
var dangerousClientHeaders = map[string]bool{
	"Forwarded":       true,
	"X-Remote-User":   true,
	"X-Remote-Groups": true,
	"Cookie":          true,
	"X-Real-Ip":       true,
	"True-Client-Ip":  true,
	"Remote-User":     true,
	"Remote-Groups":   true,
	"Remote-Email":    true,
	"Remote-Name":     true,
	// An upstream or its router can act on these instead of the real request line.
	"X-Http-Method-Override": true,
	"X-Http-Method":          true,
	"X-Method-Override":      true,
	"X-Original-Url":         true,
	"X-Rewrite-Url":          true,
}

// dangerousClientHeaderPrefixes are header-name prefixes (canonical casing)
// stripped with dangerousClientHeaders. In-cluster auth proxies such as
// oauth2-proxy assert identity with these, so a tenant must not set them.
var dangerousClientHeaderPrefixes = []string{"X-Forwarded-", "X-Auth-", "X-Authentik-", "Cf-Access-"}

// providerCredentialRetargetHeaders are also stripped on the provider
// passthrough path only, so a tenant cannot redirect billing or attribution
// away from the operator's configuration. anthropic-beta is included although
// it also carries feature flags. The MCP/A2A proxy carries no provider
// credential and passes nil.
var providerCredentialRetargetHeaders = map[string]bool{
	"Openai-Organization": true,
	"Openai-Project":      true,
	"Anthropic-Beta":      true,
}

// dangerousResponseHeaders are upstream reply headers that proxyUpstream never
// relays, on provider and MCP/A2A paths alike. The gateway origin also serves
// /admin, so an upstream must not set cookies or browser security policy for
// it. The account ids would tell a tenant which operator account is billed.
//
// It is a deny-list on purpose: client SDKs read other provider headers, such
// as rate-limit telemetry, and passthrough must relay them.
var dangerousResponseHeaders = map[string]bool{
	"Set-Cookie":                true,
	"Strict-Transport-Security": true,
	"Content-Security-Policy":   true,
	"Openai-Organization":       true,
	"Openai-Project":            true,
	"Anthropic-Organization-Id": true,
}

// Hardening values on every non-admin response. Set before dispatch, so an
// upstream X-Content-Type-Options copied over them wins. An upstream
// Content-Security-Policy is stripped above, so the gateway value stays.
const (
	relayContentTypeOptions    = "nosniff"
	relayContentSecurityPolicy = "sandbox"
)

func setRelayHardeningHeaders(h http.Header) {
	h.Set("X-Content-Type-Options", relayContentTypeOptions)
	h.Set("Content-Security-Policy", relayContentSecurityPolicy)
}

// dangerousResponseHeaderPrefixes strips every upstream Access-Control-*
// header: the CORS policy of the gateway origin belongs to the gateway.
var dangerousResponseHeaderPrefixes = []string{"Access-Control-"}

// stripHeaderPrefixes deletes every header in h whose canonical name starts
// with one of prefixes. Deleting from a map during range is safe in Go.
func stripHeaderPrefixes(h http.Header, prefixes []string) {
	for k := range h {
		for _, prefix := range prefixes {
			if strings.HasPrefix(k, prefix) {
				h.Del(k)
				break
			}
		}
	}
}

// copyHeadersExcept copies every header in src to dst except the keys in any of
// excepts. net/http canonicalizes parsed header keys, so an exact map lookup
// matches.
func copyHeadersExcept(dst, src http.Header, excepts ...map[string]bool) {
	for k, vs := range src {
		skip := false
		for _, ex := range excepts {
			if ex[k] {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		dst[k] = append([]string(nil), vs...)
	}
}

// connectionNamedHeaders lists the headers that h's Connection header marks as
// hop-by-hop.
func connectionNamedHeaders(h http.Header) map[string]bool {
	named := map[string]bool{}
	for _, v := range h.Values("Connection") {
		for _, name := range strings.Split(v, ",") {
			named[http.CanonicalHeaderKey(strings.TrimSpace(name))] = true
		}
	}
	return named
}

// passthroughRoute splits "/{providerName}/{rest...}". Pass
// r.URL.EscapedPath(), never r.URL.Path: decoding turns "%2f" into a routing
// separator and "%23" into a fragment that truncates the upstream URL. ok is
// false for an empty or "/" path. The caller must check that the provider is
// configured.
func passthroughRoute(path string) (string, string, bool) {
	trimmed := strings.TrimPrefix(path, "/")
	if trimmed == "" {
		return "", "", false
	}
	providerName, rest, _ := strings.Cut(trimmed, "/")
	if providerName == "" {
		return "", "", false
	}
	return providerName, rest, true
}

// hasTraversalSegment reports whether rest, still escaped, can resolve to a
// ".." segment on an upstream. The decoding here is for validation only: the
// upstream URL keeps the client's encoding.
//
// It rejects what a permissive upstream can read as "..": encoded slashes, ";"
// path parameters (Tomcat and Spring ignore them), backslashes (some servers
// treat them as "/"), and any "%" left after one unescape, which can hide
// double encoding. That last rule also refuses a legitimate literal "%25"; fail
// closed. A rest that does not unescape is rejected too.
func hasTraversalSegment(rest string) bool {
	decoded, err := url.PathUnescape(rest)
	if err != nil {
		return true
	}
	if strings.Contains(decoded, "%") {
		return true
	}
	normalized := strings.ReplaceAll(decoded, `\`, "/")
	for _, seg := range strings.Split(normalized, "/") {
		if i := strings.IndexByte(seg, ';'); i >= 0 {
			seg = seg[:i]
		}
		if seg == ".." {
			return true
		}
	}
	return false
}

// cappedAccountingBuffer is the accounting side of the io.TeeReader around a
// non-streaming JSON reply. It stores the first maxAccountingTeeBytes and keeps
// a rolling tail of sseAccountingTailBytes from the rest, so a trailing usage
// object stays readable. truncated records that the cap was hit, so the caller
// skips a full parse of cut-off JSON.
//
// The tail is outside teeBudget: under 2*sseAccountingTailBytes retained per
// truncated reply.
type cappedAccountingBuffer struct {
	budget    *teeBudget
	tail      []byte
	buf       bytes.Buffer
	reserved  int64
	overflow  int64
	truncated bool
}

// teeBudget bounds the bytes that all in-flight accounting tees hold together.
// It uses the sync/atomic function forms for Yaegi.
type teeBudget struct {
	used  int64
	limit int64
}

func newTeeBudget(limit int64) *teeBudget { return &teeBudget{limit: limit} }

// reserve claims n bytes and reports whether the budget had room.
func (b *teeBudget) reserve(n int64) bool {
	for {
		cur := atomic.LoadInt64(&b.used)
		if cur+n > b.limit {
			return false
		}
		if atomic.CompareAndSwapInt64(&b.used, cur, cur+n) {
			return true
		}
	}
}

func (b *teeBudget) free(n int64) { atomic.AddInt64(&b.used, -n) }

// release returns the tee's reserved bytes to the budget. It is safe on a
// nil receiver and idempotent.
func (c *cappedAccountingBuffer) release() {
	if c == nil || c.budget == nil || c.reserved == 0 {
		return
	}
	c.budget.free(c.reserved)
	c.reserved = 0
}

// Write always reports the full length: io.TeeReader aborts the client copy on
// a short write.
func (c *cappedAccountingBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if c.truncated {
		c.addTail(p)
		return n, nil
	}
	remaining := maxAccountingTeeBytes - c.buf.Len()
	if remaining <= 0 {
		c.truncated = true
		c.addTail(p)
		return n, nil
	}
	stored := p
	var overflow []byte
	if len(p) > remaining {
		stored = p[:remaining]
		overflow = p[remaining:]
		c.truncated = true
	}
	if c.budget != nil {
		if !c.budget.reserve(int64(len(stored))) {
			c.truncated = true
			c.addTail(p)
			return n, nil
		}
		c.reserved += int64(len(stored))
	}
	c.buf.Write(stored) //nolint:errcheck // bytes.Buffer.Write never errors
	if len(overflow) > 0 {
		c.addTail(overflow)
	}
	return n, nil
}

func (c *cappedAccountingBuffer) addTail(p []byte) {
	c.tail = appendRollingTail(c.tail, p)
	c.overflow += int64(len(p))
}

// scanTail returns the end of the reply: the tail, preceded by the end of the
// stored head when no bytes are missing between them, so a usage object that
// straddles the cap stays readable.
func (c *cappedAccountingBuffer) scanTail() []byte {
	if c.overflow != int64(len(c.tail)) {
		return lastTailBytes(c.tail)
	}
	head := c.buf.Bytes()
	if len(head) > sseAccountingTailBytes {
		head = head[len(head)-sseAccountingTailBytes:]
	}
	joined := make([]byte, 0, len(head)+len(c.tail))
	joined = append(joined, head...)
	return append(joined, c.tail...)
}

// tailBytes returns the last (at most) sseAccountingTailBytes of the bytes
// Write did not store in buf.
func (c *cappedAccountingBuffer) tailBytes() []byte { return lastTailBytes(c.tail) }

// appendRollingTail appends a copy of p to tail and keeps at least the last
// sseAccountingTailBytes, at most twice that; read it with lastTailBytes. A p
// that alone reaches the cap replaces the tail.
func appendRollingTail(tail, p []byte) []byte {
	if len(p) >= sseAccountingTailBytes {
		return append(tail[:0], p[len(p)-sseAccountingTailBytes:]...)
	}
	tail = append(tail, p...)
	if len(tail) >= 2*sseAccountingTailBytes {
		tail = append(tail[:0], tail[len(tail)-sseAccountingTailBytes:]...)
	}
	return tail
}

func lastTailBytes(tail []byte) []byte {
	if len(tail) > sseAccountingTailBytes {
		return tail[len(tail)-sseAccountingTailBytes:]
	}
	return tail
}

// sseAccountingBuffer reads usage from an SSE reply as it passes through the
// io.TeeReader around the client copy, so Write always reports success.
type sseAccountingBuffer struct {
	budget *teeBudget
	// These fields parse usage during the stream, so a final event of any size
	// is read. typeName selects the provider's shapes.
	typeName string
	model    string
	event    string
	// line is the unfinished line, data the open event's joined data lines.
	line []byte
	data []byte
	// events counts "data:" markers as a completion estimate when no usage
	// arrives. A marker split across two writes is missed.
	events   int64
	outBytes int64
	reserved int64
	u        usage
	// over marks an event past the bound: data then holds only its tail.
	over    bool
	hasData bool
	afterCR bool
}

// Write implements io.Writer.
func (b *sseAccountingBuffer) Write(p []byte) (int, error) {
	b.events += int64(bytes.Count(p, sseDataMarker))
	b.parse(p)
	return len(p), nil
}

// parse splits p into lines, ending on CR, LF or CRLF as readSSE does.
func (b *sseAccountingBuffer) parse(p []byte) {
	for len(p) > 0 {
		if b.afterCR && p[0] == '\n' {
			p = p[1:]
			b.afterCR = false
			continue
		}
		b.afterCR = false
		// One search for both: a search per byte value rescans CR-ended lines.
		i := bytes.IndexAny(p, "\r\n")
		if i >= 0 && p[i] == '\r' {
			b.afterCR = true
		}
		if i < 0 {
			b.addLine(p)
			return
		}
		b.addLine(p[:i])
		b.endLine()
		p = p[i+1:]
	}
}

// addLine extends the unfinished line. Past the event bound, or without tee
// budget, only the event's tail is kept.
func (b *sseAccountingBuffer) addLine(p []byte) {
	if !b.over {
		size := int64(len(b.data) + len(b.line) + len(p))
		if size > maxAccountingTeeBytes || !b.grow(size) {
			b.over = true
			b.hasData = b.hasData || bytes.HasPrefix(b.line, sseDataMarker)
			b.data = appendRollingTail(appendRollingTail(nil, b.data), b.line)
			b.line = nil
		}
	}
	if b.over {
		b.data = appendRollingTail(b.data, p)
		return
	}
	b.line = append(b.line, p...)
}

// grow reserves budget for an event of size bytes. The first
// sseAccountingTailBytes are free, like the rolling tail.
func (b *sseAccountingBuffer) grow(size int64) bool {
	need := size - sseAccountingTailBytes - b.reserved
	if b.budget == nil || need <= 0 {
		return true
	}
	if !b.budget.reserve(need) {
		return false
	}
	b.reserved += need
	return true
}

// release returns the reserved bytes and drops the buffers. It is safe on a
// nil receiver.
func (b *sseAccountingBuffer) release() {
	if b == nil {
		return
	}
	if b.budget != nil && b.reserved > 0 {
		b.budget.free(b.reserved)
	}
	b.reserved = 0
	b.line = nil
	b.data = nil
}

func (b *sseAccountingBuffer) endLine() {
	if b.over {
		// The line breaks of an oversized event do not matter to the tail scan.
		if len(b.data) > 0 && b.data[len(b.data)-1] == '\n' {
			b.endEvent()
			return
		}
		b.data = appendRollingTail(b.data, []byte{'\n'})
		return
	}
	line := b.line
	b.line = b.line[:0]
	if len(line) == 0 {
		b.endEvent()
		return
	}
	colon := bytes.IndexByte(line, ':')
	if colon <= 0 {
		return
	}
	value := bytes.TrimPrefix(line[colon+1:], []byte(" "))
	switch string(line[:colon]) {
	case "event":
		b.event = string(value)
	case "data":
		if b.hasData {
			b.data = append(b.data, '\n')
		}
		b.data = append(b.data, value...)
		b.hasData = true
	}
}

func (b *sseAccountingBuffer) endEvent() {
	switch {
	case b.over:
		if u, ok := tailEventUsage(b.typeName, b.data); ok {
			b.u = mergeTailUsage(b.u, u)
		}
	case b.hasData && len(b.data) > 0:
		b.apply(sseEvent{event: b.event, data: b.data})
	}
	b.release()
	b.event = ""
	b.over = false
	b.hasData = false
}

func (b *sseAccountingBuffer) apply(ev sseEvent) {
	if b.typeName == providerTypeAnthropic {
		b.outBytes += anthropicDeltaBytes(ev.data)
	}
	// Most events are deltas: once the model is known, only usage matters.
	if b.model != "" && !bytes.Contains(ev.data, []byte(`"usage`)) {
		return
	}
	applySSEUsage(b.typeName, ev, &b.u, &b.model)
}

// finish reads an event the stream left open and returns what was seen.
func (b *sseAccountingBuffer) finish(providerName string) (usage, string) {
	if len(b.line) > 0 {
		b.endLine()
	}
	b.endEvent()
	model := b.model
	if model == "" {
		model = "unknown/" + providerName
	}
	return b.u, model
}

var anthropicDeltaMarker = []byte(`"content_block_delta"`)

func anthropicDeltaBytes(data []byte) int64 {
	if !bytes.Contains(data, anthropicDeltaMarker) {
		return 0
	}
	var ev struct {
		Type  string `json:"type"`
		Delta struct {
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
		} `json:"delta"`
	}
	if json.Unmarshal(data, &ev) != nil || ev.Type != "content_block_delta" {
		return 0
	}
	return int64(len(ev.Delta.Text) + len(ev.Delta.Thinking) + len(ev.Delta.PartialJSON))
}

// mergeTailUsage overlays the non-zero sides of next on u, so that an
// Anthropic message_delta keeps the prompt of message_start.
func mergeTailUsage(u, next usage) usage {
	if next.prompt > 0 {
		u.prompt = next.prompt
		u.cached = next.cached
		u.cacheWrite = next.cacheWrite
		u.cacheWrite1h = next.cacheWrite1h
	}
	if next.completion > 0 {
		u.completion = next.completion
	}
	return u
}

// tailEventUsage reads the usage object from the tail of an event too large to
// decode whole: the last usage key whose value decodes with figures wins.
func tailEventUsage(typeName string, tail []byte) (usage, bool) {
	usageKey := "usage"
	if typeName == providerTypeGemini {
		usageKey = "usageMetadata"
	}
	needle := []byte(`"` + usageKey + `"`)
	end := len(tail)
	for attempt := 0; attempt < maxKeyDecodeAttempts; attempt++ {
		i := bytes.LastIndex(tail[:end], needle)
		if i < 0 {
			break
		}
		end = i
		rest := bytes.TrimLeft(tail[i+len(needle):], " \t\r\n")
		if len(rest) == 0 || rest[0] != ':' {
			continue
		}
		var raw json.RawMessage
		if json.NewDecoder(bytes.NewReader(rest[1:])).Decode(&raw) != nil {
			continue
		}
		u, _, err := extractPassthroughUsage(typeName, "", []byte(`{"`+usageKey+`":`+string(raw)+`}`))
		if err == nil && u.total() > 0 {
			return u, true
		}
	}
	return usage{}, false
}

// passthroughUsagePayload covers the non-streaming usage shapes of the three
// native provider types. Gemini carries no "model" field, because the model id
// is in the URL.
type passthroughUsagePayload struct {
	// Response carries the Responses API's nested object on streaming
	// events such as response.completed.
	Response *struct {
		Model string                `json:"model"`
		Usage responsesUsagePayload `json:"usage"`
	} `json:"response"`
	Model        string `json:"model"`
	ModelVersion string `json:"modelVersion"`
	Usage        struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
		InputTokens      int64 `json:"input_tokens"`
		OutputTokens     int64 `json:"output_tokens"`
		// Anthropic reports the two prompt-cache counters apart from
		// InputTokens. extractPassthroughUsage adds them, so cached calls are
		// not under-billed.
		CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`

		CacheCreation anthropicCacheCreation `json:"cache_creation"`
		// PromptDetails carries the OpenAI-shaped cached_tokens count.
		PromptDetails        promptTokenDetails `json:"prompt_tokens_details"`
		PromptCacheHitTokens int64              `json:"prompt_cache_hit_tokens"`
		InputDetails         promptTokenDetails `json:"input_tokens_details"`
	} `json:"usage"`
	UsageMetadata struct {
		PromptTokenCount        int64 `json:"promptTokenCount"`
		CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
		ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
		CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
	} `json:"usageMetadata"`
}

// responsesUsagePayload is the OpenAI Responses API usage object.
type responsesUsagePayload struct {
	InputTokens  int64              `json:"input_tokens"`
	OutputTokens int64              `json:"output_tokens"`
	InputDetails promptTokenDetails `json:"input_tokens_details"`
}

// openAIUsageOf reads chat-completions figures, falling back to the
// Responses API names when both chat counters are zero.
func openAIUsageOf(p *passthroughUsagePayload) usage {
	if p.Usage.PromptTokens == 0 && p.Usage.CompletionTokens == 0 {
		return usage{prompt: p.Usage.InputTokens, completion: p.Usage.OutputTokens, cached: p.Usage.InputDetails.CachedTokens}
	}
	return usage{prompt: p.Usage.PromptTokens, completion: p.Usage.CompletionTokens, cached: cachedPromptTokens(p.Usage.PromptDetails.CachedTokens, p.Usage.PromptCacheHitTokens)}
}

func geminiUsageOf(p *passthroughUsagePayload) usage {
	return usage{prompt: p.UsageMetadata.PromptTokenCount, completion: p.UsageMetadata.CandidatesTokenCount + p.UsageMetadata.ThoughtsTokenCount, cached: p.UsageMetadata.CachedContentTokenCount}
}

// decodeGeminiArrayUsage handles streamGenerateContent without alt=sse,
// which replies with a JSON array of chunks; the last chunk reporting
// usageMetadata wins.
func decodeGeminiArrayUsage(body []byte) (passthroughUsagePayload, error) {
	var chunks []passthroughUsagePayload
	if err := json.Unmarshal(body, &chunks); err != nil {
		return passthroughUsagePayload{}, err
	}
	for i := len(chunks) - 1; i >= 0; i-- {
		if geminiUsageOf(&chunks[i]).total() > 0 {
			return chunks[i], nil
		}
	}
	return passthroughUsagePayload{}, nil
}

// extractPassthroughUsage returns the usage and model of a native non-streaming
// reply, by typeName. On a decode error it returns zero usage (no charge is
// recorded) and the error for the caller to log. The model falls back to
// "unknown/"+providerName, which is always the case for Gemini.
func extractPassthroughUsage(typeName, providerName string, body []byte) (usage, string, error) {
	var payload passthroughUsagePayload
	var err error
	first := 0
	for first < len(body) && (body[first] == ' ' || body[first] == '\n' || body[first] == '\r' || body[first] == '\t') {
		first++
	}
	if typeName == providerTypeGemini && first < len(body) && body[first] == '[' {
		payload, err = decodeGeminiArrayUsage(body)
	} else {
		err = json.Unmarshal(body, &payload)
	}

	model := payload.Model
	if model == "" {
		model = payload.ModelVersion
	}
	if model == "" {
		model = "unknown/" + providerName
	}

	switch typeName {
	case providerTypeOpenAI:
		return openAIUsageOf(&payload), model, err
	case providerTypeAnthropic:
		return usage{prompt: payload.Usage.InputTokens + payload.Usage.CacheCreationInputTokens + payload.Usage.CacheReadInputTokens, completion: payload.Usage.OutputTokens, cached: payload.Usage.CacheReadInputTokens, cacheWrite: payload.Usage.CacheCreationInputTokens, cacheWrite1h: payload.Usage.CacheCreation.Ephemeral1h}, model, err
	case providerTypeGemini:
		return geminiUsageOf(&payload), model, err
	default:
		return usage{}, model, err
	}
}

// maxKeyDecodeAttempts bounds closedTailUsage: each failed decode rescans to
// the end, so unbounded attempts on nested keys are quadratic. When it runs
// out, the caller uses the estimate.
const maxKeyDecodeAttempts = 16

// usageFromDoc decodes doc as one object, or an array of objects when array is
// set, and returns the usage and modelVersion of the last element that carries
// usageKey. It reads the top level only, so an unrelated field of another type
// does not reject the figures.
func usageFromDoc(typeName, providerName string, doc []byte, array bool, usageKey string) (usage, string, bool) {
	var elems []map[string]json.RawMessage
	if array {
		if json.Unmarshal(doc, &elems) != nil {
			return usage{}, "", false
		}
	} else {
		var m map[string]json.RawMessage
		if json.Unmarshal(doc, &m) != nil {
			return usage{}, "", false
		}
		elems = append(elems, m)
	}
	var zero usage
	zeroVersion := ""
	zeroFound := false
	for i := len(elems) - 1; i >= 0; i-- {
		var raw json.RawMessage
		var has bool
		raw, has = elems[i][usageKey]
		if !has {
			continue
		}
		u, _, err := extractPassthroughUsage(typeName, providerName, []byte(`{"`+usageKey+`":`+string(raw)+`}`))
		if err != nil {
			continue
		}
		version := ""
		var rawVersion json.RawMessage
		var hasVersion bool
		rawVersion, hasVersion = elems[i]["modelVersion"]
		if hasVersion {
			_ = json.Unmarshal(rawVersion, &version)
		}
		if u.total() > 0 || !array {
			return u, version, true
		}
		if !zeroFound {
			zero, zeroVersion, zeroFound = u, version, true
		}
	}
	return zero, zeroVersion, zeroFound
}

// closedTailUsage reads usage from the tail alone. From each `"usage":`
// position, the rest prefixed with `{` (`[{` for a Gemini array) must decode as
// one whole document. That rejects nested usage objects and cut-off replies.
// The last candidate that closes wins.
func closedTailUsage(typeName, providerName string, tail []byte, usageKey string, array bool) (usage, string, bool) {
	needle := []byte(`"` + usageKey + `"`)
	prefix := []byte("{")
	if array {
		prefix = []byte("[{")
	}
	end := len(tail)
	attempts := 0
	for end > 0 {
		i := bytes.LastIndex(tail[:end], needle)
		if i < 0 {
			break
		}
		end = i
		j := i - 1
		for j >= 0 && (tail[j] == ' ' || tail[j] == '\n' || tail[j] == '\r' || tail[j] == '\t') {
			j--
		}
		if j >= 0 && tail[j] != '{' && tail[j] != ',' {
			continue
		}
		pos := i + len(needle)
		for pos < len(tail) && (tail[pos] == ' ' || tail[pos] == '\n' || tail[pos] == '\r' || tail[pos] == '\t') {
			pos++
		}
		if pos >= len(tail) || tail[pos] != ':' {
			continue
		}
		if attempts >= maxKeyDecodeAttempts {
			break
		}
		attempts++
		doc := make([]byte, 0, len(tail)-i+len(prefix))
		doc = append(doc, prefix...)
		doc = append(doc, tail[i:]...)
		u, version, ok := usageFromDoc(typeName, providerName, doc, array, usageKey)
		if ok {
			return u, version, true
		}
	}
	return usage{}, "", false
}

// walkUsageObject reads the top-level keys of the object whose opening brace
// dec has consumed, skipping each value in one native decode. It returns the
// last usage found, the last modelVersion, whether a usage was found, and
// whether the object closed within the data.
func walkUsageObject(dec *json.Decoder, typeName, providerName, usageKey string) (usage, string, bool, bool) {
	var found usage
	version := ""
	ok := false
	for dec.More() {
		keyTok, keyErr := dec.Token()
		if keyErr != nil {
			return found, version, ok, false
		}
		var key string
		var isString bool
		key, isString = keyTok.(string)
		if !isString {
			return found, version, ok, false
		}
		var raw json.RawMessage
		if dec.Decode(&raw) != nil {
			return found, version, ok, false
		}
		switch {
		case strings.EqualFold(key, usageKey):
			u, _, extractErr := extractPassthroughUsage(typeName, providerName, []byte(`{"`+usageKey+`":`+string(raw)+`}`))
			if extractErr == nil {
				found = u
				ok = true
			}
		case key == "modelVersion":
			var v string
			if json.Unmarshal(raw, &v) == nil {
				version = v
			}
		}
	}
	_, closeErr := dec.Token()
	return found, version, ok, closeErr == nil
}

// headTopLevelUsage walks the top-level keys of head from the start (the
// elements of a Gemini array reply, one level down) and returns the last
// top-level usage complete within head, with the top-level modelVersion.
func headTopLevelUsage(typeName, providerName string, head []byte, usageKey string) (usage, string, bool) {
	dec := json.NewDecoder(bytes.NewReader(head))
	tok, err := dec.Token()
	if err != nil {
		return usage{}, "", false
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return usage{}, "", false
	}
	if delim == '{' {
		u, version, ok, _ := walkUsageObject(dec, typeName, providerName, usageKey)
		return u, version, ok
	}
	if delim != '[' || typeName != providerTypeGemini {
		return usage{}, "", false
	}
	var found usage
	version := ""
	ok := false
	for dec.More() {
		elemTok, elemErr := dec.Token()
		if elemErr != nil {
			break
		}
		var d json.Delim
		var isOpen bool
		d, isOpen = elemTok.(json.Delim)
		if !isOpen || d != '{' {
			break
		}
		u, v, elemOK, clean := walkUsageObject(dec, typeName, providerName, usageKey)
		if elemOK && (u.total() > 0 || !ok) {
			found = u
			ok = true
		}
		if v != "" {
			version = v
		}
		if !clean {
			break
		}
	}
	return found, version, ok
}

// firstNonSpace returns the first byte of b that is not JSON whitespace, or 0.
func firstNonSpace(b []byte) byte {
	for i := 0; i < len(b); i++ {
		if b[i] != ' ' && b[i] != '\n' && b[i] != '\r' && b[i] != '\t' {
			return b[i]
		}
	}
	return 0
}

// extractTruncatedJSONUsage reads usage from a JSON reply larger than the
// accounting tee. A usage that closes the reply in the tail wins, then a
// top-level usage in the head. A cut copy (complete false) never closes, so
// only the head counts. Zero usage sends the caller to its estimate.
func extractTruncatedJSONUsage(typeName, providerName string, head, tail []byte, complete bool) (usage, string) {
	usageKey := "usage"
	if typeName == providerTypeGemini {
		usageKey = "usageMetadata"
	}
	array := typeName == providerTypeGemini && firstNonSpace(head) == '['
	var found usage
	version := ""
	ok := false
	if complete {
		found, version, ok = closedTailUsage(typeName, providerName, tail, usageKey, array)
	}
	if !ok {
		var headVersion string
		found, headVersion, _ = headTopLevelUsage(typeName, providerName, head, usageKey)
		if version == "" {
			version = headVersion
		}
	}

	model := ""
	if typeName == providerTypeGemini {
		model = version
		if model == "" && ok {
			_, model, _ = headTopLevelUsage(typeName, providerName, head, usageKey)
		}
	} else {
		model, _, _, _ = scanTopLevelModel(head)
	}
	if model == "" {
		model = "unknown/" + providerName
	}
	return found, model
}

// relayHardeningHeaderNames are the headers setRelayHardeningHeaders owns.
var relayHardeningHeaderNames = []string{"X-Content-Type-Options", "Content-Security-Policy"}

// saveRelayHardeningHeaders copies the hardening headers already in h.
func saveRelayHardeningHeaders(h http.Header) http.Header {
	saved := http.Header{}
	for _, name := range relayHardeningHeaderNames {
		var v []string
		var ok bool
		v, ok = h[name]
		if ok {
			saved[name] = append([]string(nil), v...)
		}
	}
	return saved
}

// restoreRelayHardeningHeaders drops the gateway's hardening headers and
// puts back the saved values, so a header an outer middleware set survives.
func restoreRelayHardeningHeaders(h, saved http.Header) {
	for _, name := range relayHardeningHeaderNames {
		h.Del(name)
		var v []string
		var ok bool
		v, ok = saved[name]
		if ok {
			h[name] = v
		}
	}
}

// applySSEUsage folds one event's usage and model into u and model.
func applySSEUsage(typeName string, ev sseEvent, u *usage, model *string) {
	switch typeName {
	case providerTypeOpenAI:
		if string(ev.data) == "[DONE]" {
			return
		}
		var chunk passthroughUsagePayload
		if json.Unmarshal(ev.data, &chunk) != nil {
			return
		}
		if cu := openAIUsageOf(&chunk); cu.prompt > 0 || cu.completion > 0 {
			*u = cu
		}
		if chunk.Model != "" {
			*model = chunk.Model
		}
		if r := chunk.Response; r != nil {
			if r.Usage.InputTokens > 0 || r.Usage.OutputTokens > 0 {
				*u = usage{prompt: r.Usage.InputTokens, completion: r.Usage.OutputTokens, cached: r.Usage.InputDetails.CachedTokens}
			}
			if r.Model != "" {
				*model = r.Model
			}
		}
	case providerTypeGemini:
		var chunk passthroughUsagePayload
		if json.Unmarshal(ev.data, &chunk) != nil {
			return
		}
		if gu := geminiUsageOf(&chunk); gu.total() > 0 {
			*u = gu
		}
		if chunk.ModelVersion != "" {
			*model = chunk.ModelVersion
		}
	case providerTypeAnthropic:
		switch ev.event {
		case "message_start":
			var payload struct {
				Message struct {
					Model string `json:"model"`
					Usage struct {
						InputTokens              int64 `json:"input_tokens"`
						CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
						CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`

						CacheCreation anthropicCacheCreation `json:"cache_creation"`
					} `json:"usage"`
				} `json:"message"`
			}
			if json.Unmarshal(ev.data, &payload) != nil {
				return
			}
			u.prompt = payload.Message.Usage.InputTokens + payload.Message.Usage.CacheCreationInputTokens + payload.Message.Usage.CacheReadInputTokens
			u.cached = payload.Message.Usage.CacheReadInputTokens
			u.cacheWrite = payload.Message.Usage.CacheCreationInputTokens
			u.cacheWrite1h = payload.Message.Usage.CacheCreation.Ephemeral1h
			if payload.Message.Model != "" {
				*model = payload.Message.Model
			}
		case "message_delta":
			var payload struct {
				Usage struct {
					OutputTokens int64 `json:"output_tokens"`
				} `json:"usage"`
			}
			if json.Unmarshal(ev.data, &payload) != nil {
				return
			}
			if payload.Usage.OutputTokens > 0 {
				u.completion = payload.Usage.OutputTokens
			}
		}
	}
}

// peekPassthroughModel reads at most maxModelPeekBytes of the body to find the
// top-level "model" string, then restores r.Body so the complete original body
// streams upstream without being buffered. hasModel only reports what was
// found; the caller decides the policy.
//
// A binary Content-Type is not read unless billed. It is a token walk, not
// json.Unmarshal, because the window is often a prefix of a larger body.
//
// truncated means the body is longer than the window: the caller must then deny
// whatever model and hasModel say, because parsers take the last of duplicate
// keys. err is a body-read failure only.
func peekPassthroughModel(r *http.Request) (string, bool, bool, error) {
	model, hasModel, truncated, _, _, _, err := peekPassthroughModelUpTo(r, maxModelPeekBytes, false)
	return model, hasModel, truncated, err
}

// peekPassthroughModelUpTo is peekPassthroughModel with an explicit read
// limit. truncated means the body is longer than limit, so a later "model"
// cannot be ruled out. It also reports a duplicate top-level "model" key, and
// unparseable: the body opens a JSON object that is not exactly one whole
// JSON value. An untruncated unparseable body reports no model, because an
// upstream can read it differently. isObject reports that the body opens a
// JSON object.
func peekPassthroughModelUpTo(r *http.Request, limit int64, billed bool) (string, bool, bool, bool, bool, bool, error) {
	// A token-billed path is read whatever its Content-Type says: the client picks that header.
	if r.Body == nil || (!billed && isPassthroughBinaryContentType(r.Header.Get("Content-Type"))) {
		return "", false, false, false, false, false, nil
	}

	// One byte past the limit tells a longer body from one that ends at it.
	head, readErr := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if readErr != nil {
		return "", false, false, false, false, false, readErr
	}
	truncated := int64(len(head)) > limit
	r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(head), r.Body))

	// A leading BOM makes the scan fail at the first token; the forwarded
	// body keeps its bytes.
	scanned := bytes.TrimPrefix(head, utf8BOM)
	model, hasModel, closed, duplicate := scanTopLevelModel(scanned)
	isObject := bytes.HasPrefix(bytes.TrimLeft(scanned, " \t\r\n"), []byte("{"))
	unparseable := !closed && isObject
	if unparseable && !truncated {
		model, hasModel = "", false
	}
	return model, hasModel, truncated, duplicate, unparseable, isObject, nil
}

// scanTopLevelModel walks head, a possibly truncated prefix of a JSON body,
// token by token. It returns the top-level "model" string, found, closed and
// duplicate.
//
// closed is true only after an explicit closing '}' was consumed with only
// whitespace after it: dec.More() returns false both at the delimiter and when
// the input runs out. duplicate means a second top-level "model" key, so the
// model is ambiguous, not absent.
func scanTopLevelModel(head []byte) (string, bool, bool, bool) {
	var model string
	var found bool
	seenModel := false
	dec := json.NewDecoder(bytes.NewReader(head))
	tok, err := dec.Token()
	if err != nil {
		return "", false, false, false
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return "", false, false, false
	}
	for dec.More() {
		keyTok, keyErr := dec.Token()
		if keyErr != nil {
			return model, found, false, false
		}
		var key string
		var ok bool
		key, ok = keyTok.(string)
		if !ok {
			return model, found, false, false // malformed: expected an object key
		}
		if strings.EqualFold(key, "model") && key != "model" {
			// A case-sensitive upstream ignores this key and runs its default
			// model, a folding one runs this value; neither matches the
			// model that would be gated.
			return "", false, false, true
		}
		if key != "model" {
			// Decode into RawMessage skips a whole value in one native call;
			// stepping its tokens through the interpreter costs ~15x more CPU
			// on a multi-MiB body.
			var skipped json.RawMessage
			if skipErr := dec.Decode(&skipped); skipErr != nil {
				return model, found, false, false
			}
			continue
		}
		var rawModel json.RawMessage
		if valErr := dec.Decode(&rawModel); valErr != nil {
			return model, found, false, false
		}
		// A duplicate top-level "model" fails closed: the body is forwarded
		// unchanged and upstream parsers take the last key, so
		// {"model":"allowed","model":"expensive"} would be authorized as one
		// and run as the other. The match ignores case because encoding/json
		// does.
		if seenModel {
			return "", false, false, true
		}
		seenModel = true
		if len(rawModel) > 0 && rawModel[0] == '"' {
			var s string
			if json.Unmarshal(rawModel, &s) == nil && s != "" {
				model = s
				found = true
			}
		}
	}
	// More() cannot tell a closed object from the end of the input, so consume
	// the '}' explicitly.
	closeTok, err := dec.Token()
	if err != nil {
		return model, found, false, false
	}
	if d, ok := closeTok.(json.Delim); !ok || d != '}' {
		return model, found, false, false
	}
	// Anything but whitespace after the object means head is not one document.
	if _, err := dec.Token(); err != io.EOF {
		return model, found, false, false
	}
	return model, found, true, false
}

// allowsPassthroughModel reports whether grp allows model on a passthrough
// request whose URL names providerName. It offers the model as sent, without
// the provider prefix, and as providerName+"/"+bareModel, so a body that
// already carries the prefix is not refused.
func (g *Gateway) allowsPassthroughModel(grp *group, providerName, model string) bool {
	bareModel := ownBareModel(providerName, model)
	// One grant must allow both the provider and the model; grants never
	// combine.
	return grp.allowsProviderModel(providerName, model, bareModel, providerName+"/"+bareModel)
}

// allowsPassthroughModelForPath is the multi-grant form of
// allowsPassthroughModel: one grant must allow the provider, the path and the
// model.
func (g *Gateway) allowsPassthroughModelForPath(grp *group, providerName, path, model string) bool {
	bareModel := ownBareModel(providerName, model)
	return grp.allowsPassthroughModelForPath(providerName, path, model, bareModel, providerName+"/"+bareModel)
}

// peekAndValidateModel runs peekPassthroughModel and fails closed (truncated,
// or no model). ok is false after it wrote the 400 or 403.
func (g *Gateway) peekAndValidateModel(w http.ResponseWriter, r *http.Request) (model string, ok bool) {
	model, hasModel, truncated, err := peekPassthroughModel(r)
	if err != nil {
		writeOAIError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
		return "", false
	}
	// truncated is checked before hasModel: a later duplicate "model" past the
	// window would win upstream.
	if truncated {
		writeOAIError(w, http.StatusForbidden, "invalid_request_error", "request body exceeds the model-enforcement window; a top-level model field beyond it cannot be safely authorized")
		return "", false
	}
	if !hasModel {
		writeOAIError(w, http.StatusForbidden, "invalid_request_error", "model could not be determined")
		return "", false
	}
	return model, true
}

// passthroughGrantedModel returns the model to authorise for a restricted
// grant: the path's when it names one, else the body's. ok is false after it
// wrote the refusal.
func (g *Gateway) passthroughGrantedModel(w http.ResponseWriter, r *http.Request, providerName, rest string) (string, bool) {
	adapter := g.adapters[providerName]
	base, err := passthroughUpstreamBase(r, adapter, rest)
	if err != nil {
		writeOAIError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
		return "", false
	}
	model, source := upstreamPathModel(adapter.typeName(), base, rest)
	switch source {
	case modelInPath:
		return model, true
	case modelAmbiguous:
		writeOAIError(w, http.StatusForbidden, "invalid_request_error", "model could not be determined")
		return "", false
	}
	return g.peekAndValidateModel(w, r)
}

// refuseUnpriced writes the 402 for a model with no price under a cost budget,
// and reports whether it did.
func (g *Gateway) refuseUnpriced(w http.ResponseWriter, scopes []limitScope, providerName, model string) bool {
	canonical := providerName + "/" + model
	if priceKnown(canonical, model, g.cfg.Pricing, g.cfg.ModelMeta) {
		return false
	}
	shown := shortenRefusedText(model)
	// Only ids the provider is known to serve may name a counter key.
	counterModel := ""
	if g.registry.providerHasModel(providerName, model) {
		counterModel = canonical
	}
	g.logf("passthrough: refusing model %q: it has no configured price, and a cost budget applies to this caller that cannot be enforced without one", shown)
	g.recordUnpricedRefusal(scopes, counterModel, shortenRefusedText(canonical), providerName, routePassthrough)
	writeOAIError(w, http.StatusPaymentRequired, "invalid_request_error",
		fmt.Sprintf("model %q has no configured price, so the cost budget that applies to this request cannot be enforced; add a \"pricing\" entry for it, or set allowUnpricedWithCostBudget to serve it unbounded", shown))
	return true
}

// normalPath is rest as a lenient upstream router can read it: decoded, without
// ";" parameters or dot segments, in lower case.
func normalPath(rest string) string {
	segs := strings.Split(unescapeSegment(rest), "/")
	for i, seg := range segs {
		if at := strings.IndexByte(seg, ';'); at >= 0 {
			segs[i] = seg[:at]
		}
	}
	return strings.ToLower(path.Clean("/" + strings.Join(segs, "/")))
}

// isResponsesPath reports the Responses API create path.
func isResponsesPath(rest string) bool {
	return strings.HasSuffix(normalPath(rest), "/responses")
}

func scopesHaveTokenOrCostLimit(scopes []limitScope) bool {
	for _, sc := range scopes {
		if l := sc.limits; l != nil && (l.TokensPerMinute > 0 || l.TokensPerDay > 0 || l.TokensPerMonth > 0) {
			return true
		}
	}
	return scopesHaveCostBudget(scopes)
}

const asyncCreateRefusal = "asynchronous batch jobs are not accepted: a token or cost limit applies to this caller, and their usage cannot be metered"

// isAsyncCreatePath reports a path whose POST starts a job that reports no
// usage in its reply. The base path counts: it can hold part of the endpoint.
func isAsyncCreatePath(base, rest string) bool {
	full := "/" + rest
	if u, err := url.Parse(base); err == nil {
		full = u.EscapedPath() + full
	}
	p := normalPath(strings.ReplaceAll(unescapeSegment(full), `\`, "/"))
	return strings.HasSuffix(p, "/batches") || strings.HasSuffix(p, "/batch/jobs") ||
		strings.HasSuffix(p, ":batchgeneratecontent") ||
		strings.HasSuffix(p, ":asyncbatchembedcontent")
}

// billsPrompt reports a passthrough path that a provider bills by token.
func billsPrompt(rest string) bool {
	rest = "/" + unescapeSegment(rest)
	lower := strings.ToLower(rest)
	return isGenerationPath(rest) || builtinPathKind(lower) != "" ||
		strings.HasSuffix(lower, ":embedcontent") || strings.HasSuffix(lower, ":batchembedcontents")
}

// checkPassthroughFields refuses a JSON body with a top-level field the
// caller may not send, and writes the error itself. The body is restored for
// forwarding. A body it cannot read whole is refused. A path billed by token
// takes only a JSON object, whatever its Content-Type says. It returns the
// body's top-level "model".
func (g *Gateway) checkPassthroughFields(w http.ResponseWriter, r *http.Request, userName, rest string, selectors, background bool, tool toolCheck) (string, bool) {
	billed := billsPrompt(normalPath(rest))
	if r.Body == nil || (!billed && isPassthroughBinaryContentType(r.Header.Get("Content-Type"))) {
		return "", true
	}
	for _, enc := range r.Header.Values("Content-Encoding") {
		if enc != "" && !strings.EqualFold(strings.TrimSpace(enc), "identity") {
			writeOAIError(w, http.StatusBadRequest, "invalid_request_error", "a compressed request body cannot be checked against this caller's limits")
			return "", false
		}
	}
	head, err := peekBody(r, maxModelPeekBytes)
	if err == nil && len(head) > maxModelPeekBytes {
		release, admitted := g.acquireBodyAdmission(r.Context(), &statusTrackingWriter{ResponseWriter: w}, writeOAIError)
		if !admitted {
			return "", false
		}
		defer release()
		guarded := g.guardBody(r, userName)
		head, err = peekBody(r, maxPassthroughBytes)
		guarded.finish()
		if err == nil && len(head) > maxPassthroughBytes {
			writeOAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body exceeds the maximum allowed size")
			return "", false
		}
	}
	if err != nil {
		writeOAIError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
		return "", false
	}
	model, ok := checkBodyFields(w, bytes.TrimPrefix(head, utf8BOM), billed, selectors, background, tool)
	return model, ok
}

// toolCheck returns the status and message that refuse a tool's model, or 0.
type toolCheck func(model string) (int, string)

// rawToolModels is toolModels on raw bytes: every occurrence of a repeated key
// counts.
func rawToolModels(raw json.RawMessage) []string {
	var tools []json.RawMessage
	if json.Unmarshal(raw, &tools) != nil {
		return nil
	}
	var models []string
	for _, tool := range tools {
		dec := json.NewDecoder(bytes.NewReader(tool))
		if open, err := dec.Token(); err != nil || open != json.Delim('{') {
			continue
		}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				break
			}
			var val any
			if dec.Decode(&val) != nil {
				break
			}
			var key string
			key, _ = keyTok.(string)
			var m string
			var ok bool
			m, ok = val.(string)
			if ok && strings.EqualFold(key, "model") {
				models = append(models, m)
			}
		}
	}
	return models
}

// peekBody reads up to one byte past limit and puts the bytes back.
func peekBody(r *http.Request, limit int64) ([]byte, error) {
	head, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(head), r.Body))
	return head, nil
}

// checkBodyFields walks the top-level keys of a JSON object body. Every
// occurrence counts, whichever a parser would keep. objectOnly also refuses a
// non-empty body that is not an object, such as a UTF-16 one.
func checkBodyFields(w http.ResponseWriter, body []byte, objectOnly, selectors, background bool, tool toolCheck) (string, bool) {
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	if !bytes.HasPrefix(trimmed, []byte("{")) {
		if objectOnly && len(trimmed) > 0 {
			writeOAIError(w, http.StatusBadRequest, "invalid_request_error", "the request body is not one JSON object, so its fields cannot be checked")
			return "", false
		}
		return "", true
	}
	var model string
	dec := json.NewDecoder(bytes.NewReader(body))
	_, err := dec.Token()
	for err == nil && dec.More() {
		var keyTok json.Token
		keyTok, err = dec.Token()
		if err != nil {
			break
		}
		var raw json.RawMessage
		if err = dec.Decode(&raw); err != nil {
			break
		}
		var key string
		key, _ = keyTok.(string)
		if key == "model" {
			var m string
			if json.Unmarshal(raw, &m) == nil {
				model = m
			}
		}
		if selectors && isSelectorKey(key) && string(raw) != "null" {
			writeOAIError(w, http.StatusBadRequest, "invalid_request_error", selectorRefusal)
			return "", false
		}
		if tool != nil && strings.EqualFold(key, "tools") {
			for _, m := range rawToolModels(raw) {
				if status, msg := tool(m); status != 0 {
					writeOAIError(w, status, "invalid_request_error", msg)
					return "", false
				}
			}
		}
		if background && strings.EqualFold(key, "background") && string(raw) != "false" && string(raw) != "null" {
			writeOAIError(w, http.StatusBadRequest, "invalid_request_error", `"background" responses are not accepted: a token or cost limit applies to this caller`)
			return "", false
		}
	}
	if err == nil {
		_, err = dec.Token()
	}
	if err == nil {
		if _, trailing := dec.Token(); trailing != io.EOF {
			err = errors.New("data after the object")
		}
	}
	if err != nil {
		writeOAIError(w, http.StatusBadRequest, "invalid_request_error", "the request body is not one JSON object, so its fields cannot be checked")
		return "", false
	}
	return model, true
}

// handlePassthrough reverse-proxies "/{providerName}/{rest...}" verbatim to the
// provider, with the client's gateway credential replaced by the provider's
// own. It translates nothing: a non-2xx upstream reply reaches the client as
// sent. ServeHTTP's route gate already returned 404 for a provider with
// passthrough disabled.
//
// Order: group authorization (403), then capability checks (Upgrade 501, bad
// path 400), then rate limits (429/503), so a caller learns first what it may
// not use.
//
// Single-grant principals check model then path. Multi-grant principals check
// path first, then model, and one grant must satisfy both, or two grants could
// combine into access neither gave. An empty PassthroughPaths allows every
// path.
//
// The body is read for a model only when the grant restricts models (for
// multi-grant: when every grant matching provider and path does). A model named
// in the path overrides the body. A restricted caller's request with no
// determinable model, or a body not closed within the peek window, is denied
// (fail closed); the unified /v1 routes serve large restricted requests.
//
// For Gemini, rest is appended unchanged, so clients use Gemini's native
// "/v1beta/models/{model}:generateContent" paths.
func (g *Gateway) handlePassthrough(w http.ResponseWriter, r *http.Request, u *user, grp *group, providerName, rest string) {
	if !grp.allowsProvider(providerName) {
		writeOAIError(w, http.StatusForbidden, "invalid_request_error", "provider access denied")
		return
	}

	if grp.grantCount() > 1 {
		// Multi-grant: the path is checked before the model, so the model check
		// only considers grants that already match provider and path.
		if !grp.allowsPassthroughPathForProvider(providerName, rest) {
			writeOAIError(w, http.StatusForbidden, "invalid_request_error", "path access denied")
			return
		}
		if grp.hasModelRestrictionForProviderPath(providerName, rest) {
			model, ok := g.passthroughGrantedModel(w, r, providerName, rest)
			if !ok {
				return
			}
			if !g.allowsPassthroughModelForPath(grp, providerName, rest, model) {
				writeOAIError(w, http.StatusForbidden, "invalid_request_error", "model access denied")
				return
			}
		}
	} else {
		// Single grant: two independent checks cannot disagree about which
		// grant authorized.
		if grp.hasModelRestriction() {
			model, ok := g.passthroughGrantedModel(w, r, providerName, rest)
			if !ok {
				return
			}
			if !g.allowsPassthroughModel(grp, providerName, model) {
				writeOAIError(w, http.StatusForbidden, "invalid_request_error", "model access denied")
				return
			}
		}

		if !grp.allowsPassthroughPathForProvider(providerName, rest) {
			writeOAIError(w, http.StatusForbidden, "invalid_request_error", "path access denied")
			return
		}
	}

	if !proxyMethodAllowed(w, r) {
		return
	}
	if r.Header.Get("Upgrade") != "" {
		writeOAIError(w, http.StatusNotImplemented, "invalid_request_error", "websocket/upgrade passthrough not supported")
		return
	}

	if hasTraversalSegment(rest) {
		writeOAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid path")
		return
	}

	scopes := withTotalScope(buildLimitScopes(u, grp))
	exempt := g.kindExempt(g.passthroughKind(r, providerName, rest))
	violation, gone := g.admitCounted(r.Context(), w, scopes, reserveTokensFor(r.ContentLength), exempt)
	if exempt {
		scopes = exemptScopes(scopes)
	}
	if gone {
		return
	}
	if violation != nil {
		g.recordLimitEvent(scopes, routePassthrough, violation, recordOf(r.Context()).requestID())
		writeLimitViolation(w, violation)
		return
	}
	// Last-seen is recorded for admitted requests only.
	g.limiter.recordLastSeen(scopes, g.limiter.now())
	defer g.limiter.releaseReservations(scopes)

	// ServeHTTP already checked that providerName is configured.
	adapter := g.adapters[providerName]

	// Cost budgets need a price for native passthrough too, or a tenant with an
	// exhausted budget could spend through "/{provider}/...". A model named by
	// the path is gated and billed. Otherwise the first 64KiB settle it if the
	// object closes there; else up to min(maxRequestBytes, the passthrough cap)
	// is read and the request refused (402 missing or repeated model, 413
	// object not closed). Still ungated: Gemini passthrough and, off
	// token-billed paths, a binary content type or a non-object body under
	// 64KiB.
	upstreamBase, baseErr := passthroughUpstreamBase(r, adapter, rest)
	if baseErr != nil {
		writeOAIError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
		return
	}
	if strings.EqualFold(r.Method, http.MethodPost) && isAsyncCreatePath(upstreamBase, rest) && scopesHaveTokenOrCostLimit(scopes) {
		g.logf("passthrough: refusing an asynchronous batch create for provider %q: a token or cost limit applies to this caller", providerName)
		writeOAIError(w, http.StatusPaymentRequired, "invalid_request_error", asyncCreateRefusal)
		return
	}
	pathModel, pathSource := upstreamPathModel(adapter.typeName(), upstreamBase, rest)
	var gatedModel string
	if pathSource == modelInPath {
		gatedModel = pathModel
	}
	gated := !g.cfg.AllowUnpricedWithCostBudget && scopesHaveCostBudget(scopes)
	switch {
	case gated && pathSource == modelInPath:
		// Gemini passthrough with the model in the URL is documented as ungated.
		if adapter.typeName() != providerTypeGemini && g.refuseUnpriced(w, scopes, providerName, pathModel) {
			return
		}
	case gated && pathSource == modelAmbiguous && adapter.typeName() != providerTypeGemini:
		g.recordUnpricedRefusal(scopes, "", undeterminedModelLabel, providerName, routePassthrough)
		writeOAIError(w, http.StatusPaymentRequired, "invalid_request_error",
			"the model cannot be determined from the request path, so the cost budget that applies to this request cannot be enforced; send a path that names one model, or set allowUnpricedWithCostBudget to serve it unbounded")
		return
	case gated:
		billed := billsPrompt(normalPath(rest))
		model, hasModel, truncated, duplicate, unparseable, isObject, peekErr := peekPassthroughModelUpTo(r, maxModelPeekBytes, billed)
		widened := peekErr == nil && truncated
		if widened {
			// The first window cannot settle the model, because a later key may
			// add or repeat it: read more, up to the smaller of maxRequestBytes
			// and the route cap, and restore the body.
			if r.ContentLength > maxPassthroughBytes {
				writeOAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body exceeds the maximum allowed size")
				return
			}
			bound := g.unifiedRequestBytes
			if bound <= 0 || bound > maxPassthroughBytes {
				bound = maxPassthroughBytes
			}
			// The scan allocates a few times the body, so it runs inside a
			// body-admission slot like the unified routes' decode.
			release, admitted := g.acquireBodyAdmission(r.Context(), &statusTrackingWriter{ResponseWriter: w}, writeOAIError)
			if !admitted {
				return
			}
			guarded := g.guardBody(r, u.name)
			model, hasModel, truncated, duplicate, unparseable, isObject, peekErr = peekPassthroughModelUpTo(r, bound, billed)
			guarded.finish()
			release()
			if peekErr != nil {
				writeOAIError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
				return
			}
			// An object that does not close within the bound may repeat the
			// model past it, so the model cannot be settled.
			if truncated {
				writeOAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error",
					"request body exceeds maxRequestBytes before its top-level JSON object ends, so the model cannot be determined for the cost budget; send a smaller body or raise maxRequestBytes")
				return
			}
		}
		// A JSON object that names no model is refused at any size; the
		// model of a Gemini request is in the URL, so its body never has one.
		noModelObject := isObject && !hasModel && adapter.typeName() != providerTypeGemini
		if peekErr == nil && (duplicate || unparseable || (!hasModel && widened) || noModelObject) {
			g.logf("passthrough: refusing a request whose top-level model cannot be determined: a cost budget applies to this caller that cannot be enforced without it")
			g.recordUnpricedRefusal(scopes, "", undeterminedModelLabel, providerName, routePassthrough)
			writeOAIError(w, http.StatusPaymentRequired, "invalid_request_error",
				"the model cannot be determined from the request body (missing or repeated top-level \"model\", or a malformed or unterminated JSON object), so the cost budget that applies to this request cannot be enforced; send the model once, or set allowUnpricedWithCostBudget to serve it unbounded")
			return
		}
		if peekErr == nil && hasModel {
			gatedModel = model
			if g.refuseUnpriced(w, scopes, providerName, model) {
				return
			}
		}
	}

	restricted := grp.hasModelRestriction()
	if grp.grantCount() > 1 {
		restricted = grp.hasModelRestrictionForProviderPath(providerName, rest)
	}
	// Gemini names the model in the URL and has no selector field.
	selectors := adapter.typeName() != providerTypeGemini && (restricted || scopesHaveCostBudget(scopes))
	// A background response replies before it runs, so its tokens are never seen.
	background := adapter.typeName() == providerTypeOpenAI && isResponsesPath(rest) && scopesHaveTokenOrCostLimit(scopes)
	var tool toolCheck
	if selectors {
		tool = func(model string) (int, string) {
			granted := true
			switch {
			case !restricted:
			case grp.grantCount() > 1:
				granted = g.allowsPassthroughModelForPath(grp, providerName, rest, model)
			default:
				granted = g.allowsPassthroughModel(grp, providerName, model)
			}
			status, msg := g.toolModelRefusal(granted, scopes)
			return status, msg
		}
	}
	// The model of a call whose reply never arrives: without it an ungated
	// cost budget is billed nothing.
	var bodyModel string
	if selectors || background {
		var fieldsOK bool
		bodyModel, fieldsOK = g.checkPassthroughFields(w, r, u.name, rest, selectors, background, tool)
		if !fieldsOK {
			return
		}
	}

	upstreamURL := upstreamBase + "/" + rest
	if r.URL.RawQuery != "" {
		upstreamURL += "?" + r.URL.RawQuery
	}

	// Provider-level only: the model is known only from the reply.
	clientCtx := r.Context()
	trackedCtx, endUpstream := g.trackUpstream(clientCtx, w, providerName, "")
	defer endUpstream()
	trackedCtx, sent := trackSent(trackedCtx)
	r = r.WithContext(trackedCtx)
	// Latency is measured when metrics or admin.stats.latency is on. It reaches
	// the provider bucket only, because the model is not known yet.
	var latSample latencySample
	var hasLat bool
	if metricsEnabled(g.cfg) || g.limiter.statsLatency {
		r = r.WithContext(withLatencyRecorder(r.Context(), func(sample latencySample) {
			latSample = sample
			hasLat = true
			if metricsEnabled(g.cfg) {
				g.recordLatency(providerName, "", sample)
			}
		}))
	}

	record := recordOf(r.Context())
	record.setModel(gatedModel, false)
	record.setAttempt(providerName, gatedModel)
	r = r.WithContext(context.WithValue(r.Context(), sseUsageTypeKey{}, adapter.typeName()))
	result, complete := g.proxyUpstream(w, withConfiguredURL(r, upstreamBase), upstreamURL, adapter.httpClient(), adapter.injectAuth, providerCredentialRetargetHeaders, true, "passthrough (provider "+providerName+")", adapter.requestTimeout(), false)
	defer result.tee.release()
	defer result.sseTee.release()
	g.recordProxyEvent(scopes, providerName, routePassthrough, result, record.requestID())
	if result.refusal != nil {
		record.setUpstreamError(providerName, result.refusal)
	}

	// status 0 means no response was ever written: nothing to bill beyond the
	// counted request, except a model call the client abandoned, whose prompt
	// is still owed. Every other outcome is billed at least the request-size
	// estimate, so a cut stream is not free. Binary replies carry no usage and
	// get no estimate.
	abandoned := result.status == 0 && result.clientCanceled && result.requestBytes > 0 && sent.owed() &&
		r.Method == http.MethodPost && billsPrompt(normalPath(rest)) && clientLeft(clientCtx, record, context.Canceled)
	if !abandoned && (result.status == 0 || (!result.isJSON && !result.isSSE)) {
		return
	}

	var respUsage usage
	var respModel string
	switch {
	case abandoned:
		respUsage = usage{prompt: estimatePromptTokens(result.requestBytes), estimated: true}
		g.logf("passthrough: usage for provider %q logged as estimated (prompt tokens estimated from the request size, the client left before the reply)", providerName)
	case result.isJSON && !result.tee.truncated:
		// respModel: the RESPONSE body's own reported model id
		// (extractPassthroughUsage reads it, when present, from the
		// upstream's reply) — never named "model" here, so it can never
		// be confused with (or shadow) the REQUEST body's "model" field
		// the enforcement block above already consumed via
		// peekPassthroughModel (review fix, 2026-08-22, round 2).
		var unmarshalErr error
		respUsage, respModel, unmarshalErr = extractPassthroughUsage(adapter.typeName(), providerName, result.tee.buf.Bytes())
		if unmarshalErr != nil {
			g.logf("passthrough: response body did not decode as JSON for usage accounting (provider %q): %v", providerName, unmarshalErr)
		}
	case result.isJSON:
		respUsage, respModel = extractTruncatedJSONUsage(adapter.typeName(), providerName, result.tee.buf.Bytes(), result.tee.scanTail(), complete)
		if respUsage.total() == 0 {
			g.logf("passthrough: response body exceeded %d bytes; falling back to an estimate (provider %q)", maxAccountingTeeBytes, providerName)
		}
	default: // result.isSSE
		respUsage, respModel = result.sseTee.finish(providerName)
	}

	is2xx := result.status >= 200 && result.status < 300
	// An SSE reply with events but no completion usage (no include_usage, or an
	// early hang-up) must not record zero output: Anthropic delta text is
	// sized, else one token per data event is the floor.
	sseNoCompletion := is2xx && result.isSSE && respUsage.completion == 0 && result.sseTee.events > 0
	if respUsage.total() == 0 || sseNoCompletion {
		// Estimate only when the upstream accepted the request (2xx) and the
		// usage may be missing through no fault of the reply: SSE, or JSON cut
		// short by the tee cap or an aborted copy. A complete 2xx JSON without
		// usage (uploads, transcriptions, batches) stays unbilled, and so does
		// a 4xx/5xx body: the upstream billed nothing.
		copyAborted := !complete
		canEstimate := is2xx && (result.isSSE || (result.isJSON && (result.tee.truncated || copyAborted)))
		if !canEstimate || (respUsage.prompt == 0 && result.requestBytes <= 0) {
			return
		}
		promptEstimated := respUsage.prompt == 0
		completionSource := "the stream event count"
		if promptEstimated {
			respUsage.prompt = estimatePromptTokens(int64(result.requestBytes))
		}
		if sseNoCompletion {
			respUsage.completion = result.sseTee.events
			if adapter.typeName() == providerTypeAnthropic && result.sseTee.outBytes > 0 {
				respUsage.completion = estimateCompletionTokens(result.sseTee.outBytes)
				completionSource = "the streamed delta text"
			}
			if respUsage.completion > maxEstimatedPromptTokens {
				respUsage.completion = maxEstimatedPromptTokens
			}
		}
		respUsage.estimated = true
		if respModel == "" {
			respModel = "unknown/" + providerName
		}
		var estimatedParts string
		if promptEstimated {
			estimatedParts = "prompt tokens estimated from the request size"
		}
		if sseNoCompletion {
			if estimatedParts != "" {
				estimatedParts += ", "
			}
			estimatedParts += "completion tokens estimated from " + completionSource
		}
		g.logf("passthrough: usage for provider %q logged as estimated (%s)", providerName, estimatedParts)
	}

	if abandoned && gatedModel == "" && bodyModel != "" {
		respModel = ownBareModel(providerName, bodyModel)
	}
	if respModel == "" && pathSource == modelInPath {
		respModel = gatedModel
	}
	canonical := providerName + "/" + respModel
	billModel := respModel
	// Gate and bill on the same price: an upstream that echoes a model id
	// the gate never saw must not turn a priced request into a free one.
	if gatedModel != "" && respModel != gatedModel && !priceKnown(canonical, respModel, g.cfg.Pricing, g.cfg.ModelMeta) {
		billModel = gatedModel
	}
	cost := unifiedCostMicros(providerName+"/"+billModel, billModel, respUsage, g.cfg.Pricing, g.cfg.ModelMeta, g.pricingWarn)
	if record != nil && respModel != "" {
		record.servedModel = bounded(respModel)
	}
	record.addUsage(respUsage, cost)
	// Only ids the provider is known to serve get a model scope: this id comes
	// from the upstream body, so other values would create counter keys without
	// bound.
	if !g.registry.providerHasModel(providerName, respModel) {
		canonical = ""
	}
	// withModelScope adds no model scope for an empty respModel.
	// noModelHistograms suppresses the per-model latency and umodel families:
	// an upstream-echoed id would grow their cardinality without bound.
	extras := accountExtras{provider: providerName, noModelHistograms: true}
	if hasLat {
		extras.lat = latSample
		extras.hasLat = true
	}
	extras.promptCacheSaved = unifiedPromptCacheSaved(providerName+"/"+billModel, billModel, respUsage, g.cfg.Pricing, g.cfg.ModelMeta)
	// The echoed id is upstream-controlled; an uncatalogued one must not mint label series.
	statModel := respModel
	if canonical == "" {
		statModel = "unknown"
	}
	g.recordPromptCache(providerName, statModel, respUsage)
	g.limiter.accountWith(withModelScope(scopes, canonical), respUsage, cost, extras)
}

// sseUsageTypeKey carries the provider type whose usage shapes the SSE tee
// reads. The field keeps it distinct from other context keys under Yaegi.
type sseUsageTypeKey struct{ _ [13]byte }

func sseUsageTypeOf(ctx context.Context) string {
	v, _ := ctx.Value(sseUsageTypeKey{}).(string)
	return v
}

// proxyResult is what proxyUpstream reports after it streamed the reply, so
// that handlePassthrough can do usage accounting. At most one of tee
// (non-streaming JSON) and sseTee (SSE, non-nil when isSSE) is set, and only
// when accountJSON was true.
type proxyResult struct {
	tee    *cappedAccountingBuffer
	sseTee *sseAccountingBuffer
	// refusal is a provider's 401 or 403 that was not relayed, for the request log.
	refusal *providerHTTPError
	// status is the upstream status once headers were written, 0 before that.
	// Target health needs it to tell no answer from a 5xx. The field order
	// satisfies fieldalignment.
	status int
	// requestBytes counts the client body bytes read while forwarding. It is
	// the only request-size signal for the zero-usage prompt estimate, since
	// the body is never buffered.
	requestBytes int64
	isJSON       bool
	// isSSE marks a text/event-stream reply, teed into sseTee.
	isSSE bool
	// refused means the gateway rejected the upstream's reply, so the upstream is at fault.
	refused bool
	// clientCanceled is true when the client, not the upstream, ended the
	// request. Passive target health must then record nothing.
	clientCanceled bool
	// clientFault is true when the client's own request or connection ended
	// the attempt, so it says nothing about the upstream's health.
	clientFault bool
}

// errPassthroughBodyTooLarge is cappedBodyReader's error once a body exceeds
// maxPassthroughBytes. io.LimitReader is not used: it reports a clean EOF at
// the cap, so a truncated upload would be accepted silently.
var errPassthroughBodyTooLarge = errors.New("llmgateway: passthrough request body exceeds the configured limit")

// cappedBodyReader counts the bytes read and fails past limit. It reads up to
// limit+1, so a body of exactly limit bytes still completes. read is atomic
// because http.Transport can still be writing the body in its own goroutine
// when client.Do returns.
type cappedBodyReader struct {
	r     io.Reader
	limit int64
	read  int64
	fail  int32
}

// Read implements io.Reader.
func (c *cappedBodyReader) Read(p []byte) (int, error) {
	already := atomic.LoadInt64(&c.read)
	if already > c.limit {
		return 0, errPassthroughBodyTooLarge
	}
	if allowed := c.limit + 1 - already; int64(len(p)) > allowed {
		p = p[:allowed]
	}
	n, err := c.r.Read(p)
	if err != nil && err != io.EOF {
		atomic.StoreInt32(&c.fail, 1)
	}
	total := atomic.AddInt64(&c.read, int64(n))
	if total > c.limit && err == nil {
		return n, errPassthroughBodyTooLarge
	}
	return n, err
}

// readFailed reports that the client's side of the body broke.
func (c *cappedBodyReader) readFailed() bool { return atomic.LoadInt32(&c.fail) != 0 }

// bytesRead returns the bytes read so far, at most limit+1.
func (c *cappedBodyReader) bytesRead() int64 {
	return atomic.LoadInt64(&c.read)
}

// proxyUpstream is the reverse-proxy core of provider passthrough and the
// MCP/A2A target proxy. It streams the reply to w chunk by chunk, never
// buffered.
//
// Request: hop-by-hop, gateway credential, Accept-Encoding, client identity and
// forwarding headers, and extraStrip are removed. injectAuth, when non-nil,
// adds the provider's credential; targets pass nil and get none. Reply:
// hop-by-hop, dangerousResponseHeaders and Access-Control-* are removed.
//
// On a build or connection failure it writes a 502 and returns ok=false. On
// client cancel it writes nothing and returns ok=false. A copy failure after
// the headers also returns ok=false. logPrefix labels log lines.
//
// accountJSON tees JSON and SSE replies for usage parsing; the target proxy
// passes false. timeout arms an idle-progress watchdog on the reply body
// (ResponseHeaderTimeout is already on client). A declared Content-Length over
// maxPassthroughBytes is refused with 413 first; an unknown length is stopped
// by cappedBodyReader.
func (g *Gateway) proxyUpstream(w http.ResponseWriter, r *http.Request, upstreamURL string, client *http.Client, injectAuth func(*http.Request), extraStrip map[string]bool, accountJSON bool, logPrefix string, timeout time.Duration, idleEventStreams bool) (result proxyResult, ok bool) {
	if r.ContentLength > maxPassthroughBytes {
		writeOAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body exceeds the maximum allowed size")
		return proxyResult{clientFault: true}, false
	}
	configuredURL := configuredURLOf(r)
	body := &cappedBodyReader{r: r.Body, limit: maxPassthroughBytes}
	// gosec G704: upstreamURL is request-derived by design. The host is never:
	// callers concatenate an operator-configured base with "/"+rest, which is
	// traversal-checked and forwarded escaped. cancel is released by
	// watchdogBody, or below when no body exists.
	reqCtx, cancel := context.WithCancel(r.Context())
	// #nosec G704 -- operator-fixed host; rest is traversal-checked and forwarded escaped, see above
	upstreamReq, err := http.NewRequestWithContext(reqCtx, r.Method, upstreamURL, body) //nolint:gosec // see above
	if err != nil {
		cancel()
		g.errorf("%s: build upstream request: %v", logPrefix, sanitizeProviderErr(err.Error(), configuredURL))
		writeOAIError(w, http.StatusBadGateway, "server_error", "upstream connection error")
		return proxyResult{}, false
	}
	// ContentLength is within the cap or unknown here; cappedBodyReader bounds
	// the body.
	upstreamReq.ContentLength = r.ContentLength
	copyHeadersExcept(upstreamReq.Header, r.Header, hopByHopHeaders, gatewayCredentialHeaders, clientNegotiationHeaders, dangerousClientHeaders, extraStrip, connectionNamedHeaders(r.Header))
	stripHeaderPrefixes(upstreamReq.Header, dangerousClientHeaderPrefixes)
	var secrets []string
	if injectAuth != nil {
		before := upstreamReq.Header.Clone()
		injectAuth(upstreamReq)
		secrets = mcpSecrets(changedHeaders(before, upstreamReq.Header))
	}
	// A transport error can quote what the upstream echoed back.
	scrub := func(err error) string {
		return redactSecrets(sanitizeProviderErr(err.Error(), configuredURL), secrets)
	}

	// The latency clock starts just before the request is sent.
	start := time.Now()
	// #nosec G704 -- the request built above, on an operator-fixed host
	resp, err := client.Do(upstreamReq) //nolint:gosec // see above
	// One attempt, no retry. Only handlePassthrough's context carries a
	// recorder, so target proxy calls are not counted as provider traffic. rec
	// also feeds the watchdog, so a mid-body stall counts against provider
	// health.
	rec := attemptRecorderFromContext(r.Context())
	// latRec is nil for the target proxy and when metrics collection is off.
	latRec := latencyRecorderFromContext(r.Context())
	bodyTooLarge := errors.Is(err, errPassthroughBodyTooLarge)
	cutOff := err != nil && body.readFailed()
	if rec != nil && !bodyTooLarge && !cutOff {
		rec(resp, err)
	}
	// client.Do has drained the request body or hit its error, so the count is
	// final.
	requestBytes := body.bytesRead()
	if err != nil {
		cancel()
		if errors.Is(err, context.Canceled) {
			g.logf("%s: %s: %v", logPrefix, recordOf(r.Context()).cancelCause(), scrub(err))
			return proxyResult{clientCanceled: true, requestBytes: requestBytes}, false
		}
		if bodyTooLarge {
			// A chunked body over the cap is a 413, not the generic 502.
			g.logf("%s: request body exceeded %d bytes; rejecting", logPrefix, maxPassthroughBytes)
			writeOAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body exceeds the maximum allowed size")
			return proxyResult{clientFault: true}, false
		}
		if cutOff {
			g.logf("%s: cannot read the client's request body", logPrefix)
			writeOAIError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
			return proxyResult{clientFault: true}, false
		}
		// err is commonly a *url.Error that quotes upstreamURL, which can carry
		// a configured credential in its query, so scrub it.
		g.errorf("%s: upstream connection error: %v", logPrefix, scrub(err))
		writeOAIError(w, http.StatusBadGateway, "server_error", "upstream connection error")
		return proxyResult{}, false
	}
	// A redirect Location commonly echoes the request query, so one that
	// answers a request carrying a gateway-added query would hand the
	// configured credential to the client.
	if resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.Header.Get("Location") != "" && queryAddedByGateway(upstreamURL, r.URL.RawQuery) {
		_ = resp.Body.Close()
		cancel()
		g.errorf("%s: upstream answered %d with a redirect; not relaying it because the upstream URL carries a configured query", logPrefix, resp.StatusCode)
		writeOAIError(w, http.StatusBadGateway, "server_error", "upstream answered with a redirect, which the gateway does not relay")
		return proxyResult{}, false
	}
	// logPrefix, not "provider", because this can be an MCP/A2A target.
	wb := newWatchdogBody(resp.Body, cancel, timeout, logPrefix, rec)
	// An MCP server-to-client stream (a GET answered with text/event-stream) is
	// silent until the server has something to send, so the progress watchdog
	// would cut it. It runs unwatched and is ended by the client, the upstream,
	// or DrainIdleStreams.
	if idleEventStreams && r.Method == http.MethodGet && isEventStreamResponse(resp) {
		wb.disarm()
		id, tracked := g.idleStreams.add(cancel)
		if !tracked {
			cancel()
		}
		defer g.idleStreams.remove(id)
	}
	if latRec != nil {
		wb.armLatency(start, isEventStreamResponse(resp), latRec)
	}
	resp.Body = wb
	defer resp.Body.Close() //nolint:errcheck // read-side close; nothing actionable on failure

	// With the gateway's own key, a 401 or 403 describes the operator's account:
	// none of its headers or body reaches the client. A target proxy with
	// no injected header (no injectAuth) relays it.
	refused := injectAuth != nil && isUpstreamAuthStatus(resp.StatusCode)
	relayHeader := resp.Header
	if refused {
		relayHeader = http.Header{}
	}
	gwRateHeaders := snapshotRateLimitHeaders(w.Header())
	copyHeadersExcept(w.Header(), relayHeader, hopByHopHeaders, dangerousResponseHeaders, connectionNamedHeaders(relayHeader))
	record := recordOf(r.Context())
	record.markRelayed()
	if record != nil {
		if record.attempts == 0 {
			record.attempts = 1
		}
		keepRequestID(w.Header(), record.idHeader, record.id)
	}
	stripHeaderPrefixes(w.Header(), dangerousResponseHeaderPrefixes)
	restoreRateLimitHeaders(w.Header(), gwRateHeaders)
	if refused {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, errorLogMaxBody+1)) // best effort: only the log reads it
		g.errorf("%s: upstream answered %d; not relaying its reply", logPrefix, resp.StatusCode)
		writeOAIError(w, resp.StatusCode, "upstream_error", upstreamAuthRefusal)
		return proxyResult{status: resp.StatusCode, requestBytes: requestBytes, refusal: &providerHTTPError{status: resp.StatusCode, body: detail}}, true
	}
	w.WriteHeader(resp.StatusCode)
	fw := newFlushWriter(w)
	// An event stream can stay silent for a long time, and a proxy in front
	// gives up when no response headers arrive.
	if fw.f != nil && isEventStreamResponse(resp) {
		fw.f.Flush()
	}

	// Tee JSON and SSE replies for accounting when asked; the client bytes are
	// unaffected. JSON uses the head-capped cappedAccountingBuffer. SSE uses
	// sseAccountingBuffer, which parses as it passes, because usage arrives at
	// the end.
	isJSON := accountJSON && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json")
	isSSE := accountJSON && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
	var tee *cappedAccountingBuffer
	var sseTee *sseAccountingBuffer
	var reader io.Reader = resp.Body
	switch {
	case isJSON:
		tee = &cappedAccountingBuffer{budget: g.teeBudget}
		reader = io.TeeReader(resp.Body, tee)
	case isSSE:
		sseTee = &sseAccountingBuffer{typeName: sseUsageTypeOf(r.Context()), budget: g.teeBudget}
		reader = io.TeeReader(resp.Body, sseTee)
	}

	// The caller releases tee only after this function returns; a panic in
	// the copy never returns, so release here and keep unwinding.
	defer func() {
		if p := recover(); p != nil {
			tee.release()
			sseTee.release()
			panic(p)
		}
	}()

	if _, err := io.Copy(fw, reader); err != nil {
		// context.Canceled means the client left: watchdogBody never wraps a
		// timeout in it.
		if errors.Is(err, context.Canceled) {
			g.logf("%s: %s: %v", logPrefix, recordOf(r.Context()).cancelCause(), scrub(err))
			return proxyResult{isJSON: isJSON, isSSE: isSSE, tee: tee, sseTee: sseTee, status: resp.StatusCode, clientCanceled: true, requestBytes: requestBytes}, false
		}
		refused := errors.Is(fw.err, errMCPReplyRefused)
		clientFault := fw.err != nil && !refused
		switch {
		case refused:
			g.errorf("%s: the gateway refused the upstream reply: %v", logPrefix, fw.err)
			record.markStreamCut()
		case clientFault:
			g.logf("%s: client went away during the response: %v", logPrefix, scrub(fw.err))
		default:
			g.errorf("%s: stream response body: %v", logPrefix, scrub(err))
			record.markStreamCut()
		}
		return proxyResult{isJSON: isJSON, isSSE: isSSE, tee: tee, sseTee: sseTee, status: resp.StatusCode, requestBytes: requestBytes, clientFault: clientFault, refused: refused}, false
	}
	return proxyResult{isJSON: isJSON, isSSE: isSSE, tee: tee, sseTee: sseTee, status: resp.StatusCode, requestBytes: requestBytes}, true
}

// changedHeaders returns the headers that after sets and before does not.
func changedHeaders(before, after http.Header) map[string]string {
	out := make(map[string]string)
	for name, values := range after {
		if value := strings.Join(values, ", "); value != strings.Join(before[name], ", ") {
			out[name] = value
		}
	}
	return out
}

// proxyMethodAllowed rejects the methods a reverse proxy to a configured
// backend must never relay. CONNECT opens a tunnel and TRACE echoes the
// request back, and no supported provider or target needs either.
func proxyMethodAllowed(w http.ResponseWriter, r *http.Request) bool {
	switch r.Method {
	case http.MethodConnect, http.MethodTrace:
		w.Header().Set("Allow", "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS")
		writeOAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return false
	}
	return true
}
