package traefikllmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"strings"
)

// mcpToolAllowed reports whether ONE member group grants both server and
// tool. Lists are never merged across groups.
func (g *Gateway) mcpToolAllowed(grp *group, server, tool string) bool {
	for _, member := range grp.memberScopeGroups() {
		var gc *GroupConfig
		var known bool
		gc, known = g.cfg.Groups[member.name]
		if !known || !member.allowsMCP(server) {
			continue
		}
		globs, restricted := gc.mcpToolGlobs(server)
		if !restricted {
			return true
		}
		for _, glob := range globs {
			if ok, err := path.Match(glob, tool); ok && err == nil {
				return true
			}
		}
	}
	return false
}

// mcpToolsRestricted reports whether grp reaches server only with a tool list.
func (g *Gateway) mcpToolsRestricted(grp *group, server string) bool {
	for _, member := range grp.memberScopeGroups() {
		var gc *GroupConfig
		var known bool
		gc, known = g.cfg.Groups[member.name]
		if !known || !member.allowsMCP(server) {
			continue
		}
		if _, restricted := gc.mcpToolGlobs(server); !restricted {
			return false
		}
	}
	return true
}

// mcpMessage is what the gateway checked in a client's direct-route body.
type mcpMessage struct {
	method string
	tool   string
	id     json.RawMessage
	body   []byte
}

var (
	errMCPNotOneObject = errors.New("the body must be one JSON-RPC object")
	errMCPAmbiguous    = errors.New("the body has a duplicate key or a key in the wrong case")
	errMCPBadMessage   = errors.New("unsupported JSON-RPC message")
	errMCPTooManyKeys  = errors.New("the JSON-RPC object has too many members")
)

// mcpMaxObjectMembers bounds strictObject's pairwise key comparison. A real
// envelope or tools/call params object has fewer than ten members.
const mcpMaxObjectMembers = 64

// strictObject decodes raw as an object that every JSON decoder reads alike:
// no two keys that differ only in case, and no case variant of a known key.
func strictObject(raw []byte, known ...string) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil, errMCPNotOneObject
	}
	var keys []string
	out := make(map[string]json.RawMessage)
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return nil, errMCPNotOneObject
		}
		var key string
		var ok bool
		key, ok = token.(string)
		if !ok {
			return nil, errMCPNotOneObject
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, errMCPNotOneObject
		}
		if len(keys) == mcpMaxObjectMembers {
			return nil, errMCPTooManyKeys
		}
		for _, seen := range keys {
			if strings.EqualFold(seen, key) {
				return nil, errMCPAmbiguous
			}
		}
		for _, name := range known {
			if key != name && strings.EqualFold(key, name) {
				return nil, errMCPAmbiguous
			}
		}
		keys = append(keys, key)
		out[key] = value
	}
	if _, err := dec.Token(); err != nil {
		return nil, errMCPNotOneObject
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errMCPNotOneObject
	}
	return out, nil
}

