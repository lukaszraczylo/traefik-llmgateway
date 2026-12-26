package traefikllmgateway

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	rejectDrainTestWait = 200 * time.Millisecond
	rejectPatience      = 5 * time.Second
)

func rejectServer(t *testing.T, next http.Handler) string {
	t.Helper()
	srv := httptest.NewServer(BoundUnreadBody(next, rejectDrainTestWait))
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	return srv.Listener.Addr().String()
}

func rejectGateway(t *testing.T) http.Handler {
	t.Helper()
	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{"openai": {Type: "openai", APIKey: "k", Models: []string{"m"}}}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{{Name: "a", Group: "default", APIKey: "sk-a"}}}
	h, err := New(context.Background(), http.NotFoundHandler(), cfg, "llmgw")
	require.NoError(t, err)
	return h
}

func dialReject(t *testing.T, addr string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.SetDeadline(time.Now().Add(rejectPatience)))
	return c, bufio.NewReader(c)
}

// exchange sends raw and nothing more, then returns the status once the server
// has answered and closed the connection.
func exchange(t *testing.T, addr, raw string) int {
	t.Helper()
	c, br := dialReject(t, addr)
	_, err := io.WriteString(c, raw)
	require.NoError(t, err)
	res, err := http.ReadResponse(br, nil)
	require.NoError(t, err, "no reply")
	defer func() { _ = res.Body.Close() }()
	_, err = io.Copy(io.Discard, res.Body)
	require.NoError(t, err)
	_, err = br.ReadByte()
	require.Error(t, err, "connection still open")
	require.False(t, errors.Is(err, os.ErrDeadlineExceeded), "connection still open")
	return res.StatusCode
}

func TestUnsentBodyIsAnsweredAndReleased(t *testing.T) {
	gw := rejectGateway(t)
	mux := http.NewServeMux()
	mux.Handle("/", gw)
	mux.HandleFunc("/silent", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/ok", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	addr := rejectServer(t, mux)

	const length = "Content-Length: 1000\r\n"
	cases := []struct {
		name, line, headers string
		want                int
	}{
		{"unauthorized", "POST /v1/chat/completions", length, http.StatusUnauthorized},
		{"unauthorized anthropic", "POST /v1/messages", length, http.StatusUnauthorized},
		{"chunked", "POST /v1/chat/completions", "Transfer-Encoding: chunked\r\n", http.StatusUnauthorized},
		{"expect continue", "POST /v1/chat/completions", length + "Expect: 100-continue\r\n", http.StatusUnauthorized},
		{"unknown route", "POST /nope/v1/x", length, http.StatusNotFound},
		{"wrong method", "PUT /mcp", length, http.StatusMethodNotAllowed},
		{"models", "GET /v1/models", length, http.StatusUnauthorized},
		{"successful GET", "GET /ok", length, http.StatusOK},
		{"handler writes nothing", "GET /silent", length, http.StatusOK},
		{"huge declared", "POST /v1/chat/completions", "Content-Length: 10000000\r\n", http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf("%s HTTP/1.1\r\nHost: x\r\n%s\r\n", tc.line, tc.headers)
			assert.Equal(t, tc.want, exchange(t, addr, raw))
		})
	}
}

// A client that sends its whole body before it reads must still get the refusal.
func TestRefusalReachesAClientThatStillSends(t *testing.T) {
	addr := rejectServer(t, rejectGateway(t))
	body := strings.Repeat("x", 100<<10)
	raw := fmt.Sprintf("POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	assert.Equal(t, http.StatusUnauthorized, exchange(t, addr, raw))
}

func TestBodylessRefusalKeepsTheConnection(t *testing.T) {
	c, br := dialReject(t, rejectServer(t, rejectGateway(t)))
	for range 2 {
		_, err := io.WriteString(c, "GET /v1/models HTTP/1.1\r\nHost: x\r\n\r\n")
		require.NoError(t, err)
		res, err := http.ReadResponse(br, nil)
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, res.Body)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		assert.False(t, res.Close)
	}
}

// An upload that the handler reads, and a success answered before the body ends, keep their time.
func TestSlowUploadOutlivesTheDrainWait(t *testing.T) {
	readFirst := func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write(b)
	}
	answerFirst := func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.EnableFullDuplex(); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		if err := rc.Flush(); err != nil {
			return
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		_, _ = w.Write(b)
	}
	cases := []struct {
		handler http.HandlerFunc
		name    string
	}{
		{readFirst, "body read before the reply"},
		{answerFirst, "success before the body ends"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr := rejectServer(t, tc.handler)
			pr, pw := io.Pipe()
			go func() {
				for _, part := range []string{"one ", "two ", "three"} {
					time.Sleep(rejectDrainTestWait)
					_, _ = io.WriteString(pw, part)
				}
				_ = pw.Close()
			}()
			res, err := http.Post("http://"+addr+"/x", "text/plain", pr)
			require.NoError(t, err)
			defer func() { _ = res.Body.Close() }()
			b, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, res.StatusCode)
			assert.Equal(t, "one two three", string(b))
		})
	}
}
