package traefikllmgateway

import "sync"

const (
	smartTopShareWidth   = 5
	smartTopShareBuckets = 400
	// smartTopShareMinSample is the sample count below which the configured top minScore applies.
	smartTopShareMinSample = 500
	// smartTopShareWindow halves the histogram, so the threshold follows the traffic.
	smartTopShareWindow = 20000
	// smartTopShareEvery spaces the quantile walk, which is too slow under yaegi to run per request.
	smartTopShareEvery = 64
	maxSmartTopShare   = 99
)

// smartTopShare sets the top tier threshold from the routed values (score plus margin) of this process,
// so that at most percent of the sampled asks reach the top tier by score.
type smartTopShare struct {
	counts                  []int
	percent, total, pending int
	// quantile is the last computed threshold, or -1 while the sample is too small.
	quantile int
	mu       sync.Mutex
}

func newSmartTopShare(percent int) *smartTopShare {
	return &smartTopShare{percent: percent, counts: make([]int, smartTopShareBuckets), quantile: -1}
}

func (s *smartTopShare) observe(value int) {
	bucket := smartMinInt(smartMaxInt(value, 0)/smartTopShareWidth, smartTopShareBuckets-1)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counts[bucket]++
	s.total++
	s.pending++
	if s.total < smartTopShareMinSample || (s.quantile >= 0 && s.pending < smartTopShareEvery) {
		return
	}
	if s.total >= smartTopShareWindow {
		s.total = 0
		for i := 0; i < len(s.counts); i++ {
			s.counts[i] /= 2
			s.total += s.counts[i]
		}
	}
	s.pending = 0
	// The upper edge of the last bucket that does not fit the budget: a lower edge would let through
	// the whole bucket, and the scores sit in large groups on the intent bases.
	above, edge := 0, 0
	for i := len(s.counts) - 1; i >= 0; i-- {
		above += s.counts[i]
		if above*100 > s.percent*s.total {
			edge = i + 1
			break
		}
	}
	s.quantile = edge * smartTopShareWidth
}

// threshold is the value the top tier needs: the configured one until the sample is large enough, then
// the quantile, which stays above below, the threshold of the tier under the top.
func (s *smartTopShare) threshold(below, configured int) int {
	s.mu.Lock()
	q := s.quantile
	s.mu.Unlock()
	if q < 0 {
		return configured
	}
	return smartMaxInt(q, below+1)
}

// rank maps a routed value to a tier with the top threshold top.
func (rt *smartRouter) topShareRank(value, top int) int {
	last := len(rt.tiers) - 1
	if value >= top {
		return last
	}
	return smartMinInt(smartTierForScore(rt, value), last-1)
}

// applyTopShare records the ask and re-ranks a live verdict against the quantile threshold.
func (rt *smartRouter) applyTopShare(v smartVerdict, sample bool) smartVerdict {
	if rt.topShare == nil {
		return v
	}
	last := len(rt.tiers) - 1
	value := v.score + smartScaled(rt, rt.riskZ*v.sigma/100, v.score)
	top := rt.topShare.threshold(rt.tierMin(last-1), rt.tierMin(last))
	v.rank, v.freeRank = rt.topShareRank(value, top), rt.topShareRank(v.score, top)
	if sample {
		rt.topShare.observe(value)
	}
	return v
}
