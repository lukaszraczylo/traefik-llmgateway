package traefikllmgateway

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// LPUSH is a mutating command: a pipeline with it must not be resent after a reply was lost, or an
// event is pushed twice.
func TestPipelineMutates_LPUSH(t *testing.T) {
	cases := []struct {
		name string
		cmds [][]string
		want bool
	}{
		{name: "LPUSH alone", cmds: [][]string{{"LPUSH", "llmgw:events", "{}"}}, want: true},
		{name: "LPUSH+LTRIM (events.go's own pipeline)", cmds: [][]string{{"LPUSH", "k", "v"}, {"LTRIM", "k", "0", "199"}}, want: true},
		{name: "INCRBY still mutates", cmds: [][]string{{"INCRBY", "k", "1"}}, want: true},
		{name: "INCRBYFLOAT still mutates", cmds: [][]string{{"INCRBYFLOAT", "k", "1.5"}}, want: true},
		{name: "read-only GET/LRANGE does not mutate", cmds: [][]string{{"GET", "k"}, {"LRANGE", "llmgw:events", "0", "49"}}, want: false},
		{name: "empty pipeline does not mutate", cmds: nil, want: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := pipelineMutates(c.cmds); got != c.want {
				t.Errorf("pipelineMutates(%v) = %v, want %v", c.cmds, got, c.want)
			}
		})
	}
}

func encodeCommand(args []string) string {
	return string(encodeCommands([][]string{args}))
}

func TestEncodeCommand(t *testing.T) {
	cases := []struct {
		name string
		want string
		args []string
	}{
		{name: "single arg", args: []string{"GET"}, want: "*1\r\n$3\r\nGET\r\n"},
		{name: "multiple args", args: []string{"SET", "k", "v"}, want: "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$1\r\nv\r\n"},
		{name: "empty arg", args: []string{"SELECT", ""}, want: "*2\r\n$6\r\nSELECT\r\n$0\r\n\r\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := encodeCommand(c.args); got != c.want {
				t.Errorf("encodeCommand(%v) = %q, want %q", c.args, got, c.want)
			}
		})
	}
}

// referenceEncodeCommand is a plain fmt implementation, the byte-for-byte oracle for encodeCommands.
func referenceEncodeCommand(args []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	return b.String()
}

func TestEncodeCommands_MatchesReference(t *testing.T) {
	hundredK := strings.Repeat("x", 100000)
	cases := []struct {
		name string
		cmds [][]string
	}{
		{name: "one command", cmds: [][]string{{"GET", "k"}}},
		{name: "pipeline of several commands", cmds: [][]string{
			{"SET", "k", "v"},
			{"GET", "k"},
			{"EXPIRE", "k", "10"},
		}},
		{name: "empty string arg", cmds: [][]string{{"SET", "k", ""}}},
		{name: "command with zero args", cmds: [][]string{{}}},
		{name: "zero commands", cmds: nil},
		{name: "binary arg with CRLF, NUL and invalid UTF-8 bytes", cmds: [][]string{{"SET", "k", "a\r\nb\x00c\xff\x80"}}},
		{name: "100000 byte arg (multi-digit length)", cmds: [][]string{{"SET", "k", hundredK}}},
		{name: "arg length crosses 9 to 10 bytes", cmds: [][]string{
			{"SET", "k", strings.Repeat("a", 9)},
			{"SET", "k", strings.Repeat("a", 10)},
		}},
		{name: "arg length crosses 99 to 100 bytes", cmds: [][]string{
			{"SET", "k", strings.Repeat("a", 99)},
			{"SET", "k", strings.Repeat("a", 100)},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var want strings.Builder
			for _, args := range c.cmds {
				want.WriteString(referenceEncodeCommand(args))
			}

			got := encodeCommands(c.cmds)

			assert.Equal(t, want.String(), string(got))
		})
	}
}

// The 3-argument fast path reads only args[0..2], so a 4-argument command routed to it loses an
// argument.
func TestEncodeCommands_ArityBoundary(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{name: "2 args, below the fast path", args: []string{"GET", "k"}},
		{name: "3 args, the fast path itself", args: []string{"INCRBY", "k", "5"}},
		{name: "4 args, just above the fast path", args: []string{"HSET", "k", "f", "v"}},
		{name: "5 args, well above the fast path", args: []string{"MSET", "k1", "v1", "k2", "v2"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			want := referenceEncodeCommand(c.args)
			got := string(encodeCommands([][]string{c.args}))
			assert.Equal(t, want, got)
		})
	}
}