// reencodeJSON writes raw back from its decoded form, so that the server
// reads the values that the gateway read.
func reencodeJSON(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

// mcpForwardedMethod is an allow list: an unknown method could run a tool.
func mcpForwardedMethod(method string) bool {
	switch method {
	case "initialize", "ping", "tools/list", "tools/call", "completion/complete", "logging/setLevel":
		return true
	}
	return strings.HasPrefix(method, "resources/") || strings.HasPrefix(method, "prompts/") || strings.HasPrefix(method, "notifications/")
}

func parseRestrictedMessage(raw []byte) (mcpMessage, error) {
	var msg mcpMessage
	top, err := strictObject(raw, "jsonrpc", "id", "method", "params", "result", "error")
	if err != nil {
		return msg, err
	}
	msg.id = top["id"]
	clean := make(map[string]json.RawMessage, len(top))
	for _, key := range []string{"jsonrpc", "id", "method", "params", "result", "error"} {
		var value json.RawMessage
		var present bool
		value, present = top[key]
		if present {
			clean[key] = value
		}
	}
	rawMethod, hasMethod := top["method"]
	if !hasMethod {
		// A reply to a request from the server carries no method.
		_, hasResult := top["result"]
		_, hasError := top["error"]
		_, hasParams := top["params"]
		if (!hasResult && !hasError) || hasParams {
			return msg, errMCPBadMessage
		}
	} else {
		if json.Unmarshal(rawMethod, &msg.method) != nil || !mcpForwardedMethod(msg.method) {
			return msg, errMCPBadMessage
		}
	}
	if msg.method == "tools/call" {
		params, paramsErr := strictObject(top["params"], "name", "arguments", "_meta")
		if paramsErr != nil {
			return msg, paramsErr
		}
		var name *string
		if json.Unmarshal(params["name"], &name) != nil || name == nil || *name == "" {
			return msg, errMCPBadMessage
		}
		msg.tool = *name
		encoded, nameErr := json.Marshal(*name)
		if nameErr != nil {
			return msg, nameErr
		}
		params["name"] = encoded
		if clean["params"], err = json.Marshal(params); err != nil {
			return msg, err
		}
	}
	joined, err := json.Marshal(clean)
	if err != nil {
		return msg, errMCPBadMessage
	}
	if msg.body, err = reencodeJSON(joined); err != nil {
		return msg, errMCPBadMessage
	}
	return msg, nil
}

// readRestrictedMessage reads and checks the body under a body-admission
// slot. ok false means that a refusal is already written.
func (g *Gateway) readRestrictedMessage(w http.ResponseWriter, r *http.Request, userName string) (mcpMessage, bool) {
	var msg mcpMessage
	release, admitted := g.acquireBodyAdmission(r.Context(), &statusTrackingWriter{ResponseWriter: w}, writeOAIError)
	defer release()
	if !admitted {
		recordOf(r.Context()).deny(serverFullReason)
		return msg, false
	}
	guarded := g.guardBody(r, userName)
	defer guarded.finish()
	raw, ok := readMCPBody(w, r)
	if !ok {
		return msg, false
	}
	msg, err := parseRestrictedMessage(raw)
	if err != nil {
		writeOAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return msg, false
	}
	return msg, true
}

// readMCPBody reads a body that the gateway must hold in full.
func readMCPBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	raw, oversize, err := readCapped(r.Body, maxRequestBytes)
	if err != nil {
		writeOAIError(w, http.StatusBadRequest, "invalid_request_error", "cannot read request body")
		return nil, false
	}
	if oversize {
		writeOAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body exceeds the maximum allowed size")
		return nil, false
	}
	return raw, true
}

// Sized on purpose: Yaegi treats distinct empty struct types as one context key.
type mcpRequestIDKey struct{ _ [6]byte }

// mcpRequestID is the JSON-RPC id of a restricted request, nil when there is none.
func mcpRequestID(r *http.Request) json.RawMessage {
	id, _ := r.Context().Value(mcpRequestIDKey{}).(json.RawMessage)
	return id
}

