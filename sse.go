package traefikllmgateway

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
)

// sseScannerInitialBufSize is bufio.Scanner's starting token buffer for
// readSSE. It grows on demand up to sseScannerMaxLineSize.
const sseScannerInitialBufSize = 4 * 1024

// sseScannerMaxLineSize caps one field line. It is generous because an event
// can carry a base64 image; a longer line fails with bufio.ErrTooLong.
const sseScannerMaxLineSize = 4 * 1024 * 1024

// sseMaxEventBytes caps the data of one event across all its "data:" lines. The
// line cap does not bound this: an upstream that sends many short lines and
// never a blank one would grow the shared Traefik process without limit.
const sseMaxEventBytes = 8 * 1024 * 1024

// sseDataLineOverhead is what each line costs besides its payload: the joining
// "\n" and the 16-byte string header.
const sseDataLineOverhead = 1 + 16

// errSSEEventTooLarge is returned by readSSE when one event exceeds
// sseMaxEventBytes.
var errSSEEventTooLarge = errors.New("llmgateway: sse event data exceeded the maximum accumulated size")

// sseDataPrefix is the "data:" field prefix sseWriter writes before every
// event payload, per the text/event-stream wire format.
const sseDataPrefix = "data: "

// sseBOM: some proxies add a BOM at stream start, which would hide the first
// "data:" field. readSSE removes it.
const sseBOM = "\ufeff"

// sseEvent is one parsed text/event-stream event: its "event:" field
// (empty when the stream omits it) and its "data:" field, with multi-line
// data joined by "\n" per the SSE spec.
type sseEvent struct {
	event string
	data  []byte
}

// scanSSELines returns a split function that ends lines at CRLF, LF or a lone
// CR, as the EventSource specification does; bufio.ScanLines ignores a lone CR.
// A CR at the buffer end waits for more input, so a split CRLF is one
// terminator. It holds state: one per scanner.
func scanSSELines() bufio.SplitFunc {
	// scanned counts the bytes at the start of data that hold no line ending. Without
	// it, a long line that arrives in small reads is searched again on every read.
	scanned := 0
	return func(data []byte, atEOF bool) (int, []byte, error) {
		if atEOF && len(data) == 0 {
			return 0, nil, nil
		}
		i := bytes.IndexAny(data[scanned:], "\r\n")
		if i < 0 {
			if atEOF {
				scanned = 0
				return len(data), data, nil
			}
			scanned = len(data)
			return 0, nil, nil
		}
		i += scanned
		if data[i] == '\r' && i+1 == len(data) && !atEOF {
			scanned = i
			return 0, nil, nil
		}
		scanned = 0
		if data[i] == '\r' && i+1 < len(data) && data[i+1] == '\n' {
			return i + 2, data[:i], nil
		}
		return i + 1, data[:i], nil
	}
}

