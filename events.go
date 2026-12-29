package traefikllmgateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Event kinds of GET /admin/api/events. eventRingCap bounds the local ring and
// the Redis list, which has no expiry. eventPushPerSecond limits Redis pushes
// per replica, not the ring. The limit constants bound the "limit" query
// parameter.
const (
	eventKindRateLimit = "rate_limit"
	eventKindBudget    = "budget"
	eventKindStoreDown = "store_down"
	eventKindUpstream  = "upstream"
	eventKindTimeout   = "timeout"
	eventKindUnpriced  = "unpriced"
	eventKindCapacity  = "capacity"

	eventRingCap       = 200
	eventsRedisKey     = "llmgw:events"
	eventPushPerSecond = 50

	adminEventsPath         = "/admin/api/events"
	adminEventsDefaultLimit = 50
	adminEventsMaxLimit     = eventRingCap
)

// Route values of gatewayEvent.Route. They are separate from the cacheEndpoint*
// constants, which exist to keep cache keys apart. MCP and A2A use
// targetKindMCP and targetKindAgent.
const (
	routeChatCompletions     = "chat/completions"
	routeEmbeddings          = "embeddings"
	routeRerank              = "rerank"
	routeMessages            = "messages"
	routeImages              = "images"
	routeAudioSpeech         = "audio/speech"
	routeAudioTranscriptions = "audio/transcriptions"
	routePassthrough         = "passthrough"
	routeMCPFederated        = "mcp-federated"
	routePricing             = "pricing"
	// routeCapacity marks capacity events: the body-admission slot is shared by
	// all routes, so no route is named.
	routeCapacity = "capacity"
)

// eventRouteForEndpoint maps a cacheEndpoint* value to the Route vocabulary;
// only "chat" differs.
func eventRouteForEndpoint(endpoint string) string {
	if endpoint == cacheEndpointChat {
		return routeChatCompletions
	}
	return endpoint
}

// gatewayEvent is one event, stored as this JSON in the ring and in Redis.
// Security: Message is a fixed string or sanitizeProviderErr output, never a
// raw body, header or key.
type gatewayEvent struct {
	Time      time.Time `json:"time"`
	Replica   string    `json:"replica"`
	Instance  string    `json:"instance,omitempty"`
	User      string    `json:"user,omitempty"`
	RequestID string    `json:"requestId,omitempty"`
	Group     string    `json:"group,omitempty"`
	Model     string    `json:"model,omitempty"`
	Provider  string    `json:"provider,omitempty"`
	Route     string    `json:"route"`
	Kind      string    `json:"kind"`
	Message   string    `json:"message"`
	Status    int       `json:"status,omitempty"`
}

// adminEventsResponse is the full body of GET /admin/api/events.
type adminEventsResponse struct {
	Source   string         `json:"source"`
	Replica  string         `json:"replica"`
	Events   []gatewayEvent `json:"events"`
	Capacity int            `json:"capacity"`
	Degraded bool           `json:"degraded,omitempty"`
}

// eventRing is this replica's own fixed-size event buffer, newest overwriting
// oldest, so the endpoint answers without Redis. mu guards it.
type eventRing struct {
	buf  [eventRingCap]gatewayEvent
	mu   sync.Mutex
	next int // index the NEXT add writes to
	n    int // number of valid entries so far, capped at eventRingCap
}

// add appends ev, overwriting the oldest entry once the ring is full.
func (r *eventRing) add(ev gatewayEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf[r.next] = ev
	r.next = (r.next + 1) % eventRingCap
	if r.n < eventRingCap {
		r.n++
	}
}

// snapshot returns up to limit newest entries, newest first, as a copy.
func (r *eventRing) snapshot(limit int) []gatewayEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := r.n
	if limit < n {
		n = limit
	}
	out := make([]gatewayEvent, n)
	for i := 0; i < n; i++ {
		idx := (r.next - 1 - i + eventRingCap) % eventRingCap
		out[i] = r.buf[idx]
	}
	return out
}

// eventLog is the local ring plus a best-effort Redis mirror, so any replica
// shows all events. It uses the limiter's Redis client and store-health latch.
type eventLog struct {
	ring     *eventRing
	client   *respClient // nil when Redis is not configured
	replica  string
	instance string
	nowFn    func() time.Time
	spawn    func(func())
	logf     func(format string, args ...any)
	logGate  logGate

	throttleMu     sync.Mutex
	throttleSecond int64 // unix second of the current push-rate window
	throttleCount  int   // pushes already spawned within throttleSecond
}