// Depth 0 is a top-level reply.
func TestDecodeReply(t *testing.T) {
	t.Run("simple string", func(t *testing.T) {
		v, err := decodeReply(newReader("+OK\r\n"), 0)
		if err != nil {
			t.Fatalf("decodeReply: %v", err)
		}
		if v != "OK" {
			t.Errorf("v = %#v, want %q", v, "OK")
		}
	})

	t.Run("error reply decodes to respErr, not a decode error", func(t *testing.T) {
		v, err := decodeReply(newReader("-ERR wrong number of arguments\r\n"), 0)
		if err != nil {
			t.Fatalf("decodeReply returned an error for a well-formed RESP error reply: %v", err)
		}
		e, ok := v.(respErr)
		if !ok {
			t.Fatalf("v = %#v (%T), want respErr", v, v)
		}
		if e.Error() != "ERR wrong number of arguments" {
			t.Errorf("e.Error() = %q, want %q", e.Error(), "ERR wrong number of arguments")
		}
	})

	t.Run("integer", func(t *testing.T) {
		v, err := decodeReply(newReader(":42\r\n"), 0)
		if err != nil {
			t.Fatalf("decodeReply: %v", err)
		}
		if v != int64(42) {
			t.Errorf("v = %#v, want int64(42)", v)
		}
	})

	t.Run("negative integer", func(t *testing.T) {
		v, err := decodeReply(newReader(":-7\r\n"), 0)
		if err != nil {
			t.Fatalf("decodeReply: %v", err)
		}
		if v != int64(-7) {
			t.Errorf("v = %#v, want int64(-7)", v)
		}
	})

	t.Run("bulk string", func(t *testing.T) {
		v, err := decodeReply(newReader("$5\r\nhello\r\n"), 0)
		if err != nil {
			t.Fatalf("decodeReply: %v", err)
		}
		b, ok := v.([]byte)
		if !ok || !bytes.Equal(b, []byte("hello")) {
			t.Errorf("v = %#v, want []byte(\"hello\")", v)
		}
	})

	t.Run("null bulk (missing key)", func(t *testing.T) {
		v, err := decodeReply(newReader("$-1\r\n"), 0)
		if err != nil {
			t.Fatalf("decodeReply: %v", err)
		}
		if v != nil {
			t.Errorf("v = %#v, want nil", v)
		}
	})

	t.Run("array (flat, not nested)", func(t *testing.T) {
		v, err := decodeReply(newReader("*2\r\n:5\r\n:1\r\n"), 0)
		if err != nil {
			t.Fatalf("decodeReply: %v", err)
		}
		arr, ok := v.([]any)
		if !ok || len(arr) != 2 || arr[0] != int64(5) || arr[1] != int64(1) {
			t.Errorf("v = %#v, want []any{int64(5), int64(1)}", v)
		}
	})

	t.Run("null array", func(t *testing.T) {
		v, err := decodeReply(newReader("*-1\r\n"), 0)
		if err != nil {
			t.Fatalf("decodeReply: %v", err)
		}
		if v != nil {
			t.Errorf("v = %#v, want nil", v)
		}
	})

	t.Run("malformed type byte is a decode error", func(t *testing.T) {
		if _, err := decodeReply(newReader("?nope\r\n"), 0); err == nil {
			t.Fatal("want error for an unknown reply type byte")
		}
	})

	// decodeBulk and decodeArray reject out-of-range lengths before allocating, and decodeBulk checks
	// its CRLF trailer.

	t.Run("oversized bulk length is a protocol error, not a panic", func(t *testing.T) {
		// n+2 overflows int64, so an unchecked make would panic.
		if _, err := decodeReply(newReader("$9223372036854775807\r\n"), 0); err == nil {
			t.Fatal("want an error for a bulk length exceeding respMaxBulkLen")
		}
	})

	t.Run("bulk length just over the cap is a protocol error", func(t *testing.T) {
		if _, err := decodeReply(newReader(fmt.Sprintf("$%d\r\n", respMaxBulkLen+1)), 0); err == nil {
			t.Fatal("want an error for a bulk length one over respMaxBulkLen")
		}
	})

	t.Run("huge array length is a protocol error", func(t *testing.T) {
		if _, err := decodeReply(newReader("*1000000000\r\n"), 0); err == nil {
			t.Fatal("want an error for an array length exceeding respMaxArrayLen")
		}
	})

	t.Run("bulk with wrong trailer is a protocol error", func(t *testing.T) {
		if _, err := decodeReply(newReader("$5\r\nhelloXX"), 0); err == nil {
			t.Fatal("want an error when a bulk reply's trailing bytes are not CRLF")
		}
	})

	t.Run("reply line exceeding the cap is a protocol error, not unbounded buffering", func(t *testing.T) {
		// No CRLF at all: readLine must stop at respMaxLineLen.
		huge := strings.Repeat("x", respMaxLineLen+10)
		if _, err := decodeReply(newReader("+"+huge), 0); err == nil {
			t.Fatal("want an error for a reply line exceeding respMaxLineLen")
		}
	})

	// Nested arrays are rejected, so decodeReply cannot recurse. Arrays are capped at respMaxArrayLen.

	t.Run("array nested two levels is a protocol error, not unbounded recursion", func(t *testing.T) {
		// Unbounded nesting would exhaust the Go stack, which is fatal.
		if _, err := decodeReply(newReader("*1\r\n*1\r\n*1\r\n:1\r\n"), 0); err == nil {
			t.Fatal("want an error for an array nested two levels deep")
		}
	})

	t.Run("HSCAN reply nests one level", func(t *testing.T) {
		v, err := decodeReply(newReader("*2\r\n$1\r\n0\r\n*2\r\n$1\r\nf\r\n$1\r\nv\r\n"), 0)
		if err != nil {
			t.Fatal(err)
		}
		arr := v.([]any)
		if string(arr[0].([]byte)) != "0" || len(arr[1].([]any)) != 2 {
			t.Fatalf("decoded %#v", v)
		}
	})

	t.Run("array length just over the new (1024) cap is a protocol error", func(t *testing.T) {
		if _, err := decodeReply(newReader(fmt.Sprintf("*%d\r\n", respMaxArrayLen+1)), 0); err == nil {
			t.Fatal("want an error for an array length one over respMaxArrayLen")
		}
	})
}

func newReader(s string) *bufio.Reader {
	return bufio.NewReader(strings.NewReader(s))
}