// readSSE calls fn once per event of a text/event-stream body. "data:" lines
// join with "\n"; comments, "id:" and "retry:" are ignored; an event without
// data is not dispatched. It stops at fn's first error and returns it.
//
// Unlike the specification, a pending event at EOF is dispatched; treat it as
// possibly incomplete. An over-long line returns bufio.ErrTooLong.
func readSSE(r io.Reader, fn func(sseEvent) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, sseScannerInitialBufSize), sseScannerMaxLineSize)
	scanner.Split(scanSSELines())

	var (
		event     string
		dataLines []string
		hasData   bool
		dataBytes int
	)
	firstLine := true

	// dispatch fires fn only when there is data, and always resets the fields.
	dispatch := func() error {
		joined := strings.Join(dataLines, "\n")
		fire := hasData && joined != ""
		ev := sseEvent{event: event, data: []byte(joined)}
		// Three separate assignments: Yaegi panics on a multi-value assignment
		// mixing a string, a nil slice and a bool.
		event = ""
		dataLines = dataLines[:0]
		hasData = false
		dataBytes = 0
		if !fire {
			return nil
		}
		return fn(ev)
	}

	for scanner.Scan() {
		line := scanner.Text()
		if firstLine {
			firstLine = false
			line = strings.TrimPrefix(line, sseBOM)
		}
		if line == "" {
			if err := dispatch(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue // comment line, per the SSE spec
		}

		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			event = value
		case "data":
			// Count before appending, so the cap bounds what is held, empty
			// lines included.
			dataBytes += len(value) + sseDataLineOverhead
			if dataBytes > sseMaxEventBytes {
				return errSSEEventTooLarge
			}
			dataLines = append(dataLines, value)
			hasData = true
		case "id", "retry":
			// recognized fields, intentionally ignored
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return dispatch()
}

// sseWriter writes Server-Sent Events, flushing after each one.
type sseWriter struct {
	w http.ResponseWriter
	f http.Flusher
}

// newSSEWriter sets the SSE headers, including X-Accel-Buffering: no for a
// proxy in front.
//
// Under Traefik's Yaegi the Flusher assertion always fails, because Yaegi
// passes the ResponseWriter with only its three methods (traefik/yaegi#1600,
// traefik/traefik#10269). Streams then arrive in one batch when the handler
// returns; compiled Go streams correctly.
func newSSEWriter(w http.ResponseWriter) *sseWriter {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")

	f, _ := w.(http.Flusher)
	return &sseWriter{w: w, f: f}
}

// splitSSELines splits on the same terminators as scanSSELines, and drops them.
func splitSSELines(b []byte) [][]byte {
	var lines [][]byte
	for {
		i := bytes.IndexAny(b, "\r\n")
		if i < 0 {
			return append(lines, b)
		}
		lines = append(lines, b[:i])
		if b[i] == '\r' && i+1 < len(b) && b[i+1] == '\n' {
			i++
		}
		b = b[i+1:]
	}
}

// writeData writes b as one data event in a single Write. Each line of b gets
// its own "data: " prefix, so an upstream payload with CR or LF cannot end the
// frame and inject a second event. Keep the splitting on all three terminators.
func (s *sseWriter) writeData(b []byte) error {
	var buf []byte
	if !bytes.ContainsAny(b, "\r\n") {
		buf = make([]byte, 0, len(sseDataPrefix)+len(b)+2)
		buf = append(buf, sseDataPrefix...)
		buf = append(buf, b...)
		buf = append(buf, '\n')
	} else {
		lines := splitSSELines(b)
		buf = make([]byte, 0, len(b)+len(lines)*len(sseDataPrefix)+1)
		for _, line := range lines {
			buf = append(buf, sseDataPrefix...)
			buf = append(buf, line...)
			buf = append(buf, '\n')
		}
	}
	buf = append(buf, '\n')

	if _, err := s.w.Write(buf); err != nil {
		return err
	}
	if s.f != nil {
		s.f.Flush()
	}
	return nil
}

// writeDone writes "data: [DONE]" and flushes. Errors are ignored: it is the
// last write.
func (s *sseWriter) writeDone() {
	_, _ = s.w.Write([]byte(sseDataPrefix + "[DONE]\n\n"))
	if s.f != nil {
		s.f.Flush()
	}
}

// flushWriter flushes after every Write, so a proxied stream arrives
// incrementally.
type flushWriter struct {
	w io.Writer
	f http.Flusher
	// err is the first failed write, which tells it from a failed read in io.Copy.
	err error
}

// newFlushWriter wraps w and checks once for http.Flusher.
func newFlushWriter(w io.Writer) *flushWriter {
	f, _ := w.(http.Flusher)
	return &flushWriter{w: w, f: f}
}

// Write delegates to the wrapped io.Writer, then flushes when f is
// non-nil.
func (fw *flushWriter) Write(b []byte) (int, error) {
	n, err := fw.w.Write(b)
	if err != nil && fw.err == nil {
		fw.err = err
	}
	if fw.f != nil {
		fw.f.Flush()
	}
	return n, err
}
