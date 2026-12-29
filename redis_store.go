package traefikllmgateway

import (
	"fmt"
	"strconv"
	"sync"
	"time"
)

// redisStore is a counterStore on a Redis-compatible server, so that all
// instances share the limit counters.
type redisStore struct {
	client *respClient
	// expireSeen and expireOrder form a bounded set of keys with a confirmed
	// EXPIRE. expireMu guards them: all request goroutines share one
	// redisStore.
	expireSeen  map[string]struct{}
	expireOrder []string
	expireMu    sync.Mutex
}

// newRedisStore returns a redisStore on client.
func newRedisStore(client *respClient) *redisStore {
	return &redisStore{client: client, expireSeen: make(map[string]struct{})}
}

// expireOnceCacheMax bounds the set, with FIFO eviction. An evicted key only
// gets a redundant EXPIRE.
const expireOnceCacheMax = 4096

// needsExpireBatch reports which entries need an EXPIRE, in one lock. It runs
// before the pipeline is sent.
func (s *redisStore) needsExpireBatch(entries []counterIncr) []bool {
	out := make([]bool, len(entries))
	s.expireMu.Lock()
	defer s.expireMu.Unlock()
	for i, e := range entries {
		// An absolute entry is SET with EX, so it never needs EXPIRE.
		if e.absolute {
			out[i] = false
			continue
		}
		_, ok := s.expireSeen[e.key]
		out[i] = !ok
	}
	return out
}

// settleExpireBatch commits confirmed EXPIREs and forgets recreated keys, in
// one lock. Pass only the entries that were processed: a lost forget would
// leave a key without TTL.
func (s *redisStore) settleExpireBatch(entries []counterIncr, confirmed, firstWrite []bool) {
	s.expireMu.Lock()
	defer s.expireMu.Unlock()
	for i, e := range entries {
		if confirmed[i] {
			s.commitExpireLocked(e.key)
		} else if firstWrite[i] {
			s.forgetExpireLocked(e.key)
		}
	}
}

// commitExpireLocked is commitExpire for a caller that holds expireMu.
func (s *redisStore) commitExpireLocked(key string) {
	if _, ok := s.expireSeen[key]; ok {
		return
	}
	if len(s.expireOrder) >= expireOnceCacheMax {
		oldest := s.expireOrder[0]
		s.expireOrder = s.expireOrder[1:]
		delete(s.expireSeen, oldest)
	}
	s.expireSeen[key] = struct{}{}
	s.expireOrder = append(s.expireOrder, key)
}

// forgetExpireLocked drops key from the confirmed set, when its INCRBY reply
// equals the delta: Redis lost the key (restart, eviction, flush, failover) and
// recreated it without TTL. The next increment then sends EXPIRE again.
// repairRecreatedExpires also fixes it at once. A stale expireOrder entry is
// harmless. The caller holds expireMu.
func (s *redisStore) forgetExpireLocked(key string) {
	delete(s.expireSeen, key)
}

// commitExpire records a key as having a confirmed EXPIRE. Call it only after
// the pipeline succeeded.
func (s *redisStore) commitExpire(key string) {
	s.expireMu.Lock()
	defer s.expireMu.Unlock()
	s.commitExpireLocked(key)
}

// ttlToSeconds rounds up to whole seconds, at least 1: EXPIRE 0 deletes the
// key.
func ttlToSeconds(ttl time.Duration) int64 {
	s := int64(ttl / time.Second)
	if ttl%time.Second != 0 {
		s++
	}
	if s < 1 {
		s = 1
	}
	return s
}

// repairRecreatedExpires sends one more pipeline of EXPIREs for the keys that
// Redis recreated without TTL. It runs in the same call because another
// instance, whose set still holds the key, would never send EXPIRE. Best
// effort: a failure is ignored, the values are still correct, and the next
// increment retries.
func (s *redisStore) repairRecreatedExpires(entries []counterIncr, recreated []bool) {
	var keys []string
	var cmds [][]string
	for i, e := range entries {
		if !recreated[i] {
			continue
		}
		keys = append(keys, e.key)
		cmds = append(cmds, []string{"EXPIRE", e.key, strconv.FormatInt(ttlToSeconds(e.ttl), 10)})
	}
	if len(cmds) == 0 {
		return
	}
	replies, err := s.client.pipeline(cmds)
	if err != nil || len(replies) != len(cmds) {
		return
	}
	for i, k := range keys {
		var n int64
		var ok bool
		n, ok = replies[i].(int64)
		if ok && n == 1 {
			s.commitExpire(k)
		}
	}
}

