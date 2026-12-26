package traefikllmgateway

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// An MCP server with a shared injected credential cannot tell gateway users
// apart, so each session id is tagged with the user and server it was issued to.
// The key comes from the config alone, so that every replica agrees on it.

const (
	mcpSessionKeyDomain = "llmgateway/mcp-session/v1"
	// mcpSessionLineMax bounds the held part of an unfinished event-stream line.
	mcpSessionLineMax = 64 << 10
)

// deriveMCPSessionKey hashes the configured secrets. It returns no key when
// the config holds none.
func deriveMCPSessionKey(cfg *Config) ([]byte, error) {
	var secrets []string
	for _, pc := range cfg.Providers {
		key, err := resolveSecret(pc.APIKey)
		if err != nil {
			return nil, err
		}
		if key != "" {
			secrets = append(secrets, key)
		}
	}
	for _, tc := range cfg.MCPServers {
		headers, err := tc.resolvedHeaders()
		if err != nil {
			return nil, err
		}
		for name, value := range headers {
			if !mcpPublicHeaders[name] && name != "Host" && name != "Accept-Encoding" {
				secrets = append(secrets, value)
			}
		}
		u, err := url.Parse(tc.URL)
		if err != nil {
			return nil, errTargetURLUnparseable
		}
		if u.User != nil {
			secrets = append(secrets, u.User.String())
		}
		if u.RawQuery != "" {
			secrets = append(secrets, u.RawQuery)
		}
	}
	if len(secrets) == 0 {
		return nil, nil
	}
	sort.Strings(secrets)
	sum := sha256.Sum256([]byte(mcpSessionKeyDomain + lengthPrefixed(secrets)))
	return sum[:], nil
}

// lengthPrefixed joins parts so that no two lists give the same text.
func lengthPrefixed(parts []string) string {
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(strconv.Itoa(len(p)))
		b.WriteByte(':')
		b.WriteString(p)
	}
	return b.String()
}

// mcpSessionBinding signs and opens the session ids of one user on one server.
type mcpSessionBinding struct {
	server, user string
	key          []byte
}

func (b *mcpSessionBinding) sign(id string) string {
	mac := hmac.New(sha256.New, b.key)
	_, _ = mac.Write([]byte(lengthPrefixed([]string{b.server, b.user, id}))) // a hash write cannot fail
	return id + "." + hex.EncodeToString(mac.Sum(nil))
}

// open returns the server's own id when signed was issued to this binding.
func (b *mcpSessionBinding) open(signed string) (string, bool) {
	i := strings.LastIndexByte(signed, '.')
	if i <= 0 {
		return "", false
	}
	id := signed[:i]
	if !hmac.Equal([]byte(b.sign(id)), []byte(signed)) {
		return "", false
	}
	return id, true
}

// isMCPSessionParam matches the query names that legacy SSE servers use.
func isMCPSessionParam(name string) bool {
	return strings.EqualFold(strings.NewReplacer("_", "", "-", "").Replace(name), "sessionid")
}

// openQuery strips the tag from every session parameter of raw. ok false
// means that one is not bound, or that raw can be read in two ways.
func (b *mcpSessionBinding) openQuery(raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	parts := strings.Split(raw, "&")
	for i, part := range parts {
		name, value, _ := strings.Cut(part, "=")
		key, err := url.QueryUnescape(name)
		if err != nil {
			return "", false
		}
		// Some servers split a query on ";" too.
		if strings.Contains(part, ";") {
			whole, wholeErr := url.QueryUnescape(part)
			if wholeErr != nil || strings.Contains(strings.ToLower(whole), "session") {
				return "", false
			}
		}
		if !isMCPSessionParam(key) {
			continue
		}
		signed, err := url.QueryUnescape(value)
		if err != nil {
			return "", false
		}
		id, ok := b.open(signed)
		if !ok {
			return "", false
		}
		parts[i] = name + "=" + url.QueryEscape(id)
	}
	return strings.Join(parts, "&"), true
}

// openRequest returns the request to forward, with the server's own session
// ids. ok false means that the client sent an id this binding did not issue.
func (b *mcpSessionBinding) openRequest(r *http.Request) (*http.Request, bool) {
	query, ok := b.openQuery(r.URL.RawQuery)
	if !ok {
		return nil, false
	}
	out := r.Clone(r.Context())
	out.URL.RawQuery = query
	for name := range out.Header {
		// A CGI-style server reads "_" as "-".
		if name != mcpSessionHeader && strings.EqualFold(strings.ReplaceAll(name, "_", "-"), mcpSessionHeader) {
			delete(out.Header, name)
		}
	}
	values := out.Header.Values(mcpSessionHeader)
	if len(values) == 0 {
		return out, true
	}
	if len(values) != 1 {
		return nil, false
	}
	id, ok := b.open(values[0])
	if !ok {
		return nil, false
	}
	out.Header.Set(mcpSessionHeader, id)
	return out, true
}

