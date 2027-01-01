package traefikllmgateway

import "time"

// requestBreakerProbeLease is how long one attempt holds the probe of a half-open breaker. After it, the
// next attempt can take the lease, so a probe with no outcome cannot keep a candidate demoted.
const requestBreakerProbeLease = requestBreakerOpenDuration

// gateProbes moves a candidate whose half-open provider or model another request is probing behind the other candidates.
// It drops nothing and takes no lease: a candidate list can hold providers that are never tried.
func (t *requestHealthTracker) gateProbes(list []resolveCandidate) []resolveCandidate {
	if t == nil || t.probeLease <= 0 || len(list) < 2 {
		return list
	}
	ready := make([]resolveCandidate, 0, len(list))
	var waiting []resolveCandidate
	for _, c := range list {
		if t.probing(c.providerName) || t.probing(modelBreakerID(c.providerName, c.upstreamModel)) {
			waiting = append(waiting, c)
		} else {
			ready = append(ready, c)
		}
	}
	return append(ready, waiting...)
}

// probing reports whether the breaker id is half-open and a request holds its probe lease.
func (t *requestHealthTracker) probing(id string) bool {
	st := t.peek(id)
	if st == nil {
		return false
	}
	fleet := t.fleetHalfOpen(id)
	st.mu.Lock()
	defer st.mu.Unlock()
	now := t.nowFn()
	return st.halfOpenLocked(now, fleet) && now.Before(st.probeUntil)
}

// probeLeases are the leases one attempt holds on its provider and model breakers.
type probeLeases struct {
	provider time.Time
	model    time.Time
}

// claimProbes takes the leases of whichever of the candidate's breakers are half-open.
func (t *requestHealthTracker) claimProbes(provider, upstreamModel string) probeLeases {
	var l probeLeases
	l.provider = t.claimProbe(provider)
	l.model = t.claimProbe(modelBreakerID(provider, upstreamModel))
	return l
}

func (t *requestHealthTracker) releaseProbes(provider, upstreamModel string, l probeLeases) {
	t.releaseProbe(provider, l.provider)
	t.releaseProbe(modelBreakerID(provider, upstreamModel), l.model)
}

// claimProbe takes the probe lease of a half-open breaker for the attempt that follows. A non-zero deadline
// makes the caller the holder, which records the outcome and then passes the deadline to releaseProbe.
func (t *requestHealthTracker) claimProbe(id string) time.Time {
	if t == nil || t.probeLease <= 0 {
		return time.Time{}
	}
	fleet := t.fleetHalfOpen(id)
	if !fleet && t.peek(id) == nil {
		return time.Time{}
	}
	st := t.stateFor(id)
	st.mu.Lock()
	defer st.mu.Unlock()
	now := t.nowFn()
	if isModelBreakerID(id) {
		st.expireLocked(now)
	}
	if !st.halfOpenLocked(now, fleet) || now.Before(st.probeUntil) {
		return time.Time{}
	}
	st.probeUntil = now.Add(t.probeLease)
	return st.probeUntil
}

// releaseProbe ends the lease that claimProbe gave with this deadline, and no later one.
func (t *requestHealthTracker) releaseProbe(id string, lease time.Time) {
	if t == nil || lease.IsZero() {
		return
	}
	st := t.stateFor(id)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.probeUntil.Equal(lease) {
		st.probeUntil = time.Time{}
	}
}

func (t *requestHealthTracker) fleetHalfOpen(id string) bool {
	return t.shared != nil && t.shared.halfOpen(id)
}

// halfOpenLocked reports whether the cooldown of a local or fleet trip is over with no success since.
// Callers must hold st.mu.
func (st *requestHealthState) halfOpenLocked(now time.Time, fleet bool) bool {
	return fleet || (st.open && !now.Before(st.openUntil))
}

// halfOpen reports whether the fleet breaker tripped, its open time is over and no success closed it yet.
func (b *sharedBreaker) halfOpen(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.opensSeen[id] > 0 && b.openUntil[id] <= b.nowFn().UnixMilli()
}
