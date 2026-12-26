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

// maxPassthroughBytes caps a client passthrough request body: 32MiB,
// generous enough for a native multimodal payload (audio, image, or a
// large document) that the unified routes' 10MiB maxRequestBytes does not
// need to accommodate, while still bounding memory against an oversized
// or malicious body.
const maxPassthroughBytes = 32 << 20

// maxAccountingTeeBytes caps how much of a non-streaming JSON response
// body handlePassthrough tees off for best-effort usage accounting: 4MiB,
// generous for a usage object even inside a very large chat response,
// while the client-facing io.Copy streams every byte of the response —
// of any size — without ever waiting for the full body to buffer first.
const maxAccountingTeeBytes = 4 << 20

// maxAccountingTeeTotalBytes caps the bytes all concurrent accounting tees
// may retain together. A response that cannot reserve room is accounted
// from the truncated-body estimate instead of its parsed usage.
const maxAccountingTeeTotalBytes = 256 << 20

// sseAccountingHeadBytes/sseAccountingTailBytes cap sseAccountingBuffer
// (verify-core fix, round 4): an SSE stream used to be teed through the
// same 4MiB-capped cappedAccountingBuffer as a JSON body, which held
// every stream's first 4MiB in memory for its whole life AND — the worse
// half of the same bug — silently lost usage entirely for any stream
// whose final event (OpenAI's trailing usage chunk, Anthropic's last
// message_delta) arrived past that cap, which a long completion reaches
// easily. 64KiB of head is far more than message_start or the first
// content-bearing chunk ever needs; 64KiB of tail is far more than the
// one small trailing usage event ever needs — together, ~128KiB per
// concurrent SSE stream instead of up to 4MiB, and the final usage event
// is never dropped no matter how long the stream runs in between.
const (
	sseAccountingHeadBytes = 64 << 10
	sseAccountingTailBytes = 64 << 10
)

var sseDataMarker = []byte("data:")

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// maxModelPeekBytes caps how much of a passthrough request body
// peekPassthroughModel reads to find a top-level "model" field: 64KiB
// (security review fix, 2026-08-22, round 2). This is deliberately far
// smaller than maxPassthroughBytes: a legitimate LLM request always
// carries "model" in its first bytes, so 64KiB is generous headroom
// ahead of it while bounding memory to a small constant regardless of how
// large the rest of the body (a long messages/documents array) is. The
// body is never fully buffered to find this — see peekPassthroughModel's
// own doc comment for the io.MultiReader restoration that lets the
// remainder stream straight to the upstream, unread by this gateway.
//
// OPERATOR CONTRACT: for a group with a non-empty Models list, a request
// whose path names no model (passthroughPathModel) and whose "model" field
// does not appear within this window is DENIED (403), fail-closed.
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

// passthroughBinaryContentTypePrefixes lists Content-Type prefixes
// peekPassthroughModel treats as genuinely binary and never reads at all
// (security review fix, 2026-08-22, round 2): multipart uploads
// (parakeet-mlx's transcription passthrough shape) and raw audio/image/
// video/octet-stream payloads carry no JSON "model" field to find, and
// reading them would only cost memory for nothing.
//
// This is a SKIP-list, not an ALLOW-list — the deliberate inversion of
// this gate's first version, which skipped the read unless Content-Type
// contained "application/json". That allow-list shape let a client bypass
// model enforcement outright merely by omitting Content-Type or sending
// an unexpected value (e.g. "text/plain"): the reviewer measured a
// {"model":"EXPENSIVE"} body reaching the upstream with a 200, because
// the Content-Type check alone decided whether the check ran, and
// Content-Type is entirely client-controlled. With a skip-list, every
// Content-Type NOT matching one of these prefixes — including "text/plain"
// and an ABSENT header — is inspected; the attacker no longer controls
// whether the check runs, only (still) what non-binary Content-Type they
// send.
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

// hopByHopHeaders lists the RFC 7230 §6.1 hop-by-hop headers, stripped
// from both the outgoing upstream request and the response copied back
// to the client — they describe this one TCP hop, not the end-to-end
// message, and must never be relayed by an intermediary.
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

// gatewayCredentialHeaders are the client's own gateway-authentication
// headers — auth.go's presentedKey reads exactly these two. Stripped from
// the outgoing upstream request so a client's gateway API key never
// reaches the upstream provider; adapter.injectAuth sets the provider's
// own credential afterward.
var gatewayCredentialHeaders = map[string]bool{
	"Authorization": true,
	"X-Api-Key":     true,
}

// clientNegotiationHeaders are content-negotiation headers stripped from
// the outgoing upstream request only, never from the response:
// Accept-Encoding, so Go's http.Transport negotiates compression itself
// and transparently decompresses the reply — per its documented contract,
// that automatic decompression only happens when Transport itself added
// the header, not when the caller (this gateway, forwarding the client's
// own Accept-Encoding) set one explicitly. Without this strip, a client
// that sends "Accept-Encoding: gzip" (every mainstream OpenAI SDK and
// curl --compressed does) gets its exact header forwarded verbatim,
// Transport hands back raw gzip bytes, and the accounting JSON parse in
// handlePassthrough silently fails on binary it cannot decode.
var clientNegotiationHeaders = map[string]bool{
	"Accept-Encoding": true,
}

// dangerousClientHeaders lists exact-match client-supplied headers
// stripped from the outgoing request on BOTH proxy paths (native provider
// passthrough and the MCP/A2A target proxy) — additive to
// hopByHopHeaders/gatewayCredentialHeaders/clientNegotiationHeaders,
// never a full allowlist inversion (security+performance audit,
// 2026-08-22). Each of these conveys a caller's identity, or a downstream
// auth-proxy's own asserted identity for THIS gateway's inbound edge, and
// has no legitimate client-to-LLM/MCP use once it reaches an upstream
// provider or an in-cluster MCP server/A2A agent: handleTargetProxy's own
// doc comment (mcp_a2a.go) already documents that a target trusts the
// gateway's network position, not a caller-supplied identity header —
// forwarding one of these would let a tenant impersonate a different
// identity to that target instead of relying on auth.identify, which has
// already established who the caller is.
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

// dangerousClientHeaderPrefixes lists header-name PREFIXES (canonical
// textproto casing — net/http's own canonicalization, matching
// copyHeadersExcept's doc comment) stripped alongside
// dangerousClientHeaders on both proxy paths: every X-Forwarded-*
// (X-Forwarded-For, X-Forwarded-Host, X-Forwarded-User, ...) and X-Auth-*
// (X-Auth-Request-Email, X-Auth-Request-User, ...) header a client sends
// — the convention an in-cluster auth proxy (e.g. oauth2-proxy) uses to
// assert identity to whatever it fronts. A tenant must never spoof that
// convention simply by setting the header on their own request to this
// gateway.
var dangerousClientHeaderPrefixes = []string{"X-Forwarded-", "X-Auth-", "X-Authentik-", "Cf-Access-"}

// providerCredentialRetargetHeaders are additionally stripped from the
// outgoing request on the NATIVE PROVIDER PASSTHROUGH path only (passed as
// proxyUpstream's extraStrip; the MCP/A2A target proxy passes nil, since
// it never carries a provider credential to retarget in the first place):
// a tenant must not be able to redirect the operator's own upstream
// billing/attribution away from what the adapter configured, by simply
// setting these on their own request. anthropic-beta is included even
// though it also carries genuine opt-in feature flags (e.g. prompt
// caching) — an operator who wants to offer those through native
// passthrough sets them on the provider's own adapter/config surface, not
// by trusting an arbitrary client-supplied value straight onto the
// operator's own key (security+performance audit, 2026-08-22).
var providerCredentialRetargetHeaders = map[string]bool{
	"Openai-Organization": true,
	"Openai-Project":      true,
	"Anthropic-Beta":      true,
}