// respStep is one step of a fake server script.
type respStep struct {
	// wantArgs, if non-nil, asserts the next command read equals this
	// exactly before replying.
	wantArgs []string
	// reply is written back verbatim; ignored when closeConn is true.
	reply []byte
	// closeConn drops the connection instead of replying. The next step uses a new connection.
	closeConn bool
}

// runFakeRESPServer runs script in a goroutine and accepts a new connection after each close.
func runFakeRESPServer(t *testing.T, ln net.Listener, script []respStep) {
	t.Helper()
	go func() {
		var conn net.Conn
		var r *bufio.Reader
		for _, step := range script {
			if conn == nil {
				c, err := ln.Accept()
				if err != nil {
					return // listener closed by t.Cleanup; test is finishing
				}
				conn = c
				r = bufio.NewReader(conn)
			}

			args, err := readRESPCommand(r)
			if err != nil {
				t.Errorf("fake RESP server: read command: %v", err)
				return
			}
			if step.wantArgs != nil && !equalStrSlices(args, step.wantArgs) {
				t.Errorf("fake RESP server: got command %v, want %v", args, step.wantArgs)
			}

			if step.closeConn {
				_ = conn.Close()
				conn, r = nil, nil
				continue
			}
			if _, err := conn.Write(step.reply); err != nil {
				t.Errorf("fake RESP server: write reply: %v", err)
				return
			}
		}
	}()
}

func readRESPCommand(r *bufio.Reader) ([]string, error) {
	line, err := readLine(r)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(line, "*") {
		return nil, &strconvLikeError{"want array header, got " + strconv.Quote(line)}
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	args := make([]string, n)
	for i := 0; i < n; i++ {
		lenLine, err := readLine(r)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(lenLine, "$") {
			return nil, &strconvLikeError{"want bulk header, got " + strconv.Quote(lenLine)}
		}
		l, err := strconv.Atoi(lenLine[1:])
		if err != nil {
			return nil, err
		}
		buf := make([]byte, l+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args[i] = string(buf[:l])
	}
	return args, nil
}

type strconvLikeError struct{ msg string }

func (e *strconvLikeError) Error() string { return e.msg }

func equalStrSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func newFakeListener(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

// newHungListener accepts connections and reads, but never replies.
func newHungListener(t *testing.T) net.Listener {
	t.Helper()
	ln := newFakeListener(t)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				buf := make([]byte, 4096)
				for {
					if _, err := c.Read(buf); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return ln
}

// AUTH precedes SELECT, and SELECT is sent even for db 0: a proxy connection may not be on database 0.
func TestRESPClient_ConnectSendsAuthThenSelect(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"AUTH", "pw"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"GET", "missing-key"}, reply: []byte("$-1\r\n")},
	})

	c := newRESPClient(ln.Addr().String(), "pw", 0)
	v, err := c.do("GET", "missing-key")
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if v != nil {
		t.Errorf("v = %#v, want nil (null bulk for a missing key)", v)
	}
}

func TestRESPClient_NoPasswordSkipsAuth(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "3"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"GET", "k"}, reply: []byte("$1\r\nv\r\n")},
	})

	c := newRESPClient(ln.Addr().String(), "", 3)
	v, err := c.do("GET", "k")
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if b, ok := v.([]byte); !ok || string(b) != "v" {
		t.Errorf("v = %#v, want []byte(\"v\")", v)
	}
}

// A connection dropped before the reply is retried once, with a new handshake.
func TestRESPClient_ReconnectsOnceOnMidCommandClose(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"GET", "k"}, closeConn: true},
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"GET", "k"}, reply: []byte("$2\r\nv2\r\n")},
	})

	c := newRESPClient(ln.Addr().String(), "", 0)
	v, err := c.do("GET", "k")
	if err != nil {
		t.Fatalf("do: %v (want the client to reconnect once and succeed)", err)
	}
	if b, ok := v.([]byte); !ok || string(b) != "v2" {
		t.Errorf("v = %#v, want []byte(\"v2\")", v)
	}
}

// A write to a half-closed pooled connection can succeed, so a stale connection shows as a read with
// zero reply bytes. That must retry, or every idle close trips the store-down latch.
func TestRESPClient_Pipeline_RetriesIncrByOnStaleConnZeroReplyBytes(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		// The server reads INCRBY and closes without a reply byte.
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "k", "1"}, closeConn: true},
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "k", "1"}, reply: []byte(":1\r\n")},
	})

	c := newRESPClient(ln.Addr().String(), "", 0)
	replies, err := c.pipeline([][]string{{"INCRBY", "k", "1"}})
	if err != nil {
		t.Fatalf("pipeline: %v (want the client to retry a zero-reply-bytes failure, even for a mutating command)", err)
	}
	if len(replies) != 1 || replies[0] != int64(1) {
		t.Errorf("replies = %#v, want [int64(1)]", replies)
	}
}

