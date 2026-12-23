package traefikllmgateway

import (
	"context"
	"fmt"
	"hash/fnv"
	"net/http"
	"strconv"
	"time"
)

const (
	headerRoutedModel = "X-Llmgw-Routed-Model"
	headerRouterTier  = "X-Llmgw-Router-Tier"
	// headerRouterReason and headerRouterScore are set only on routers with tiers.
	headerRouterReason = "X-Llmgw-Router-Reason"
	headerRouterScore  = "X-Llmgw-Router-Score"
	// headerRouterDowngraded names the tier a saturated router started below.
	headerRouterDowngraded = "X-Llmgw-Router-Downgraded"
	smartReasonSaturated   = "saturated"
	routerOwnedBy          = "smart-router"
)

// routerTargetError is returned when a router cannot serve a request at all.
// Callers detect it by type assertion; errors.As panics under yaegi.
type routerTargetError struct {
	message string
	status  int
}

func (e *routerTargetError) Error() string { return e.message }

type routerPlanEntry struct {
	tier string
	cand resolveCandidate
}

// routerPlan is the ordered attempt list for one routed request.
type routerPlan struct {
	// pickFallback returns the timeout-fallback entry; nil unless the router has timeoutFallback.
	pickFallback func() (routerPlanEntry, bool)
	// sess is the router's session for this request; nil when the router does not use sessions.
	sess *smartSessionRun
	// bandit is the router's bandit when selection is adaptive; the outcome of each attempt feeds it.
	bandit    *smartBandit
	reason    string
	startTier string
	// floorCause is the closed-set reason the request sits above its score tier; empty for tierless routers.
	floorCause string
	// bumpCause is why the session raised the tier; empty when it did not.
	bumpCause string
	// scoreBand is the 50-point step of the score before the risk margin; empty for tierless routers.
	scoreBand string
	// askSize and askIntent label the ask counter; askSize is empty for tierless routers.
	askSize string
	// score is the score before the risk margin; empty for tierless routers.
	score     string
	askIntent string
	// mathHits labels the math marker counter; empty unless the ask has the math intent.
	mathHits []string
	// shadowTier is the tier the router's shadowWeights chose; empty when unset.
	shadowTier string
	// scoreTier and shadowScoreTier are the tiers of the two scores alone; empty unless a new ask was scored twice.
	scoreTier       string
	shadowScoreTier string
	// heuristicTier, decisionTier and decisionOutcome describe the decision-model call; empty when none was made.
	heuristicTier   string
	decisionTier    string
	decisionOutcome string
	// downgradedFrom is the classified tier a saturation downgrade started below; empty when not downgraded.
	downgradedFrom string
	router         string
	// fallbackFrom is the first attempted tier once the extra attempt was added; empty before.
	fallbackFrom string
	entries      []routerPlanEntry
	// margin is the score points that the risk margin added.
	margin int
	// promptBytes is the size estimate that calibration compares with reported usage.
	promptBytes int64
	// firstByte is the router's per-attempt first-byte deadline; 0 means none.
	firstByte time.Duration
	// fallbackAt is the index of the extra attempt in entries; 0 means none.
	fallbackAt int
	// clientCap is the client's own output cap, 0 when absent or capCutNeutral is off.
	clientCap int64
	// calibrate is true when the router counts this request's outcome for threshold calibration.
	calibrate bool
	// maxTokensSet is true when the client capped the output; a length cut is then its own choice.
	maxTokensSet bool
	// slowSeen is set when an attempt missed the first-byte deadline.
	slowSeen bool
	// newAsk is true when the request brings a new ask, not a tool-loop step.
	newAsk bool
	// clientEnded is set when the last attempt ended for a reason that says nothing about its model.
	clientEnded bool
	// capCut is set when the client's own cap cut the last answer.
	capCut bool
	// firstOutput times each attempt to its first output instead of its first byte.
	firstOutput bool
	// outputDeadline makes firstByteTimeout wait for first output and holds the stream until then.
	outputDeadline bool
	// cacheHit is set when the response cache answered, so no model gave a sample.
	cacheHit bool
	hasImage bool
}