// allowPush enforces eventPushPerSecond, so an event flood cannot amplify
// writes to the shared store.
func (el *eventLog) allowPush(now time.Time) bool {
	sec := now.Unix()
	el.throttleMu.Lock()
	defer el.throttleMu.Unlock()
	if sec != el.throttleSecond {
		el.throttleSecond = sec
		el.throttleCount = 0
	}
	if el.throttleCount >= eventPushPerSecond {
		return false
	}
	el.throttleCount++
	return true
}

// push does LPUSH and LTRIM in one pipeline, so the list stays bounded. A
// failure is logged, rate-limited, and never latches the limiter's store
// failure.
func (el *eventLog) push(ev gatewayEvent) {
	payload, err := json.Marshal(ev)
	if err != nil {
		return // a gatewayEvent literal always marshals; defensive only
	}
	_, err = el.client.pipeline([][]string{
		{"LPUSH", eventsRedisKey, string(payload)},
		{"LTRIM", eventsRedisKey, "0", strconv.Itoa(eventRingCap - 1)},
	})
	if err != nil {
		if log, suppressed := el.logGate.shouldLog(el.nowFn()); log {
			// Pre-format: Yaegi crashes on a func-typed struct field called
			// with two or more variadic arguments.
			el.logf("%s", fmt.Sprintf("events: push to redis failed%s: %v", suppressedSuffix(suppressed), err))
		}
	}
}

// read returns up to limit events from Redis (source "redis"), else from the
// local ring (source "replica"). degraded means a configured store could not be
// read. While storeLatched it skips LRANGE rather than wait for the timeout on
// every poll.
func (el *eventLog) read(limit int, storeLatched bool) (events []gatewayEvent, source string, degraded bool) {
	if el == nil {
		return []gatewayEvent{}, "replica", false
	}
	if el.client == nil {
		return el.ring.snapshot(limit), "replica", false
	}
	if storeLatched {
		return el.ring.snapshot(limit), "replica", true
	}
	reply, err := el.client.do("LRANGE", eventsRedisKey, "0", strconv.Itoa(limit-1))
	if err != nil {
		return el.ring.snapshot(limit), "replica", true
	}
	arr, ok := reply.([]any)
	if !ok {
		return el.ring.snapshot(limit), "replica", true
	}
	out := make([]gatewayEvent, 0, len(arr))
	for _, item := range arr {
		var b []byte
		var ok bool
		b, ok = item.([]byte)
		if !ok {
			continue // a malformed or error-typed entry — skip it, never fail the whole read for one bad element
		}
		var ev gatewayEvent
		if json.Unmarshal(b, &ev) != nil {
			continue
		}
		out = append(out, ev)
	}
	return out, "redis", false
}

// recordEvent stamps ev, adds it to the ring, and mirrors it to Redis off the
// request path when the store is configured, not latched and within the push
// rate. Called on error paths only.
func (g *Gateway) recordEvent(ev gatewayEvent) {
	el := g.events
	if el == nil {
		return
	}
	ev.Time = el.nowFn()
	ev.Replica = el.replica
	ev.Instance = el.instance
	el.ring.add(ev)

	if el.client == nil || g.limiter.storeLatched() || !el.allowPush(ev.Time) {
		return
	}
	el.spawn(func() { el.push(ev) })
}

// applyRequestID sets ev.RequestID from the optional argument of the record helpers.
func applyRequestID(ev *gatewayEvent, requestID []string) {
	if len(requestID) > 0 {
		ev.RequestID = requestID[0]
	}
}

// applyScopeAttribution sets ev.User and ev.Group from the first "user" and
// "group" scopes.
func applyScopeAttribution(ev *gatewayEvent, scopes []limitScope) {
	for _, sc := range scopes {
		switch sc.kind {
		case "user":
			if ev.User == "" {
				ev.User = sc.id
			}
		case "group":
			if ev.Group == "" {
				ev.Group = sc.id
			}
		}
	}
}

// recordLimitEvent records a checkAndCount rejection; scopes is the slice it
// was called with. Status is 503 for store-down, else 429.
func (g *Gateway) recordLimitEvent(scopes []limitScope, route string, v *limitViolation, requestID ...string) {
	status := http.StatusTooManyRequests
	if v.storeDown {
		status = http.StatusServiceUnavailable
	}
	ev := gatewayEvent{Route: route, Kind: v.kind, Message: v.message, Status: status}
	applyRequestID(&ev, requestID)
	applyScopeAttribution(&ev, scopes)
	g.recordEvent(ev)
}