// dangerousResponseHeaders lists exact-match upstream RESPONSE headers
// stripped before being relayed to the client (security review finding
// 5, round 3, 2026-08-22; account-identity headers added, review-routes
// finding 17, 2026-09 review) — additive to hopByHopHeaders, which
// proxyUpstream already strips from both directions; this is the
// RESPONSE-side counterpart to dangerousClientHeaders/
// providerCredentialRetargetHeaders above, which already hardened the
// REQUEST side. proxyUpstream copies every OTHER upstream response
// header verbatim to the client — a raw reverse-proxy contract, not a
// translation layer — but these let the upstream act on THIS gateway's
// own origin, or leak the operator's own upstream account identity to
// the tenant that made the request, an origin that also serves the
// WAN-exposed /admin dashboard (admin.go): an upstream provider, or an
// in-cluster MCP/A2A target reached with no credential trust boundary of
// its own (handleTargetProxy's own doc comment, mcp_a2a.go — this strip
// applies there too, since both callers share this one function), could
// otherwise plant a Set-Cookie under the gateway's own domain, rewrite
// the browser's security policy toward that domain via
// Strict-Transport-Security/Content-Security-Policy, or — Openai-
// Organization/Openai-Project/Anthropic-Organization-Id — echo the
// operator's own upstream org/project id straight back to a tenant who
// was never meant to see which account the gateway is billing against
// (the request side already treats these same identifiers as sensitive:
// providerCredentialRetargetHeaders above strips a tenant's own attempt
// to SET them; this is the matching response-side strip so the
// operator's real ids never round-trip back out either), merely by
// returning it in a response this gateway was only ever asked to relay.
//
// Deliberately a DENY-list, not an allowlist (unlike the request-side
// dangerous-header strips, which are also deny-lists, for the same
// reason): passthrough's whole purpose is exposing the provider's raw
// response, including headers this gateway's own code never reads but a
// client SDK does — grepping this repo for what it actually reads off a
// response finds exactly two: Content-Type (every adapter's streaming/
// non-streaming branch) and Retry-After (retry.go's OWN internal retry
// decision on the unified routes, never read from a passthrough
// response). Everything else — provider rate-limit telemetry headers
// like x-ratelimit-remaining-requests/-tokens included — is opaque to
// this gateway but commonly read by an external client's own SDK. An
// allowlist would silently break that transparency for every header this
// package does not already know to name; this narrow deny-list closes
// exactly the origin-integrity and account-identity holes named above
// without that cost.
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

// dangerousResponseHeaderPrefixes strips every Access-Control-* header
// (Access-Control-Allow-Origin, Access-Control-Allow-Credentials, ...)
// an upstream response sets (security review finding 5, round 3,
// 2026-08-22): an upstream provider or in-cluster MCP/A2A target has no
// legitimate reason to dictate THIS gateway's own CORS policy toward
// whatever browser called it — the gateway's own response to the client
// is a separate origin boundary the upstream must never get to speak
// for.
var dangerousResponseHeaderPrefixes = []string{"Access-Control-"}

// stripHeaderPrefixes deletes every header in h whose canonical name
// starts with one of prefixes — the prefix-matching half of the
// dangerous-header strip copyHeadersExcept's own exact-match excepts
// cannot express (security+performance audit, 2026-08-22): every
// X-Forwarded-* and X-Auth-* header a client sends, regardless of its
// exact suffix. Deleting the currently-visited (or a not-yet-visited) key
// from a map mid-range is well-defined in Go and safe here.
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

// copyHeadersExcept copies every header in src to dst, skipping any key
// present in any of excepts. Header keys from both an *http.Request
// parsed off the wire and an *http.Response parsed by the client's
// Transport are already canonicalized by net/http, so a plain map lookup
// against the canonical names above is exact.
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

// passthroughRoute splits path into a candidate provider name and the
// remaining rest path, per the native passthrough convention
// "/{providerName}/{rest...}". Callers must pass path as
// r.URL.EscapedPath(), never the decoded r.URL.Path: a decoded path
// collapses a client's percent-encoded "%2f" into a literal "/" before it
// ever reaches this split, silently turning what the client sent as one
// opaque path segment into extra routing segments (and, downstream, into
// a "#" that would truncate the rest of the upstream URL at a fragment
// boundary if the encoded byte were "%23"). ok is false for an empty or
// "/"-only path, which carries no candidate provider name at all — the
// caller falls through to its next-route/404 handling in that case.
// passthroughRoute makes no claim the returned providerName is actually
// configured; the caller checks that against g.adapters before treating
// the request as passthrough.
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

// hasTraversalSegment reports whether rest, once percent-decoded and
// normalized, contains a path segment that resolves to exactly "..".
// rest is still in its escaped form here (see passthroughRoute) — decoding it
// is a validation-only step, never used to build the outgoing upstream
// URL, so a legitimate percent-encoded segment (e.g. "a%2Fb" naming a
// literal "a/b" resource) still reaches the upstream exactly as the
// client sent it. Checking the decoded form, not the escaped one, is what
// catches an encoded traversal attempt like "..%2f..%2fsecret": as a
// single escaped segment it has no literal "/" for a naive split to
// catch, but a permissive upstream server decoding that same "%2f"
// itself would read it as "../../secret" — this check rejects it here
// instead. A rest that fails to url.PathUnescape at all is rejected too:
// a malformed percent-encoding is not a path this gateway can reason
// about safely.
//
// Round 3 (security review, 2026-08-22) closes three further bypasses the
// single-pass decode-and-split above missed, each measured against a
// real upstream convention:
//
//   - Path parameters ("..;/x", the Tomcat/Spring RFC 3986 §3.3
//     convention): a segment's own identity is everything BEFORE its
//     first ";" — an upstream honoring that convention resolves
//     "..;foo=bar" identically to "..". Every segment has its
//     ";"-suffix stripped before the ".." comparison below.
//
//   - Backslash normalization ("..%5c..%5cx", decoding to "..\..\x"):
//     Windows/.NET and other backslash-normalizing upstreams treat "\"
//     as an equivalent path separator. The fully decoded string has
//     every "\" replaced with "/" before splitting, so a segment
//     hidden behind a backslash is caught the same as one behind "/".
//
//   - Double-encoding ("%252e%252e/x"): one url.PathUnescape pass
//     decodes this to "%2e%2e/x" — still containing "%", meaning a
//     SECOND decode pass (which this function deliberately never
//     performs — attempting one only invites indefinite re-encoding)
//     would reveal a hidden "..". Rather than decode again, a rest that
//     still contains "%" after the one legitimate unescape pass is
//     rejected outright — fail closed on ambiguity, matching this
//     function's existing rule for a rest that fails to unescape at
//     all.
//
//     CORRECTED (round 3, 2026-08-22 review): this rule's own comment
//     used to say it "rejects an intentionally double-encoded %25" —
//     that is not quite right and overstated the certainty. "%25" is
//     the CORRECT, single, standards-conforming encoding of a literal
//     "%" character (RFC 3986). After exactly one unescape pass, a
//     legitimately single-encoded literal "%" is byte-for-byte
//     indistinguishable from a genuinely double-encoded sequence (e.g.
//     "%252e") that would reveal a hidden "..%2e" on a second pass —
//     there is no way to tell them apart from the decoded bytes alone.
//     The false-positive cost is real and known: a rest like
//     "v1/100%25done" (a literal "100%done" resource path) decodes once
//     to "v1/100%done", still contains "%", and is rejected here even
//     though the ORIGINAL request carried no traversal attempt at all.
//     Fail-closed on this ambiguity is still the correct call — refusing
//     an occasional legitimate literal "%" is a far smaller cost than
//     admitting a real double-encoded traversal — but the comment should
//     not have implied the rejected input was provably malicious.
//
// Literal ".." and single-encoded "..%2f" keep their existing, already
// correct behavior — both still resolve to a segment of exactly "..".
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

// cappedAccountingBuffer is an io.Writer that accumulates up to
// maxAccountingTeeBytes of a response body, then silently discards the
// rest while still reporting every byte as written. It is the accounting
// side of an io.TeeReader wrapped around a non-streaming JSON response
// body in handlePassthrough: the client-facing io.Copy reads the real
// response (of any size) through the tee, and this buffer only ever
// retains the first maxAccountingTeeBytes of it for a best-effort usage
// parse afterward. truncated records whether the cap was hit, so the
// caller knows a parse would only fail on cut-off JSON and skips it.
// Bytes the buffer does not store also feed a rolling tail of
// sseAccountingTailBytes, so a trailing usage object stays readable. The
// tail sits outside teeBudget: under 2*sseAccountingTailBytes retained per
// truncated reply, with the allocation peaking above that during a trim.
type cappedAccountingBuffer struct {
	budget    *teeBudget
	tail      []byte
	buf       bytes.Buffer
	reserved  int64
	overflow  int64
	truncated bool
}

// teeBudget bounds the bytes every in-flight accounting tee may hold at
// once, so N concurrent large responses cannot add up to N x
// maxAccountingTeeBytes. Counters use the sync/atomic function forms, the
// style this package already uses under Yaegi.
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