func (p *routerPlan) candidates() []resolveCandidate {
	out := make([]resolveCandidate, len(p.entries))
	for i := range p.entries {
		out[i] = p.entries[i].cand
	}
	return out
}

type routerSkips struct {
	// largest is the context-skipped candidate with the biggest known window.
	largest                                       *routerPlanEntry
	denied, unresolved, vision, context, unpriced int
	largestCtx                                    int
}

func (s routerSkips) total() int {
	return s.denied + s.unresolved + s.vision + s.context + s.unpriced
}

func (s routerSkips) detail() string {
	return fmt.Sprintf("skipped: %d denied, %d unresolved, %d without vision, %d too small for the prompt, %d unpriced under a cost budget",
		s.denied, s.unresolved, s.vision, s.context, s.unpriced)
}

type routerRequestFacts struct {
	promptBytes  int64
	imageTokens  int64
	outputTokens int64
	hasImage     bool
	costBudget   bool
}

func smartTextHash(s string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return int(h.Sum32() & 0x7fffffff)
}

// planSmartRouter validates access and builds the attempt list: tiers from the
// classified rank upward, never below it. A tier never takes the last slot while
// a higher tier has a usable candidate, so escalation stays reachable.
// Invariants plan_bounded (at most maxAttempts entries) and downgrade_gated (a lower start needs the
// saturation gate) have one runtime exception: with timeoutFallback, addTimeoutFallback appends one
// lower-tier entry after an all-slow plan, so entries can reach maxAttempts+1.
func (g *Gateway) planSmartRouter(ctx context.Context, rt *smartRouter, req map[string]any, endpoint string, hdr http.Header, grp *group, scopes []limitScope) (*routerPlan, error) {
	if !grp.allowsModelName(rt.name) {
		return nil, errModelDenied
	}
	// A tiered router (tiers + classifier) ranks a prompt, which neither
	// embeddings nor rerank has in the chat sense; only a router declared
	// with models can serve them, by balancing across its own model list.
	if !rt.tierless {
		switch endpoint {
		case cacheEndpointEmbeddings:
			return nil, &routerTargetError{status: http.StatusBadRequest, message: fmt.Sprintf("smart router %q does not support embeddings; request an embedding model directly, or a router declared with models", rt.name)}
		case cacheEndpointRerank:
			return nil, &routerTargetError{status: http.StatusBadRequest, message: fmt.Sprintf("smart router %q does not support rerank; request a rerank model directly, or a router declared with models", rt.name)}
		}
	}
	g.registry.noteRouterShadow(rt.name, grp)
	g.touchRouterLearning(rt)

	var cls smartClassification
	var sess *smartSessionRun
	if rt.tierless {
		cls = smartTierlessClassification(req, endpoint)
	} else {
		cls, sess = g.classifyWithSession(ctx, rt, req, endpoint, hdr, scopes)
	}
	start, reason, scored, hasImage := cls.rank, cls.reason, cls.scoredText, cls.hasImage
	promptBytes, imageTokens := smartPromptBytes(req, endpoint)
	facts := routerRequestFacts{
		hasImage:     hasImage,
		promptBytes:  promptBytes,
		imageTokens:  imageTokens,
		outputTokens: requestedOutputTokens(req, endpoint),
		costBudget:   !g.cfg.AllowUnpricedWithCostBudget && scopesHaveCostBudget(scopes),
	}
	plan := &routerPlan{router: rt.name, reason: reason, floorCause: cls.floorCause, scoreBand: smartScoreBand(cls.score), startTier: rt.tiers[start].name, promptBytes: promptBytes, hasImage: hasImage, maxTokensSet: facts.outputTokens > 0, sess: sess, calibrate: rt.calibState != nil, bandit: rt.bandit, firstByte: rt.firstByte}
	plan.firstOutput = rt.firstOutput
	plan.outputDeadline = rt.outputDeadline
	if rt.capCutNeutral {
		plan.clientCap = clientOutputCap(req, endpoint, facts.outputTokens)
	}
	plan.margin, plan.bumpCause = cls.margin, cls.bumpCause
	if !rt.tierless {
		plan.askSize, plan.askIntent, plan.mathHits = smartAskSize(cls.askBytes), smartAskIntent(cls.intent), cls.mathHits
		plan.score, plan.newAsk = strconv.Itoa(cls.score), smartIsNewAsk(req, rt.askStrip)
	}
	if cls.shadowRank >= 0 {
		plan.shadowTier = rt.tiers[cls.shadowRank].name
	}
	if cls.scores != nil && plan.newAsk {
		plan.scoreTier, plan.shadowScoreTier = rt.tiers[cls.scores.live].name, rt.tiers[cls.scores.shadow].name
	}
	if cls.decisionOutcome != "" {
		plan.decisionOutcome = cls.decisionOutcome
		plan.heuristicTier = rt.tiers[cls.heuristicRank].name
		if cls.decisionTier >= 0 {
			plan.decisionTier = rt.tiers[cls.decisionTier].name
		}
	}
	seen := make(map[string]bool)
	var skips routerSkips

	lists := make([][]resolveCandidate, len(rt.tiers))
	built := make([]bool, len(rt.tiers))
	fresh := func(rank int) []resolveCandidate {
		if !built[rank] {
			built[rank] = true
			lists[rank] = g.routerTierCandidates(rt, rank, scored, facts, grp, &skips)
		}
		out := make([]resolveCandidate, 0, len(lists[rank]))
		for _, cand := range lists[rank] {
			if !seen[routerCandidateKey(cand)] {
				out = append(out, cand)
			}
		}
		return out
	}

	if rt.satDowngrade && reason == smartReasonScore {
		if from, ok := g.saturationDowngrade(rt, cls, start, fresh); ok {
			plan.downgradedFrom = rt.tiers[from].name
			plan.startTier = rt.tiers[from-1].name
			plan.reason = smartReasonSaturated
			start = from - 1
		}
	}

	for rank := start; rank < len(rt.tiers) && len(plan.entries) < rt.maxAttempts; rank++ {
		cands := fresh(rank)
		if len(cands) == 0 {
			continue
		}
		cands = g.balancedOrder(rt, rank, cands, len(plan.entries) == 0)
		cands = g.affinityOrder(rt, rt.tiers[rank].name, cands, sess)
		room := rt.maxAttempts - len(plan.entries)
		take := len(cands)
		if take > room {
			take = room
		}
		if take == room && g.routerHigherTierUsable(rt, rank, fresh, cands[:room-1]) {
			take = room - 1
		}
		if take < 1 {
			take = 1
		}
		// Gated last: the probe changes the order, never which candidates the plan holds.
		chosen := cands[:take]
		if g.failover.enabled {
			chosen = g.failoverHealth.gateProbes(chosen)
		}
		for _, cand := range chosen {
			seen[routerCandidateKey(cand)] = true
			plan.entries = append(plan.entries, routerPlanEntry{tier: rt.tiers[rank].name, cand: cand})
		}
	}

	// Context skips alone emptied the plan: the largest known window beats a 404.
	if len(plan.entries) == 0 && skips.largest != nil {
		plan.entries = append(plan.entries, *skips.largest)
	}

	if len(plan.entries) == 0 {
		g.registry.warnRouterOnce("router-empty:"+rt.name, fmt.Sprintf("model registry: smart router %q has no usable target (%s)", rt.name, skips.detail()))
		if skips.denied > 0 && skips.denied == skips.total() {
			return nil, &routerTargetError{status: http.StatusForbidden, message: "model access denied"}
		}
		return nil, &routerTargetError{status: http.StatusNotFound, message: fmt.Sprintf("smart router %q has no usable target", rt.name)}
	}
	if rt.timeoutFallback && plan.firstByte > 0 {
		plan.pickFallback = func() (routerPlanEntry, bool) {
			rank := routerFallbackRank(rt.rankOf(plan.entries[0].tier), func(r int) bool { return len(fresh(r)) > 0 })
			if rank < 0 {
				return routerPlanEntry{}, false
			}
			return routerPlanEntry{tier: rt.tiers[rank].name, cand: g.balancedOrder(rt, rank, fresh(rank), false)[0]}, true
		}
	}
	g.storeSession(sess)
	return plan, nil
}

