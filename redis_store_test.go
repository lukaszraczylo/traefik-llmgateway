package traefikllmgateway

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// incrOne runs incrMulti on a single entry.
func incrOne(s *redisStore, key string, n int64, ttl time.Duration) (int64, error) {
	vals, err := s.incrMulti([]counterIncr{{key: key, delta: n, ttl: ttl}})
	if err != nil {
		return 0, err
	}
	return vals[0], nil
}

// getOne runs getMulti on a single key.
func getOne(s *redisStore, key string) (int64, error) {
	vals, err := s.getMulti([]string{key})
	if err != nil {
		return 0, err
	}
	return vals[0], nil
}

func TestRedisStore_IncrBy_PipelinesIncrbyAndExpire(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "llmgw:user:a:req:day:20260820", "1"}, reply: []byte(":5\r\n")},
		{wantArgs: []string{"EXPIRE", "llmgw:user:a:req:day:20260820", "60"}, reply: []byte(":1\r\n")},
	})

	store := newRedisStore(newRESPClient(ln.Addr().String(), "", 0))
	v, err := incrOne(store, "llmgw:user:a:req:day:20260820", 1, 60*time.Second)
	if err != nil {
		t.Fatalf("incrMulti: %v", err)
	}
	if v != 5 {
		t.Errorf("incrMulti = %d, want 5", v)
	}
}

// All INCRBY and EXPIRE pairs go in one pipeline, and replies come back in entry order.
func TestRedisStore_IncrMulti_PipelinesAllPairsInOneCall(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "llmgw:user:a:req:hour:2026082014", "1"}, reply: []byte(":11\r\n")},
		{wantArgs: []string{"EXPIRE", "llmgw:user:a:req:hour:2026082014", "172800"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"INCRBY", "llmgw:user:a:tokin:day:20260820", "40"}, reply: []byte(":140\r\n")},
		{wantArgs: []string{"EXPIRE", "llmgw:user:a:tokin:day:20260820", "3024000"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"INCRBY", "llmgw:total:all:cost:month:202608", "500"}, reply: []byte(":9500\r\n")},
		{wantArgs: []string{"EXPIRE", "llmgw:total:all:cost:month:202608", "34560000"}, reply: []byte(":1\r\n")},
	})

	store := newRedisStore(newRESPClient(ln.Addr().String(), "", 0))
	entries := []counterIncr{
		{key: "llmgw:user:a:req:hour:2026082014", delta: 1, ttl: hourWindowTTL},
		{key: "llmgw:user:a:tokin:day:20260820", delta: 40, ttl: dayWindowTTL},
		{key: "llmgw:total:all:cost:month:202608", delta: 500, ttl: monthWindowTTL},
	}
	got, err := store.incrMulti(entries)
	if err != nil {
		t.Fatalf("incrMulti: %v", err)
	}
	want := []int64{11, 140, 9500}
	if len(got) != len(want) {
		t.Fatalf("len(got) = %d, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("got[%d] = %d, want %d (entry order, not reply-stream position)", i, got[i], w)
		}
	}
}

// All INCRBY, EXPIRE and GET commands go in one pipeline, and each result set keeps its order.
func TestRedisStore_IncrAndGetMulti_PipelinesEverythingInOneCall(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "llmgw:user:a:req:min:202608220900", "1"}, reply: []byte(":3\r\n")},
		{wantArgs: []string{"EXPIRE", "llmgw:user:a:req:min:202608220900", "120"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"INCRBY", "llmgw:user:a:req:day:20260822", "1"}, reply: []byte(":7\r\n")},
		{wantArgs: []string{"EXPIRE", "llmgw:user:a:req:day:20260822", "3024000"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"GET", "llmgw:user:a:tokin:day:20260822"}, reply: []byte("$3\r\n150\r\n")},
		{wantArgs: []string{"GET", "llmgw:user:a:tokout:day:20260822"}, reply: []byte("$-1\r\n")}, // missing -> 0
		{wantArgs: []string{"GET", "llmgw:user:a:cost:day:20260822"}, reply: []byte("$2\r\n50\r\n")},
	})

	store := newRedisStore(newRESPClient(ln.Addr().String(), "", 0))
	entries := []counterIncr{
		{key: "llmgw:user:a:req:min:202608220900", delta: 1, ttl: minWindowTTL},
		{key: "llmgw:user:a:req:day:20260822", delta: 1, ttl: dayWindowTTL},
	}
	reads := []string{
		"llmgw:user:a:tokin:day:20260822",
		"llmgw:user:a:tokout:day:20260822",
		"llmgw:user:a:cost:day:20260822",
	}
	incrVals, readVals, err := store.incrAndGetMulti(entries, reads)
	if err != nil {
		t.Fatalf("incrAndGetMulti: %v", err)
	}
	assert.Equal(t, []int64{3, 7}, incrVals)
	assert.Equal(t, []int64{150, 0, 50}, readVals)
}

