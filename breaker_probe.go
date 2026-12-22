package traefikllmgateway

// requestBreakerProbeLease is how long one request holds the probe of a half-open breaker. A probe with no
// outcome after it lets every request in, so a probe that was never sent cannot keep a provider demoted.
const requestBreakerProbeLease = requestBreakerOpenDuration

// gateProbes moves a half-open provider that another request is probing behind the other candidates.
// It drops nothing, so a request with no other candidate keeps the order it had.
func (t *requestHealthTracker) gateProbes(list []resolveCandidate) []resolveCandidate {
	if t == nil || t.probeLease <= 0 {
		return list
	}
	ready := make([]resolveCandidate, 0, len(list))
	var waiting []resolveCandidate
	for _, c := range list {
		// Only the candidate that this request tries first takes the lease.
		if t.admitProbe(c.providerName, len(ready) == 0) {
			ready = append(ready, c)
		} else {
			waiting = append(waiting, c)
		}
	}
	return append(ready, waiting...)
}

// admitProbe reports whether a request may use provider now, and takes the probe lease when take is set.
func (t *requestHealthTracker) admitProbe(provider string, take bool) bool {
	fleet := t.shared != nil && t.shared.halfOpen(provider)
	st := t.stateFor(provider)
	st.mu.Lock()
	defer st.mu.Unlock()
	now := t.nowFn()
	if !fleet && (!st.open || now.Before(st.openUntil)) {
		return true
	}
	if st.probeUntil.IsZero() {
		if take {
			st.probeUntil = now.Add(t.probeLease)
		}
		return true
	}
	return !now.Before(st.probeUntil)
}

// halfOpen reports whether the fleet breaker tripped, its open time is over and no success closed it yet.
func (b *sharedBreaker) halfOpen(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.opensSeen[id] > 0 && b.openUntil[id] <= b.nowFn().UnixMilli()
}