// saturationDowngrade decides whether a score-routed request starts one tier below its classified
// tier. It needs a lower tier that clears every floor, a score within the band above the tier's
// threshold, a tier with no free capacity, and a usable candidate one tier down. It returns the
// classified rank to downgrade from.
func (g *Gateway) saturationDowngrade(rt *smartRouter, cls smartClassification, rank int, fresh func(int) []resolveCandidate) (int, bool) {
	if rank < 1 || rank-1 < cls.hardRank || cls.score >= rt.tierMin(rank)+rt.downgradeBand {
		return 0, false
	}
	cands := fresh(rank)
	inFlight := make([]int, len(cands))
	limit := make([]int, len(cands))
	for i := range cands {
		inFlight[i], limit[i] = g.providerLoad(cands[i].providerName)
	}
	if !smartAllSaturated(inFlight, limit) || len(fresh(rank-1)) == 0 {
		return 0, false
	}
	return rank, true
}

// smartAllSaturated reports whether a tier has candidates and every one is at its known limit.
func smartAllSaturated(inFlight, limit []int) bool {
	if len(inFlight) == 0 || len(inFlight) != len(limit) {
		return false
	}
	for i := range inFlight {
		if !smartSaturated(inFlight[i], limit[i]) {
			return false
		}
	}
	return true
}