// signEndpoint tags the session parameters of a legacy SSE endpoint URL.
func (b *mcpSessionBinding) signEndpoint(endpoint string) string {
	path, query, found := strings.Cut(endpoint, "?")
	if !found {
		return endpoint
	}
	query, fragment, hasFragment := strings.Cut(query, "#")
	parts := strings.Split(query, "&")
	for i, part := range parts {
		name, value, _ := strings.Cut(part, "=")
		key, err := url.QueryUnescape(name)
		if err != nil || !isMCPSessionParam(key) {
			continue
		}
		id, err := url.QueryUnescape(value)
		if err != nil {
			continue
		}
		parts[i] = name + "=" + url.QueryEscape(b.sign(id))
	}
	out := path + "?" + strings.Join(parts, "&")
	if hasFragment {
		out += "#" + fragment
	}
	return out
}

// mcpSessionWriter tags the session ids that a reply hands to the client: the
// header, and the endpoint event of a legacy SSE stream.
type mcpSessionWriter struct {
	w       http.ResponseWriter
	binding *mcpSessionBinding
	event   string
	line    []byte
	wrote   bool
	// stream is set on a GET event stream until its first event has ended.
	stream  bool
	isGet   bool
	fielded bool
	afterCR bool
}

func (s *mcpSessionWriter) Header() http.Header { return s.w.Header() }

func (s *mcpSessionWriter) WriteHeader(status int) {
	if s.wrote {
		return
	}
	s.wrote = true
	h := s.w.Header()
	if id := h.Get(mcpSessionHeader); id != "" {
		h.Set(mcpSessionHeader, s.binding.sign(id))
	}
	mediaType, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	if s.isGet && status == http.StatusOK && strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream") {
		s.stream = true
		h.Del("Content-Length")
	}
	s.w.WriteHeader(status)
}

func (s *mcpSessionWriter) Write(p []byte) (int, error) {
	if !s.wrote {
		s.WriteHeader(http.StatusOK)
	}
	if !s.stream {
		return s.w.Write(p)
	}
	s.line = append(s.line, p...)
	// One write per upstream chunk, so that the flush behaviour stays the same.
	var out []byte
	for s.stream {
		i := bytes.IndexAny(s.line, "\r\n")
		if i < 0 {
			break
		}
		term := s.line[i]
		// The "\n" of a "\r\n" pair is not a blank line.
		if !s.afterCR || i > 0 || term != '\n' {
			out = append(out, s.rewrite(string(s.line[:i]))...)
		}
		out = append(out, term)
		s.afterCR = term == '\r'
		s.line = s.line[i+1:]
	}
	if !s.stream || len(s.line) > mcpSessionLineMax {
		s.stream = false
		out = append(out, s.line...)
		s.line = nil
	}
	if len(out) == 0 {
		return len(p), nil
	}
	if _, err := s.w.Write(out); err != nil { // #nosec G705 -- relays the reply of a configured MCP server
		return 0, err
	}
	return len(p), nil
}

// rewrite handles one line of the first event of a stream.
func (s *mcpSessionWriter) rewrite(line string) string {
	if line == "" {
		// The endpoint event comes first, so later events pass untouched.
		s.stream = !s.fielded
		s.event = ""
		return line
	}
	field, value, _ := strings.Cut(strings.TrimPrefix(line, sseBOM), ":")
	value = strings.TrimPrefix(value, " ")
	switch field {
	case "event":
		s.event = value
		s.fielded = true
	case "data":
		s.fielded = true
		if s.event == "endpoint" {
			return "data: " + s.binding.signEndpoint(value)
		}
	}
	return line
}

func (s *mcpSessionWriter) Flush() {
	if f, ok := s.w.(http.Flusher); ok {
		f.Flush()
	}
}

// finish writes an unterminated last line once the reply has ended.
func (s *mcpSessionWriter) finish() {
	if len(s.line) > 0 {
		_, _ = s.w.Write(s.line) // headers already committed; nothing useful to do on write failure
		s.line = nil
	}
}