// After any reply byte was read, the server may have applied INCRBY, so there is no retry: a resend
// double-counts. The server closes its listener on accept, so a wrong retry fails with "connection
// refused" and not the "read reply 2/2" error.
func TestRESPClient_Pipeline_DoesNotRetryIncrByAfterReplyBytesRead(t *testing.T) {
	ln := newFakeListener(t)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		_ = ln.Close() // no further connections accepted, from here on
		defer func() { _ = conn.Close() }()

		r := bufio.NewReader(conn)
		if args, err := readRESPCommand(r); err != nil || !equalStrSlices(args, []string{"SELECT", "0"}) {
			t.Errorf("fake RESP server: SELECT: args=%v err=%v", args, err)
			return
		}
		if _, err := conn.Write([]byte("+OK\r\n")); err != nil {
			t.Errorf("fake RESP server: write SELECT reply: %v", err)
			return
		}
		if args, err := readRESPCommand(r); err != nil || !equalStrSlices(args, []string{"INCRBY", "k", "1"}) {
			t.Errorf("fake RESP server: INCRBY: args=%v err=%v", args, err)
			return
		}
		if args, err := readRESPCommand(r); err != nil || !equalStrSlices(args, []string{"EXPIRE", "k", "60"}) {
			t.Errorf("fake RESP server: EXPIRE: args=%v err=%v", args, err)
			return
		}
		// INCRBY is answered, then the connection drops before the EXPIRE reply.
		if _, err := conn.Write([]byte(":1\r\n")); err != nil {
			t.Errorf("fake RESP server: write INCRBY reply: %v", err)
			return
		}
	}()

	c := newRESPClient(ln.Addr().String(), "", 0)
	_, err := c.pipeline([][]string{{"INCRBY", "k", "1"}, {"EXPIRE", "k", "60"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read reply 2/2",
		"pipeline retried an INCRBY+EXPIRE pipeline after INCRBY's own reply bytes were already read (double-apply risk) instead of surfacing the first attempt's own error")
}

func TestRESPClient_ReconnectFailsTwice_ReturnsError(t *testing.T) {
	ln := newFakeListener(t)
	deadAddr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	} // nothing listens at deadAddr from here on

	c := newRESPClient(deadAddr, "", 0)
	if _, err := c.do("GET", "k"); err == nil {
		t.Fatal("want an error dialing a dead address")
	}
}

// A server that never replies is bounded by respCallTimeout. A timeout is not retried.
func TestRESPClient_HungServer_BoundedByCallDeadline(t *testing.T) {
	ln := newHungListener(t)
	c := newRESPClient(ln.Addr().String(), "", 0)

	start := time.Now()
	_, err := c.do("GET", "k")
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("want an error from a server that never replies")
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("elapsed = %v, want < 3s (one bounded call deadline, no retry-doubling on timeout)", elapsed)
	}
}

// --- setEx and getBytes ---

// EX takes whole seconds, so a fraction rounds up.
func TestRESPClient_SetEx_SendsSETWithEXAndWholeSeconds(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"SET", "llmgw:cache:abc", "hello", "EX", "5"}, reply: []byte("+OK\r\n")},
	})

	c := newRESPClient(ln.Addr().String(), "", 0)
	if err := c.setEx("llmgw:cache:abc", []byte("hello"), 4500*time.Millisecond); err != nil {
		t.Fatalf("setEx: %v", err)
	}
}

// EX 0 would delete the key at once.
func TestRESPClient_SetEx_FloorsSubSecondTTLAtOneSecond(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"SET", "k", "v", "EX", "1"}, reply: []byte("+OK\r\n")},
	})

	c := newRESPClient(ln.Addr().String(), "", 0)
	if err := c.setEx("k", []byte("v"), 200*time.Millisecond); err != nil {
		t.Fatalf("setEx: %v", err)
	}
}

func TestRESPClient_SetEx_ServerErrorReplyIsReturned(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"SET", "k", "v", "EX", "5"}, reply: []byte("-ERR oom\r\n")},
	})

	c := newRESPClient(ln.Addr().String(), "", 0)
	if err := c.setEx("k", []byte("v"), 5*time.Second); err == nil {
		t.Fatal("want an error for a RESP error reply to SET")
	}
}

// setEx builds its payload by hand, so compare the raw bytes: a parsed check does not catch a wrong
// length field. A preset fakeConn skips the handshake.
func TestRESPClient_SetEx_WireBytesMatchReference(t *testing.T) {
	cases := []struct {
		name string
		key  string
		val  []byte
		ttl  time.Duration
	}{
		{name: "small ASCII value", key: "k", val: []byte("hello"), ttl: 5 * time.Second},
		{name: "binary value with CRLF, NUL and non-UTF8 bytes", key: "k", val: []byte("a\r\nb\x00c\xff\x80"), ttl: 5 * time.Second},
		{name: "100000 byte value", key: "k", val: bytes.Repeat([]byte("x"), 100000), ttl: 5 * time.Second},
		{name: "ttl rounds 1500ms up to 2s", key: "k", val: []byte("v"), ttl: 1500 * time.Millisecond},
		{name: "ttl floors 0 up to 1s", key: "k", val: []byte("v"), ttl: 0},
		{name: "multi-digit ttl (default 5m cache TTL)", key: "k", val: []byte("v"), ttl: 300 * time.Second},
		{name: "key with CRLF, NUL, 0xff and a literal %s", key: "k\r\n\x00\xff%s", val: []byte("v"), ttl: 5 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ttlSeconds := int64(c.ttl / time.Second)
			if c.ttl%time.Second != 0 {
				ttlSeconds++
			}
			if ttlSeconds < 1 {
				ttlSeconds = 1
			}
			want := referenceEncodeCommand([]string{"SET", c.key, string(c.val), "EX", strconv.FormatInt(ttlSeconds, 10)})

			var written []byte
			client := &respClient{free: make(chan *respConn, 1)}
			client.free <- &respConn{
				conn: fakeConn{written: &written},
				r:    bufio.NewReader(strings.NewReader("+OK\r\n")),
			}

			require.NoError(t, client.setEx(c.key, c.val, c.ttl))
			assert.Equal(t, want, string(written))
		})
	}
}