func routerCandidateKey(cand resolveCandidate) string {
	return cand.providerName + "\x00" + cand.upstreamModel
}

// routerHigherTierUsable reports whether any tier above rank still has a candidate to try
// once the candidates in placing take their slots.
func (g *Gateway) routerHigherTierUsable(rt *smartRouter, rank int, fresh func(int) []resolveCandidate, placing []resolveCandidate) bool {
	taken := make(map[string]bool, len(placing))
	for i := range placing {
		taken[routerCandidateKey(placing[i])] = true
	}
	for r := rank + 1; r < len(rt.tiers); r++ {
		higher := fresh(r)
		for i := range higher {
			if !taken[routerCandidateKey(higher[i])] {
				return true
			}
		}
	}
	return false
}

// routerTierCandidates returns one tier's usable candidates in attempt order,
// deduplicated within the tier; the plan dedupes across tiers.
func (g *Gateway) routerTierCandidates(rt *smartRouter, rank int, scored string, facts routerRequestFacts, grp *group, skips *routerSkips) []resolveCandidate {
	tier := rt.tiers[rank]
	n := len(tier.models)
	offset := 0
	if rt.selection == smartSelectionHash && n > 1 {
		offset = smartTextHash(scored) % n
	}
	var out []resolveCandidate
	inTier := make(map[string]bool)
	for k := 0; k < n; k++ {
		target := tier.models[(offset+k)%n]
		for _, cand := range g.routerTargetCandidates(rt, tier.name, target, facts, grp, skips) {
			key := routerCandidateKey(cand)
			if inTier[key] {
				continue
			}
			inTier[key] = true
			out = append(out, cand)
		}
	}
	if rt.bandit != nil {
		out = g.banditOrder(rt, tier.name, out)
	}
	return out
}

// routerTargetCandidates resolves one target into its usable candidates.
// Ordering, cost filtering and capping run per model, never across tiers.
func (g *Gateway) routerTargetCandidates(rt *smartRouter, tier, target string, facts routerRequestFacts, grp *group, skips *routerSkips) []resolveCandidate {
	var primary resolveCandidate
	var extra []resolveCandidate
	var err error
	if g.failover.enabled {
		primary, extra, err = g.registry.resolveWithCandidates(target, grp)
	} else {
		primary, err = g.registry.resolvePrimaryOnly(target, grp)
	}
	if err != nil {
		if err == errModelDenied {
			skips.denied++
			return nil
		}
		skips.unresolved++
		g.registry.warnRouterTargetOnce(rt.name, target)
		return nil
	}

	ordered := g.orderedFailoverCandidates(primary, extra)
	usable := make([]resolveCandidate, 0, len(ordered))
	for _, cand := range ordered {
		if g.routerCandidateSkipped(cand, target, tier, rt, facts, skips) {
			continue
		}
		usable = append(usable, cand)
	}
	usable = g.filterCandidatesByCost(usable, target)
	return capFailoverCandidates(usable, g.failover.maxAttempts)
}

