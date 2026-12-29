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
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// federatedMCPPath is the aggregated MCP endpoint over every configured server,
// separate from the per-server "/mcp/{name}/..." proxy (handleTargetProxy),
// which rejects a bare "/mcp".
const federatedMCPPath = "/mcp"

// JSON-RPC 2.0 envelope fields and standard error codes. MCP uses JSON-RPC 2.0
// as its wire format.
const (
	jsonrpcVersion        = "2.0"
	jsonrpcParseError     = -32700
	jsonrpcInvalidParams  = -32602
	jsonrpcMethodNotFound = -32601
	jsonrpcInternalError  = -32603
)

// mcpSessionHeader is the MCP Streamable HTTP session-id header: a server sets
// it on "initialize" and the client echoes it on later calls.
const mcpSessionHeader = "Mcp-Session-Id"

// Time budgets per backend server for one federated call. The budget covers the
// whole operation: a bare attempt and, when a session is required, initialize,
// retry and session close. tools/list runs one per server concurrently, so it
// gets the shorter budget.
const (
	toolsListBackendTimeout = 20 * time.Second
	toolsCallBackendTimeout = 120 * time.Second
	// mcpSessionCloseTimeout bounds the best-effort DELETE that ends a
	// handshake session, on its own context.Background() deadline, so cleanup
	// cannot be starved by an exhausted call budget.
	mcpSessionCloseTimeout = 5 * time.Second
)

// mcpBackendResponseMaxBytes caps one backend reply in the tools/list fan-out,
// which holds several replies in memory at once. tools/call has its own, larger
// cap.
const mcpBackendResponseMaxBytes = 4 << 20

// mcpBackendCallResponseMaxBytes caps a tools/call reply. One backend is
// involved and a tool result can be large (a document, an image), so the
// fan-out's smaller cap does not apply.
const mcpBackendCallResponseMaxBytes = maxRequestBytes

// errMCPResponseTooLarge marks a reply over its cap. errors.Is works under
// Yaegi here, because errors.New and fmt.Errorf values are compiled.
var errMCPResponseTooLarge = errors.New("mcp backend response too large")

// jsonrpcRequest is one JSON-RPC request or notification (ID nil). Batch arrays
// are not supported. The jsonrpc version is not validated, on purpose.
type jsonrpcRequest struct {
	Params  json.RawMessage `json:"params,omitempty"`
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	ID      json.RawMessage `json:"id,omitempty"`
}

// jsonrpcError is a JSON-RPC 2.0 error object.
type jsonrpcError struct {
	Message string `json:"message"`
	Code    int    `json:"code"`
}

// jsonrpcResponse decodes a backend reply and encodes this gateway's reply.
// Result stays raw so it relays verbatim. ID has no omitempty: JSON-RPC
// requires "id", null when unknown.
type jsonrpcResponse struct {
	Error   *jsonrpcError   `json:"error,omitempty"`
	JSONRPC string          `json:"jsonrpc"`
	Result  json.RawMessage `json:"result,omitempty"`
	ID      json.RawMessage `json:"id"`
}

// mcpResponseFormat is the response framing negotiated once per request and
// passed explicitly to writeJSONRPCEnvelope.
type mcpResponseFormat int

const (
	// mcpResponseJSON is the default: a bare JSON document.
	mcpResponseJSON mcpResponseFormat = iota
	// mcpResponseSSE sends the same envelope as one "data:" event.
	mcpResponseSSE
)

// mcpNegotiateFormat picks SSE only when Accept names text/event-stream. "*/*"
// keeps JSON, so generic clients do not change framing unasked.
func mcpNegotiateFormat(r *http.Request) mcpResponseFormat {
	if mcpAcceptsSSE(r) {
		return mcpResponseSSE
	}
	return mcpResponseJSON
}

// mcpAcceptsSSE checks every media range on every Accept line for an exact,
// case-insensitive "text/event-stream", ignoring parameters. No substring
// match.
func mcpAcceptsSSE(r *http.Request) bool {
	for _, header := range r.Header.Values("Accept") {
		for _, part := range strings.Split(header, ",") {
			mediaType, _, _ := strings.Cut(part, ";")
			if strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream") {
				return true
			}
		}
	}
	return false
}

// writeJSONRPCEnvelope writes resp in format. A JSON-RPC error is HTTP 200;
// transport errors (auth, rate limit, method) are answered before this with the
// gateway envelope. The SSE branch is one event, with no [DONE].
func writeJSONRPCEnvelope(w http.ResponseWriter, format mcpResponseFormat, resp jsonrpcResponse) {
	resp.JSONRPC = jsonrpcVersion
	if format == mcpResponseSSE {
		sw := newSSEWriter(w) // commits SSE headers unconditionally, before the encode below — same header-then-body order as the JSON branch
		b, err := json.Marshal(resp)
		if err != nil {
			return // headers already committed; nothing useful to do on encode failure
		}
		_ = sw.writeData(b) // headers already committed; nothing useful to do on write failure
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp) // headers already committed; nothing useful to do on encode failure
}