// Write implements io.Writer. It always reports success for the full
// input length — even once truncated is set and further bytes are being
// discarded — because this type is driven by io.TeeReader, whose Read
// aborts the underlying copy with an error the moment a tee Write returns
// anything short of len(p); silently dropping bytes past the cap must
// never disrupt the real, client-facing copy this buffer is only
// observing.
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

// scanTail returns the bytes that end the reply: the tail, preceded by the
// end of the stored head when the tail still follows the head without a gap,
// so a usage object that straddles the cap stays readable.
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

// appendRollingTail appends p to tail, keeping at least the last
// sseAccountingTailBytes (up to twice that before a trim; read it via
// lastTailBytes). It copies p. When p alone reaches the cap, the result
// is p's own last sseAccountingTailBytes, which bounds memory for a single
// oversized write.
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

// sseAccountingBuffer is an io.Writer that keeps a bounded HEAD (the
// first sseAccountingHeadBytes, never overwritten once full — mirrors
// cappedAccountingBuffer's own cap-then-discard behavior) alongside a
// bounded, rolling TAIL (the last sseAccountingTailBytes seen so far,
// updated on every write for as long as the stream runs) of an SSE
// response body (verify-core fix, round 4 — see sseAccountingHeadBytes'
// own doc comment for why a stream needs both ends kept, not just a
// single front-loaded cap). Like cappedAccountingBuffer, Write always
// reports success for the full input length: it drives an io.TeeReader
// wrapped around the real, client-facing copy, and must never make that
// copy fail just because this accounting side-buffer discarded bytes
// outside its two windows.
type sseAccountingBuffer struct {
	budget *teeBudget
	// The fields below parse usage as the stream passes, so that a final event
	// of any size is read. typeName selects the provider's shapes.
	typeName string
	model    string
	event    string
	// line is the unfinished line, data the open event's joined data lines.
	line []byte
	data []byte
	tail []byte
	head bytes.Buffer
	// events counts "data:" markers across all writes, for a completion
	// estimate when no usage arrives. A marker split across two writes is
	// missed; that is acceptable for an estimate.
	events   int64
	outBytes int64
	reserved int64
	u        usage
	// over marks an event past the bound: data then holds only its tail.
	over    bool
	hasData bool
	afterCR bool
}