// No reads (no budget configured) sends no GET.
func TestRedisStore_IncrAndGetMulti_EmptyReads(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "k", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "k", "60"}, reply: []byte(":1\r\n")},
	})

	store := newRedisStore(newRESPClient(ln.Addr().String(), "", 0))
	incrVals, readVals, err := store.incrAndGetMulti([]counterIncr{{key: "k", delta: 1, ttl: time.Minute}}, nil)
	if err != nil {
		t.Fatalf("incrAndGetMulti: %v", err)
	}
	if len(incrVals) != 1 || incrVals[0] != 1 {
		t.Errorf("incrVals = %v, want [1]", incrVals)
	}
	if len(readVals) != 0 {
		t.Errorf("readVals = %v, want empty", readVals)
	}
}

func TestRedisStore_IncrAndGetMulti_NoEntriesOrReads_SkipsThePipelineCall(t *testing.T) {
	ln := newFakeListener(t)
	// Without a script step, any command fails the test, even the connection SELECT.
	store := newRedisStore(newRESPClient(ln.Addr().String(), "", 0))
	incrVals, readVals, err := store.incrAndGetMulti(nil, nil)
	if err != nil {
		t.Fatalf("incrAndGetMulti: %v", err)
	}
	if len(incrVals) != 0 || len(readVals) != 0 {
		t.Errorf("incrVals=%v readVals=%v, want both empty", incrVals, readVals)
	}
}

// An error or non-integer on any read fails the whole call, as in getBatch.
func TestRedisStore_IncrAndGetMulti_GetReplyErrors(t *testing.T) {
	cases := []struct {
		name          string
		wantErrSubstr string
		steps         []respStep
	}{
		{
			name: "a RESP error reply on a read key fails the whole call",
			steps: []respStep{
				{wantArgs: []string{"INCRBY", "k", "1"}, reply: []byte(":1\r\n")},
				{wantArgs: []string{"EXPIRE", "k", "60"}, reply: []byte(":1\r\n")},
				{wantArgs: []string{"GET", "budget"}, reply: []byte("-ERR busy\r\n")},
			},
			wantErrSubstr: "ERR busy",
		},
		{
			name: "a non-integer value on a read key fails the whole call",
			steps: []respStep{
				{wantArgs: []string{"INCRBY", "k", "1"}, reply: []byte(":1\r\n")},
				{wantArgs: []string{"EXPIRE", "k", "60"}, reply: []byte(":1\r\n")},
				{wantArgs: []string{"GET", "budget"}, reply: []byte("$3\r\nabc\r\n")},
			},
			wantErrSubstr: "non-integer value",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ln := newFakeListener(t)
			steps := append([]respStep{{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")}}, c.steps...)
			runFakeRESPServer(t, ln, steps)

			store := newRedisStore(newRESPClient(ln.Addr().String(), "", 0))
			entries := []counterIncr{{key: "k", delta: 1, ttl: time.Minute}}
			_, _, err := store.incrAndGetMulti(entries, []string{"budget"})
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.wantErrSubstr)
		})
	}
}

// EXPIRE 0 would delete the key, so a fraction of a second rounds up to 1.
func TestRedisStore_IncrBy_RoundsSubSecondTTLUp(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "k", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "k", "1"}, reply: []byte(":1\r\n")},
	})

	store := newRedisStore(newRESPClient(ln.Addr().String(), "", 0))
	if _, err := incrOne(store, "k", 1, 10*time.Millisecond); err != nil {
		t.Fatalf("incrMulti: %v", err)
	}
}

func TestRedisStore_Get_MissingKeyReturnsZero(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"GET", "llmgw:user:a:req:day:20260820"}, reply: []byte("$-1\r\n")},
	})

	store := newRedisStore(newRESPClient(ln.Addr().String(), "", 0))
	v, err := getOne(store, "llmgw:user:a:req:day:20260820")
	if err != nil {
		t.Fatalf("getMulti: %v", err)
	}
	if v != 0 {
		t.Errorf("getMulti = %d, want 0", v)
	}
}