func TestRESPClient_GetBytes_HitReturnsBody(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"GET", "k"}, reply: []byte("$5\r\nhello\r\n")},
	})

	c := newRESPClient(ln.Addr().String(), "", 0)
	b, found, err := c.getBytes("k")
	if err != nil {
		t.Fatalf("getBytes: %v", err)
	}
	if !found {
		t.Fatal("found = false, want true")
	}
	if string(b) != "hello" {
		t.Errorf("b = %q, want %q", b, "hello")
	}
}

func TestRESPClient_GetBytes_MissReturnsFoundFalse(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"GET", "missing"}, reply: []byte("$-1\r\n")},
	})

	c := newRESPClient(ln.Addr().String(), "", 0)
	b, found, err := c.getBytes("missing")
	if err != nil {
		t.Fatalf("getBytes: %v", err)
	}
	if found {
		t.Fatal("found = true, want false for a null bulk reply")
	}
	if b != nil {
		t.Errorf("b = %#v, want nil", b)
	}
}

func TestRESPClient_GetBytes_ServerErrorReplyIsReturned(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"GET", "k"}, reply: []byte("-ERR busy\r\n")},
	})

	c := newRESPClient(ln.Addr().String(), "", 0)
	if _, _, err := c.getBytes("k"); err == nil {
		t.Fatal("want an error for a RESP error reply to GET")
	}
}

// The response cache turns this error into a miss.
func TestRESPClient_GetBytes_DownServer_ReturnsError(t *testing.T) {
	ln := newFakeListener(t)
	deadAddr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	c := newRESPClient(deadAddr, "", 0)
	if _, _, err := c.getBytes("k"); err == nil {
		t.Fatal("want an error dialing a dead address")
	}
}

// --- fakeConn: a net.Conn that fails on command and records writes ---

type fakeAddr struct{}

func (fakeAddr) Network() string { return "fake" }
func (fakeAddr) String() string  { return "fake" }

// fakeConn returns writeErr and setDeadlineErr when set, and appends writes to written when non-nil.
type fakeConn struct {
	writeErr       error
	setDeadlineErr error
	written        *[]byte
}

func (fakeConn) Read([]byte) (int, error) { return 0, io.EOF }

func (c fakeConn) Write(b []byte) (int, error) {
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	if c.written != nil {
		*c.written = append(*c.written, b...)
	}
	return len(b), nil
}

func (fakeConn) Close() error         { return nil }
func (fakeConn) LocalAddr() net.Addr  { return fakeAddr{} }
func (fakeConn) RemoteAddr() net.Addr { return fakeAddr{} }

func (c fakeConn) SetDeadline(time.Time) error {
	if c.setDeadlineErr != nil {
		return c.setDeadlineErr
	}
	return nil
}

func (fakeConn) SetReadDeadline(time.Time) error  { return nil }
func (fakeConn) SetWriteDeadline(time.Time) error { return nil }

type closeCountingConn struct {
	fakeConn
	count *int
}

func (c *closeCountingConn) Close() error {
	*c.count++
	return c.fakeConn.Close()
}

// --- dialTimeoutFor / respDeadlineExceededErr ---

// dialTimeoutFor gives the smaller of respDialTimeout and the time left.
func TestDialTimeoutFor(t *testing.T) {
	cases := []struct {
		check func(t *testing.T, got time.Duration)
		name  string
		delta time.Duration
	}{
		{
			name:  "deadline farther away than respDialTimeout clamps to respDialTimeout",
			delta: 10 * time.Second,
			check: func(t *testing.T, got time.Duration) {
				assert.Equal(t, respDialTimeout, got)
			},
		},
		{
			name:  "deadline closer than respDialTimeout returns the remaining time",
			delta: 50 * time.Millisecond,
			check: func(t *testing.T, got time.Duration) {
				assert.Greater(t, got, time.Duration(0))
				assert.Less(t, got, respDialTimeout)
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.check(t, dialTimeoutFor(time.Now().Add(c.delta)))
		})
	}
}

// pipeline's isTimeout check must treat an elapsed deadline as a timeout.
func TestRespDeadlineExceededErr(t *testing.T) {
	var err respDeadlineExceededErr
	assert.Equal(t, "resp: call deadline already elapsed", err.Error())
	assert.True(t, err.Timeout())
	assert.True(t, err.Temporary())
}

// --- error branches that need a preset connection ---

// A failed SetDeadline on a reused connection, and a deadline that elapsed before the dial.
func TestRESPClient_EnsureConnOn_Errors(t *testing.T) {
	cases := []struct {
		deadline        time.Time
		pc              func() *respConn
		name            string
		addr            string
		wantErrContains string
	}{
		{
			name: "reused connection: SetDeadline failure surfaces",
			pc: func() *respConn {
				return &respConn{conn: fakeConn{setDeadlineErr: errors.New("stub: set deadline failed")}}
			},
			deadline:        time.Now().Add(time.Second),
			wantErrContains: "set deadline",
		},
		{
			name:            "no connection yet: an already-elapsed deadline never dials",
			pc:              func() *respConn { return &respConn{} },
			addr:            "127.0.0.1:1",
			deadline:        time.Now().Add(-time.Second),
			wantErrContains: "call deadline already elapsed",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client := &respClient{addr: c.addr}
			err := client.ensureConnOn(c.pc(), c.deadline)
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.wantErrContains)
		})
	}
}

