package traefikllmgateway

import "time"

// requestBreakerProbeLease is how long one attempt holds the probe of a half-open breaker. After it, the
// next attempt can take the lease, so a probe with no outcome cannot keep a provider demoted.
const requestBreakerProbeLease = requestBreakerOpenDuration

// gateProbes moves a half-open provider that another request is probing behind the other candidates.
// It drops nothing and takes no lease: a candidate list can hold providers that are never tried.
func (t *requestHealthTracker) gateProbes(list []resolveCandidate) []resolveCandidate {
	if t == nil || t.probeLease <= 0 || len(list) < 2 {
		return list
	}
	ready := make([]resolveCandidate, 0, len(list))
	var waiting []resolveCandidate
	for _, c := range list {
		if t.probing(c.providerName) {
			waiting = append(waiting, c)
		} else {
			ready = append(ready, c)
		}
	}
	return append(ready, waiting...)
}

// probing reports whether provider is half-open and a request holds its probe lease.
func (t *requestHealthTracker) probing(provider string) bool {
	fleet := t.fleetHalfOpen(provider)
	st := t.stateFor(provider)
	st.mu.Lock()
	defer st.mu.Unlock()
	now := t.nowFn()
	return st.halfOpenLocked(now, fleet) && now.Before(st.probeUntil)
}

// claimProbe takes the probe lease of a half-open provider for the attempt that follows. A true result
// makes the caller the holder, which must record an outcome or call releaseProbe.
func (t *requestHealthTracker) claimProbe(provider string) bool {
	if t == nil || t.probeLease <= 0 {
		return false
	}
	fleet := t.fleetHalfOpen(provider)
	st := t.stateFor(provider)
	st.mu.Lock()
	defer st.mu.Unlock()
	now := t.nowFn()
	if !st.halfOpenLocked(now, fleet) || now.Before(st.probeUntil) {
		return false
	}
	st.probeUntil = now.Add(t.probeLease)
	return true
}

// releaseProbe ends the lease of an attempt that told nothing about the provider.
func (t *requestHealthTracker) releaseProbe(provider string) {
	st := t.stateFor(provider)
	st.mu.Lock()
	defer st.mu.Unlock()
	st.probeUntil = time.Time{}
}

func (t *requestHealthTracker) fleetHalfOpen(provider string) bool {
	return t.shared != nil && t.shared.halfOpen(provider)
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