// wrapStoreErr adds the operation name and keeps the not-applied mark of a
// failure that never reached the wire, for the shared-state flushers.
func wrapStoreErr(op string, err error) error {
	wrapped := fmt.Errorf("redisStore: %s: %w", op, err)
	if respNotApplied(err) {
		return &notAppliedError{err: wrapped}
	}
	return wrapped
}

// applyIncrReplies writes each entry's new value into out. incrReplyIdx gives
// each reply index: a skipped EXPIRE shifts later commands. confirmed[i] means
// EXPIRE was sent and replied 1 (a denied EXPIRE must not count). firstWrite[i]
// means EXPIRE was not sent but the reply equals the delta, so the key was
// recreated. It returns the number of entries processed before the first
// failure; the caller must settle exactly that prefix, also on error. No
// deferred closure: it costs time under Yaegi.
func (s *redisStore) applyIncrReplies(method string, entries []counterIncr, replies []any, incrReplyIdx []int, sent []bool, out []int64, confirmed, firstWrite []bool) (processed int, err error) {
	for i, e := range entries {
		reply := replies[incrReplyIdx[i]]
		var re error
		var isErr bool
		re, isErr = reply.(error)
		if isErr {
			// An absolute entry is a SET, so name the right command.
			cmd := "INCRBY"
			if e.absolute {
				cmd = "SET"
			}
			return i, fmt.Errorf("redisStore: %s %q: %s failed: %w", method, e.key, cmd, re)
		}
		// SET replies the simple string "OK", which resp.go decodes to a
		// string. It carries no count, so out[i] is the written value.
		if e.absolute {
			var s string
			var ok bool
			s, ok = reply.(string)
			if !ok || s != "OK" {
				return i, fmt.Errorf("redisStore: %s %q: unexpected SET reply %v (%T)", method, e.key, reply, reply)
			}
			out[i] = e.delta
			continue
		}
		var v int64
		var ok bool
		v, ok = reply.(int64)
		if !ok {
			return i, fmt.Errorf("redisStore: %s %q: unexpected INCRBY reply type %T", method, e.key, reply)
		}
		out[i] = v
		if sent[i] {
			var expireReply int64
			var isInt bool
			expireReply, isInt = replies[incrReplyIdx[i]+1].(int64)
			confirmed[i] = isInt && expireReply == 1
		} else {
			firstWrite[i] = v == e.delta
		}
	}
	return len(entries), nil
}

// incrMulti sends every INCRBY (SET for an absolute entry) and the needed
// EXPIREs as one pipeline. Expire bookkeeping happens only after the replies
// arrive.
//
// Semantics are at-least-once: the reconnect retry in respClient.pipeline can
// apply a batch twice, and the failOpen path can also count a request in the
// fallback store. Both only over-count, which is the safe direction.
func (s *redisStore) incrMulti(entries []counterIncr) ([]int64, error) {
	if len(entries) == 0 {
		return nil, nil
	}

	cmds := make([][]string, 0, len(entries)*2)
	incrReplyIdx := make([]int, len(entries))
	sendExpire := s.needsExpireBatch(entries)
	for i, e := range entries {
		incrReplyIdx[i] = len(cmds)
		if e.absolute {
			cmds = append(cmds, []string{"SET", e.key, strconv.FormatInt(e.delta, 10), "EX", strconv.FormatInt(ttlToSeconds(e.ttl), 10)})
			continue
		}
		cmds = append(cmds, []string{"INCRBY", e.key, strconv.FormatInt(e.delta, 10)})
		if sendExpire[i] {
			cmds = append(cmds, []string{"EXPIRE", e.key, strconv.FormatInt(ttlToSeconds(e.ttl), 10)})
		}
	}

	replies, err := s.client.pipeline(cmds)
	if err != nil {
		return nil, wrapStoreErr("incrMulti", err)
	}
	if len(replies) != len(cmds) {
		return nil, fmt.Errorf("redisStore: incrMulti: expected %d replies, got %d", len(cmds), len(replies))
	}

	out := make([]int64, len(entries))
	confirmed := make([]bool, len(entries))
	firstWrite := make([]bool, len(entries))
	processed, applyErr := s.applyIncrReplies("incrMulti", entries, replies, incrReplyIdx, sendExpire, out, confirmed, firstWrite)
	s.settleExpireBatch(entries[:processed], confirmed[:processed], firstWrite[:processed])
	if applyErr != nil {
		return nil, applyErr
	}
	// Repair all recreated keys in one follow-up pipeline.
	s.repairRecreatedExpires(entries, firstWrite)
	return out, nil
}

