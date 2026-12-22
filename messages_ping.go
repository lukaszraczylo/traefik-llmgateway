package traefikllmgateway

import "time"

const anthropicPingData = `{"type":"ping"}`

// startPings arms the ping timer. Only start calls it, so no ping precedes
// message_start and failover stays possible until the upstream answers. The
// caller holds s.mu.
func (s *anthropicStreamWriter) startPings() {
	if s.pingEvery <= 0 || s.pingsDone {
		return
	}
	s.lastWrite = time.Now()
	s.pingTimer = time.AfterFunc(s.pingEvery, s.ping)
}

// ping runs on the timer goroutine. It writes only after pingEvery without an event.
func (s *anthropicStreamWriter) ping() {
	s.mu.Lock()
	defer s.mu.Unlock()
	// net/http recovers only the request goroutine, so a panic here would end the process.
	defer func() {
		if rec := recover(); rec != nil {
			s.pingsDone = true
			s.onPingPanic(rec)
		}
	}()
	if s.pingsDone {
		return
	}
	if quiet := time.Since(s.lastWrite); quiet < s.pingEvery {
		s.pingTimer.Reset(s.pingEvery - quiet)
		return
	}
	if s.muted != nil && s.muted() {
		s.pingTimer.Reset(s.pingEvery)
		return
	}
	if err := s.sse.writeEvent("ping", []byte(anthropicPingData)); err != nil {
		s.pingsDone = true // the client is gone, and the status writer kept the error
		return
	}
	s.lastWrite = time.Now()
	s.pingTimer.Reset(s.pingEvery)
}

// stopPings guarantees that no ping writes after it returns.
func (s *anthropicStreamWriter) stopPings() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.haltPings()
}

func (s *anthropicStreamWriter) haltPings() {
	s.pingsDone = true
	if s.pingTimer != nil {
		s.pingTimer.Stop()
	}
}