// writeJSONRPCResult writes result as a successful response under id, or a
// JSON-RPC internal error when it cannot be marshaled.
func writeJSONRPCResult(w http.ResponseWriter, format mcpResponseFormat, id json.RawMessage, result any) {
	resultBytes, err := json.Marshal(result)
	if err != nil {
		writeJSONRPCErrorResponse(w, format, id, jsonrpcInternalError, "failed to encode result")
		return
	}
	writeJSONRPCEnvelope(w, format, jsonrpcResponse{ID: id, Result: resultBytes})
}

// writeJSONRPCErrorResponse writes a JSON-RPC error under id in the negotiated
// format.
func writeJSONRPCErrorResponse(w http.ResponseWriter, format mcpResponseFormat, id json.RawMessage, code int, message string) {
	writeJSONRPCEnvelope(w, format, jsonrpcResponse{ID: id, Error: &jsonrpcError{Code: code, Message: message}})
}

// isLegacySSETransportURL reports a URL ending in "/sse" (trailing slash
// ignored), MCP's older HTTP+SSE transport, where the client must drive a
// persistent session. Federation cannot speak it, so such servers are excluded
// from tools/list and tools/call; they stay reachable through /mcp/{name}. An
// unparsable URL is not excluded.
func isLegacySSETransportURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return strings.HasSuffix(strings.TrimSuffix(u.Path, "/"), "/sse")
}

// allowedMCPServerNames returns the sorted MCP servers that grp may use (the
// check handleTargetProxy applies) and that federation can speak to.
func allowedMCPServerNames(cfg *Config, grp *group) []string {
	names := make([]string, 0, len(cfg.MCPServers))
	for name, tc := range cfg.MCPServers {
		if grp.allowsMCP(name) && !isLegacySSETransportURL(tc.URL) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// handleMCPFederated implements POST /mcp. ServeHTTP answers other methods with
// 405. The gateway terminates the JSON-RPC exchange: it answers initialize and
// ping itself, and calls backends with its own ids for tools/list and
// tools/call. No session state persists across client requests.
//
// checkAndCount charges one request per incoming request, whatever the method.
// The fan-out is deliberately not weighted by server count: a low
// requestsPerMinute would then refuse tools/list with no configuration change.
// Per-server attempts are counted at the "mcp" target scope, and
// mcpFederatedFanoutConcurrency bounds the cost.
func (g *Gateway) handleMCPFederated(w http.ResponseWriter, r *http.Request, u *user, grp *group) {
	if r.Header.Get("Upgrade") != "" {
		writeOAIError(w, http.StatusNotImplemented, "invalid_request_error", "websocket/upgrade passthrough not supported")
		return
	}

	// The format comes from the request alone, before the body is read, so that
	// parse errors honor it too. Transport errors stay in the gateway envelope.
	format := mcpNegotiateFormat(r)

	req, ok := g.readFederatedRequest(w, r, u.name, format)
	if !ok {
		return
	}

	scopes := withTotalScope(buildLimitScopes(u, grp))
	violation, gone := g.admitCounted(r.Context(), w, scopes, 0, false)
	if gone {
		return
	}
	if violation != nil {
		g.recordLimitEvent(scopes, routeMCPFederated, violation)
		writeLimitViolation(w, violation)
		return
	}
	// Last-seen is recorded for admitted requests only.
	g.limiter.recordLastSeen(scopes, g.limiter.now())

	switch {
	case req.Method == "initialize":
		g.mcpFederatedInitialize(w, format, req)
	case req.Method == "ping":
		writeJSONRPCResult(w, format, req.ID, map[string]any{})
	case req.Method == "tools/list":
		g.mcpFederatedToolsList(w, format, r, req, grp, u.name)
	case req.Method == "tools/call":
		g.mcpFederatedToolsCall(w, format, r, req, grp, u.name)
	case strings.HasPrefix(req.Method, "notifications/"):
		// A notification gets 202 and no body, in either format.
		w.WriteHeader(http.StatusAccepted)
	default:
		writeJSONRPCErrorResponse(w, format, req.ID, jsonrpcMethodNotFound, "method not found: "+req.Method)
	}
}

// readFederatedRequest reads and decodes the body under a body-admission
// slot. ok false means that a refusal is already written.
func (g *Gateway) readFederatedRequest(w http.ResponseWriter, r *http.Request, userName string, format mcpResponseFormat) (jsonrpcRequest, bool) {
	var req jsonrpcRequest
	release, admitted := g.acquireBodyAdmission(r.Context(), &statusTrackingWriter{ResponseWriter: w}, writeOAIError)
	defer release()
	if !admitted {
		recordOf(r.Context()).deny(serverFullReason)
		return req, false
	}
	guarded := g.guardBody(r, userName)
	defer guarded.finish()
	body, ok := readMCPBody(w, r)
	if !ok {
		return req, false
	}
	if err := json.Unmarshal(body, &req); err != nil {
		// A parse error has no usable id, so JSON-RPC requires "id": null.
		writeJSONRPCErrorResponse(w, format, json.RawMessage("null"), jsonrpcParseError, "parse error")
		return req, false
	}
	return req, true
}

// mcpInitializeParams is the one field of MCP's "initialize" request
// params this gateway reads.
type mcpInitializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
}

// defaultMCPProtocolVersion is answered when the client's protocolVersion is
// missing or unknown.
const defaultMCPProtocolVersion = "2025-11-25"

// knownMCPProtocolVersions lists the revisions echoed back. An arbitrary value
// would claim compatibility that was never checked; a newer revision falls back
// to the default.
var knownMCPProtocolVersions = map[string]bool{
	"2024-11-05": true,
	"2025-03-26": true,
	"2025-06-18": true,
	"2025-11-25": true,
}

// mcpFederatedInitialize answers "initialize" without contacting a backend. It
// echoes a known protocolVersion, else the default. capabilities.tools is
// empty: listChanged is never sent.
func (g *Gateway) mcpFederatedInitialize(w http.ResponseWriter, format mcpResponseFormat, req jsonrpcRequest) {
	var params mcpInitializeParams
	_ = json.Unmarshal(req.Params, &params) // best-effort; empty/malformed params falls back to defaultMCPProtocolVersion below

	protocolVersion := defaultMCPProtocolVersion
	if knownMCPProtocolVersions[params.ProtocolVersion] {
		protocolVersion = params.ProtocolVersion
	}

	writeJSONRPCResult(w, format, req.ID, map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities": map[string]any{
			"tools": map[string]any{},
		},
		"serverInfo": map[string]any{
			"name":    "traefik-llmgateway",
			"version": pluginVersion,
		},
	})
}