// incrAndGetMulti is incrMulti plus one GET per read key in the same pipeline.
// checkAndCount fuses its increments and budget reads this way. A missing key
// reads as 0.
func (s *redisStore) incrAndGetMulti(entries []counterIncr, reads []string) ([]int64, []int64, error) {
	if len(entries) == 0 && len(reads) == 0 {
		return nil, nil, nil
	}

	cmds := make([][]string, 0, len(entries)*2+len(reads))
	incrReplyIdx := make([]int, len(entries))
	sendExpire := s.needsExpireBatch(entries)
	for i, e := range entries {
		incrReplyIdx[i] = len(cmds)
		if e.absolute {
			cmds = append(cmds, []string{"SET", e.key, strconv.FormatInt(e.delta, 10), "EX", strconv.FormatInt(ttlToSeconds(e.ttl), 10)})
			continue
		}
		cmds = append(cmds, []string{"INCRBY", e.key, strconv.FormatInt(e.delta, 10)})
		if sendExpire[i] {
			cmds = append(cmds, []string{"EXPIRE", e.key, strconv.FormatInt(ttlToSeconds(e.ttl), 10)})
		}
	}
	base := len(cmds)
	for _, k := range reads {
		cmds = append(cmds, []string{"GET", k})
	}

	replies, err := s.client.pipeline(cmds)
	if err != nil {
		return nil, nil, wrapStoreErr("incrAndGetMulti", err)
	}
	if len(replies) != len(cmds) {
		return nil, nil, fmt.Errorf("redisStore: incrAndGetMulti: expected %d replies, got %d", len(cmds), len(replies))
	}

	incrVals := make([]int64, len(entries))
	confirmed := make([]bool, len(entries))
	firstWrite := make([]bool, len(entries))
	processed, applyErr := s.applyIncrReplies("incrAndGetMulti", entries, replies, incrReplyIdx, sendExpire, incrVals, confirmed, firstWrite)
	s.settleExpireBatch(entries[:processed], confirmed[:processed], firstWrite[:processed])
	if applyErr != nil {
		return nil, nil, applyErr
	}
	// Repair all recreated keys in one follow-up pipeline.
	s.repairRecreatedExpires(entries, firstWrite)

	// Expire bookkeeping is already settled here. Do not settle in this loop: i
	// counts reads, not entries.
	readVals := make([]int64, len(reads))
	for i, k := range reads {
		reply := replies[base+i]
		if reply == nil {
			continue // missing key -> 0, matching getBatch's own convention
		}
		var re error
		var isErr bool
		re, isErr = reply.(error)
		if isErr {
			return nil, nil, fmt.Errorf("redisStore: incrAndGetMulti %q: GET failed: %w", k, re)
		}
		var b []byte
		var ok bool
		b, ok = reply.([]byte)
		if !ok {
			return nil, nil, fmt.Errorf("redisStore: incrAndGetMulti %q: unexpected GET reply type %T", k, reply)
		}
		n, perr := strconv.ParseInt(string(b), 10, 64)
		if perr != nil {
			return nil, nil, fmt.Errorf("redisStore: incrAndGetMulti %q: non-integer value %q: %w", k, b, perr)
		}
		readVals[i] = n
	}
	return incrVals, readVals, nil
}

// getMulti reads all keys in one pipeline.
func (s *redisStore) getMulti(keys []string) ([]int64, error) {
	v, err := s.client.getBatch(keys)
	if err != nil {
		return nil, fmt.Errorf("redisStore: getMulti: %w", err)
	}
	return v, nil
}