func TestRedisStore_Get_ParsesIntegerValue(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"GET", "k"}, reply: []byte("$3\r\n123\r\n")},
	})

	store := newRedisStore(newRESPClient(ln.Addr().String(), "", 0))
	v, err := getOne(store, "k")
	if err != nil {
		t.Fatalf("getMulti: %v", err)
	}
	if v != 123 {
		t.Errorf("getMulti = %d, want 123", v)
	}
}

// --- expireOnce: EXPIRE is sent once per key --- These tests use a pool of 1: the fake server scripts
// one connection, and another pool slot would send an unscripted SELECT.

func TestRedisStore_IncrBy_SecondCallSameKey_SkipsExpire(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "k", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "k", "60"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"INCRBY", "k", "1"}, reply: []byte(":2\r\n")}, // no EXPIRE step: none must be sent
	})

	store := newRedisStore(newRESPClientPool(ln.Addr().String(), "", 0, 1))
	v1, err := incrOne(store, "k", 1, 60*time.Second)
	if err != nil {
		t.Fatalf("incrMulti (1st): %v", err)
	}
	if v1 != 1 {
		t.Errorf("incrMulti (1st) = %d, want 1", v1)
	}

	v2, err := incrOne(store, "k", 1, 60*time.Second)
	if err != nil {
		t.Fatalf("incrMulti (2nd): %v", err)
	}
	if v2 != 2 {
		t.Errorf("incrMulti (2nd) = %d, want 2", v2)
	}
}

func TestRedisStore_IncrBy_DifferentKeys_EachGetsItsOwnFirstExpire(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "a", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "a", "60"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"INCRBY", "b", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "b", "60"}, reply: []byte(":1\r\n")},
	})

	store := newRedisStore(newRESPClientPool(ln.Addr().String(), "", 0, 1))
	if _, err := incrOne(store, "a", 1, 60*time.Second); err != nil {
		t.Fatalf("incrMulti(a): %v", err)
	}
	if _, err := incrOne(store, "b", 1, 60*time.Second); err != nil {
		t.Fatalf("incrMulti(b): %v", err)
	}
}

// A repeated key sends no EXPIRE, so later replies sit at a different offset. Each entry must still
// get its own value.
func TestRedisStore_IncrMulti_RepeatedKeyAcrossCalls_SkipsRedundantExpireAndKeepsReplyIndexingCorrect(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "hot", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "hot", "60"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"INCRBY", "cold", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "cold", "60"}, reply: []byte(":1\r\n")},
		// "hot" sends one command and "new" two.
		{wantArgs: []string{"INCRBY", "hot", "1"}, reply: []byte(":2\r\n")},
		{wantArgs: []string{"INCRBY", "new", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "new", "60"}, reply: []byte(":1\r\n")},
	})

	store := newRedisStore(newRESPClientPool(ln.Addr().String(), "", 0, 1))
	first, err := store.incrMulti([]counterIncr{
		{key: "hot", delta: 1, ttl: time.Minute},
		{key: "cold", delta: 1, ttl: time.Minute},
	})
	if err != nil {
		t.Fatalf("incrMulti (1st): %v", err)
	}
	assert.Equal(t, []int64{1, 1}, first)

	second, err := store.incrMulti([]counterIncr{
		{key: "hot", delta: 1, ttl: time.Minute},
		{key: "new", delta: 1, ttl: time.Minute},
	})
	if err != nil {
		t.Fatalf("incrMulti (2nd): %v", err)
	}
	assert.Equal(t, []int64{2, 1}, second)
}

// GET replies start after the commands actually sent (3 here), not after len(entries)*2.
func TestRedisStore_IncrAndGetMulti_MixedFirstAndRepeatedKeys_ReadsStillLandAfterEntries(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "hot", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "hot", "60"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"INCRBY", "hot", "1"}, reply: []byte(":2\r\n")},
		{wantArgs: []string{"INCRBY", "cold", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "cold", "60"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"GET", "budget"}, reply: []byte("$2\r\n42\r\n")},
	})

	store := newRedisStore(newRESPClientPool(ln.Addr().String(), "", 0, 1))
	if _, err := incrOne(store, "hot", 1, time.Minute); err != nil {
		t.Fatalf("incrMulti (prime hot's expireOnce state): %v", err)
	}

	incrVals, readVals, err := store.incrAndGetMulti(
		[]counterIncr{
			{key: "hot", delta: 1, ttl: time.Minute},
			{key: "cold", delta: 1, ttl: time.Minute},
		},
		[]string{"budget"},
	)
	if err != nil {
		t.Fatalf("incrAndGetMulti: %v", err)
	}
	assert.Equal(t, []int64{2, 1}, incrVals)
	assert.Equal(t, []int64{42}, readVals)
}