// restrictedMCPRequest returns the request to forward for a principal with a
// tool list on server. ok false means that a refusal is already written.
func (g *Gateway) restrictedMCPRequest(w http.ResponseWriter, r *http.Request, grp *group, userName, server, targetURL, rest string) (*http.Request, bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeOAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "only POST is allowed: a tool list applies to this server")
		return nil, false
	}
	// Another path or a query can address an API that the filter does not
	// read. A legacy SSE server answers on a stream that needs GET.
	if rest != "" || r.URL.RawQuery != "" || isLegacySSETransportURL(targetURL) {
		writeOAIError(w, http.StatusForbidden, "invalid_request_error", "this path is not available: a tool list applies to this server")
		return nil, false
	}
	msg, ok := g.readRestrictedMessage(w, r, userName)
	if !ok {
		return nil, false
	}
	if msg.method == "tools/call" && !g.mcpToolAllowed(grp, server, msg.tool) {
		id := msg.id
		if id == nil {
			id = json.RawMessage("null")
		}
		writeJSONRPCErrorResponse(w, mcpNegotiateFormat(r), id, jsonrpcInvalidParams, "unknown tool: "+msg.tool)
		return nil, false
	}

	out := r.Clone(context.WithValue(r.Context(), mcpRequestIDKey{}, msg.id))
	out.Body = io.NopCloser(bytes.NewReader(msg.body))
	out.ContentLength = int64(len(msg.body))
	for name := range out.Header {
		// Mcp-* headers mirror the body, and a server can route on them.
		if strings.HasPrefix(name, "Mcp-") && name != mcpSessionHeader && name != "Mcp-Protocol-Version" {
			out.Header.Del(name)
		}
	}
	// Connection can name a header for removal; the others change how the
	// server reads the body or what it replays.
	for _, name := range []string{"Connection", "Content-Encoding", "Range", "Last-Event-Id"} {
		out.Header.Del(name)
	}
	out.Header.Set("Content-Type", "application/json")
	return out, true
}

// filterToolsMessage drops every tool that allow refuses from one server
// message. ok false means that the message cannot be checked.
func filterToolsMessage(data []byte, allow func(string) bool) ([]byte, bool) {
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(data, &msg); err != nil || msg == nil {
		return nil, false
	}
	// Only exact keys survive: a case-insensitive client reads "Result" too.
	clean := make(map[string]json.RawMessage, len(msg))
	for _, key := range []string{"jsonrpc", "id", "method", "params", "result", "error"} {
		var value json.RawMessage
		var present bool
		value, present = msg[key]
		if present {
			clean[key] = value
		}
	}
	if raw, present := clean["result"]; present {
		filtered, good := filterToolsResult(raw, allow)
		if !good {
			return nil, false
		}
		clean["result"] = filtered
	}
	out, err := json.Marshal(clean)
	return out, err == nil
}

func filterToolsResult(raw json.RawMessage, allow func(string) bool) (json.RawMessage, bool) {
	var result map[string]json.RawMessage
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, false
	}
	for key := range result {
		if key != "tools" && strings.EqualFold(key, "tools") {
			delete(result, key)
		}
	}
	if list, present := result["tools"]; present {
		var tools []map[string]json.RawMessage
		if err := json.Unmarshal(list, &tools); err != nil {
			return nil, false
		}
		kept := make([]map[string]json.RawMessage, 0, len(tools))
		for _, tool := range tools {
			var name string
			if err := json.Unmarshal(tool["name"], &name); err != nil || name == "" || !allow(name) {
				continue
			}
			for key := range tool {
				if key != "name" && strings.EqualFold(key, "name") {
					delete(tool, key)
				}
			}
			kept = append(kept, tool)
		}
		encoded, err := json.Marshal(kept)
		if err != nil {
			return nil, false
		}
		result["tools"] = encoded
	}
	out, err := json.Marshal(result)
	return out, err == nil
}

const (
	mcpReplyPending = iota
	mcpReplyPass
	mcpReplyEvents
	mcpReplyDocument
	mcpReplyEmpty
	mcpReplyRefused
	mcpReplyEnded
)

const mcpRefusedReply = "the gateway cannot relay the reply of the MCP server"

var errMCPReplyRefused = errors.New("mcp reply exceeds the size limit")

// mcpReply stands between a direct-route reply and the client. It redacts the
// server's header values and, with allow set, filters tool lists.
type mcpReply struct {
	w       http.ResponseWriter
	allow   func(string) bool
	secrets []string
	buf     []byte
	event   [][]byte
	id      json.RawMessage
	size    int
	status  int
	mode    int
	// scanned counts the bytes at the start of buf that hold no line ending.
	scanned int
	isJSON  bool
	// begun is set once the start of an event stream is past its byte order mark.
	begun bool
}

func (m *mcpReply) Header() http.Header { return m.w.Header() }

