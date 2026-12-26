package traefikllmgateway

import (
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

// requireAuth authenticates r, logs the outcome and, on refusal, writes the
// 401 or 403 in the route's error shape (Anthropic when anthropic is true).
func (g *Gateway) requireAuth(w http.ResponseWriter, r *http.Request, anthropic bool) (*user, *group, bool) {
	u, grp, st, reason := g.auth.authenticateDetail(r)
	g.logAuthEvent(st == authOK, authEventUserName(u), r, reason)
	rec := recordOf(r.Context())
	rec.setCaller(u, grp)
	write := writeOAIError
	if anthropic {
		write = writeAnthropicError
	}
	switch st {
	case authOK:
		if g.refuseAnonymousOrigin(w, r, u, write) {
			rec.deny("anonymous request from a browser origin")
			break
		}
		return u, grp, true
	case authForbidden:
		rec.deny("token has no group mapped for this gateway")
		write(w, http.StatusForbidden, "permission_error", "token has no group mapped for this gateway")
	default:
		write(w, http.StatusUnauthorized, "authentication_error", "invalid or missing API key")
	}
	return nil, nil, false
}

// BoundUnreadBody is for a server with no read timeout. net/http reads an unread
// request body before and after a reply, so a client that declares a body and
// never sends it gets no answer and keeps its connection. A refusal, or any reply
// to GET or HEAD, sent before the body ends therefore closes the connection, and
// the rest of the body has wait to arrive.
func BoundUnreadBody(next http.Handler, wait time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A deadline on a request with no body would cancel its context.
		if r.ProtoMajor != 1 || r.ContentLength == 0 {
			next.ServeHTTP(w, r)
			return
		}
		body := &eofBody{ReadCloser: r.Body}
		bw := &unreadBodyWriter{
			ResponseWriter: w, body: body, wait: wait,
			bodyless: r.Method == http.MethodGet || r.Method == http.MethodHead,
		}
		req := r.WithContext(r.Context())
		req.Body = body
		next.ServeHTTP(bw, req)
		bw.commit(http.StatusOK)
	})
}

// eofBody records that the body ended. The read can run on another goroutine.
type eofBody struct {
	io.ReadCloser
	eof int32
}

func (b *eofBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		atomic.StoreInt32(&b.eof, 1)
	}
	return n, err
}

type unreadBodyWriter struct {
	http.ResponseWriter
	body      *eofBody
	wait      time.Duration
	bodyless  bool
	committed bool
}

// commit runs once, before the status line is fixed.
func (w *unreadBodyWriter) commit(status int) {
	if w.committed || status < http.StatusOK {
		return
	}
	w.committed = true
	if atomic.LoadInt32(&w.body.eof) != 0 || (!w.bodyless && status < http.StatusBadRequest) {
		return
	}
	w.Header().Set("Connection", "close")
	// A writer with no deadline support still sends the reply at once.
	_ = http.NewResponseController(w.ResponseWriter).SetReadDeadline(time.Now().Add(w.wait))
}

func (w *unreadBodyWriter) WriteHeader(status int) {
	w.commit(status)
	w.ResponseWriter.WriteHeader(status)
}

func (w *unreadBodyWriter) Write(p []byte) (int, error) {
	w.commit(http.StatusOK)
	return w.ResponseWriter.Write(p)
}

// Flush keeps streaming: the root package asserts http.Flusher.
func (w *unreadBodyWriter) Flush() {
	w.commit(http.StatusOK)
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the connection.
func (w *unreadBodyWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