// At expireOnceCacheMax keys, the oldest is evicted (FIFO) and sends a redundant EXPIRE next time.
func TestRedisStore_ExpireOnce_BoundedEviction(t *testing.T) {
	store := newRedisStore(nil) // needsExpire/commitExpire touch no network at all

	if !store.needsExpire("key-0") {
		t.Fatal("needsExpire(key-0) (before ever committed) = false, want true")
	}
	store.commitExpire("key-0")
	if store.needsExpire("key-0") {
		t.Fatal("needsExpire(key-0) (after commit) = true, want false (already seen)")
	}

	for i := 1; i <= expireOnceCacheMax; i++ {
		store.commitExpire(fmt.Sprintf("key-%d", i))
	}

	if got := len(store.expireSeen); got != expireOnceCacheMax {
		t.Errorf("len(expireSeen) = %d, want exactly %d (bounded)", got, expireOnceCacheMax)
	}
	if !store.needsExpire("key-0") {
		t.Error("needsExpire(key-0) after the tracker wrapped = false, want true (evicted, so unseen again)")
	}
}

// --- a key is "seen" only once its EXPIRE is confirmed, else a failed pipeline or a lost key leaves
// it without a TTL ---

// A failed pipeline must not mark the key as expiring: the next call still sends EXPIRE.
func TestRedisStore_IncrBy_FailedPipeline_DoesNotConsumeExpireCredit(t *testing.T) {
	ln := newFakeListener(t)
	deadAddr := ln.Addr().String()
	require.NoError(t, ln.Close()) // nothing listens at deadAddr from here on

	store := newRedisStore(newRESPClientPool(deadAddr, "", 0, 1))
	if _, err := incrOne(store, "k", 1, 60*time.Second); err == nil {
		t.Fatal("want an error: nothing listens at deadAddr")
	}
	if len(store.expireSeen) != 0 {
		t.Fatalf("expireSeen = %v after a failed pipeline, want empty (the EXPIRE credit must not be consumed by a failed send)", store.expireSeen)
	}

	// The next call for the same key must still send EXPIRE.
	ln2 := newFakeListener(t)
	runFakeRESPServer(t, ln2, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "k", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "k", "60"}, reply: []byte(":1\r\n")},
	})
	store.client = newRESPClientPool(ln2.Addr().String(), "", 0, 1)
	if _, err := incrOne(store, "k", 1, 60*time.Second); err != nil {
		t.Fatalf("incrMulti after recovery: %v", err)
	}
}

// A reply equal to the delta means that Redis lost the key and created it again without a TTL. EXPIRE
// is resent in the same call, and the third call sends INCRBY alone.
func TestRedisStore_IncrBy_KeyRecreatedAfterLoss_ForgetsAndResendsExpireNextCall(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "k", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "k", "60"}, reply: []byte(":1\r\n")},
		// The reply equals the delta: the key was lost.
		{wantArgs: []string{"INCRBY", "k", "1"}, reply: []byte(":1\r\n")},
		// Repaired in the same call.
		{wantArgs: []string{"EXPIRE", "k", "60"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"INCRBY", "k", "1"}, reply: []byte(":1\r\n")},
	})

	store := newRedisStore(newRESPClientPool(ln.Addr().String(), "", 0, 1))
	for i := 0; i < 3; i++ {
		if _, err := incrOne(store, "k", 1, 60*time.Second); err != nil {
			t.Fatalf("incrMulti (call %d): %v", i+1, err)
		}
	}
}

// In a batch, only the recreated key gets the repair EXPIRE, in one follow-up pipeline.
func TestRedisStore_IncrMulti_KeyRecreatedAfterLoss_ForgetsAndResendsExpireNextCall(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "lost", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "lost", "60"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"INCRBY", "alive", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "alive", "60"}, reply: []byte(":1\r\n")},
		// "lost" replies its own delta (recreated), "alive" does not.
		{wantArgs: []string{"INCRBY", "lost", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"INCRBY", "alive", "1"}, reply: []byte(":2\r\n")},
		{wantArgs: []string{"EXPIRE", "lost", "60"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"INCRBY", "lost", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"INCRBY", "alive", "1"}, reply: []byte(":3\r\n")},
	})

	store := newRedisStore(newRESPClientPool(ln.Addr().String(), "", 0, 1))
	entries := []counterIncr{
		{key: "lost", delta: 1, ttl: time.Minute},
		{key: "alive", delta: 1, ttl: time.Minute},
	}
	for i := 0; i < 3; i++ {
		if _, err := store.incrMulti(entries); err != nil {
			t.Fatalf("incrMulti (batch %d): %v", i+1, err)
		}
	}
}

