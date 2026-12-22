package traefikllmgateway

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	maxRequestIDLen   = 128
	requestIDBytes    = 16
	upstreamIDHeader  = "X-Upstream-Request-Id"
	requestIDAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.:"
)

// validRequestID bounds what a client can put into a log line, an event and a response header.
func validRequestID(s string) bool {
	if s == "" || len(s) > maxRequestIDLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(requestIDAlphabet, s[i]) < 0 {
			return false
		}
	}
	return true
}

func newRequestID() string {
	var b [requestIDBytes]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "t" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b[:])
}

// requestIDFor returns the client's id when it is safe to repeat, else a new one.
func requestIDFor(r *http.Request, header string) string {
	if v := r.Header.Get(header); validRequestID(v) {
		return v
	}
	return newRequestID()
}

// keepRequestID runs after a relayed response's headers replaced the gateway's: the gateway id
// stays in header, and the upstream's own id moves aside so that a support ticket can name it.
func keepRequestID(h http.Header, header, id string) {
	if header == "" || id == "" {
		return
	}
	if theirs := h.Get(header); theirs != "" && theirs != id {
		h.Set(upstreamIDHeader, theirs)
	}
	h.Set(header, id)
}