// mcpTool is a fixed-shape tool used by tests to build backend replies.
// Production keeps tools raw (mcpToolsListResult).
type mcpTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// mcpToolsListResult is a tools/list result, from a backend and from this
// gateway. Tools are raw maps so that every field (title, annotations,
// outputSchema, _meta) passes through; only "name" is rewritten. NextCursor is
// followed up to mcpToolsListMaxPagesPerServer.
type mcpToolsListResult struct {
	NextCursor string                       `json:"nextCursor,omitempty"`
	Tools      []map[string]json.RawMessage `json:"tools"`
}

// mcpToolsListPage is one backend page. Its tools stay raw until the count cap
// cuts them: a tiny tool costs far more as a map than as bytes.
type mcpToolsListPage struct {
	NextCursor string            `json:"nextCursor,omitempty"`
	Tools      []json.RawMessage `json:"tools"`
}

// mcpToolsListParams is one tools/list request. Cursor echoes that same
// server's nextCursor: cursors are per server and opaque.
type mcpToolsListParams struct {
	Cursor string `json:"cursor,omitempty"`
}

// mcpToolsListMaxPagesPerServer stops a server that always returns nextCursor
// from holding its slot for the whole budget. Reaching it gives a partial list
// and a log line.
const mcpToolsListMaxPagesPerServer = 20

// mcpToolsListMaxTools and mcpToolsListMaxBytes bound what one server's pages
// hold together, and also what one tools/list call merges. One page always fits
// the byte cap.
const (
	mcpToolsListMaxTools = 2000
	mcpToolsListMaxBytes = 2 * mcpBackendResponseMaxBytes
)

// mergeMCPTools takes one tool from each server in turn until a call cap is
// reached, so that one large server cannot push out the others.
func mergeMCPTools(perServer [][]mcpMergedTool) ([]mcpMergedTool, bool) {
	var merged []mcpMergedTool
	truncated := false
	size := 0
	for k, more := 0, true; more; k++ {
		more = false
		for _, tools := range perServer {
			if k >= len(tools) {
				continue
			}
			more = true
			if len(merged) == mcpToolsListMaxTools {
				return merged, true
			}
			if size+tools[k].size > mcpToolsListMaxBytes {
				truncated = true
				continue
			}
			size += tools[k].size
			merged = append(merged, tools[k])
		}
	}
	return merged, truncated
}

// prefixMCPTool returns a shallow copy of tool with "name" set to
// "<serverName>_<name>" and every other field unchanged, plus the new name. ok
// is false when name is missing, not a string, null or empty; the caller skips
// that entry only.
func prefixMCPTool(serverName string, tool map[string]json.RawMessage) (map[string]json.RawMessage, string, bool) {
	rawName, present := tool["name"]
	if !present {
		return nil, "", false
	}
	var toolName string
	if err := json.Unmarshal(rawName, &toolName); err != nil {
		return nil, "", false
	}
	// "name": null unmarshals to "" without error, so it is rejected like a
	// missing name.
	if toolName == "" {
		return nil, "", false
	}
	fullName := serverName + "_" + toolName
	prefixedRaw, err := json.Marshal(fullName)
	if err != nil {
		return nil, "", false
	}
	out := make(map[string]json.RawMessage, len(tool))
	for k, v := range tool {
		out[k] = v
	}
	out["name"] = json.RawMessage(prefixedRaw)
	return out, fullName, true
}