// --- a pipeline that fails partway still settles the entries it examined, else a recreated key keeps
// no TTL. kA and kB reply their own delta, then kC replies READONLY ---

func TestRedisStore_IncrMulti_PartialFailureStillSettlesProcessedPrefix(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "kA", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"INCRBY", "kB", "1"}, reply: []byte(":1\r\n")},
		// kC's EXPIRE is already on the wire when its INCRBY fails, so the server must answer both.
		{wantArgs: []string{"INCRBY", "kC", "1"}, reply: []byte("-READONLY You can't write against a read only replica.\r\n")},
		{wantArgs: []string{"EXPIRE", "kC", "60"}, reply: []byte(":1\r\n")},
	})

	store := newRedisStore(newRESPClientPool(ln.Addr().String(), "", 0, 1))
	store.commitExpire("kA")
	store.commitExpire("kB")

	entries := []counterIncr{
		{key: "kA", delta: 1, ttl: time.Minute},
		{key: "kB", delta: 1, ttl: time.Minute},
		{key: "kC", delta: 1, ttl: time.Minute},
	}
	_, err := store.incrMulti(entries)
	require.Error(t, err, "kC's READONLY reply must fail the whole call")
	assert.Contains(t, err.Error(), "READONLY")

	assert.True(t, store.needsExpire("kA"), "kA must be forgotten — its delta-equal reply was processed before kC's failure")
	assert.True(t, store.needsExpire("kB"), "kB must be forgotten — its delta-equal reply was processed before kC's failure")
	assert.True(t, store.needsExpire("kC"), "kC was never reached far enough to commit or forget; must stay in its original unseen state")
}

func TestRedisStore_IncrAndGetMulti_PartialFailureStillSettlesProcessedPrefix(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "kA", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"INCRBY", "kB", "1"}, reply: []byte(":1\r\n")},
		// kC's EXPIRE is already on the wire when its INCRBY fails, so the server must answer both.
		{wantArgs: []string{"INCRBY", "kC", "1"}, reply: []byte("-READONLY You can't write against a read only replica.\r\n")},
		{wantArgs: []string{"EXPIRE", "kC", "60"}, reply: []byte(":1\r\n")},
	})

	store := newRedisStore(newRESPClientPool(ln.Addr().String(), "", 0, 1))
	store.commitExpire("kA")
	store.commitExpire("kB")

	entries := []counterIncr{
		{key: "kA", delta: 1, ttl: time.Minute},
		{key: "kB", delta: 1, ttl: time.Minute},
		{key: "kC", delta: 1, ttl: time.Minute},
	}
	_, _, err := store.incrAndGetMulti(entries, nil)
	require.Error(t, err, "kC's READONLY reply must fail the whole call")
	assert.Contains(t, err.Error(), "READONLY")

	assert.True(t, store.needsExpire("kA"), "kA must be forgotten — its delta-equal reply was processed before kC's failure")
	assert.True(t, store.needsExpire("kB"), "kB must be forgotten — its delta-equal reply was processed before kC's failure")
	assert.True(t, store.needsExpire("kC"), "kC was never reached far enough to commit or forget; must stay in its original unseen state")
}

// An ACL can allow INCRBY and deny EXPIRE: an error reply does not confirm the TTL, so the next call
// resends EXPIRE.
func TestRedisStore_IncrBy_ExpireErrorReply_NotConfirmed_ResendsNextCall(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "k", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "k", "60"}, reply: []byte("-NOPERM this user has no permissions to run the 'expire' command\r\n")},
		{wantArgs: []string{"INCRBY", "k", "2"}, reply: []byte(":3\r\n")},
		{wantArgs: []string{"EXPIRE", "k", "60"}, reply: []byte(":1\r\n")},
	})

	store := newRedisStore(newRESPClientPool(ln.Addr().String(), "", 0, 1))
	v, err := incrOne(store, "k", 1, 60*time.Second)
	if err != nil {
		t.Fatalf("incrMulti (call 1): %v", err)
	}
	if v != 1 {
		t.Errorf("incrMulti (call 1) = %d, want 1 (INCRBY still succeeds even though EXPIRE was denied)", v)
	}
	if len(store.expireSeen) != 0 {
		t.Fatalf("expireSeen = %v after an EXPIRE error reply, want empty (must not be recorded as confirmed)", store.expireSeen)
	}
	v, err = incrOne(store, "k", 2, 60*time.Second)
	if err != nil {
		t.Fatalf("incrMulti (call 2): %v", err)
	}
	if v != 3 {
		t.Errorf("incrMulti (call 2) = %d, want 3", v)
	}
}