// Write implements io.Writer. head fills once, like
// cappedAccountingBuffer.Write; tail is maintained as a plain rolling
// window — appended to, then trimmed back down to sseAccountingTailBytes
// from the front only once it reaches twice that cap, so each byte is
// copied O(1) times amortized (a trim moves at most
// sseAccountingTailBytes bytes and happens once per
// sseAccountingTailBytes appended) rather than on every small write.
// Chosen over a circular-index ring buffer for simplicity.
func (b *sseAccountingBuffer) Write(p []byte) (int, error) {
	n := len(p)
	b.events += int64(bytes.Count(p, sseDataMarker))
	if remaining := sseAccountingHeadBytes - b.head.Len(); remaining > 0 {
		head := p
		if len(head) > remaining {
			head = head[:remaining]
		}
		b.head.Write(head) //nolint:errcheck // bytes.Buffer.Write never errors
	}
	b.appendTail(p)
	b.parse(p)
	return n, nil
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

// addLine extends the unfinished line. Past the event bound, or when the tee
// budget is spent, only the event's tail is kept.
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

func (b *sseAccountingBuffer) appendTail(p []byte) { b.tail = appendRollingTail(b.tail, p) }

// tailBytes returns the last (at most) sseAccountingTailBytes written.
func (b *sseAccountingBuffer) tailBytes() []byte { return lastTailBytes(b.tail) }

// passthroughUsagePayload captures every shape the three provider types'
// native non-streaming JSON responses report token usage in, plus the
// optional top-level "model" field OpenAI- and Anthropic-shaped responses
// carry (Gemini's native response carries neither "model" nor any of the
// URL-supplied model id).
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
		// CacheCreationInputTokens/CacheReadInputTokens (item 6 fix,
		// 2026-08-22 review — applied "for the anthropic provider
		// generally", not only translate_anthropic.go's own
		// anthropicUsagePayload): Anthropic's native passthrough
		// response reports these two prompt-cache counters separately
		// from InputTokens, and extractPassthroughUsage's own
		// providerTypeAnthropic case folds them in below so a
		// cache-heavy caller's usage is not silently under-billed on
		// this route either.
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

// extractPassthroughUsage best-effort parses body as one of the three
// provider types' native non-streaming JSON response shapes, returning
// its reported token usage and model id, keyed by typeName (one of
// providerTypeOpenAI/Anthropic/Gemini). The returned error is body's own
// json.Unmarshal error, when decoding failed — the caller logs it rather
// than discarding it, since a body that should have been JSON (its
// Content-Type said so) but did not decode as JSON is worth knowing
// about, not silently swallowing. Usage and model still come back as
// their best-effort zero/fallback values in that case: a zero usage is a
// no-op for the caller's account call, not a wrong charge. The model id
// falls back to "unknown/"+providerName when the response carries no
// "model" field of its own, which is always true for Gemini's native
// response.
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

// maxKeyDecodeAttempts bounds the candidate decodes of closedTailUsage: a
// failed decode rescans to the end of the tail, so unbounded attempts over
// nested keys are quadratic. More nested usage keys than this after the
// real one exhaust it, and the caller falls back to the estimate.
const maxKeyDecodeAttempts = 16

// usageFromDoc decodes doc as one top-level object (or, when array is set, an
// array of objects) and returns the usage of the last element that carries
// usageKey. Only the top level is read, and an unrelated field of another
// type does not reject the figures. version is that element's modelVersion.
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

// closedTailUsage reads the usage of a reply from its tail alone. Every
// `"usage":` key position is a candidate; the bytes from there to the end,
// prefixed with `{` (`[{` for a Gemini array reply), must decode as one whole
// document. A usage nested in another object leaves the parent's closing
// brace over, a reply cut short never closes, and neither is accepted. The
// last candidate that closes wins.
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

// extractTruncatedJSONUsage reads the usage of a JSON reply that outgrew the
// accounting tee: head is the stored prefix, tail the last bytes. A usage
// that closes the reply in the tail wins, then a top-level usage inside the
// head. A reply whose copy was cut short (complete false) never closes, so
// its tail proves nothing and only the head counts. Zero usage when neither
// exists, which sends the caller to its estimate.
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

// extractPassthroughSSEUsage best-effort parses head and tail — the
// bounded first/last windows an sseAccountingBuffer captured, teed
// alongside the client-facing copy (verify-core fix, round 4: a single
// front-loaded 4MiB cap, the previous shape, silently lost the trailing
// usage event on any stream longer than that — see sseAccountingHeadBytes'
// own doc comment) — for one of the two documented native streaming usage
// shapes (finding 2 fix, review-routes.md): OpenAI's own final chunk (the
// identical top-level "usage" object extractPassthroughUsage already
// parses out of a non-streaming OpenAI response, just carried on the LAST
// SSE data event instead of the whole body — present only when the client
// itself asked for it via stream_options.include_usage, which native
// passthrough never forces the way the unified route's own
// chatCompletion does) and Anthropic's own two-event shape:
// message_start.message.usage for the prompt side (folding in its own
// prompt-cache counters, matching extractPassthroughUsage's
// providerTypeAnthropic case) and the LAST message_delta.usage.
// output_tokens for the completion side. Gemini's usageMetadata is read from every
// data event (last wins), and the Responses API's response.completed
// event carries usage under "response". Any other unrecognized or empty
// stream stays zero and the caller's own estimate covers the rest. model falls back to "unknown/"+providerName when neither
// window named one, matching extractPassthroughUsage's own convention.
//
// head and tail are parsed independently (parseSSEUsageChunk, below),
// then merged field-by-field: prompt/completion each take the tail's own
// value when it is non-zero, otherwise the head's — tail wins because it
// is closer to the stream's actual end (OpenAI's one usage chunk and
// Anthropic's last message_delta both land there), while Anthropic's
// prompt tokens (message_start, always the first event) still come from
// head on any stream long enough that message_start has already scrolled
// out of the tail window. model prefers tail, then head, over the
// "unknown/"+providerName fallback, applied once here rather than inside
// parseSSEUsageChunk so a real model name found in EITHER window is never
// masked by the other window's own fallback.
func extractPassthroughSSEUsage(typeName, providerName string, head, tail []byte) (usage, string) {
	headUsage, headModel := parseSSEUsageChunk(typeName, head)
	tailUsage, tailModel := parseSSEUsageChunk(typeName, tail)

	u := headUsage
	if tailUsage.prompt > 0 {
		u.prompt = tailUsage.prompt
		u.cached = tailUsage.cached
		u.cacheWrite = tailUsage.cacheWrite
		u.cacheWrite1h = tailUsage.cacheWrite1h
	}
	if tailUsage.completion > 0 {
		u.completion = tailUsage.completion
	}

	model := tailModel
	if model == "" {
		model = headModel
	}
	if model == "" {
		model = "unknown/" + providerName
	}
	return u, model
}

// parseSSEUsageChunk best-effort parses raw — one captured window (head
// or tail) of a text/event-stream byte buffer — for the usage/model
// shapes extractPassthroughSSEUsage documents above. It returns a bare
// (usage, model) pair with no "unknown/"+providerName fallback applied:
// that fallback is the caller's job, once, after merging both windows.
//
// readSSE (sse.go) is reused verbatim rather than re-implemented: this is
// the identical event-stream framing the unified route's own
// forwardStream implementations already parse, so any CR-handling or
// injection-safety fix to readSSE (finding 3, review-routes.md) covers
// this path automatically, with nothing to keep in sync by hand. Every
// readSSE/json.Unmarshal error is swallowed deliberately — best-effort
// parsing of a possibly-truncated buffer (raw's own leading or trailing
// bytes may cut an event in half at the window boundary), not a hard
// requirement.
func parseSSEUsageChunk(typeName string, raw []byte) (usage, string) {
	var u usage
	var model string

	_ = readSSE(bytes.NewReader(raw), func(ev sseEvent) error {
		applySSEUsage(typeName, ev, &u, &model)
		return nil
	})

	return u, model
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

// peekPassthroughModel reads at most maxModelPeekBytes of a passthrough
// request body to find its top-level "model" field, then restores r.Body
// to stream the ORIGINAL, complete body to the upstream unchanged — the
// bytes already read prepended (io.MultiReader) to whatever remains
// unread on the real r.Body, never fully buffered in memory (security
// review fix, 2026-08-22, round 2: the first version buffered the whole
// body, up to 32MiB, into memory before forwarding it).
//
// Callers only invoke this once they have already decided enforcement is
// required (handlePassthrough checks group.hasModelRestriction —
// single-grant — or group.hasModelRestrictionForProviderPath —
// multi-grant — first) — this function itself has no fail-open/
// fail-closed opinion; hasModel simply reports whether a non-empty
// top-level "model" STRING was found
// within the peek window. Unless billed, it is skipped, with no read at all,
// for a Content-Type isPassthroughBinaryContentType recognizes as
// genuinely binary (multipart uploads, audio/image/video, octet-stream):
// none of those carry a JSON "model" field to find. Every OTHER
// Content-Type, including "text/plain" or an absent header, IS read: the
// caller decides what a "not found" result means, not this gate — see
// maxModelPeekBytes' own doc comment for why the caller's answer is
// fail-closed.
//
// The scan (scanTopLevelModel) is a bounded JSON TOKEN walk, not a full
// json.Unmarshal: the peek window is very often a PREFIX of a larger body
// (a long messages/documents array trailing the model field), and
// Unmarshal requires a complete, valid document — it would reject a
// legitimately-truncated-but-found "model" as if it were malformed JSON.
//
// truncated is true when the body is longer than maxModelPeekBytes. A
// caller must then DENY whatever model/hasModel say: RFC 8259 permits
// duplicate keys and mainstream parsers resolve them last-wins, so a second
// "model" past the window would authorise against the first and execute the
// second.
//
// err is non-nil only for a genuine body-read failure (client disconnect,
// deadline) distinct from merely reaching the end of a body shorter than
// the peek window — the caller maps err to the same 400 runUnified's own
// body-read failure uses (routes_unified.go).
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

// scanTopLevelModel walks head — a bounded, possibly-truncated PREFIX of
// a JSON request body (peekPassthroughModel's own maxModelPeekBytes cap)
// — as a stream of JSON tokens (encoding/json's Decoder.Token, the
// documented mechanism for parsing a document incrementally) and returns
// the string value of its top-level "model" key, without ever requiring
// head to be a complete, valid JSON document on its own: a legitimate
// request's "model" field sits well within the cap even when a trailing
// field (a long messages/documents array) does not, and this walk finds
// it regardless of what truncation or garbage follows. found is false —
// not an error — for anything else: head is not a JSON object at all,
// "model" never appears among its top-level keys before head runs out,
// or "model" is present but its value is not a string.
//
// closed reports whether this walk actually confirmed the top-level
// object's closing '}' within head, with only whitespace after it — round-3 fix (coordinator ruling,
// 2026-08-22): every early-return branch below (a token error, a
// non-string key, a duplicate "model", a nested value that never
// finishes) sets closed=false, and the ONLY way to reach closed=true is
// to fall all the way through the main loop and then successfully
// consume a literal '}' token afterward. dec.More() alone cannot make
// this distinction — its own doc comment says it "reports whether there
// is another element", but internally it treats "the next byte is the
// closing delimiter" and "the underlying reader ran out of bytes mid-
// object" identically (both make its own peek fail and it just returns
// false either way) — so this function does its own explicit
// closing-token check rather than trusting a loop-exited-via-More()
// alone. peekPassthroughModel combines closed with its own knowledge of
// whether the read actually hit the byte cap (there is more of r.Body
// left unread) to decide whether a "found" model can be trusted.
//
// duplicate is true only when a second top-level "model" key was seen: the
// model is then ambiguous, which is different from absent.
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
		// A DUPLICATE top-level "model" fails closed, matching
		// extractMultipartModel's errDuplicateModelField rule
		// (routes_media.go). Returning on the FIRST occurrence would be
		// an authorization bypass: RFC 8259 permits duplicate names and
		// every mainstream parser an upstream might use (Go's
		// encoding/json, Python json.loads, Node JSON.parse, Ruby, PHP,
		// Newtonsoft) resolves them LAST-wins, while this body is
		// forwarded byte-for-byte unmodified — so a client could get
		// {"model":"allowed","model":"expensive"} authorized against the
		// first and executed as the second. Ambiguity is not
		// resolvable here without rewriting the client's bytes, so the
		// only safe answer is to refuse to answer. The key is matched
		// case-insensitively because Go's encoding/json folds case, so
		// {"model":"a","Model":"b"} runs "b" there.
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
	// dec.More() returned false above: either the object legitimately
	// closed, or the decoder simply ran out of bytes searching for the
	// next token — see this function's own doc comment for why More()
	// cannot tell those apart. Explicitly consume the closing '}' to find
	// out which; only a real, present '}' confirms the object closed
	// within head.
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

// allowsPassthroughModel reports whether grp's Models glob authorizes
// model for a native passthrough request already pinned to providerName
// by the URL (security review, 2026-08-22, round 2 — fixes a matcher-
// parity bug: gluing providerName+"/" onto model UNCONDITIONALLY, the
// round-1 version's approach, produces "openai/openai/x" and false-403s a
// legitimate client whose body already carries the prefixed form).
//
// Three candidates are checked, covering this package's two conventions for
// writing one model as a glob:
//   - model, exactly as the client sent it
//   - bareModel, model without the addressed provider's own prefix
//   - providerName+"/"+bareModel, the canonical id on this route
func (g *Gateway) allowsPassthroughModel(grp *group, providerName, model string) bool {
	bareModel := ownBareModel(providerName, model)
	// allowsProviderModel (multi-group/personal-grant feature, auth.go)
	// requires providerName AND one of the three model candidates to come
	// from the SAME grant — the no-cross-grant-leak rule. For an ordinary
	// single-grant group this is byte-identical to the combined
	// provider-then-model check this replaced (handlePassthrough already
	// gated on grp.allowsProvider(providerName) before ever calling
	// here).
	return grp.allowsProviderModel(providerName, model, bareModel, providerName+"/"+bareModel)
}

// allowsPassthroughModelForPath is allowsPassthroughModel's multi-grant,
// path-coupled counterpart (HIGH fix, review round 3): the SAME three
// model candidates, but checked via group.allowsPassthroughModelForPath
// — which requires provider, path, AND the model to all come from ONE
// grant — rather than group.allowsProviderModel, which knows nothing
// about path at all. Used only when grp.grantCount() > 1
// (handlePassthrough, below); a single-grant principal keeps calling
// allowsPassthroughModel, unchanged.
func (g *Gateway) allowsPassthroughModelForPath(grp *group, providerName, path, model string) bool {
	bareModel := ownBareModel(providerName, model)
	return grp.allowsPassthroughModelForPath(providerName, path, model, bareModel, providerName+"/"+bareModel)
}

// peekAndValidateModel runs peekPassthroughModel and its two fail-closed
// checks (truncated, no model found), writing the matching 400/403 error
// itself on failure — shared by handlePassthrough's single-grant and
// multi-grant (HIGH fix, review round 3) branches so the two can never
// drift into different error bodies for the identical failure. ok is
// false whenever an error was already written and the caller must return
// immediately without doing anything else.
func (g *Gateway) peekAndValidateModel(w http.ResponseWriter, r *http.Request) (model string, ok bool) {
	model, hasModel, truncated, err := peekPassthroughModel(r)
	if err != nil {
		writeOAIError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
		return "", false
	}
	// Checked BEFORE hasModel (round-3 coordinator ruling, 2026-08-22):
	// a truncated peek means a "model" found within the window cannot
	// be trusted — a duplicate top-level "model" beyond
	// maxModelPeekBytes may still exist and would win upstream
	// (last-wins parsing) — so this must fail closed regardless of
	// whatever hasModel/model peekPassthroughModel also returned. See
	// peekPassthroughModel's own doc comment for the full mechanism.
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
	g.recordUnpricedRefusal(scopes, counterModel, shortenRefusedText(canonical), providerName, routePassthrough) // F3 hook 5 (item 5, this round)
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
	return strings.HasSuffix(p, "/batches") || strings.HasSuffix(p, ":batchgeneratecontent") ||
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

// handlePassthrough implements the native provider passthrough route:
// "/{providerName}/{rest...}" reverse-proxies rest, verbatim, to
// providerName's configured upstream, with the client's gateway
// credential swapped for the provider's own. It is a raw proxy, not a
// translation layer like the unified routes — a non-2xx upstream status
// is forwarded to the client exactly as the upstream sent it, not wrapped
// in the gateway's own error envelope the way the unified routes wrap a
// providerHTTPError.
//
// Checks run in this order: group authorization — provider (403), then
// EITHER model-then-path OR path-then-model (see below), each check
// itself a 403 — before capability checks (Upgrade→501, path
// validity→400) before rate limits (429/503) — a caller who cannot use
// providerName/model/path at all learns that first, rather than learning
// something about how they tried to use it. The provider-level
// Passthrough toggle (ProviderConfig, llmgateway.go) is checked earlier
// still, by ServeHTTP's own route gate — a disabled provider never
// reaches this function at all, reported as the ordinary unknown-route
// 404 instead.
//
// ORDER DIFFERS BY GRANT COUNT (HIGH fix, review round 3): a
// SINGLE-grant principal (grp.grantCount() == 1, the overwhelmingly
// common case) keeps this feature's original order — model (when
// restricted at all) THEN path, checked INDEPENDENTLY of each other,
// exactly as before multi-group support existed; with only one grant to
// combine from, independent checks can never disagree about which grant
// authorized what. A MULTI-grant principal checks path FIRST, then
// model, and BOTH must be satisfied by the SAME grant — see the
// MODEL+PATH FROM ONE GRANT paragraph below for why, and why the order
// flips for that case specifically (cheaper to fail on path before ever
// peeking a body).
//
// MODEL ENFORCEMENT (security review, 2026-08-22, round 2 — closes a
// round-1 bypass): for a SINGLE-grant principal, enforcement runs ONLY
// when that one grant restricts models (grp.hasModelRestriction, auth.go
// — for an ordinary single-grant group this is exactly "a non-empty
// Models list"). For a MULTI-grant principal, enforcement runs
// ONLY when EVERY grant that allows THIS EXACT provider+path combination
// also restricts models (grp.hasModelRestrictionForProviderPath, auth.go
// — the HIGH fix's own per-provider-AND-path scoping, review round 3;
// see the MODEL+PATH FROM ONE GRANT paragraph below for why provider
// alone is no longer the right scope once a principal can carry more
// than one grant). Either way, a grant with nothing allowsProviderModel/
// allowsPassthroughModelForPath could ever reject means the request body
// is never even read, exactly as before this feature, and before the
// multi-group/personal-grant feature, existed at all. For a restricted
// principal, peekPassthroughModel reads (bounded,
// maxModelPeekBytes) for a top-level "model" field and this function
// checks it via allowsPassthroughModel (single-grant) or
// allowsPassthroughModelForPath (multi-grant) — the round-1 version instead
// gated the READ ITSELF on Content-Type containing "application/json",
// which a client fully controls: sending "text/plain", an unexpected
// value, or no Content-Type at all skipped the check outright and let
// {"model":"EXPENSIVE"} straight through. There is no such escape now: a
// restricted group's every non-genuinely-binary request body is
// inspected (isPassthroughBinaryContentType's skip-list, not an
// allow-list), and one where "model" cannot be found within the peek
// window is DENIED (403) — fail CLOSED, not open, the opposite direction
// from a body with no inspectable model under round 1. This is
// deliberate: it only affects a group that already opted into model
// restriction, and a legitimate LLM request always carries "model" well
// within maxModelPeekBytes. A path that names the model
// (passthroughPathModel) overrides the body.
//
// PADDED-DUPLICATE MODEL (round 3, 2026-08-22, coordinator ruling — closes
// the round-2 fix's own residual gap): round 2 made a duplicate top-level
// "model" WITHIN the peek window fail closed (scanTopLevelModel), but a
// client can still pad the body so a second "model" key sits just PAST
// maxModelPeekBytes: `{"model":"cheap", <64KiB padding>,
// "model":"expensive"}` — the peek reports "cheap" (the only one it saw),
// the body is forwarded byte-for-byte, and the upstream (last-wins on
// every mainstream JSON parser) executes "expensive". Fixed the same way:
// peekPassthroughModel now also reports truncated=true whenever the read
// hit the byte cap AND the scanned window never confirmed the top-level
// object actually closed — meaning a later duplicate cannot be ruled
// out — and this function denies (403, a message distinct from "model
// could not be determined") BEFORE even looking at hasModel/model in that
// case. This only ever applies to a restricted group whose body was
// large enough to hit maxModelPeekBytes in the first place; an
// unrestricted group never calls peekPassthroughModel at all (unchanged
// from round 2), and the unified /v1/* route remains the supported path
// for a legitimately large restricted-group request.
//
// PATH ALLOWLIST (same review): GroupConfig.PassthroughPaths, when
// non-empty, additionally restricts which rest path this group's
// passthrough requests may address
// (grp.allowsPassthroughPathForProvider, which couples the path check to
// the SAME grant that authorizes providerName — HIGH-1 fix, review round
// 2: passthroughPaths is not simply unioned across a multi-group
// principal's member groups, so joining a further, less-restricted group
// can never strip a more specific one's own path restriction on a
// DIFFERENT provider). Empty (the default, matchesGlob's own
// empty-means-all contract) allows every path, exactly as before this
// field existed — see its own doc comment for a path.Match footgun this
// allow-list inherits (a literal "*" pattern does NOT mean "allow
// everything").
//
// MODEL+PATH FROM ONE GRANT (HIGH fix, review round 3 — closes a round-2
// residual gap): round 2 coupled provider+model per grant
// (group.allowsProviderModel) and, separately, provider+path per grant
// (group.allowsPassthroughPathForProvider) — but nothing required BOTH
// checks to succeed via the SAME grant. A multi-grant principal with one
// grant that restricts models but not paths, and another that restricts
// paths but not models, could satisfy the path check via the second
// grant's own unrestricted models and the (irrelevant) model check via
// the first grant's own unrestricted path — authorizing a provider+path+
// model combination NEITHER grant alone ever granted. Fixed by branching
// on grp.grantCount(): a MULTI-grant principal (> 1) checks path FIRST
// (group.allowsPassthroughPathForProvider, unchanged), then — only when
// EVERY grant that allows that exact provider+path also restricts
// models (group.hasModelRestrictionForProviderPath) — peeks the body and
// checks the model via group.allowsPassthroughModelForPath, which
// re-derives the SAME provider+path-matching grant set and requires one
// of THOSE to also allow the model. A SINGLE-grant principal (the
// overwhelmingly common case, grp.grantCount() == 1) keeps the exact
// pre-round-3 code, order, and error messages: model (if grp.
// hasModelRestriction) then path — with only one grant to combine
// from, the two checks can never disagree about which grant authorized
// what, so there is nothing to couple.
//
// For a Gemini provider, rest is appended to base() exactly as the client
// sent it: there is no URL rewriting here, so a
// Gemini passthrough client must address it with Gemini's own native URL
// structure, including its "/v1beta/models/{model}:generateContent"
// paths — injectAuth still sets the same x-goog-api-key header it sets
// for every other Gemini request.
func (g *Gateway) handlePassthrough(w http.ResponseWriter, r *http.Request, u *user, grp *group, providerName, rest string) {
	if !grp.allowsProvider(providerName) {
		writeOAIError(w, http.StatusForbidden, "invalid_request_error", "provider access denied")
		return
	}

	if grp.grantCount() > 1 {
		// Multi-grant principal (HIGH fix, review round 3): path checked
		// BEFORE model — cheaper than peeking a body, and it lets
		// hasModelRestrictionForProviderPath/allowsPassthroughModelForPath
		// below scope themselves to exactly the grants that already
		// matched provider+path, never a grant that only matched provider.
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
		// Single-grant principal: unchanged pre-round-3 order (model, then
		// path), checked INDEPENDENTLY of each other — with only one grant
		// to combine from, this can never produce the cross-grant leak the
		// branch above exists to prevent.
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
	// P9 fix (admin dashboard redesign verify round): last-seen only for
	// an admitted request — recordLastSeen's own doc comment (limits.go).
	g.limiter.recordLastSeen(scopes, g.limiter.now())
	defer g.limiter.releaseReservations(scopes)

	// providerName is only ever passed here by ServeHTTP's dispatch, which
	// already confirmed it is a key of g.adapters before calling in.
	adapter := g.adapters[providerName]

	// Finding 6 fix (review-routes.md): the same unpriced-model-under-a-
	// cost-budget refusal runMeteredCall applies to /v1/chat/completions
	// must cover native passthrough, or a tenant whose cost budget is
	// exhausted on the unified routes can keep spending through
	// "/{provider}/...". A model the path names is the one gated and
	// billed. Otherwise a first 64KiB peek of the body settles it when the object closes
	// there; otherwise the body is read up to min(maxRequestBytes, the
	// passthrough cap) and the request is refused (402 missing or repeated
	// model, 413 object not closed) rather than served unpriced. Still
	// ungated: Gemini passthrough (model in the URL) and, off the token-billed
	// paths, a binary content type or a body under 64KiB that is not a JSON
	// object.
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
			// The first window cannot settle the model (a later key may add or
			// repeat it): look at the rest of the body, up to the smaller of
			// maxRequestBytes and the route cap. The body is restored for
			// forwarding.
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

	// Feature A (v0.22): provider-level only — unlike runUnified/the media
	// routes, the upstream model here lives in the response body
	// (extractPassthroughUsage, below), read only after this attempt
	// already resolved, so there is no model to attribute it to yet. See
	// recordProviderAttempt's own doc comment (limits.go).
	clientCtx := r.Context()
	trackedCtx, endUpstream := g.trackUpstream(clientCtx, w, providerName, "")
	defer endUpstream()
	trackedCtx, sent := trackSent(trackedCtx)
	r = r.WithContext(trackedCtx)
	// feat: instrument upstream latency — gated on metricsEnabled OR
	// admin.stats.latency (admin-redesign WP-A), same reasoning as
	// runUnified's identical wiring (routes_unified.go). No model here
	// either, for the identical reason the attemptRecorder above passes
	// "": the upstream model lives in the response body, read only after
	// this attempt already resolved (comment above) — so accountWith's own
	// opt-in latency block below only ever writes this request's PROVIDER
	// bucket, never a model one, for native passthrough.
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
	g.recordProxyEvent(scopes, providerName, routePassthrough, result, record.requestID()) // F3 hook 3 (v0.3 dashboard task)
	if result.refusal != nil {
		record.setUpstreamError(providerName, result.refusal)
	}

	// Finding 2 fix (review-routes.md): a build/dial failure that never
	// produced any response at all (result.status == 0 — proxyUpstream
	// returned before ever writing headers to the client: a connection
	// failure, or the client canceling before the request was even sent)
	// has nothing to account beyond the request itself, already counted
	// by checkAndCount above — the same "a connection failure before any
	// write always carries zero usage by contract" rule runMeteredCall
	// applies (routes_unified.go). Every OTHER outcome below — a complete
	// or truncated JSON body, a complete or aborted SSE stream — now
	// falls through to at least the request-body-size estimate, so a
	// streamed or malformed response can no longer be billed zero just by
	// never finishing cleanly. A binary/other response (audio, image, a
	// content type this gateway does not parse at all) is unchanged from
	// before this finding: it never carries a token-shaped usage object
	// and this gateway has no basis to estimate one for it.
	// The client left before the reply to a model call: the prompt is still owed.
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
	// An SSE reply that delivered events but no completion usage (no
	// include_usage, or a hang-up before the final usage event) must not
	// record zero output tokens: Anthropic delta text is sized, else one
	// token per data event is the floor.
	sseNoCompletion := is2xx && result.isSSE && respUsage.completion == 0 && result.sseTee.events > 0
	if respUsage.total() == 0 || sseNoCompletion {
		// Verify-core fix (round 4): the estimate below is only a valid
		// stand-in for real usage when the upstream actually accepted
		// the request (2xx) AND either the response is SSE (whose usage
		// event may simply not have arrived yet in the parsed window) or
		// the JSON body was cut short — by the tee cap (result.tee.
		// truncated) or by the copy itself aborting (!complete: a client
		// cancel mid-copy, or a watchdog/transport error after headers
		// were already written). A complete 2xx JSON body that simply
		// has no usage field (file uploads, audio transcriptions,
		// moderations, batches, assistants) must stay a true accounting
		// no-op, exactly as before this fix — estimating from its body
		// size charged a 4 MiB upload roughly 1M phantom prompt tokens.
		// A 4xx/5xx JSON error body must never be estimated either: the
		// upstream billed nothing for a rejected request, so neither
		// should this gateway.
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
	// Only ids the provider is known to serve get a model scope: the id is
	// read from the upstream response body, so any other value would mint
	// counter keys without bound.
	if !g.registry.providerHasModel(providerName, respModel) {
		canonical = ""
	}
	// withModelScope drops the model scope when respModel is empty (the
	// upstream reported no model id), so a passthrough reply the gateway
	// cannot attribute still accounts to user/group/total as before.
	//
	// noModelHistograms: true (P13 fix, admin dashboard redesign verify
	// round; plan §2(c): passthrough gets "provider histograms only") —
	// canonical here is providerName + "/" + an upstream-ECHOED model id,
	// not one of this gateway's own configured/catalogued models, so
	// keying the opt-in latency and umodel counter families off it would
	// grow both families' cardinality by whatever an upstream (or a
	// client spoofing its response shape) chooses to report, for entries
	// that can never appear in usage/models or usermodel totals anyway —
	// both rank off the configured catalog, never an arbitrary passthrough
	// id. The base model-scope req/tokin/tokout/cost counters below are
	// unaffected; only the two per-model-keyed opt-in families are
	// suppressed.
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

// proxyResult is what proxyUpstream reports back to its caller once it has
// streamed a response to the client: enough for a caller that wants
// best-effort JSON/SSE usage accounting (handlePassthrough) to run it,
// without proxyUpstream itself knowing anything about usage or pricing.
// tee is nil unless accountJSON was true and the response's Content-Type
// was application/json (finding 2 fix, review-routes.md). sseTee is its
// SSE counterpart (verify-core fix, round 4): non-nil exactly when isSSE
// is true, nil whenever tee is non-nil and vice versa — a response is
// teed through at most one of the two buffer types, never both.
type proxyResult struct {
	tee    *cappedAccountingBuffer
	sseTee *sseAccountingBuffer
	// refusal is a provider's 401 or 403 that was not relayed, for the request log.
	refusal *providerHTTPError
	// status is the upstream response's own status code, once headers
	// were actually written to w — 0 when proxyUpstream returned before
	// ever writing them (a build/connection failure, or a client cancel
	// before the request was even sent). Additive field for
	// feat/target-health's passive recording (recordTargetProxyHealth,
	// target_health.go): ok=false alone conflates "the upstream never
	// answered at all" with "it answered with a 5xx", which that
	// feature's failure rule needs to distinguish. Field order (pointer,
	// then the int fields, then the bools last) is fieldalignment-
	// sensitive, the same convention this package's other structs
	// already follow.
	status int
	// requestBytes is the total number of bytes actually read from the
	// client's own request body while forwarding it upstream (finding 2
	// fix, review-routes.md) — cappedBodyReader's own running count,
	// captured once the upstream call completes. It is the best
	// available proxy for the client's own request size: proxyUpstream
	// never buffers the request body into memory the way the unified
	// routes' own decode step does, so there is no other length signal
	// to derive a zero-usage response's own prompt-token estimate from.
	// 0 whenever the request never had a body, or the upstream call
	// failed before any of it was sent.
	requestBytes int64
	isJSON       bool
	// isSSE mirrors isJSON for a text/event-stream response (finding 2
	// fix): a streamed response is teed into result.tee the identical
	// way a non-streaming JSON one already was, so handlePassthrough can
	// parse usage out of the captured raw SSE bytes once the copy ends,
	// instead of never accounting a streamed passthrough response at
	// all.
	isSSE bool
	// refused means the gateway rejected the upstream's reply, so the upstream is at fault.
	refused bool
	// clientCanceled is true exactly when either of proxyUpstream's own
	// errors.Is(err, context.Canceled) branches fired — the CLIENT, not
	// the upstream, ended the request, whether before the upstream call
	// was even sent or mid-copy of an already-started response.
	// feat/target-health's passive recording must record NOTHING for
	// this case (handleTargetProxy's own doc comment, mcp_a2a.go): a
	// client hanging up says nothing about the target's own health.
	clientCanceled bool
	// clientFault is true when the client's own request or connection ended
	// the attempt, so it says nothing about the upstream's health.
	clientFault bool
}

// errPassthroughBodyTooLarge is cappedBodyReader's (below) terminal
// error, surfacing through client.Do once a passthrough request body
// delivers more than maxPassthroughBytes total (finding 8 fix, review-
// routes.md): io.LimitReader, the previous mechanism, truncates silently
// at its cap and reports a clean EOF regardless of whether the
// underlying reader actually had more to give — so an oversized body
// with unknown Content-Length (chunked transfer) previously completed as
// a valid, silently-truncated upstream request instead of failing
// loudly. A multipart audio upload over the cap, for instance, still
// parsed a valid, truncated prefix and got transcribed with no error at
// all.
var errPassthroughBodyTooLarge = errors.New("llmgateway: passthrough request body exceeds the configured limit")

// cappedBodyReader wraps r, tracking every byte actually read (via
// bytesRead) and erroring with errPassthroughBodyTooLarge once more than
// limit bytes have been delivered (finding 8 fix). It deliberately
// requests one byte beyond limit from the underlying reader before
// erroring — limit+1, not limit — so a body of EXACTLY limit bytes still
// completes normally: the underlying reader's own clean EOF is what ends
// it, never this cap, while a body with anything left beyond limit is
// caught here as an error instead of a silent truncation.
//
// read is accessed via atomic.AddInt64/LoadInt64, not a bare field
// (matching this package's own established convention — see
// watchdogBody's identical reasoning, timeout.go): proxyUpstream reads
// bytesRead() from a different goroutine's perspective than Read() runs
// in, in the sense that Go's http.Transport can still be finishing a
// request-body write in its own internal goroutine at the exact moment
// client.Do returns and proxyUpstream inspects the total (verified
// empirically: Go's Transport does not guarantee the body write
// goroutine has fully synchronized before RoundTrip returns for every
// response-arrives-early shape), so every access goes through atomic
// operations to guarantee the caller sees the true final count.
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

// bytesRead reports the total number of bytes read so far, capped
// implicitly at limit+1 by Read's own contract above — proxyUpstream's
// own best-effort request-size signal (finding 2 fix) for
// handlePassthrough's zero-usage estimate fallback.
func (c *cappedBodyReader) bytesRead() int64 {
	return atomic.LoadInt64(&c.read)
}

// proxyUpstream is the shared reverse-proxy core behind both native
// provider passthrough (handlePassthrough, above) and the MCP/A2A target
// proxy (handleTargetProxy, mcp_a2a.go): it builds an upstream request
// from r's method/body/headers, sends it over client, and streams the
// response back to w incrementally through a flushWriter — so an SSE or
// other chunked upstream body reaches the client as each chunk arrives,
// never buffered until the copy finishes.
//
// Every hop-by-hop header (hopByHopHeaders) and the client's own gateway
// credential (gatewayCredentialHeaders) are stripped from the outgoing
// request, and Accept-Encoding (clientNegotiationHeaders) besides, so
// Transport can negotiate and transparently decompress compression
// itself — plus, additively (security+performance audit, 2026-08-22),
// every client-supplied identity/forwarding header (dangerousClientHeaders,
// dangerousClientHeaderPrefixes: Forwarded, X-Forwarded-*, X-Auth-*,
// X-Remote-User, X-Remote-Groups, Cookie) on BOTH callers, and every
// header in extraStrip on top of that — handlePassthrough passes
// providerCredentialRetargetHeaders (OpenAI-Organization, OpenAI-Project,
// anthropic-beta: a tenant must not retarget the operator's own upstream
// billing/attribution), handleTargetProxy passes nil, since an MCP/A2A
// target never carries a provider credential to retarget in the first
// place. injectAuth, when non-nil, is called on the built request before
// it is sent — handlePassthrough passes its adapter's injectAuth to swap
// the client's key for the provider's own; handleTargetProxy passes nil,
// since an MCP server or A2A agent is an in-cluster target that receives
// no injected credential at all.
//
// The RESPONSE side is hardened too (security review finding 5, round 3,
// 2026-08-22; account-identity headers added, review-routes finding 17,
// 2026-09 review): every hop-by-hop header AND dangerousResponseHeaders
// (Set-Cookie, Strict-Transport-Security, Content-Security-Policy,
// Openai-Organization, Openai-Project, Anthropic-Organization-Id) plus
// dangerousResponseHeaderPrefixes (Access-Control-*) are stripped before
// the upstream's response headers reach the client, for BOTH callers —
// an upstream provider or an in-cluster MCP/A2A target must never get to
// plant a cookie, dictate a security/CORS policy on this gateway's own
// origin, or leak the operator's own upstream account identity to the
// tenant, merely by setting it on a response this function was only ever
// asked to relay. See dangerousResponseHeaders' own doc comment for why
// this is a narrow deny-list, not an allowlist.
//
// A build failure or a dead upstream writes a 502 envelope to w and
// returns ok=false; a canceled client context (errors.Is context.Canceled)
// is logged, not surfaced, and also returns ok=false, writing nothing —
// the client is already gone. A response-copy failure after headers were
// already written also returns ok=false, since nothing further can be
// written to w at that point either way. logPrefix labels every
// logf/errorf line this call emits, so passthrough and target-proxy
// failures stay distinguishable in the log.
//
// accountJSON gates whether a non-streaming application/json response
// gets teed off into result.tee for the caller's own best-effort usage
// parse afterward: handlePassthrough passes true; handleTargetProxy
// passes false, since target-proxy accounting never goes past the
// request-count checkAndCount already ran before calling in, and teeing a
// response nobody will ever read back would only cost memory for nothing.
//
// timeout (feature: request timeout) arms an idle-progress watchdog
// (watchdogBody, timeout.go) around resp.Body: handlePassthrough passes
// its adapter's own requestTimeout(), handleTargetProxy passes
// g.targetTimeout (mcp_a2a.go) — both share the SAME defect this feature
// fixes (client, above, built via newAdapterHTTPClient, previously had no
// timeout at all), so both are covered the same way. The Transport-level
// half (ResponseHeaderTimeout) is already set on client itself and needs
// no separate wiring here.
//
// BODY SIZE (finding 8 fix, review-routes.md): a request whose declared
// Content-Length already exceeds maxPassthroughBytes is rejected up
// front with 413, before any request is even built — the cheapest
// possible rejection. An unknown length (chunked transfer) is caught
// mid-copy instead (net/http never reads past a declared Content-Length,
// so an understated length cannot reach here), by cappedBodyReader (below): unlike the previous plain
// io.LimitReader, which silently truncates at the cap and reports a
// clean EOF regardless of whether more data actually existed, it errors
// once more than the cap has been delivered, aborting the upstream
// request instead of completing it against a silently truncated prefix
// (a multipart audio upload over the cap previously still parsed a
// valid, truncated body and got transcribed with no error at all).
func (g *Gateway) proxyUpstream(w http.ResponseWriter, r *http.Request, upstreamURL string, client *http.Client, injectAuth func(*http.Request), extraStrip map[string]bool, accountJSON bool, logPrefix string, timeout time.Duration, idleEventStreams bool) (result proxyResult, ok bool) {
	if r.ContentLength > maxPassthroughBytes {
		writeOAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body exceeds the maximum allowed size")
		return proxyResult{clientFault: true}, false
	}
	configuredURL := configuredURLOf(r)
	body := &cappedBodyReader{r: r.Body, limit: maxPassthroughBytes}
	// gosec G704 (SSRF via taint analysis) flags upstreamURL as
	// request-derived: it is, by design — this is a reverse proxy, and its
	// whole job is to forward a client-supplied path/query onto the
	// upstream. The host component is never request-derived: every caller
	// builds upstreamURL as an operator-configured base (a provider's
	// adapter.base(), or an MCP-server/agent TargetConfig.URL validated at
	// construction — see validateTargetURLs) plus "/"+rest — string
	// concatenation, not a second url.Parse of rest alone — so no
	// client-supplied value can change the scheme or host url.Parse
	// resolves for the final string. rest is additionally
	// traversal-checked by every caller before this point is reached
	// (hasTraversalSegment rejects any ".." segment in its decoded form)
	// and is forwarded here in its original escaped form — see
	// passthroughRoute's and targetRoute's EscapedPath()-based splits — so
	// a client cannot smuggle an encoded "/" (%2f) past this gateway's own
	// routing only to have a permissive upstream reinterpret it as a real
	// separator.
	// reqCtx/cancel bound the response body to timeout via watchdogBody
	// (timeout.go), the same idle-progress mechanism upstreamBytes
	// (providers.go) applies to every provider-adapter call — cancel is
	// released either by watchdogBody (once resp.Body exists) or directly
	// below, on a build/send failure that never produced a body to wrap.
	reqCtx, cancel := context.WithCancel(r.Context())
	upstreamReq, err := http.NewRequestWithContext(reqCtx, r.Method, upstreamURL, body) //nolint:gosec // operator-fixed host, rest is traversal-checked and forwarded escaped; see comment above
	if err != nil {
		cancel()
		g.errorf("%s: build upstream request: %v", logPrefix, sanitizeProviderErr(err.Error(), configuredURL))
		writeOAIError(w, http.StatusBadGateway, "server_error", "upstream connection error")
		return proxyResult{}, false
	}
	// r.ContentLength is already <= maxPassthroughBytes here (the known-
	// oversize case returned 413 above) or -1/unknown, so it is forwarded
	// verbatim — no further adjustment needed now that cappedBodyReader,
	// not a truncating io.LimitReader, is what actually bounds the body.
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

	// start: captured just before the request is actually sent, matching
	// upstreamBytes' own identical capture (providers.go) — see
	// watchdogBody.armLatency's doc comment (timeout.go) for why this,
	// not whatever moment newWatchdogBody itself runs at, is what "just
	// before the upstream request is sent" (task brief) means here.
	start := time.Now()
	resp, err := client.Do(upstreamReq) //nolint:gosec // same upstreamReq built above; operator-fixed host, traversal-checked, see its construction comment
	// Feature A (v0.22): proxyUpstream makes exactly one attempt (no
	// retry.go policy wraps this path), so this fires once per call,
	// whichever way it resolves. Only handlePassthrough's own context ever
	// carries a recorder (attemptRecorderFromContext, providers.go) —
	// handleTargetProxy (mcp_a2a.go), this function's other caller, never
	// wraps r's context this way, so an MCP/A2A target proxy attempt is
	// correctly never accounted as provider traffic. rec is kept in scope
	// (not just checked inline) so the watchdogBody below can reuse it
	// too — a mid-body stall must reach the SAME provider-health
	// accounting a build/send failure already does (coordinator
	// adversarial review, 2026-08-23, finding F4).
	rec := attemptRecorderFromContext(r.Context())
	// latRec: nil for the MCP/A2A target proxy (handleTargetProxy,
	// mcp_a2a.go, never wraps r's context this way — the SAME exclusion
	// rec's own doc comment above already documents for attemptRecorder),
	// non-nil for native passthrough whenever metrics collection is
	// enabled (handlePassthrough's own withLatencyRecorder wiring, above
	// in this file).
	latRec := latencyRecorderFromContext(r.Context())
	bodyTooLarge := errors.Is(err, errPassthroughBodyTooLarge)
	cutOff := err != nil && body.readFailed()
	if rec != nil && !bodyTooLarge && !cutOff {
		rec(resp, err)
	}
	// requestBytes is captured now, regardless of how this call resolves:
	// client.Do fully drains a request body with a Content-Length (or
	// hits the reader's own terminal error/EOF for a chunked one) before
	// it can return at all, so cappedBodyReader's running count is
	// already final by this point (finding 2 fix, review-routes.md —
	// this is proxyUpstream's own best-effort request-size signal for
	// handlePassthrough's zero-usage estimate fallback).
	requestBytes := body.bytesRead()
	if err != nil {
		cancel()
		if errors.Is(err, context.Canceled) {
			g.logf("%s: %s: %v", logPrefix, recordOf(r.Context()).cancelCause(), scrub(err))
			return proxyResult{clientCanceled: true, requestBytes: requestBytes}, false
		}
		if bodyTooLarge {
			// Finding 8 fix (review-routes.md): the client's body exceeded
			// maxPassthroughBytes with an unknown (chunked)
			// Content-Length — cappedBodyReader's own error aborted the
			// upstream request before it could complete against a
			// silently truncated prefix. 413, not the generic 502 the
			// branch below would otherwise answer with.
			g.logf("%s: request body exceeded %d bytes; rejecting", logPrefix, maxPassthroughBytes)
			writeOAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body exceeds the maximum allowed size")
			return proxyResult{clientFault: true}, false
		}
		if cutOff {
			g.logf("%s: cannot read the client's request body", logPrefix)
			writeOAIError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
			return proxyResult{clientFault: true}, false
		}
		// P4 (review round 4): upstreamURL carries the merged target
		// query string — this gateway's own credential channel for an
		// MCP/A2A target (mcp_a2a.go), and for a provider it is
		// adapter.base() plus the client's own path/query — and err
		// here is commonly a *url.Error wrapping it verbatim. Scrubbed
		// the same way every other target/upstream-URL-bearing log line
		// in this codebase is (sanitizeBaseURL/sanitizeProviderErr,
		// admin.go).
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
	// logPrefix, not a hardcoded "provider %q": handleTargetProxy's own
	// calls here (mcp_a2a.go) pass "mcp target (name ...)"/"a2a target
	// (name ...)" — an MCP/A2A target is not a provider, and the watchdog
	// error text must not claim it is (finding F9).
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
	// none of its headers or body reaches the client. A target proxy (no
	// injectAuth) relays it.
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

	// A non-streaming JSON response, or an SSE stream (isSSE — finding 2
	// fix, review-routes.md: previously only isJSON was teed at all, so a
	// streamed passthrough response was never accounted for anything past
	// the request itself), gets teed off for best-effort accounting, and
	// only when the caller wants that at all (accountJSON); every other
	// response streams straight through fw with no extra buffering — a
	// large or slow upstream body must never sit waiting for full receipt
	// before the client sees its first byte. Bytes reaching the CLIENT
	// are unaffected either way: the tee only ever observes a copy of
	// what fw already wrote. JSON keeps the flat, 4MiB-capped
	// cappedAccountingBuffer; SSE uses the bounded head+tail
	// sseAccountingBuffer instead (verify-core fix, round 4 —
	// sseAccountingHeadBytes' own doc comment), since a streamed usage
	// event arrives at the very END and a single front-loaded cap loses
	// it on any stream longer than that cap.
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
		// errors.Is(err, context.Canceled) here means the CLIENT went away
		// mid-copy — reader wraps resp.Body, which is now a watchdogBody
		// (above): its own Read never lets a timeout error wrap
		// context.Canceled (watchdogBody's own doc comment, timeout.go),
		// so this check still correctly separates a genuine client
		// disconnect from this gateway's own idle-progress watchdog firing
		// — the latter falls through to the errorf below, unchanged.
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