// WriteHeader picks how the body is handled from the reply's status and type.
func (m *mcpReply) WriteHeader(status int) {
	if m.mode != mcpReplyPending {
		return
	}
	m.status = status
	h := m.w.Header()
	h.Del("Content-Length")
	for name, values := range h {
		for _, value := range values {
			if redactSecrets(value, m.secrets) != value {
				h.Del(name)
			}
		}
	}
	encoding := h.Get("Content-Encoding")
	mediaType, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	m.isJSON = mediaType == "application/json"
	switch {
	case encoding != "" && !strings.EqualFold(encoding, "identity"):
		m.mode = mcpReplyRefused
	// A redirect target can receive whatever the server put in Location.
	case len(m.secrets) > 0 && status >= 300 && status < 400:
		m.mode = mcpReplyRefused
	case m.allow == nil:
		m.mode = mcpReplyPass
	case status == http.StatusAccepted || status == http.StatusNoContent:
		m.mode = mcpReplyEmpty
	case status < 200 || status >= 300:
		m.mode = mcpReplyRefused
	case mediaType == "text/event-stream":
		m.mode = mcpReplyEvents
	default:
		m.mode = mcpReplyDocument
	}
	if m.mode == mcpReplyPass || m.mode == mcpReplyEvents || m.mode == mcpReplyEmpty {
		m.w.WriteHeader(status)
	}
}

func (m *mcpReply) Write(p []byte) (int, error) {
	if m.mode == mcpReplyPending {
		m.WriteHeader(http.StatusOK)
	}
	switch m.mode {
	case mcpReplyPass:
		return len(p), m.pass(p)
	case mcpReplyEvents:
		return len(p), m.events(p, false)
	case mcpReplyEnded:
		return 0, errMCPReplyRefused
	case mcpReplyDocument:
		m.buf = append(m.buf, p...)
		if int64(len(m.buf)) > mcpBackendCallResponseMaxBytes {
			m.mode = mcpReplyRefused
			m.buf = nil
			return 0, errMCPReplyRefused
		}
	}
	return len(p), nil
}

// Flush does nothing while the status line is still held back.
func (m *mcpReply) Flush() {
	if m.mode != mcpReplyPass && m.mode != mcpReplyEvents {
		return
	}
	if f, ok := m.w.(http.Flusher); ok {
		f.Flush()
	}
}

// pass holds back only a tail that can be the start of a secret, so that a
// finished event is never delayed.
func (m *mcpReply) pass(p []byte) error {
	text := redactSecrets(string(m.buf)+string(p), m.secrets)
	hold := 0
	for _, secret := range m.secrets {
		n := len(secret) - 1
		if n > len(text) {
			n = len(text)
		}
		for ; n > hold; n-- {
			if strings.HasSuffix(text, secret[:n]) {
				hold = n
				break
			}
		}
	}
	m.buf = []byte(text[len(text)-hold:])
	_, err := io.WriteString(m.w, text[:len(text)-hold]) // #nosec G705 -- relays the reply of a configured MCP server
	return err
}

// events splits the stream on every SSE line ending and emits each complete
// event after the filter.
func (m *mcpReply) events(p []byte, last bool) error {
	m.buf = append(m.buf, p...)
	if !m.begun {
		// A first write can end inside the mark.
		if !last && len(m.buf) < len(sseBOM) && strings.HasPrefix(sseBOM, string(m.buf)) {
			return nil
		}
		m.buf = bytes.TrimPrefix(m.buf, []byte(sseBOM))
		m.begun = true
	}
	for {
		i := bytes.IndexAny(m.buf[m.scanned:], "\r\n")
		if i < 0 {
			m.scanned = len(m.buf)
			break
		}
		i += m.scanned
		// A final CR can be the first half of a CRLF.
		if !last && m.buf[i] == '\r' && i+1 == len(m.buf) {
			m.scanned = i
			break
		}
		m.scanned = 0
		line := append([]byte(nil), m.buf[:i]...)
		if m.buf[i] == '\r' && i+1 < len(m.buf) && m.buf[i+1] == '\n' {
			i++
		}
		m.buf = m.buf[i+1:]
		if len(line) == 0 {
			if err := m.emit(); err != nil {
				return err
			}
			continue
		}
		// Checked for each line, so that the split of the stream does not change the result.
		if int64(m.size+len(line)) > mcpBackendCallResponseMaxBytes {
			return m.endEvents()
		}
		m.event = append(m.event, line)
		m.size += len(line)
	}
	// A held CR is a line ending, not part of the event.
	if int64(m.size+len(bytes.TrimSuffix(m.buf, []byte("\r")))) > mcpBackendCallResponseMaxBytes {
		return m.endEvents()
	}
	return nil
}

