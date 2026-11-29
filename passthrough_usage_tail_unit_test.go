package traefikllmgateway

import (
	"bytes"
	"testing"
)

func TestCappedAccountingBuffer_KeepsBoundedRollingTailAfterCap(t *testing.T) {
	c := &cappedAccountingBuffer{}
	chunk := bytes.Repeat([]byte("x"), 32<<10)
	total := 0
	for total <= maxAccountingTeeBytes+3*sseAccountingTailBytes {
		if n, err := c.Write(chunk); n != len(chunk) || err != nil {
			t.Fatalf("Write = %d, %v", n, err)
		}
		total += len(chunk)
	}
	end := []byte("END-MARKER")
	_, _ = c.Write(end)
	if c.buf.Len() != maxAccountingTeeBytes || !c.truncated {
		t.Fatalf("head len = %d truncated = %v, want cap and truncated", c.buf.Len(), c.truncated)
	}
	tail := c.tailBytes()
	if len(tail) == 0 || len(tail) > sseAccountingTailBytes {
		t.Fatalf("tail len = %d, want 1..%d", len(tail), sseAccountingTailBytes)
	}
	if !bytes.HasSuffix(tail, end) {
		t.Errorf("tail does not end with the last bytes written")
	}
}

func TestExtractTruncatedJSONUsage_PicksLastUsageKeyOutsideStrings(t *testing.T) {
	head := []byte(`{"model":"gpt-5","choices":[{"message":{"content":"text \"usage\": {\"prompt_tokens\": 9}"}}],"usage" : {"prompt_tokens":5,"completion_tokens":6}`)
	u, model := extractTruncatedJSONUsage(providerTypeOpenAI, "up", head, nil)
	if u.prompt != 5 || u.completion != 6 || model != "gpt-5" {
		t.Fatalf("usage = %+v model = %q, want 5/6 gpt-5", u, model)
	}
	if u, _ := extractTruncatedJSONUsage(providerTypeOpenAI, "up", []byte(`{"a":"b"`), nil); u.total() != 0 {
		t.Errorf("usage without a usage key = %+v, want zero", u)
	}
}

func TestPassthroughSSE_TailBufferUnchanged(t *testing.T) {
	b := &sseAccountingBuffer{}
	chunk := bytes.Repeat([]byte("y"), 10<<10)
	for i := 0; i < 40; i++ {
		_, _ = b.Write(chunk)
	}
	_, _ = b.Write([]byte("LAST"))
	tail := b.tailBytes()
	if len(tail) != sseAccountingTailBytes || !bytes.HasSuffix(tail, []byte("LAST")) {
		t.Fatalf("tail len = %d suffix ok = %v, want %d bytes ending LAST", len(tail), bytes.HasSuffix(tail, []byte("LAST")), sseAccountingTailBytes)
	}
	if b.head.Len() != sseAccountingHeadBytes {
		t.Errorf("head len = %d, want %d", b.head.Len(), sseAccountingHeadBytes)
	}
	big := &sseAccountingBuffer{}
	_, _ = big.Write(bytes.Repeat([]byte("z"), 3*sseAccountingTailBytes))
	if len(big.tailBytes()) != sseAccountingTailBytes {
		t.Errorf("single oversized write tail len = %d, want %d", len(big.tailBytes()), sseAccountingTailBytes)
	}
}