func (g *Gateway) routerCandidateSkipped(cand resolveCandidate, target, tier string, rt *smartRouter, facts routerRequestFacts, skips *routerSkips) bool {
	meta := g.registry.candidateMeta(target, cand.providerName, cand.upstreamModel)
	if facts.hasImage && !visionCapable(meta.Vision) {
		skips.vision++
		return true
	}
	if facts.costBudget && !priceKnown(cand.canonical, cand.upstreamModel, g.cfg.Pricing, g.cfg.ModelMeta) {
		skips.unpriced++
		return true
	}
	// Checked last so the fallback candidate already passed vision and cost.
	if rt.contextEscalation {
		if meta.ContextKnown && !contextFits(facts, g.tokenCalib.promptTokens(cand.providerName, cand.upstreamModel, facts.promptBytes), int64(meta.ContextTokens)) {
			skips.context++
			if skips.largest == nil || meta.ContextTokens > skips.largestCtx {
				skips.largest = &routerPlanEntry{tier: tier, cand: cand}
				skips.largestCtx = meta.ContextTokens
			}
			return true
		}
	}
	return false
}

// setRouterHeaders is the single per-attempt seam for routing: router, reason,
// this attempt's tier and the previous attempt's tier (escalation) are all known here.
func setRouterHeaders(h http.Header, plan *routerPlan, i int) {
	h.Set(headerRoutedModel, plan.entries[i].cand.canonical)
	h.Set(headerRouterTier, plan.entries[i].tier)
	if plan.score != "" {
		h.Set(headerRouterReason, routerRequestReason(plan))
		h.Set(headerRouterScore, plan.score)
	}
	if plan.fallbackAt > 0 && i == plan.fallbackAt {
		h.Set(headerRouterDowngraded, plan.fallbackFrom)
	} else if plan.downgradedFrom != "" {
		if plan.entries[i].tier == plan.startTier {
			h.Set(headerRouterDowngraded, plan.downgradedFrom)
		} else {
			h.Del(headerRouterDowngraded)
		}
	}
}

// smartImageTokens is the flat token cost of one image part: its base64 bytes
// say nothing about what the provider bills or fits in the window.
const smartImageTokens = 1000

// smartPromptBytes returns the prompt's estimated byte size and its flat image token cost.
func smartPromptBytes(req map[string]any, endpoint string) (promptBytes, imageTokens int64) {
	chars, images := smartPromptSize(req, endpoint)
	return int64(chars), int64(images) * smartImageTokens
}

// smartContextHeadroomPct caps prompt plus output at this share of a window:
// the token estimate is a byte heuristic and can undercount.
const smartContextHeadroomPct = 90

// smartOutputTokensCap keeps the fit arithmetic far from int64 overflow.
const smartOutputTokensCap = 1 << 40

// requestedOutputTokens reads the output budget the client asked for, 0 when absent.
func requestedOutputTokens(req map[string]any, endpoint string) int64 {
	keys := []string{"max_completion_tokens", "max_tokens"}
	if endpoint == cacheEndpointMessages {
		keys = keys[1:]
	}
	for _, k := range keys {
		v := req[k]
		if v == nil {
			continue
		}
		n, ok := toInt64(v)
		if !ok || n < 0 {
			return 0
		}
		if n > smartOutputTokensCap {
			return smartOutputTokensCap
		}
		return n
	}
	return 0
}

// clientOutputCap adds the Responses spelling, which some clients send to the chat route.
func clientOutputCap(req map[string]any, endpoint string, requested int64) int64 {
	if requested > 0 || endpoint != cacheEndpointChat {
		return requested
	}
	n, ok := toInt64(req["max_output_tokens"])
	if !ok || n < 0 || n > smartOutputTokensCap {
		return 0
	}
	return n
}

// contextFits reports whether the text tokens (the candidate's own estimate),
// image tokens and requested output stay within the headroom share of window.
func contextFits(facts routerRequestFacts, textTokens, window int64) bool {
	return (textTokens+facts.imageTokens+facts.outputTokens)*100 <= window*smartContextHeadroomPct
}
