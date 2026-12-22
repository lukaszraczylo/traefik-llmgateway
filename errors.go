package traefikllmgateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime/debug"
	"strconv"
)

// statusTrackingWriter wraps an http.ResponseWriter to record whether a
// response has already been committed (header written, or body bytes
// written under the net/http implicit-200 rule). recoverPanic uses this to
// avoid writing a second, conflicting response after a handler panics
// mid-stream. Flush delegates to the underlying http.Flusher when present —
// later tasks' SSE streaming depends on Flush passing through.
type statusTrackingWriter struct {
	http.ResponseWriter
	// sseError, when set, writes a mid-stream failure in the route's own SSE
	// error shape instead of the OpenAI one.
	sseError func(msg string)
	// writeErr is the first failed write to the client.
	writeErr error
	// finish is the finish reason that was written to the client, "" before that.
	finish      string
	wroteHeader bool
}

// WriteHeader records that the response was committed, then delegates.
func (w *statusTrackingWriter) WriteHeader(status int) {
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(status)
}

// Write records an implicit header commit if none happened yet, then
// delegates.
func (w *statusTrackingWriter) Write(b []byte) (int, error) {
	w.wroteHeader = true
	n, err := w.ResponseWriter.Write(b)
	if err != nil && w.writeErr == nil {
		w.writeErr = err
	}
	// After one failed write the client has a gap, so a later finish reason did not reach it.
	if w.writeErr == nil {
		if reason := sentFinishReason(b); reason != "" {
			w.finish = reason
		}
	}
	return n, err
}

// clientError returns err, or a client cancel when a write to the client
// failed: the attempt then says nothing about the provider.
func (w *statusTrackingWriter) clientError(err error) error {
	if w.writeErr == nil {
		return err
	}
	return fmt.Errorf("%w: client write: %w", context.Canceled, w.writeErr)
}

// Flush delegates to the underlying ResponseWriter's Flush when it
// implements http.Flusher, and is a no-op otherwise.
func (w *statusTrackingWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// writeOAIError writes an OpenAI-compatible error envelope:
// {"error":{"message":...,"type":...,"code":...}}. code is a JSON string —
// OpenAI-compatible SDKs expect string-or-null, not an integer.
func writeOAIError(w http.ResponseWriter, status int, errType, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": errType, "code": strconv.Itoa(status)},
	})
}

// recoverPanic recovers a panic from a handler and logs it. It writes a 500
// error envelope only if the response has not already been committed — a
// handler that panics after writing headers or body bytes (mid-stream) must
// not get a second, conflicting response appended.
func recoverPanic(w *statusTrackingWriter, g *Gateway) {
	if rec := recover(); rec != nil {
		g.errorf("panic recovered: %v\n%s", rec, debug.Stack())
		if w.wroteHeader {
			return
		}
		writeOAIError(w, http.StatusInternalServerError, "server_error", "internal error")
	}
}

var stopReasonKey = []byte(`"stop_reason":`)

// sentFinishReason returns the last finish_reason or stop_reason with a value in bytes for the
// client. Text inside a JSON string has escaped quotes, so it does not match.
func sentFinishReason(b []byte) string {
	out := ""
	keys := [][]byte{finishKey, stopReasonKey}
	for i := 0; i < len(keys); i++ {
		from := 0
		for {
			at := bytes.Index(b[from:], keys[i])
			if at < 0 {
				break
			}
			from += at + len(keys[i])
			at = skipJSONSpace(b, from)
			if at >= len(b) || b[at] != '"' {
				continue
			}
			if end := bytes.IndexByte(b[at+1:], '"'); end > 0 {
				out = string(b[at+1 : at+1+end])
			}
		}
	}
	return out
}

// chatFinishReason maps a finish or stop reason of either client format to the chat one.
func chatFinishReason(reason string) string {
	if reason == finishReasonLength || reason == finishReasonContentFilter {
		return reason
	}
	return anthropicFinishReason(reason)
}
