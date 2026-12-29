package traefikllmgateway

import (
	"bufio"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// respDialTimeout bounds a dial. respCallTimeout bounds one whole do or
// pipeline call, handshake included, through one SetDeadline: a silent server
// costs it once, not once per step.
const (
	respDialTimeout = 2 * time.Second
	respCallTimeout = 2 * time.Second
)

// respMaxBulkLen caps a declared bulk length: a huge value would overflow n+2
// (panic) or force a huge allocation.
const respMaxBulkLen = 64 << 20

// respMaxArrayLen caps a declared array count. The largest real array is one
// HSCAN page (oidcRegistryScanCount).
const respMaxArrayLen = 1024

// respMaxArrayDepth allows one nesting level (HSCAN: [cursor, [field, value,
// ...]]), so crafted input cannot exhaust the stack.
const respMaxArrayDepth = 1

// respMaxLineLen caps a header line without a '\n'.
const respMaxLineLen = 64 << 10

// Pool size bounds. One mutex-guarded connection was the throughput ceiling
// under Yaegi. respPoolMin keeps a low-GOMAXPROCS replica above a too small
// pool.
const (
	respPoolMin = 4
	respPoolMax = 8
)

// respPoolConfigMax bounds an explicit RedisConfig.PoolSize, which is allocated
// up front.
const respPoolConfigMax = 256

// defaultRespPoolSize is GOMAXPROCS clamped to [respPoolMin, respPoolMax];
// RedisConfig.PoolSize overrides it.
func defaultRespPoolSize() int {
	return clampPoolSize(runtime.GOMAXPROCS(0))
}

// clampPoolSize clamps n to the pool bounds.
func clampPoolSize(n int) int {
	switch {
	case n < respPoolMin:
		return respPoolMin
	case n > respPoolMax:
		return respPoolMax
	default:
		return n
	}
}

// respErr is a RESP2 error reply. It is a struct, not "type respErr string":
// Yaegi v0.16.1 treats a defined string type as plain string in a type
// assertion, so "+OK" replies would read as errors.
type respErr struct{ msg string }

// Error implements error.
func (e respErr) Error() string { return e.msg }

// respConn is one pool slot: a lazily dialled connection or the zero value. One
// caller owns it at a time.
type respConn struct {
	conn net.Conn
	r    *bufio.Reader
}

// respClient is a RESP2 client on the standard library alone (Yaegi). Each
// caller takes a slot from free for its whole round trip, because RESP is not
// multiplexed.
type respClient struct {
	free     chan *respConn
	addr     string
	password string
	db       int
	// tls wraps each connection in TLS and verifies the certificate. It
	// protects the AUTH password, the keys (which hold user names) and cached
	// bodies. Off by default; buildRedisClient sets it.
	tls bool
}

// newRESPClient returns a client with the default pool size. It connects
// lazily, sends AUTH when password is set, and always SELECTs db (a proxy may
// not default to 0).
func newRESPClient(addr, password string, db int) *respClient {
	return newRESPClientPool(addr, password, db, defaultRespPoolSize())
}

// newRESPClientPool takes an explicit pool size; below 1 becomes 1, else
// acquire blocks forever.
func newRESPClientPool(addr, password string, db, poolSize int) *respClient {
	if poolSize < 1 {
		poolSize = 1
	}
	c := &respClient{
		addr:     addr,
		password: password,
		db:       db,
		free:     make(chan *respConn, poolSize),
	}
	for i := 0; i < poolSize; i++ {
		c.free <- &respConn{}
	}
	return c
}

// Close closes the idle connections and returns nil. Traefik calls no close
// hook on a plugin, so this serves tests and other callers. Do not call it
// during use.
func (c *respClient) Close() error {
	for {
		select {
		case pc := <-c.free:
			closeConn(pc)
		default:
			return nil
		}
	}
}

// do sends one command.
func (c *respClient) do(args ...string) (any, error) {
	replies, err := c.pipeline([][]string{args})
	if err != nil {
		return nil, err
	}
	return replies[0], nil
}

// pipeline sends cmds in one round trip and returns the replies in order.
func (c *respClient) pipeline(cmds [][]string) ([]any, error) {
	return c.pipelineEncoded(encodeCommands(cmds), len(cmds), pipelineMutates(cmds))
}

// pipelineEncoded runs pipeline on an encoded payload with one deadline for
// acquire, the attempt and one retry. A non-timeout error retries once on the
// same slot, but only when a resend cannot apply a mutation twice:
//   - the request was not fully written, or
//   - no reply byte arrived (a stale pooled connection often fails only on the
//     read), or
//   - no command mutates (pipelineMutates).
//
// A timeout never retries. A failed connection is closed; the slot always
// returns to the pool. mutates is pipelineMutates of the encoded commands.
func (c *respClient) pipelineEncoded(payload []byte, n int, mutates bool) ([]any, error) {
	deadline := time.Now().Add(respCallTimeout)

	pc, err := c.acquire(deadline)
	if err != nil {
		return nil, &notAppliedError{err: err}
	}
	defer func() { c.free <- pc }()

	replies, wrote, readAny, err := c.attemptEncodedOn(pc, payload, n, deadline)
	if err == nil {
		return replies, nil
	}
	closeConn(pc)
	if isTimeout(err) {
		return nil, markNotApplied(err, wrote)
	}
	if wrote && readAny && mutates {
		return nil, err
	}

	replies, wrote, _, err = c.attemptEncodedOn(pc, payload, n, deadline)
	if err != nil {
		closeConn(pc)
		return nil, markNotApplied(err, wrote)
	}
	return replies, nil
}

// notAppliedError marks a failure before the request reached the wire.
type notAppliedError struct{ err error }

func (e *notAppliedError) Error() string { return e.err.Error() }
func (e *notAppliedError) Unwrap() error { return e.err }

func markNotApplied(err error, wrote bool) error {
	if wrote {
		return err
	}
	return &notAppliedError{err: err}
}

// respNotApplied checks the top-level type only: under Yaegi a %w wrapper loses
// the marker and errors.As does not work, so each wrapper must re-mark its
// error.
func respNotApplied(err error) bool {
	_, ok := err.(*notAppliedError)
	return ok
}

// pipelineMutatingCommands are the commands that a blind resend could apply
// twice. Add any new non-idempotent command here.
var pipelineMutatingCommands = map[string]bool{
	"INCRBY":      true,
	"INCRBYFLOAT": true,
	"LPUSH":       true,
}

// pipelineMutates reports whether cmds holds a mutating command.
func pipelineMutates(cmds [][]string) bool {
	for _, args := range cmds {
		if len(args) == 0 {
			continue
		}
		if pipelineMutatingCommands[args[0]] {
			return true
		}
	}
	return false
}

// acquire takes a free slot, waiting until deadline.
func (c *respClient) acquire(deadline time.Time) (*respConn, error) {
	select {
	case pc := <-c.free:
		return pc, nil
	default:
	}

	wait := time.Until(deadline)
	if wait <= 0 {
		return nil, respDeadlineExceededErr{}
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case pc := <-c.free:
		return pc, nil
	case <-t.C:
		return nil, respDeadlineExceededErr{}
	}
}

// isTimeout reports a net.Error timeout.
func isTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// dialTimeoutFor keeps a dial within the call deadline.
func dialTimeoutFor(deadline time.Time) time.Duration {
	if remaining := time.Until(deadline); remaining < respDialTimeout {
		return remaining
	}
	return respDialTimeout
}

// respDeadlineExceededErr is a deadline that passed before the attempt. It is a
// net.Error so that pipeline does not retry it.
type respDeadlineExceededErr struct{}

func (respDeadlineExceededErr) Error() string   { return "resp: call deadline already elapsed" }
func (respDeadlineExceededErr) Timeout() bool   { return true }
func (respDeadlineExceededErr) Temporary() bool { return true }

// attemptEncodedOn runs one attempt on pc. wroteRequest means all commands were
// written. readAny means at least one reply byte arrived. The retry gate in
// pipelineEncoded depends on both.
func (c *respClient) attemptEncodedOn(pc *respConn, payload []byte, n int, deadline time.Time) (replies []any, wroteRequest bool, readAny bool, err error) {
	if err := c.ensureConnOn(pc, deadline); err != nil {
		return nil, false, false, err
	}

	if _, err := pc.conn.Write(payload); err != nil {
		return nil, false, false, fmt.Errorf("resp: write: %w", err)
	}

	replies = make([]any, n)
	for i := 0; i < n; i++ {
		if !readAny {
			// Peek the first byte: nothing to read means a stale connection,
			// which is safe to retry.
			if _, peekErr := pc.r.ReadByte(); peekErr != nil {
				return nil, true, false, fmt.Errorf("resp: read reply %d/%d: %w", i+1, n, peekErr)
			}
			if unreadErr := pc.r.UnreadByte(); unreadErr != nil {
				// Cannot fail after a successful ReadByte. Keep it a hard
				// error: the retry decision depends on readAny.
				return nil, true, true, fmt.Errorf("resp: read reply %d/%d: unread byte: %w", i+1, n, unreadErr)
			}
			readAny = true
		}
		v, err := decodeReply(pc.r, 0)
		if err != nil {
			return nil, true, readAny, fmt.Errorf("resp: read reply %d/%d: %w", i+1, n, err)
		}
		replies[i] = v
	}
	return replies, true, true, nil
}

// ensureConnOn dials and runs AUTH and SELECT if needed, and sets the call
// deadline on the connection.
func (c *respClient) ensureConnOn(pc *respConn, deadline time.Time) error {
	if pc.conn != nil {
		if err := pc.conn.SetDeadline(deadline); err != nil {
			return fmt.Errorf("resp: set deadline: %w", err)
		}
		return nil
	}

	dialTimeout := dialTimeoutFor(deadline)
	if dialTimeout <= 0 {
		return fmt.Errorf("resp: dial %q: %w", c.addr, respDeadlineExceededErr{})
	}
	conn, err := net.DialTimeout("tcp", c.addr, dialTimeout) // #nosec G704 -- c.addr is the operator-configured redis address from middleware config, never request-derived
	if err != nil {
		return fmt.Errorf("resp: dial %q: %w", c.addr, err)
	}

	// TLS wraps the one dial path, so the handshake also runs inside it. The
	// certificate is verified against the configured host; never skip
	// verification.
	if c.tls {
		host, _, splitErr := net.SplitHostPort(c.addr)
		if splitErr != nil {
			host = c.addr
		}
		tlsConn := tls.Client(conn, &tls.Config{
			ServerName: host,
			MinVersion: tls.VersionTLS12,
		})
		if dlErr := tlsConn.SetDeadline(deadline); dlErr != nil {
			_ = tlsConn.Close()
			return fmt.Errorf("resp: set deadline: %w", dlErr)
		}
		if hsErr := tlsConn.Handshake(); hsErr != nil {
			_ = tlsConn.Close()
			return fmt.Errorf("resp: tls handshake %q: %w", c.addr, hsErr)
		}
		conn = tlsConn
	}

	pc.conn = conn
	pc.r = bufio.NewReader(conn)

	if err := pc.conn.SetDeadline(deadline); err != nil {
		closeConn(pc)
		return fmt.Errorf("resp: set deadline: %w", err)
	}

	if c.password != "" {
		if err := c.handshakeOn(pc, "AUTH", c.password); err != nil {
			closeConn(pc)
			return err
		}
	}
	if err := c.handshakeOn(pc, "SELECT", strconv.Itoa(c.db)); err != nil {
		closeConn(pc)
		return err
	}
	return nil
}

// handshakeOn sends AUTH or SELECT and requires a non-error reply.
func (c *respClient) handshakeOn(pc *respConn, cmd, arg string) error {
	if _, err := pc.conn.Write(encodeCommands([][]string{{cmd, arg}})); err != nil {
		return fmt.Errorf("resp: %s: write: %w", cmd, err)
	}
	v, err := decodeReply(pc.r, 0)
	if err != nil {
		return fmt.Errorf("resp: %s: read reply: %w", cmd, err)
	}
	if e, ok := v.(respErr); ok {
		return fmt.Errorf("resp: %s failed: %w", cmd, e)
	}
	return nil
}

// closeConn discards the connection of a slot.
func closeConn(pc *respConn) {
	if pc.conn == nil {
		return
	}
	_ = pc.conn.Close()
	pc.conn = nil
	pc.r = nil
}

// encodeCommands encodes RESP2 arrays with fmt.Appendf. Three arguments
// (INCRBY, EXPIRE) have a fast path. Both choices are measured under Yaegi.
func encodeCommands(cmds [][]string) []byte {
	var dst []byte
	for _, args := range cmds {
		if len(args) == 3 {
			dst = fmt.Appendf(dst, "*3\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n",
				len(args[0]), args[0], len(args[1]), args[1], len(args[2]), args[2])
			continue
		}
		dst = fmt.Appendf(dst, "*%d\r\n", len(args))
		for _, a := range args {
			dst = fmt.Appendf(dst, "$%d\r\n%s\r\n", len(a), a)
		}
	}
	return dst
}

// decodeReply decodes one reply: string, respErr (as a value, not as err, so a
// pipeline can read the rest), int64, []byte or nil bulk, []any or nil array.
// err is only for transport or protocol failures. depth is 0 at the top level.
func decodeReply(r *bufio.Reader, depth int) (any, error) {
	line, err := readLine(r)
	if err != nil {
		return nil, err
	}
	if line == "" {
		return nil, fmt.Errorf("resp: empty reply line")
	}

	prefix, rest := line[0], line[1:]
	switch prefix {
	case '+':
		return rest, nil
	case '-':
		return respErr{msg: rest}, nil
	case ':':
		n, err := strconv.ParseInt(rest, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("resp: malformed integer reply %q: %w", rest, err)
		}
		return n, nil
	case '$':
		return decodeBulk(r, rest)
	case '*':
		if depth > respMaxArrayDepth {
			// Unbounded nesting would reach a fatal, unrecoverable stack
			// overflow.
			return nil, fmt.Errorf("resp: array nested deeper than %d not supported", respMaxArrayDepth)
		}
		return decodeArray(r, rest, depth)
	default:
		return nil, fmt.Errorf("resp: unknown reply type %q", prefix)
	}
}

// decodeBulk reads a bulk body, nil for "$-1". It checks the length before it
// allocates and checks the trailing CRLF.
func decodeBulk(r *bufio.Reader, lenField string) (any, error) {
	n, err := strconv.Atoi(lenField)
	if err != nil {
		return nil, fmt.Errorf("resp: malformed bulk length %q: %w", lenField, err)
	}
	if n == -1 {
		return nil, nil
	}
	if n < -1 || n > respMaxBulkLen {
		return nil, fmt.Errorf("resp: bulk length %d out of range (max %d)", n, respMaxBulkLen)
	}

	buf, err := readBulkBody(r, n+2) // payload plus trailing CRLF; n is bounded above, so n+2 cannot overflow
	if err != nil {
		return nil, fmt.Errorf("resp: read bulk body: %w", err)
	}
	if buf[n] != '\r' || buf[n+1] != '\n' {
		return nil, fmt.Errorf("resp: bulk reply missing CRLF trailer")
	}
	return buf[:n], nil
}

// respBulkEagerBytes is the largest up-front allocation; larger bodies grow as
// bytes arrive, so a hostile peer cannot pin memory with a bare length line.
const respBulkEagerBytes = 64 << 10

// readBulkBody reads total bytes and doubles the buffer only when it is full.
func readBulkBody(r io.Reader, total int) ([]byte, error) {
	capNow := respBulkEagerBytes
	if total < capNow {
		capNow = total
	}
	buf := make([]byte, capNow)
	got := 0
	for {
		n, err := io.ReadFull(r, buf[got:])
		got += n
		if err != nil {
			return nil, err
		}
		if got == total {
			return buf, nil
		}
		capNow *= 2
		if capNow > total {
			capNow = total
		}
		grown := make([]byte, capNow)
		copy(grown, buf)
		buf = grown
	}
}

// decodeArray reads the elements of an array, nil for "*-1". It checks the
// length before it allocates.
func decodeArray(r *bufio.Reader, lenField string, depth int) (any, error) {
	n, err := strconv.Atoi(lenField)
	if err != nil {
		return nil, fmt.Errorf("resp: malformed array length %q: %w", lenField, err)
	}
	if n == -1 {
		return nil, nil
	}
	if n < -1 || n > respMaxArrayLen {
		return nil, fmt.Errorf("resp: array length %d out of range (max %d)", n, respMaxArrayLen)
	}

	arr := make([]any, n)
	for i := 0; i < n; i++ {
		v, err := decodeReply(r, depth+1)
		if err != nil {
			return nil, fmt.Errorf("resp: array element %d/%d: %w", i+1, n, err)
		}
		arr[i] = v
	}
	return arr, nil
}

// setEx sends SET with EX, the ttl rounded up with at least 1s. It builds the
// payload from val directly, to avoid a copy of a large body.
func (c *respClient) setEx(key string, val []byte, ttl time.Duration) error {
	ttlSeconds := int64(ttl / time.Second)
	if ttl%time.Second != 0 {
		ttlSeconds++
	}
	if ttlSeconds < 1 {
		ttlSeconds = 1
	}

	ttlArg := strconv.FormatInt(ttlSeconds, 10)
	payload := fmt.Appendf(nil, "*5\r\n$3\r\nSET\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n$2\r\nEX\r\n$%d\r\n%s\r\n", len(key), key, len(val), val, len(ttlArg), ttlArg)
	// SET is idempotent, so a retry is safe.
	replies, err := c.pipelineEncoded(payload, 1, false)
	if err != nil {
		return fmt.Errorf("resp: setEx %q: %w", key, err)
	}
	reply := replies[0]
	if e, ok := reply.(respErr); ok {
		return fmt.Errorf("resp: setEx %q: %w", key, e)
	}
	return nil
}

// getBytes reads a bulk value; a missing key is found=false, not an error.
func (c *respClient) getBytes(key string) ([]byte, bool, error) {
	reply, err := c.do("GET", key)
	if err != nil {
		return nil, false, fmt.Errorf("resp: getBytes %q: %w", key, err)
	}
	if reply == nil {
		return nil, false, nil
	}
	if e, ok := reply.(respErr); ok {
		return nil, false, fmt.Errorf("resp: getBytes %q: %w", key, e)
	}
	b, ok := reply.([]byte)
	if !ok {
		return nil, false, fmt.Errorf("resp: getBytes %q: unexpected reply type %T", key, reply)
	}
	return b, true, nil
}

// getBatch reads all keys in one pipeline; a missing key is 0. Any bad reply
// fails the whole batch, never a partial result.
func (c *respClient) getBatch(keys []string) ([]int64, error) {
	cmds := make([][]string, len(keys))
	for i, k := range keys {
		cmds[i] = []string{"GET", k}
	}
	replies, err := c.pipeline(cmds)
	if err != nil {
		return nil, fmt.Errorf("resp: getBatch: %w", err)
	}

	out := make([]int64, len(keys))
	for i, reply := range replies {
		if reply == nil {
			continue // missing key -> 0, matching getBytes/get's convention
		}
		var e respErr
		var isErr bool
		e, isErr = reply.(respErr)
		if isErr {
			return nil, fmt.Errorf("resp: getBatch %q: %w", keys[i], e)
		}
		var b []byte
		var ok bool
		b, ok = reply.([]byte)
		if !ok {
			return nil, fmt.Errorf("resp: getBatch %q: unexpected reply type %T", keys[i], reply)
		}
		v, err := strconv.ParseInt(string(b), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("resp: getBatch %q: non-integer value %q: %w", keys[i], b, err)
		}
		out[i] = v
	}
	return out, nil
}

// readLine reads one line, without its CRLF, up to respMaxLineLen bytes.
func readLine(r *bufio.Reader) (string, error) {
	buf := make([]byte, 0, 64)
	for {
		b, err := r.ReadByte()
		if err != nil {
			return "", fmt.Errorf("resp: read line: %w", err)
		}
		if b == '\n' {
			return strings.TrimSuffix(string(buf), "\r"), nil
		}
		if len(buf) >= respMaxLineLen {
			return "", fmt.Errorf("resp: reply line exceeds %d bytes", respMaxLineLen)
		}
		buf = append(buf, b)
	}
}