// Only the entry whose EXPIRE failed resends it.
func TestRedisStore_IncrMulti_ExpireErrorReply_NotConfirmedForThatEntryOnly(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "denied", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "denied", "60"}, reply: []byte("-NOPERM no\r\n")},
		{wantArgs: []string{"INCRBY", "ok", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "ok", "60"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"INCRBY", "denied", "1"}, reply: []byte(":2\r\n")},
		{wantArgs: []string{"EXPIRE", "denied", "60"}, reply: []byte("-NOPERM no\r\n")},
		{wantArgs: []string{"INCRBY", "ok", "1"}, reply: []byte(":2\r\n")},
	})

	store := newRedisStore(newRESPClientPool(ln.Addr().String(), "", 0, 1))
	entries := []counterIncr{
		{key: "denied", delta: 1, ttl: time.Minute},
		{key: "ok", delta: 1, ttl: time.Minute},
	}
	for i := 0; i < 2; i++ {
		got, err := store.incrMulti(entries)
		if err != nil {
			t.Fatalf("incrMulti (batch %d): %v", i+1, err)
		}
		if len(got) != 2 {
			t.Fatalf("incrMulti (batch %d): len(got) = %d, want 2", i+1, len(got))
		}
	}
	if store.needsExpire("ok") {
		t.Error(`needsExpire("ok") = true, want false (its EXPIRE was confirmed)`)
	}
	if !store.needsExpire("denied") {
		t.Error(`needsExpire("denied") = false, want true (its EXPIRE was always denied, never confirmed)`)
	}
}

func TestLimiter_FailOpenFalse_DeadRedisAddress_ReturnsStoreDownViolation(t *testing.T) {
	ln := newFakeListener(t)
	deadAddr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	} // nothing listens at deadAddr from here on

	store := newRedisStore(newRESPClient(deadAddr, "", 0))
	l := newLimiter(store, false)
	scopes := []limitScope{{kind: "user", id: "u", limits: &LimitsConfig{RequestsPerMinute: 100}}}

	v := l.checkAndCount(scopes)
	if v == nil {
		t.Fatal("want a violation when the store is unreachable and failOpen is false")
	}
	if !v.storeDown {
		t.Errorf("v.storeDown = false, want true")
	}
	if v.message != "limit store unavailable" {
		t.Errorf("v.message = %q, want %q", v.message, "limit store unavailable")
	}
}

func TestLimiter_FailOpenTrue_DeadRedisAddress_FallsBackAndAllows(t *testing.T) {
	ln := newFakeListener(t)
	deadAddr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	store := newRedisStore(newRESPClient(deadAddr, "", 0))
	l := newLimiter(store, true)
	scopes := []limitScope{{kind: "user", id: "u", limits: &LimitsConfig{RequestsPerMinute: 100}}}

	if v := l.checkAndCount(scopes); v != nil {
		t.Fatalf("want no violation with failOpen=true and a dead store, got %+v", v)
	}

	got, err := l.fallback.get(windowKey("user", "u", metricReq, windowDay, l.now()))
	if err != nil {
		t.Fatalf("fallback.get: %v", err)
	}
	if got != 1 {
		t.Errorf("fallback req:day counter = %d, want 1 (the request must have been counted in the fallback)", got)
	}
}

// The two store operations of checkAndCount cost about one respCallTimeout in total: the first failure
// latches the store down (limits.go), so the second skips the network.
func TestLimiter_FailOpenTrue_HungRedisServer_FallsBackQuickly(t *testing.T) {
	ln := newHungListener(t)
	store := newRedisStore(newRESPClient(ln.Addr().String(), "", 0))
	l := newLimiter(store, true)
	scopes := []limitScope{{kind: "user", id: "u", limits: &LimitsConfig{RequestsPerMinute: 100}}}

	start := time.Now()
	v := l.checkAndCount(scopes)
	elapsed := time.Since(start)

	if v != nil {
		t.Fatalf("want no violation with failOpen=true and a hung store, got %+v", v)
	}
	if elapsed >= 3*time.Second {
		t.Fatalf("elapsed = %v, want < 3s (one respCallTimeout for the first op, the second latched and skipping the network entirely)", elapsed)
	}
}