// providerBaseURL returns the raw configured base URL of name, for
// sanitizeProviderErr, or "".
func (g *Gateway) providerBaseURL(name string) string {
	for _, s := range g.registry.snapshot() {
		if s.name == name {
			return s.baseURL
		}
	}
	return ""
}

// recordUpstreamEvent records an adapter or failover error: timeouts as 504; a
// provider status only for 429 or >=500, since other 4xx are the client's
// fault; nothing for translateError or cancel; else 502 with a sanitized
// message. model is "provider/model".
func (g *Gateway) recordUpstreamEvent(scopes []limitScope, model, provider, route string, err error, requestID ...string) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	if _, ok := err.(*translateError); ok {
		return
	}

	// Set fields one at a time: Yaegi keeps only the last value of a tuple
	// assignment that mixes an expression and a call, silently, which compiled
	// tests cannot catch. The timeout message is sanitized too: it can hold the
	// dialed URL.
	ev := gatewayEvent{Model: model, Provider: provider, Route: route}
	applyRequestID(&ev, requestID)
	switch {
	case matchesSentinel(err, errProviderTimeout) || isDeadlineExceeded(err) || isFirstByteTimeout(err):
		ev.Kind = eventKindTimeout
		ev.Status = http.StatusGatewayTimeout
		ev.Message = sanitizeProviderErr(err.Error(), g.providerBaseURL(provider))
	default:
		if perr, ok := err.(*providerHTTPError); ok {
			if perr.status != http.StatusTooManyRequests && perr.status < http.StatusInternalServerError {
				return
			}
			ev.Kind = eventKindUpstream
			ev.Status = perr.status
			ev.Message = perr.Error()
		} else {
			ev.Kind = eventKindUpstream
			ev.Status = http.StatusBadGateway
			ev.Message = sanitizeProviderErr(err.Error(), g.providerBaseURL(provider))
		}
	}

	applyScopeAttribution(&ev, scopes)
	g.recordEvent(ev)
}

// recordUnpricedRefusalEvent records a 402 for an unpriced model under a cost
// budget. It has the same kind as a billed-0 event; only Status (402) tells
// them apart.
func (g *Gateway) recordUnpricedRefusalEvent(scopes []limitScope, model, provider, route string, requestID ...string) {
	g.recordUnpricedRefusal(scopes, model, model, provider, route, requestID...)
}

// recordUnpricedRefusal is recordUnpricedRefusalEvent with the counter key
// and the displayed model split: counterModel names the per-model counter
// ("" for the total scope only), shownModel goes into the event.
func (g *Gateway) recordUnpricedRefusal(scopes []limitScope, counterModel, shownModel, provider, route string, requestID ...string) {
	ev := gatewayEvent{
		Model: shownModel, Provider: provider, Route: route, Kind: eventKindUnpriced, Status: http.StatusPaymentRequired,
		Message: fmt.Sprintf("model %q refused: no configured price, so the cost budget that applies to this caller cannot be enforced", shownModel),
	}
	applyRequestID(&ev, requestID)
	applyScopeAttribution(&ev, scopes)
	g.recordEvent(ev)
	// Counts the 402 for both callers; a no-op with admin stats off.
	g.limiter.recordUnpriced402(counterModel)
}

// recordProxyEvent records a proxyUpstream result of 429, >=500 or no response
// (status 0). The message is fixed: nothing from the upstream. A client cancel
// records nothing.
func (g *Gateway) recordProxyEvent(scopes []limitScope, provider, route string, result proxyResult, requestID ...string) {
	// status 0 with a client fault: the gateway refused the client's body.
	if result.clientCanceled || (result.clientFault && result.status == 0) {
		return
	}
	if !result.refused && result.status != 0 && result.status != http.StatusTooManyRequests && result.status < http.StatusInternalServerError {
		return
	}
	status := result.status
	message := fmt.Sprintf("%s upstream returned status %d", route, result.status)
	if result.refused {
		status = http.StatusBadGateway
		message = "upstream reply refused: it exceeds the size limit"
	}
	if status == 0 {
		status = http.StatusBadGateway
		message = "upstream connection error"
	}
	ev := gatewayEvent{Provider: provider, Route: route, Kind: eventKindUpstream, Message: message, Status: status}
	applyRequestID(&ev, requestID)
	applyScopeAttribution(&ev, scopes)
	g.recordEvent(ev)
}
