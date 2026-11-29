package traefikllmgateway

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"
)

const flood = 200000

func TestAnthropicStreamWriter_EmptyToolBlocksCannotGrowQueueUnbounded(t *testing.T) {
	sw := newAnthropicStreamWriter(httptest.NewRecorder(), "m")
	if _, err := sw.Write(oaiFrame(toolFrame(0, "call_a", "alpha", ""))); err != nil {
		t.Fatal(err)
	}
	var err error
	for i := 1; i <= flood && err == nil; i++ {
		_, err = sw.Write(oaiFrame(toolFrame(i, "", "", "")))
	}
	if !errors.Is(err, errUpstream) {
		t.Fatalf("err = %v, want errUpstream before the flood ended", err)
	}
	if len(sw.queue) > maxStreamToolBlocks {
		t.Fatalf("queue holds %d blocks", len(sw.queue))
	}
}

func TestAnthropicStreamWriter_ToolIndexCountBounded(t *testing.T) {
	sw := newAnthropicStreamWriter(httptest.NewRecorder(), "m")
	var err error
	for i := 0; i < flood && err == nil; i++ {
		_, err = sw.Write(oaiFrame(toolFrame(i, "", "", "")))
	}
	if !errors.Is(err, errUpstream) {
		t.Fatalf("err = %v, want errUpstream before the flood ended", err)
	}
	if len(sw.tools) > maxStreamToolBlocks {
		t.Fatalf("tools map holds %d entries", len(sw.tools))
	}
}

func TestAnthropicStreamWriter_QueuedBlockChargedFixedOverhead(t *testing.T) {
	sw := newAnthropicStreamWriter(httptest.NewRecorder(), "m")
	sw.queueCap = 10 * queuedBlockOverhead
	if _, err := sw.Write(oaiFrame(toolFrame(0, "call_a", "alpha", ""))); err != nil {
		t.Fatal(err)
	}
	var err error
	for i := 1; i <= 20 && err == nil; i++ {
		_, err = sw.Write(oaiFrame(toolFrame(i, "", "", "")))
	}
	if !errors.Is(err, errUpstream) {
		t.Fatalf("err = %v, want errUpstream once empty blocks exhaust the queue cap", err)
	}
}

func TestAnthropicStreamWriter_ToolBlocksUnderBoundStillWork(t *testing.T) {
	_, evs := runStreamWriter(t, usage{},
		toolFrame(0, "call_a", "alpha", `{"a":1}`),
		toolFrame(1, "call_b", "beta", `{"b":2}`),
		toolFrame(2, "call_c", "gamma", `{"c":3}`),
	)
	if starts := blockStarts(evs); len(starts) != 3 {
		t.Fatalf("starts = %v, want 3 blocks", starts)
	}
}

func TestAnthropicStreamWriter_IDChurnOnOneIndexBounded(t *testing.T) {
	sw := newAnthropicStreamWriter(httptest.NewRecorder(), "m")
	var err error
	for i := 0; i < flood && err == nil; i++ {
		_, err = sw.Write(oaiFrame(toolFrame(0, fmt.Sprintf("call_%d", i), "n", "")))
	}
	if !errors.Is(err, errUpstream) {
		t.Fatalf("err = %v, want errUpstream before the flood ended", err)
	}
	if len(sw.queue) > maxStreamToolBlocks {
		t.Fatalf("queue holds %d blocks", len(sw.queue))
	}
}