// mcpMergedTool is a prefixed tool with its name and source server, used for
// sorting and for a deterministic collision tiebreak.
type mcpMergedTool struct {
	raw    map[string]json.RawMessage
	name   string
	server string
	size   int
}

// doBackendJSONRPC sends one JSON-RPC POST to targetURL with sessionID as
// Mcp-Session-Id when set, reading at most maxBytes; a reply over the cap wraps
// errMCPResponseTooLarge.
//
// resp is nil when err is non-nil. status is set whenever a response arrived,
// also with an error, because the handshake decision needs it. respSessionID is
// the reply's Mcp-Session-Id. A non-2xx status is always an error.
func (g *Gateway) doBackendJSONRPC(ctx context.Context, targetURL, method string, params any, sessionID string, maxBytes int64) (resp *jsonrpcResponse, status int, respSessionID string, err error) {
	paramsRaw, err := json.Marshal(params)
	if err != nil {
		return nil, 0, "", err
	}
	reqBody, err := json.Marshal(jsonrpcRequest{JSONRPC: jsonrpcVersion, ID: json.RawMessage(`"federated"`), Method: method, Params: paramsRaw})
	if err != nil {
		return nil, 0, "", err
	}

	// gosec G704: targetURL is the operator-configured MCP server base; no
	// client path or query reaches it.
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(reqBody)) //nolint:gosec // operator-configured target URL, no client-supplied path/query
	if err != nil {
		return nil, 0, "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	if sessionID != "" {
		httpReq.Header.Set(mcpSessionHeader, sessionID)
	}

	httpResp, err := g.mcpDo(httpReq)
	if err != nil {
		return nil, 0, "", err
	}
	defer httpResp.Body.Close() //nolint:errcheck // read-side close; nothing actionable on failure

	status = httpResp.StatusCode
	respSessionID = httpResp.Header.Get(mcpSessionHeader)

	// Read one byte past maxBytes to detect the cap.
	respBody, err := io.ReadAll(io.LimitReader(httpResp.Body, maxBytes+1))
	if err != nil {
		return nil, status, respSessionID, err
	}
	// Status before size: a large error page must report its status, not "too
	// large".
	if status < 200 || status >= 300 {
		return nil, status, respSessionID, fmt.Errorf("upstream returned HTTP %d", status)
	}
	if int64(len(respBody)) > maxBytes {
		return nil, status, respSessionID, fmt.Errorf("%w: exceeds %d bytes", errMCPResponseTooLarge, maxBytes)
	}

	parsed, err := parseBackendJSONRPC(httpResp.Header.Get("Content-Type"), respBody)
	if err != nil {
		return nil, status, respSessionID, errors.New(redactSecrets(err.Error(), mcpSecrets(mcpHeadersOf(ctx))))
	}
	redactResponse(parsed, mcpHeadersOf(ctx))
	return parsed, status, respSessionID, nil
}

// mcpBackendHandshake sends a session-less "initialize". sessionID is "" for a
// stateless server. A failed handshake is not retried.
func (g *Gateway) mcpBackendHandshake(ctx context.Context, targetURL string, maxBytes int64) (sessionID string, err error) {
	initParams := map[string]any{
		"protocolVersion": defaultMCPProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "traefik-llmgateway", "version": pluginVersion},
	}
	resp, _, respSessionID, err := g.doBackendJSONRPC(ctx, targetURL, "initialize", initParams, "", maxBytes)
	if err != nil {
		return "", err
	}
	if resp.Error != nil {
		return "", fmt.Errorf("initialize: %s (code %d)", resp.Error.Message, resp.Error.Code)
	}
	return respSessionID, nil
}

// mcpBackendCloseSession sends a best-effort DELETE for sessionID. Failures are
// only logged; some servers answer 404 or 405.
func (g *Gateway) mcpBackendCloseSession(ctx context.Context, targetURL, sessionID string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, targetURL, nil) //nolint:gosec // same operator-configured target URL as doBackendJSONRPC
	if err != nil {
		return
	}
	req.Header.Set(mcpSessionHeader, sessionID)

	resp, err := g.mcpDo(req)
	if err != nil {
		// err can quote targetURL, which can carry a configured credential, so
		// scrub both.
		g.logf("federated mcp: best-effort session close failed for %q: %v", sanitizeBaseURL(targetURL), sanitizeProviderErr(err.Error(), targetURL))
		return
	}
	_ = resp.Body.Close() //nolint:errcheck // read-side close; nothing actionable on failure
}