// A refused write on a connected socket, in attemptEncodedOn and in handshakeOn.
func TestRESPClient_WriteError_BrokenPipe(t *testing.T) {
	cases := []struct {
		run             func(c *respClient, pc *respConn) error
		name            string
		wantErrContains string
	}{
		{
			name: "attemptEncodedOn: payload write fails",
			run: func(c *respClient, pc *respConn) error {
				_, _, _, err := c.attemptEncodedOn(pc, encodeCommands([][]string{{"GET", "k"}}), 1, time.Now().Add(time.Second))
				return err
			},
			wantErrContains: "write",
		},
		{
			name: "handshakeOn: AUTH write fails",
			run: func(c *respClient, pc *respConn) error {
				return c.handshakeOn(pc, "AUTH", "pw")
			},
			wantErrContains: "AUTH",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client := &respClient{}
			pc := &respConn{
				conn: fakeConn{writeErr: errors.New("stub: broken pipe")},
				r:    bufio.NewReader(strings.NewReader("")),
			}
			err := c.run(client, pc)
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.wantErrContains)
		})
	}
}

// An AUTH error reply fails the call. attemptEncodedOn is called directly, because do would retry on a
// connection that the fake server cannot script.
func TestRESPClient_AuthHandshakeFailure_ErrorReplySurfaces(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"AUTH", "wrong-pw"}, reply: []byte("-ERR invalid password\r\n")},
	})

	c := newRESPClient(ln.Addr().String(), "wrong-pw", 0)
	deadline := time.Now().Add(2 * time.Second)
	pc, err := c.acquire(deadline)
	require.NoError(t, err)
	_, _, _, err = c.attemptEncodedOn(pc, encodeCommands([][]string{{"GET", "k"}}), 1, deadline)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AUTH failed")
}

// --- getBatch ---

// A missing key reads as 0. An error reply, a non-bulk reply or a non-integer fails the whole batch.
func TestRESPClient_GetBatch(t *testing.T) {
	cases := []struct {
		name          string
		wantErrSubstr string
		keys          []string
		steps         []respStep
		want          []int64
		wantErr       bool
	}{
		{
			name: "mixed hits and a missing key",
			keys: []string{"a", "b", "c"},
			steps: []respStep{
				{wantArgs: []string{"GET", "a"}, reply: []byte("$3\r\n123\r\n")},
				{wantArgs: []string{"GET", "b"}, reply: []byte("$-1\r\n")},
				{wantArgs: []string{"GET", "c"}, reply: []byte("$3\r\n456\r\n")},
			},
			want: []int64{123, 0, 456},
		},
		{
			name: "a RESP error reply fails the whole batch",
			keys: []string{"a", "b"},
			steps: []respStep{
				{wantArgs: []string{"GET", "a"}, reply: []byte("$1\r\n1\r\n")},
				{wantArgs: []string{"GET", "b"}, reply: []byte("-ERR busy\r\n")},
			},
			wantErr:       true,
			wantErrSubstr: "ERR busy",
		},
		{
			name: "an unexpected reply type fails the whole batch",
			keys: []string{"a"},
			steps: []respStep{
				{wantArgs: []string{"GET", "a"}, reply: []byte(":5\r\n")},
			},
			wantErr:       true,
			wantErrSubstr: "unexpected reply type",
		},
		{
			name: "a non-integer value fails the whole batch",
			keys: []string{"a"},
			steps: []respStep{
				{wantArgs: []string{"GET", "a"}, reply: []byte("$3\r\nabc\r\n")},
			},
			wantErr:       true,
			wantErrSubstr: "non-integer value",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ln := newFakeListener(t)
			steps := append([]respStep{{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")}}, c.steps...)
			runFakeRESPServer(t, ln, steps)

			client := newRESPClient(ln.Addr().String(), "", 0)
			got, err := client.getBatch(c.keys)
			if c.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), c.wantErrSubstr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.want, got)
		})
	}
}

// --- connection pool: one connection limits throughput under Yaegi ---

func TestDefaultRespPoolSize_ClampsToRange(t *testing.T) {
	got := defaultRespPoolSize()
	if got < respPoolMin || got > respPoolMax {
		t.Errorf("defaultRespPoolSize() = %d, want in [%d, %d]", got, respPoolMin, respPoolMax)
	}
}

func TestClampPoolSize(t *testing.T) {
	cases := []struct {
		name string
		n    int
		want int
	}{
		{name: "below min clamps up", n: 1, want: respPoolMin},
		{name: "zero clamps up", n: 0, want: respPoolMin},
		{name: "negative clamps up", n: -3, want: respPoolMin},
		{name: "above max clamps down", n: 64, want: respPoolMax},
		{name: "exactly min passes through", n: respPoolMin, want: respPoolMin},
		{name: "exactly max passes through", n: respPoolMax, want: respPoolMax},
		{name: "inside range passes through unchanged", n: 6, want: 6},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := clampPoolSize(c.n); got != c.want {
				t.Errorf("clampPoolSize(%d) = %d, want %d", c.n, got, c.want)
			}
		})
	}
}

func TestRESPClient_Acquire_WaitsForASlotThenSucceeds(t *testing.T) {
	c := newRESPClientPool("127.0.0.1:0", "", 0, 1)
	held, err := c.acquire(time.Now().Add(time.Second))
	if err != nil {
		t.Fatalf("acquire (1st): %v", err)
	}

	released := make(chan struct{})
	go func() {
		time.Sleep(20 * time.Millisecond)
		c.free <- held
		close(released)
	}()

	start := time.Now()
	pc, err := c.acquire(time.Now().Add(2 * time.Second))
	elapsed := time.Since(start)
	<-released
	if err != nil {
		t.Fatalf("acquire (2nd, blocking): %v", err)
	}
	if pc != held {
		t.Errorf("acquire (2nd) returned a different slot than the one released, want the same *respConn")
	}
	if elapsed < 15*time.Millisecond {
		t.Errorf("elapsed = %v, want it to have actually waited for the release (~20ms)", elapsed)
	}
	if elapsed >= 2*time.Second {
		t.Errorf("elapsed = %v, want well under the 2s deadline", elapsed)
	}
}

