package traefikllmgateway

import (
	"context"
	"sync/atomic"
	"time"
)

const (
	deadlineArmed int32 = iota
	deadlineCommitted
	deadlineFired
)

// deadlineGuard is maxTotalDuration for one request. The first write to the client and the timer
// race for state, so a response that started is never cut. A nil guard means no deadline.
type deadlineGuard struct {
	timer  *time.Timer
	cancel context.CancelFunc
	state  int32
}

func startDeadline(ctx context.Context, d time.Duration) (context.Context, *deadlineGuard) {
	ctx, cancel := context.WithCancel(ctx)
	g := &deadlineGuard{cancel: cancel}
	g.timer = time.AfterFunc(d, func() {
		if atomic.CompareAndSwapInt32(&g.state, deadlineArmed, deadlineFired) {
			g.cancel()
		}
	})
	return ctx, g
}

// commit disarms the deadline and reports whether it had not fired first.
func (g *deadlineGuard) commit() bool {
	if g == nil {
		return true
	}
	if atomic.CompareAndSwapInt32(&g.state, deadlineArmed, deadlineCommitted) {
		return true
	}
	return atomic.LoadInt32(&g.state) == deadlineCommitted
}

func (g *deadlineGuard) fired() bool {
	return g != nil && atomic.LoadInt32(&g.state) == deadlineFired
}

func (g *deadlineGuard) stop() {
	if g == nil {
		return
	}
	g.timer.Stop()
	g.cancel()
}