// mcpBackendSendInitializedNotification sends notifications/initialized, which
// MCP requires before other requests on a session. Best effort, and bound to
// the call's ctx.
func (g *Gateway) mcpBackendSendInitializedNotification(ctx context.Context, targetURL, sessionID string) {
	body, err := json.Marshal(jsonrpcRequest{JSONRPC: jsonrpcVersion, Method: "notifications/initialized"})
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body)) //nolint:gosec // same operator-configured target URL as doBackendJSONRPC
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sessionID != "" {
		req.Header.Set(mcpSessionHeader, sessionID)
	}

	resp, err := g.mcpDo(req)
	if err != nil {
		// Scrubbed as in mcpBackendCloseSession.
		g.logf("federated mcp: best-effort notifications/initialized failed for %q: %v", sanitizeBaseURL(targetURL), sanitizeProviderErr(err.Error(), targetURL))
		return
	}
	_ = resp.Body.Close() //nolint:errcheck // read-side close; nothing actionable on failure
}

// mcpSessionRequiredSignal reports whether the bare attempt failed only for
// lack of a session. Only then may the handshake retry run.
//
// Only HTTP 400 and 404 qualify, or a JSON-RPC error. For tools/list any
// JSON-RPC error counts: it has no side effect, and real servers reject it
// without naming sessions. For tools/call the error must mention "session",
// because retrying a real tool failure would run a non-idempotent tool twice.
// 429 and 401/403 never retry.
func mcpSessionRequiredSignal(method string, status int, resp *jsonrpcResponse, err error) bool {
	if status == http.StatusBadRequest || status == http.StatusNotFound {
		return true
	}
	if err != nil || resp == nil || resp.Error == nil {
		return false
	}
	if method == "tools/list" {
		return true
	}
	return strings.Contains(strings.ToLower(resp.Error.Message), "session")
}

// mcpBackendCall calls method on targetURL without a session, and only on a
// session-required signal does one initialize, notify, retry and close. Network
// errors, timeouts and 5xx are not retried. ctx bounds the whole operation
// except the close (mcpSessionCloseTimeout). maxBytes applies to every request.
func (g *Gateway) mcpBackendCall(ctx context.Context, targetURL, method string, params any, maxBytes int64) (*jsonrpcResponse, error) {
	resp, status, _, err := g.doBackendJSONRPC(ctx, targetURL, method, params, "", maxBytes)
	if err == nil && resp.Error == nil {
		return resp, nil
	}

	if !mcpSessionRequiredSignal(method, status, resp, err) {
		// No session signal: return the bare outcome. A retry could run a tool
		// twice or add load to a rate-limiting server.
		return resp, err
	}

	sessionID, initErr := g.mcpBackendHandshake(ctx, targetURL, maxBytes)
	if initErr != nil {
		// Prefer the bare attempt's JSON-RPC error over a generic handshake
		// failure.
		if err != nil {
			return nil, err
		}
		return resp, nil
	}
	// Required by the MCP lifecycle before any other request.
	g.mcpBackendSendInitializedNotification(ctx, targetURL, sessionID)
	if sessionID != "" {
		defer func() {
			closeCtx, cancel := context.WithTimeout(withMCPHeaders(context.Background(), mcpHeadersOf(ctx)), mcpSessionCloseTimeout)
			defer cancel()
			g.mcpBackendCloseSession(closeCtx, targetURL, sessionID)
		}()
	}

	retryResp, _, _, retryErr := g.doBackendJSONRPC(ctx, targetURL, method, params, sessionID, maxBytes)
	if retryErr != nil {
		return nil, retryErr
	}
	return retryResp, nil
}

// parseBackendJSONRPC decodes a reply as plain JSON, or SSE by Content-Type.
// JSON with neither "result" nor "error" is rejected, so it does not pass as an
// empty success.
func parseBackendJSONRPC(contentType string, body []byte) (*jsonrpcResponse, error) {
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		body = lastSSEDataLine(body)
	}
	var out jsonrpcResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	if out.Result == nil && out.Error == nil {
		return nil, fmt.Errorf("invalid JSON-RPC response: neither result nor error present")
	}
	return &out, nil
}

// lastSSEDataLine returns the data of the last complete SSE event, its "data:"
// lines joined with "\n", or body unchanged when it has none, so that Unmarshal
// reports the real problem. It does not correlate ids: a notification after the
// response on the same stream would be taken as the response.
func lastSSEDataLine(body []byte) []byte {
	normalized := bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
	events := bytes.Split(normalized, []byte("\n\n"))
	for i := len(events) - 1; i >= 0; i-- {
		var dataLines [][]byte
		for _, line := range bytes.Split(events[i], []byte("\n")) {
			line = bytes.TrimRight(line, "\r")
			if data, ok := bytes.CutPrefix(line, []byte("data: ")); ok {
				dataLines = append(dataLines, data)
			} else if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				dataLines = append(dataLines, bytes.TrimSpace(data))
			}
		}
		if dataLines != nil {
			return bytes.Join(dataLines, []byte("\n"))
		}
	}
	return body
}