// endEvents refuses the current event. The status line is sent already, so the refusal is an event too.
func (m *mcpReply) endEvents() error {
	m.buf = nil
	m.event = nil
	id := m.id
	if id == nil {
		id = json.RawMessage("null")
	}
	data, err := json.Marshal(jsonrpcResponse{JSONRPC: jsonrpcVersion, ID: id, Error: &jsonrpcError{Code: jsonrpcInternalError, Message: mcpRefusedReply}})
	if err == nil {
		_, err = m.w.Write([]byte("data: " + string(data) + "\n\n"))
		m.Flush()
	}
	m.mode = mcpReplyEnded
	if err != nil {
		return err
	}
	return errMCPReplyRefused
}

// emit writes the current event. An event whose data cannot be checked is dropped.
func (m *mcpReply) emit() error {
	lines := m.event
	// Yaegi v0.16.1 panics on a parallel assignment of nil.
	m.event = nil
	m.size = 0
	var out bytes.Buffer
	var data [][]byte
	for _, line := range lines {
		field, value, _ := bytes.Cut(line, []byte(":"))
		switch string(field) {
		case "data":
			data = append(data, bytes.TrimPrefix(value, []byte(" ")))
		case "event", "id", "retry":
			out.WriteString(redactSecrets(string(line), m.secrets))
			out.WriteByte('\n')
		}
	}
	joined := bytes.Join(data, []byte("\n"))
	if len(bytes.TrimSpace(joined)) > 0 {
		filtered, ok := filterToolsMessage(joined, m.allow)
		if !ok {
			return nil
		}
		out.WriteString("data: ")
		out.Write(redactJSON(filtered, m.secrets))
		out.WriteByte('\n')
	} else if data != nil {
		out.WriteString("data:\n")
	}
	if out.Len() == 0 {
		// A comment keeps the connection alive; its text is not relayed.
		out.WriteString(":\n")
	}
	out.WriteByte('\n')
	if _, err := m.w.Write(out.Bytes()); err != nil {
		return err
	}
	m.Flush()
	return nil
}

// finish writes what is still held once the upstream reply has ended.
func (m *mcpReply) finish() {
	switch m.mode {
	case mcpReplyPass:
		_, _ = m.w.Write(m.buf) // headers already committed; nothing useful to do on write failure
	case mcpReplyEvents:
		if len(m.buf) > 0 {
			_ = m.events([]byte("\n"), true) // as above
		}
		if len(m.event) > 0 {
			_ = m.emit() // as above
		}
	case mcpReplyDocument:
		if len(bytes.TrimSpace(m.buf)) == 0 {
			m.w.WriteHeader(m.status)
			return
		}
		filtered, ok := filterToolsMessage(m.buf, m.allow)
		if !ok || !m.isJSON {
			m.refuse()
			return
		}
		m.w.WriteHeader(m.status)
		_, _ = m.w.Write(redactJSON(filtered, m.secrets)) // as above
	case mcpReplyRefused:
		m.refuse()
	}
}

func (m *mcpReply) refuse() {
	status := m.status
	if status < http.StatusBadRequest {
		status = http.StatusBadGateway
	}
	m.w.Header().Del("Content-Encoding")
	m.w.Header().Del("Location")
	writeOAIError(m.w, status, "server_error", mcpRefusedReply)
}