// --- needsExpireBatch and settleExpireBatch: the per-batch expire bookkeeping ---

// A key needs EXPIRE until it is confirmed, and again after a delta-equal reply.
func TestRedisStore_NeedsExpireBatch_SettleExpireBatch(t *testing.T) {
	s := newRedisStore(nil) // no network: these methods touch only in-process state
	entries := []counterIncr{{key: "a", delta: 1}}

	sent := s.needsExpireBatch(entries)
	assert.Equal(t, []bool{true}, sent)
	s.settleExpireBatch(entries, sent, []bool{false})
	assert.False(t, s.needsExpire("a"))

	// No EXPIRE this round, but the reply equals the delta: the key was lost.
	sent = s.needsExpireBatch(entries)
	assert.Equal(t, []bool{false}, sent)
	s.settleExpireBatch(entries, sent, []bool{true})
	assert.True(t, s.needsExpire("a"), "a delta-equal reply must forget the key so the next call resends EXPIRE")

	sent = s.needsExpireBatch(entries)
	assert.Equal(t, []bool{true}, sent)
}

func TestRedisStore_NeedsExpireBatch_OneLockForTheWholeSlice(t *testing.T) {
	s := newRedisStore(nil)
	s.commitExpire("hot")
	entries := []counterIncr{{key: "hot", delta: 1}, {key: "cold", delta: 1}}

	got := s.needsExpireBatch(entries)
	assert.Equal(t, []bool{false, true}, got, "hot is already committed; cold is genuinely new")
}

// settleExpireBatch leaves a key alone when it is neither confirmed nor a first write.
func TestRedisStore_SettleExpireBatch_NoCommitNoForgetLeavesKeyUntouched(t *testing.T) {
	s := newRedisStore(nil)
	entries := []counterIncr{{key: "x", delta: 1}, {key: "y", delta: 1}}

	s.settleExpireBatch(entries, []bool{true, false}, []bool{false, false})
	assert.False(t, s.needsExpire("x"), "confirmed[0]=true must commit x")
	assert.True(t, s.needsExpire("y"), "neither confirmed nor firstWrite for y must leave it unseen")

	s.commitExpire("y")
	s.settleExpireBatch(entries, []bool{false, false}, []bool{false, true})
	assert.True(t, s.needsExpire("y"), "firstWrite[1]=true with confirmed[1]=false must forget y")
	assert.False(t, s.needsExpire("x"), "x must be untouched by a settle call that neither commits nor forgets it")
}

// settleExpireBatch also evicts FIFO through commitExpireLocked.
func TestRedisStore_CommitExpireLocked_BoundedEviction(t *testing.T) {
	s := newRedisStore(nil)
	entries := make([]counterIncr, 0, expireOnceCacheMax+1)
	for i := 0; i <= expireOnceCacheMax; i++ {
		entries = append(entries, counterIncr{key: fmt.Sprintf("key-%d", i), delta: 1})
	}
	sent := s.needsExpireBatch(entries)
	firstWrite := make([]bool, len(entries))
	s.settleExpireBatch(entries, sent, firstWrite)

	if got := len(s.expireSeen); got != expireOnceCacheMax {
		t.Errorf("len(expireSeen) = %d, want exactly %d (bounded)", got, expireOnceCacheMax)
	}
	if !s.needsExpire("key-0") {
		t.Error("needsExpire(key-0) after the tracker wrapped = false, want true (evicted, so unseen again)")
	}
}

// The limiter must see an outage as a store error, not a zero reading.
func TestRedisStore_Get_DownServer_ReturnsError(t *testing.T) {
	ln := newFakeListener(t)
	deadAddr := ln.Addr().String()
	require.NoError(t, ln.Close())

	store := newRedisStore(newRESPClient(deadAddr, "", 0))
	_, err := getOne(store, "k")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "redisStore: getMulti")
}

// --- absolute (last-seen SET) entries ---