// mcpFederatedFanoutConcurrency bounds concurrent backend calls of one
// tools/list. The semaphore blocks and never drops a server. It bounds memory
// and connections; fanoutCtx bounds latency.
const mcpFederatedFanoutConcurrency = 8

// mcpFederatedFanoutGlobalConcurrency caps the backend connections every
// concurrent federated tools/list call may hold together.
const mcpFederatedFanoutGlobalConcurrency = 32

// mcpFederatedToolsList implements federated tools/list. It fetches every
// server in names concurrently (bounded) under one shared
// toolsListBackendTimeout, following pages, and merges the tools with names
// "<serverName>_<toolName>". Clients persist these ids, so the separator must
// not change.
//
// A failed, panicking or invalid server is logged and skipped. If every
// attempted server fails, the call fails, so that an empty list does not look
// like no access. countTargetRequests counts one request per server actually
// dialed, after wg.Wait(). Prefixes can collide ("a"+"b_c" and "a_b"+"c"):
// colliding and repeated names are dropped and logged.
func (g *Gateway) mcpFederatedToolsList(w http.ResponseWriter, format mcpResponseFormat, r *http.Request, req jsonrpcRequest, grp *group, caller string) {
	names := allowedMCPServerNames(g.cfg, grp)
	var (
		mu sync.Mutex
		wg sync.WaitGroup
		// One entry per server, in names order.
		perServer = make([][]mcpMergedTool, len(names))
		failed    []string
		// dialed lists the servers that got a semaphore slot; only they count
		// against per-target counters.
		dialed []string
	)
	// fanoutCtx is one deadline for the whole fan-out, so latency does not grow
	// with the number of batches. A later batch gets only the remaining time,
	// so slow backends give a partial list, not a long wait.
	fanoutCtx, fanoutCancel := context.WithTimeout(r.Context(), toolsListBackendTimeout)
	defer fanoutCancel()

	sem := make(chan struct{}, mcpFederatedFanoutConcurrency)
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			// This goroutine is outside ServeHTTP's stack: an unrecovered panic
			// would crash the shared Traefik process. Treat it as that server
			// failing.
			defer func() {
				if rec := recover(); rec != nil {
					g.logf("federated tools/list: server %q panicked: %v", name, rec)
					mu.Lock()
					failed = append(failed, name)
					mu.Unlock()
				}
			}()

			// select, not a plain send: a server still waiting when fanoutCtx
			// expires is never dialed, so it must not be counted or marked
			// unhealthy.
			select {
			case sem <- struct{}{}:
			case <-fanoutCtx.Done():
				mu.Lock()
				failed = append(failed, name)
				mu.Unlock()
				return
			}
			defer func() { <-sem }()

			// fanoutGate bounds all concurrent tools/list calls together. A nil
			// gate is unbounded.
			if g.fanoutGate != nil {
				select {
				case g.fanoutGate <- struct{}{}:
					defer func() { <-g.fanoutGate }()
				case <-fanoutCtx.Done():
					mu.Lock()
					failed = append(failed, name)
					mu.Unlock()
					return
				}
			}

			// Recorded as dialed whatever the fetch returns.
			mu.Lock()
			dialed = append(dialed, name)
			mu.Unlock()

			targetURL := g.cfg.MCPServers[name].URL
			headers, headerErr := g.mcpHeaders(name)
			if headerErr != nil {
				g.logf("federated tools/list: server %q: %v", name, headerErr)
				mu.Lock()
				failed = append(failed, name)
				mu.Unlock()
				return
			}
			callCtx := withMCPHeaders(fanoutCtx, headers)
			probeStart := time.Now()

			// Follow nextCursor under the shared budget. transportErr marks the
			// server unhealthy; appFailed (JSON-RPC error or bad page) does
			// not, because the server answered.
			var (
				pageTools    []map[string]json.RawMessage
				pageSizes    []int
				cursor       string
				transportErr error
				appFailed    bool
				// appFailedErr explains appFailed in the log. It never contains
				// targetURL, so it needs no scrubbing.
				appFailedErr error
			)
			page, listBytes := 0, 0
			for ; page < mcpToolsListMaxPagesPerServer; page++ {
				resp, err := g.mcpBackendCall(callCtx, targetURL, "tools/list", mcpToolsListParams{Cursor: cursor}, mcpBackendResponseMaxBytes)
				if err != nil {
					transportErr = err
					break
				}
				if resp.Error != nil {
					appFailed = true
					appFailedErr = fmt.Errorf("%s (code %d)", resp.Error.Message, resp.Error.Code)
					break
				}
				if listBytes += len(resp.Result); listBytes > mcpToolsListMaxBytes {
					g.logf("federated tools/list: server %q hit the %d-byte cap; results truncated", name, mcpToolsListMaxBytes)
					cursor = ""
					break
				}
				var result mcpToolsListPage
				if err := json.Unmarshal(resp.Result, &result); err != nil {
					appFailed = true
					appFailedErr = err
					break
				}
				raws := result.Tools
				cut := false
				if room := mcpToolsListMaxTools - len(pageTools); len(raws) > room {
					raws, cut = raws[:room], true
				}
				tools := make([]map[string]json.RawMessage, len(raws))
				var toolErr error
				for j := 0; j < len(raws) && toolErr == nil; j++ {
					toolErr = json.Unmarshal(raws[j], &tools[j])
				}
				if toolErr != nil {
					appFailed = true
					appFailedErr = toolErr
					break
				}
				pageTools = append(pageTools, tools...)
				for _, raw := range raws {
					pageSizes = append(pageSizes, len(raw)+len(name)+1)
				}
				if cut || (len(pageTools) == mcpToolsListMaxTools && result.NextCursor != "") {
					g.logf("federated tools/list: server %q hit the %d-tool cap; results truncated", name, mcpToolsListMaxTools)
					cursor = ""
					break
				}
				if result.NextCursor == "" {
					cursor = ""
					break
				}
				cursor = result.NextCursor
			}
			// Distinguish a server that finished from one cut off by the page
			// cap.
			if page == mcpToolsListMaxPagesPerServer && cursor != "" {
				g.logf("federated tools/list: server %q hit the %d-page cap; results truncated", name, mcpToolsListMaxPagesPerServer)
			}

			// A client hang-up says nothing about server health. A deadline
			// does: this server was dialed and did not answer in time.
			if transportErr == nil || !errors.Is(transportErr, context.Canceled) {
				g.targetHealth.record(targetKindMCP, name, targetURL, transportErr == nil, transportErr, time.Since(probeStart), targetHealthSourceTraffic)
			}

			mu.Lock()
			defer mu.Unlock()
			// A failed first page means the server failed; a later failure
			// keeps the tools already fetched and logs the loss.
			if page == 0 && (transportErr != nil || appFailed) {
				failed = append(failed, name)
				return
			}
			if transportErr != nil || appFailed {
				failErr := appFailedErr
				if transportErr != nil {
					// transportErr can quote targetURL and its configured
					// credential, so scrub it.
					failErr = errors.New(sanitizeProviderErr(transportErr.Error(), targetURL))
				}
				g.logf("federated tools/list: server %q: page %d failed: %v; keeping %d tool(s) already fetched from earlier pages", name, page, failErr, len(pageTools))
			}
			for j, tool := range pageTools {
				prefixed, fullName, ok := prefixMCPTool(name, tool)
				if !ok {
					continue // malformed tool entry from this server; skip just that one, not the whole server
				}
				perServer[i] = append(perServer[i], mcpMergedTool{name: fullName, server: name, raw: prefixed, size: pageSizes[j]})
			}
		}(i, name)
	}
	wg.Wait()

	if len(dialed) > 0 {
		attempted := make([]limitScope, len(dialed))
		for i, name := range dialed {
			attempted[i] = limitScope{kind: targetKindMCP, id: name}
		}
		// Per-caller target counters are attributed to the caller's name.
		g.limiter.countTargetRequestsBy(caller, attempted)
	}

	if len(failed) > 0 {
		sort.Strings(failed)
		g.logf("federated tools/list: %d of %d allowed MCP server(s) failed and were skipped: %v", len(failed), len(names), failed)
	}

	// All servers failed: an empty list would read as "no access", so return an
	// error. No allowed servers at all is a correct empty result.
	if len(names) > 0 && len(failed) == len(names) {
		writeJSONRPCErrorResponse(w, format, req.ID, jsonrpcInternalError, "no MCP server reachable")
		return
	}

	merged, truncated := mergeMCPTools(perServer)
	if truncated {
		g.logf("federated tools/list: the call hit the %d-tool or %d-byte cap; results truncated", mcpToolsListMaxTools, mcpToolsListMaxBytes)
	}

	// Sorted by (name, server), so the output does not depend on goroutine order.
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].name != merged[j].name {
			return merged[i].name < merged[j].name
		}
		return merged[i].server < merged[j].server
	})
	deduped := make([]map[string]json.RawMessage, 0, len(merged))
	listed := ""
	for i := 0; i < len(merged); i++ {
		m := merged[i]
		// List only what tools/call reaches: the same resolution, over the same names.
		if routed, tool, ok := resolveFederatedTool(m.name, names); !ok || routed != m.server {
			g.logf("federated tools/list: tool %q from server %q dropped: tools/call routes this name to server %q instead", m.name, m.server, routed)
		} else if m.name != listed && g.mcpToolAllowed(grp, routed, tool) {
			deduped = append(deduped, m.raw)
			listed = m.name
		}
	}

	writeJSONRPCResult(w, format, req.ID, mcpToolsListResult{Tools: deduped})
}

