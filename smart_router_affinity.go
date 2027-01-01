package traefikllmgateway

// Loop affinity keeps a conversation on the candidate that served it, so the provider's prompt
// cache survives. It only reorders one tier of an adaptive router with a live session.

// smartSession.cand is 0 when unknown, smartAffinityNone after a failure, else a candidate hash.
const smartAffinityNone = 1

// smartAffinityHash includes the tier, so affinity never carries over to another tier.
func smartAffinityHash(tier string, cand resolveCandidate) int {
	h := smartTextHash(smartArmKey(tier, cand))
	if h <= smartAffinityNone {
		h += smartAffinityNone + 1
	}
	return h
}

// smartAffinityOrder moves the stored candidate to the front when eligible; the others keep their order.
func smartAffinityOrder(stored int, tier string, cands []resolveCandidate, eligible func(resolveCandidate) bool) []resolveCandidate {
	if stored <= smartAffinityNone {
		return cands
	}
	for i := 0; i < len(cands); i++ {
		if smartAffinityHash(tier, cands[i]) != stored {
			continue
		}
		if i == 0 || !eligible(cands[i]) {
			return cands
		}
		out := make([]resolveCandidate, 0, len(cands))
		out = append(out, cands[i])
		out = append(out, cands[:i]...)
		return append(out, cands[i+1:]...)
	}
	return cands
}

// smartAffinityAfter is the stored value after a request: answered is 0 when no candidate answered
// well, and failed lists the candidates that failed. It is idempotent.
func smartAffinityAfter(stored, answered int, failed []int) int {
	if answered != 0 {
		return answered
	}
	for i := 0; i < len(failed); i++ {
		if failed[i] == stored {
			return smartAffinityNone
		}
	}
	return stored
}

func (rt *smartRouter) loopAffinity() bool {
	return rt.bandit != nil && rt.bandit.cfg.loopAffinity && rt.session.live
}

// affinityOrder applies the session's affinity to one tier's candidates.
func (g *Gateway) affinityOrder(rt *smartRouter, tier string, cands []resolveCandidate, sc *smartSessionRun) []resolveCandidate {
	if sc == nil || !rt.loopAffinity() {
		return cands
	}
	eligible := func(cand resolveCandidate) bool {
		return g.affinityEligible(cand) && !rt.bandit.tooSlow(tier, cand, cands, g.affinityEligible)
	}
	return smartAffinityOrder(sc.sess.cand, tier, cands, eligible)
}

// affinityEligible refuses a saturated provider, and a candidate whose provider or model breaker is open or half-open.
func (g *Gateway) affinityEligible(cand resolveCandidate) bool {
	inFlight, limit := g.providerLoad(cand.providerName)
	if smartSaturated(inFlight, limit) {
		return false
	}
	return !g.failoverHealth.candidateOpen(cand.providerName, cand.upstreamModel)
}

// planAffinity is the change one finished request makes to the stored affinity.
func planAffinity(plan *routerPlan, attempt int, served, bad bool) (int, []int) {
	answered := 0
	var failed []int
	for i := 0; i <= attempt; i++ {
		h := smartAffinityHash(plan.entries[i].tier, plan.entries[i].cand)
		switch {
		case i < attempt:
			failed = append(failed, h)
		case served && !bad:
			// A response-cache hit reached no provider, so no prompt cache moved.
			if !plan.cacheHit {
				answered = h
			}
		case !plan.clientEnded:
			failed = append(failed, h)
		}
	}
	return answered, failed
}