func TestRESPClient_Acquire_TimesOutWhenPoolExhausted(t *testing.T) {
	c := newRESPClientPool("127.0.0.1:0", "", 0, 1)
	if _, err := c.acquire(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("acquire (1st, drains the only slot): %v", err)
	}

	start := time.Now()
	_, err := c.acquire(time.Now().Add(50 * time.Millisecond))
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("want an error: the pool's only slot is held and never released")
	}
	var wantErr respDeadlineExceededErr
	if !errors.As(err, &wantErr) {
		t.Errorf("err = %v (%T), want respDeadlineExceededErr", err, err)
	}
	if elapsed < 40*time.Millisecond || elapsed >= time.Second {
		t.Errorf("elapsed = %v, want roughly the 50ms deadline, not immediate and not unbounded", elapsed)
	}
}

// A poolSize of 0 or less is raised to 1.
func TestNewRESPClientPool_SizesPoolExactly(t *testing.T) {
	cases := []struct {
		name         string
		poolSize     int
		wantPoolSize int
	}{
		{name: "explicit size", poolSize: 3, wantPoolSize: 3},
		{name: "zero clamps to 1", poolSize: 0, wantPoolSize: 1},
		{name: "negative clamps to 1", poolSize: -5, wantPoolSize: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client := newRESPClientPool("127.0.0.1:0", "", 0, c.poolSize)
			if got := len(client.free); got != c.wantPoolSize {
				t.Errorf("len(free) = %d, want %d", got, c.wantPoolSize)
			}
			if got := cap(client.free); got != c.wantPoolSize {
				t.Errorf("cap(free) = %d, want %d", got, c.wantPoolSize)
			}
			pc := <-client.free
			if pc == nil || pc.conn != nil {
				t.Errorf("pool slot = %+v, want a non-nil *respConn with a nil conn (not yet dialled)", pc)
			}
		})
	}
}

// A failed call discards the connection but returns the slot, so the pool never shrinks.
func TestRESPClient_PoolSlotReturnedAfterError(t *testing.T) {
	ln := newFakeListener(t)
	deadAddr := ln.Addr().String()
	require.NoError(t, ln.Close()) // nothing listens at deadAddr from here on

	c := newRESPClientPool(deadAddr, "", 0, 1)
	if _, err := c.do("GET", "k"); err == nil {
		t.Fatal("want an error dialing a dead address")
	}
	if got := len(c.free); got != 1 {
		t.Fatalf("len(free) after a failed call = %d, want 1 (the slot must return to the pool)", got)
	}
}

// The server withholds reply 1 until connection 2 is served, so both calls succeed only on separate
// connections.
func TestRESPClient_PoolServesConcurrentCallersWithoutSerializing(t *testing.T) {
	ln := newFakeListener(t)
	conn1Read := make(chan struct{})

	// Errors here are dropped, because t.Fatal is unsafe from this goroutine. They surface as a do
	// error or a test timeout.
	go func() {
		c1, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		r1 := bufio.NewReader(c1)
		_, _ = readRESPCommand(r1) // SELECT
		_, _ = c1.Write([]byte("+OK\r\n"))
		_, _ = readRESPCommand(r1) // GET
		close(conn1Read)           // conn 1's GET has been read; its reply is withheld

		c2, acceptErr2 := ln.Accept()
		if acceptErr2 != nil {
			return
		}
		r2 := bufio.NewReader(c2)
		_, _ = readRESPCommand(r2) // SELECT
		_, _ = c2.Write([]byte("+OK\r\n"))
		_, _ = readRESPCommand(r2) // GET
		_, _ = c2.Write([]byte("$1\r\n2\r\n"))

		_, _ = c1.Write([]byte("$1\r\n1\r\n")) // release conn 1's reply last
	}()

	c := newRESPClientPool(ln.Addr().String(), "", 0, 2)
	var wg sync.WaitGroup
	results := make([]string, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		v, err := c.do("GET", "a")
		if err != nil {
			t.Errorf("do(a): %v", err)
			return
		}
		results[0] = string(v.([]byte)) //nolint:forcetypeassert // test-controlled reply, always a bulk string
	}()
	go func() {
		defer wg.Done()
		<-conn1Read // wait until conn 1's GET has been read server-side
		v, err := c.do("GET", "b")
		if err != nil {
			t.Errorf("do(b): %v", err)
			return
		}
		results[1] = string(v.([]byte)) //nolint:forcetypeassert // test-controlled reply, always a bulk string
	}()
	wg.Wait()
	// Equal, not ElementsMatch: the results are indexed by caller, and ElementsMatch would pass with
	// swapped replies.
	assert.Equal(t, []string{"1", "2"}, results)
}