// mcpToolCallParams is a tools/call request: the prefixed tool name, arguments
// and "_meta" (progressToken), forwarded unchanged. Progress notifications are
// not relayed back.
type mcpToolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Meta      json.RawMessage `json:"_meta,omitempty"`
}

// resolveFederatedTool finds the server by the longest "<serverName>_" prefix,
// so "foo_bar_x" goes to "foo_bar", not "foo". Only allowedNames are searched,
// which also enforces authorization and transport.
func resolveFederatedTool(fullName string, allowedNames []string) (serverName, toolName string, ok bool) {
	best := ""
	for _, name := range allowedNames {
		if strings.HasPrefix(fullName, name+"_") && len(name) > len(best) {
			best = name
		}
	}
	if best == "" {
		return "", "", false
	}
	return best, strings.TrimPrefix(fullName, best+"_"), true
}

// mcpFederatedToolsCall routes tools/call to the one resolved server with the
// prefix removed, under toolsCallBackendTimeout, and returns the reply under
// the client's id. An unresolvable name is JSON-RPC invalid params. One request
// is counted for the server once it is attempted.
func (g *Gateway) mcpFederatedToolsCall(w http.ResponseWriter, format mcpResponseFormat, r *http.Request, req jsonrpcRequest, grp *group, caller string) {
	var params mcpToolCallParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		writeJSONRPCErrorResponse(w, format, req.ID, jsonrpcInvalidParams, "invalid params")
		return
	}

	serverName, toolName, ok := resolveFederatedTool(params.Name, allowedMCPServerNames(g.cfg, grp))
	// A refused tool answers like an unknown one, so it does not show that it exists.
	if !ok || !g.mcpToolAllowed(grp, serverName, toolName) {
		writeJSONRPCErrorResponse(w, format, req.ID, jsonrpcInvalidParams, "unknown tool: "+params.Name)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), toolsCallBackendTimeout)
	defer cancel()
	targetURL := g.cfg.MCPServers[serverName].URL
	headers, headerErr := g.mcpHeaders(serverName)
	if headerErr != nil {
		g.logf("federated tools/call: server %q: %v", serverName, headerErr)
		writeJSONRPCErrorResponse(w, format, req.ID, jsonrpcInternalError, "upstream error")
		return
	}
	ctx = withMCPHeaders(ctx, headers)
	// The larger tools/call cap applies. Target health: a call error is a
	// failure, a JSON-RPC error is not.
	probeStart := time.Now()
	// Meta: params.Meta (F11) — the client's own "_meta" (progressToken
	// included, when set) forwarded verbatim to the resolved backend.
	resp, err := g.mcpBackendCall(ctx, targetURL, "tools/call", mcpToolCallParams{Name: toolName, Arguments: params.Arguments, Meta: params.Meta}, mcpBackendCallResponseMaxBytes)
	// A client cancel records nothing; a deadline is a real failure.
	if err == nil || !errors.Is(err, context.Canceled) {
		g.targetHealth.record(targetKindMCP, serverName, targetURL, err == nil, err, time.Since(probeStart), targetHealthSourceTraffic)
	}
	// Attributed to the caller's name.
	g.limiter.countTargetRequestBy(caller, targetKindMCP, serverName)
	if err != nil {
		// err can quote targetURL with its credential.
		g.logf("federated tools/call: server %q: %v", serverName, sanitizeProviderErr(err.Error(), targetURL))
		// An over-cap reply gets its own message.
		if errors.Is(err, errMCPResponseTooLarge) {
			writeJSONRPCErrorResponse(w, format, req.ID, jsonrpcInternalError, "response too large")
		} else {
			writeJSONRPCErrorResponse(w, format, req.ID, jsonrpcInternalError, "upstream error")
		}
		return
	}

	// Defensive: parseBackendJSONRPC already rejects a reply with neither
	// result nor error.
	if resp.Result == nil && resp.Error == nil {
		g.logf("federated tools/call: server %q returned a JSON-RPC response with neither result nor error", serverName)
		writeJSONRPCErrorResponse(w, format, req.ID, jsonrpcInternalError, "invalid upstream response")
		return
	}

	relayed := resp.Error
	if relayed != nil {
		scrubbed := *relayed
		scrubbed.Message = scrubRelayedBackendMessage(relayed.Message, g.cfg.MCPServers[serverName].URL)
		relayed = &scrubbed
	}
	writeJSONRPCEnvelope(w, format, jsonrpcResponse{ID: req.ID, Result: resp.Result, Error: relayed})
}

// urlQueryPattern matches the query string of any URL in free text.
var urlQueryPattern = regexp.MustCompile(`(https?://[^\s?#"']+)\?[^\s#"']*`)

// scrubRelayedBackendMessage removes credentials a backend's own error text
// can carry before the text reaches a caller: the configured target URL in
// any form, and the query string of every URL, where API keys travel.
func scrubRelayedBackendMessage(msg, targetURL string) string {
	msg = sanitizeProviderErr(msg, targetURL)
	return urlQueryPattern.ReplaceAllString(msg, "$1?[redacted]")
}