// An absolute entry sends one "SET key v EX secs" and returns its own delta as the value.
func TestRedisStore_IncrMulti_AbsoluteEntry_SendsSetNotIncrby(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"SET", "llmgw:seen:user:alice", "1700000000", "EX", "34560000"}, reply: []byte("+OK\r\n")},
	})

	store := newRedisStore(newRESPClient(ln.Addr().String(), "", 0))
	got, err := store.incrMulti([]counterIncr{
		{key: "llmgw:seen:user:alice", delta: 1700000000, ttl: monthWindowTTL, absolute: true},
	})
	if err != nil {
		t.Fatalf("incrMulti: %v", err)
	}
	if len(got) != 1 || got[0] != 1700000000 {
		t.Errorf("got = %v, want [1700000000]", got)
	}
}

// Both kinds go in one pipeline.
func TestRedisStore_IncrMulti_MixedAbsoluteAndIncr_OneEmptyPipeline(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"INCRBY", "llmgw:user:alice:req:min:202609231030", "1"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"EXPIRE", "llmgw:user:alice:req:min:202609231030", "120"}, reply: []byte(":1\r\n")},
		{wantArgs: []string{"SET", "llmgw:seen:user:alice", "42", "EX", "34560000"}, reply: []byte("+OK\r\n")},
	})

	store := newRedisStore(newRESPClient(ln.Addr().String(), "", 0))
	got, err := store.incrMulti([]counterIncr{
		{key: "llmgw:user:alice:req:min:202609231030", delta: 1, ttl: minWindowTTL},
		{key: "llmgw:seen:user:alice", delta: 42, ttl: monthWindowTTL, absolute: true},
	})
	if err != nil {
		t.Fatalf("incrMulti: %v", err)
	}
	if len(got) != 2 || got[0] != 1 || got[1] != 42 {
		t.Errorf("got = %v, want [1 42]", got)
	}
}

// A reply other than "OK" is an error.
func TestRedisStore_IncrMulti_AbsoluteEntry_UnexpectedReplyType_Errors(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"SET", "llmgw:seen:user:alice", "1", "EX", "60"}, reply: []byte(":1\r\n")}, // integer, not "OK"
	})

	store := newRedisStore(newRESPClient(ln.Addr().String(), "", 0))
	_, err := store.incrMulti([]counterIncr{
		{key: "llmgw:seen:user:alice", delta: 1, ttl: time.Minute, absolute: true},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected SET reply")
}

// The error for an absolute entry must name SET, not INCRBY: an ACL can deny only one of them.
func TestRedisStore_IncrMulti_AbsoluteEntry_ErrorReplySaysSET(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"SET", "llmgw:seen:user:alice", "1", "EX", "60"}, reply: []byte("-NOPERM this user has no permissions to run the 'set' command\r\n")},
	})

	store := newRedisStore(newRESPClient(ln.Addr().String(), "", 0))
	_, err := store.incrMulti([]counterIncr{
		{key: "llmgw:seen:user:alice", delta: 1, ttl: time.Minute, absolute: true},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SET failed")
	assert.NotContains(t, err.Error(), "INCRBY failed")
}

func TestRedisStore_NeedsExpireBatch_AbsoluteEntry_AlwaysFalse(t *testing.T) {
	s := newRedisStore(nil)
	s.commitExpire("llmgw:seen:user:alice") // even a "committed" key stays false for an absolute entry
	got := s.needsExpireBatch([]counterIncr{
		{key: "llmgw:seen:user:alice", delta: 1, absolute: true},
		{key: "llmgw:user:alice:req:min:x", delta: 1},
	})
	assert.Equal(t, []bool{false, true}, got)
}

// incrAndGetMulti sends SET for an absolute entry, before the read keys.
func TestRedisStore_IncrAndGetMulti_AbsoluteEntry_SendsSetAlongsideReads(t *testing.T) {
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"SET", "llmgw:seen:user:alice", "9", "EX", "60"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"GET", "llmgw:user:alice:tokin:day:x"}, reply: []byte("$3\r\n100\r\n")},
	})

	store := newRedisStore(newRESPClient(ln.Addr().String(), "", 0))
	incrVals, readVals, err := store.incrAndGetMulti(
		[]counterIncr{{key: "llmgw:seen:user:alice", delta: 9, ttl: time.Minute, absolute: true}},
		[]string{"llmgw:user:alice:tokin:day:x"},
	)
	if err != nil {
		t.Fatalf("incrAndGetMulti: %v", err)
	}
	if len(incrVals) != 1 || incrVals[0] != 9 {
		t.Errorf("incrVals = %v, want [9]", incrVals)
	}
	if len(readVals) != 1 || readVals[0] != 100 {
		t.Errorf("readVals = %v, want [100]", readVals)
	}
}