func TestRESPClient_Close_DrainsAndClosesIdleConnections(t *testing.T) {
	closed := 0
	c := newRESPClientPool("127.0.0.1:0", "", 0, 3)
	// Wrap each idle connection to record Close.
	for i := 0; i < 3; i++ {
		pc := <-c.free
		pc.conn = &closeCountingConn{count: &closed}
		c.free <- pc
	}

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := len(c.free); got != 0 {
		t.Errorf("len(free) after Close = %d, want 0 (every slot drained)", got)
	}
	if closed != 3 {
		t.Errorf("closed connections = %d, want 3 (every idle slot's connection actually closed)", closed)
	}
}

func TestRESPClient_Close_EmptyPool_ReturnsNilImmediately(t *testing.T) {
	c := newRESPClientPool("127.0.0.1:0", "", 0, 2)
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := len(c.free); got != 0 {
		t.Errorf("len(free) after Close = %d, want 0", got)
	}
}

// A declared bulk length must not be allocated before the payload arrives. Not parallel: it reads the
// process-wide allocation counter.
func TestDecodeBulk_AllocationFollowsBytesReceived(t *testing.T) {
	const slackBytes = 1 << 20
	tests := []struct {
		name     string
		declared int
		payload  int
		wantErr  bool
	}{
		{name: "stalled huge declaration", declared: respMaxBulkLen, payload: 0, wantErr: true},
		{name: "truncated mid payload", declared: respMaxBulkLen, payload: 1 << 20, wantErr: true},
		{name: "small complete reply", declared: 100, payload: 100, wantErr: false},
		{name: "large complete reply", declared: 2 << 20, payload: 2 << 20, wantErr: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wire := strings.Repeat("x", tt.payload)
			if !tt.wantErr {
				wire += "\r\n"
			}
			r := bufio.NewReader(strings.NewReader(wire))
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			got, err := decodeBulk(r, strconv.Itoa(tt.declared))
			runtime.ReadMemStats(&after)
			if (err != nil) != tt.wantErr {
				t.Fatalf("decodeBulk err = %v, wantErr %v", err, tt.wantErr)
			}
			maxAlloc := uint64(4*tt.payload + slackBytes) //nolint:gosec // small non-negative test constants
			if delta := after.TotalAlloc - before.TotalAlloc; delta > maxAlloc {
				t.Errorf("decodeBulk allocated %d bytes for %d received, want <= %d", delta, tt.payload, maxAlloc)
			}
			if !tt.wantErr {
				if b, _ := got.([]byte); len(b) != tt.declared {
					t.Errorf("decoded %d bytes, want %d", len(b), tt.declared)
				}
			}
		})
	}
}

func TestRESPPipelineNotApplied(t *testing.T) {
	incr := [][]string{{"INCRBY", "k", "1"}, {"EXPIRE", "k", "60"}}

	t.Run("dial failure was never written", func(t *testing.T) {
		ln := newFakeListener(t)
		addr := ln.Addr().String()
		_ = ln.Close()
		c := newRESPClient(addr, "", 0)
		_, err := c.pipeline(incr)
		if err == nil {
			t.Fatal("want an error dialing a dead address")
		}
		if !respNotApplied(err) {
			t.Errorf("respNotApplied(%v) = false, want true", err)
		}
	})

	t.Run("reply lost after bytes arrived is ambiguous", func(t *testing.T) {
		ln := newFakeListener(t)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = ln.Close()
			defer func() { _ = conn.Close() }()
			r := bufio.NewReader(conn)
			_, _ = readRESPCommand(r) // SELECT
			_, _ = conn.Write([]byte("+OK\r\n"))
			_, _ = readRESPCommand(r)
			_, _ = readRESPCommand(r)
			_, _ = conn.Write([]byte(":1\r\n"))
		}()
		c := newRESPClient(ln.Addr().String(), "", 0)
		_, err := c.pipeline(incr)
		if err == nil {
			t.Fatal("want an error")
		}
		if respNotApplied(err) {
			t.Errorf("respNotApplied(%v) = true, want false: the INCRBY may have landed", err)
		}
	})

	t.Run("timeout after the write is ambiguous", func(t *testing.T) {
		ln := newFakeListener(t)
		stop := make(chan struct{})
		t.Cleanup(func() { close(stop) })
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			r := bufio.NewReader(conn)
			_, _ = readRESPCommand(r) // SELECT
			_, _ = conn.Write([]byte("+OK\r\n"))
			_, _ = readRESPCommand(r)
			<-stop
		}()
		c := newRESPClient(ln.Addr().String(), "", 0)
		_, err := c.pipeline(incr)
		if err == nil {
			t.Fatal("want a timeout")
		}
		if respNotApplied(err) {
			t.Errorf("respNotApplied(%v) = true, want false", err)
		}
	})

	t.Run("nil and foreign errors are not marked", func(t *testing.T) {
		if respNotApplied(nil) || respNotApplied(fmt.Errorf("boom")) {
			t.Error("unmarked error reported as not applied")
		}
	})
}

func TestRedisStoreKeepsNotAppliedMarker(t *testing.T) {
	ln := newFakeListener(t)
	addr := ln.Addr().String()
	_ = ln.Close()
	s := newRedisStore(newRESPClient(addr, "", 0))
	entries := []counterIncr{{key: "k", delta: 1, ttl: time.Minute, enforceTTL: time.Minute}}
	if _, err := s.incrMulti(entries); err == nil || !respNotApplied(err) {
		t.Errorf("incrMulti error %v: respNotApplied = false, want true for a dial failure", err)
	}
	if _, _, err := s.incrAndGetMulti(entries, nil); err == nil || !respNotApplied(err) {
		t.Errorf("incrAndGetMulti error %v: respNotApplied = false, want true for a dial failure", err)
	}
}
