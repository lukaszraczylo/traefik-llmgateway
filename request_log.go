package traefikllmgateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	// maxLogFieldLen bounds every log value that a client controls.
	maxLogFieldLen  = 256
	eventKindDenied = "denied"
	// outcome values of a request log line.
	outcomeOK       = "ok"
	outcomeError    = "error"
	outcomeDenied   = "denied"
	outcomeCanceled = "canceled"
	outcomePanic    = "panic"
	outcomeDeadline = "deadline"
)

// Route names of the request log and the response metrics, beside the ones events.go declares.
const (
	routeCountTokens = "count_tokens"
	routeModels      = "models"
	routeAdmin       = "admin"
	routeMetrics     = "metrics"
	routeMCPServers  = "mcp-servers"
	routeAgents      = "agents"
	routeUnknown     = "unknown"
)

// Sized on purpose: Yaegi treats distinct empty struct types as one context key.
type requestRecordKey struct{ _ [7]byte }

// requestRecord collects what one request log line says. Only the request's own goroutine writes
// it, so it has no lock. Every method accepts a nil record.
type requestRecord struct {
	start        time.Time
	firstOutput  time.Time
	writer       *responseRecorder
	raw          http.ResponseWriter
	headers      map[string]string
	router       *requestLogRouter
	id           string
	idHeader     string
	method       string
	path         string
	route        string
	user         string
	group        string
	model        string
	servedModel  string
	provider     string
	tier         string
	routerReason string
	denyReason   string
	// upstreamError describes the last refused attempt, nil when none was refused.
	upstreamError *requestLogUpstreamError
	priorID       []string
	attempts      int
	promptTokens  int64
	outputTokens  int64
	costMicroUSD  int64
	cachedTokens  int64
	stream        bool
	streamCut     bool
	cacheHit      bool
	answered      bool
	// relayed means the status is the upstream's, so a 401 or 403 is not this gateway's denial.
	relayed bool
	// returned stays false when a panic unwinds the router.
	returned bool
	notOurs  bool
	// readCut is set when the gateway ended a body read that was too slow.
	readCut bool
}

// recordOf returns the record of ctx's request, or nil.
func recordOf(ctx context.Context) *requestRecord {
	rec, _ := ctx.Value(requestRecordKey{}).(*requestRecord)
	return rec
}

func (rec *requestRecord) setCaller(u *user, grp *group) {
	if rec == nil {
		return
	}
	if u != nil {
		rec.user = u.name
	}
	if grp != nil {
		rec.group = grp.name
	}
}

func (rec *requestRecord) setModel(model string, stream bool) {
	if rec == nil {
		return
	}
	rec.model = bounded(model)
	rec.stream = stream
}

// setFirstOutput records when the first event with output arrived from the upstream.
func (rec *requestRecord) setFirstOutput(at time.Time) {
	if rec != nil {
		rec.firstOutput = at
	}
}

// markAnswered records that the finish reason of the answer reached the client.
func (rec *requestRecord) markAnswered() {
	if rec != nil {
		rec.answered = true
	}
}

// setAttempt names the provider and model of one upstream attempt.
func (rec *requestRecord) setAttempt(provider, model string) {
	if rec == nil {
		return
	}
	rec.provider = provider
	rec.servedModel = bounded(model)
	rec.attempts++
}

// setServed names a provider that answered without an attempt, from the response cache.
func (rec *requestRecord) setServed(provider, model string) {
	if rec == nil {
		return
	}
	rec.provider = provider
	rec.servedModel = bounded(model)
}

func (rec *requestRecord) setRoute(tier, reason string) {
	if rec == nil {
		return
	}
	rec.tier = tier
	rec.routerReason = bounded(reason)
}

// holdDeadline disarms maxTotalDuration for a held stream, as its first write did without the hold.
func (rec *requestRecord) holdDeadline() {
	if rec != nil && rec.writer != nil {
		rec.writer.guard.commit()
	}
}

// resumeDeadline arms it again when the held attempt is dropped.
func (rec *requestRecord) resumeDeadline() {
	if rec != nil && rec.writer != nil {
		rec.writer.guard.resume()
	}
}

// errTotalDeadline replaces the context error in the log when maxTotalDuration ended the request.
var errTotalDeadline = errors.New("the request exceeded maxTotalDuration")

// nameDeadline keeps a log from blaming the client for a cancel that maxTotalDuration caused.
// Health and accounting must keep err itself.
func (rec *requestRecord) nameDeadline(err error) error {
	if rec == nil || !rec.writer.guard.fired() || !errors.Is(err, context.Canceled) {
		return err
	}
	return errTotalDeadline
}

// cancelCause says who canceled the request context.
func (rec *requestRecord) cancelCause() string {
	if rec != nil && rec.writer.guard.fired() {
		return errTotalDeadline.Error()
	}
	return "client canceled request"
}

func (rec *requestRecord) markCacheHit() {
	if rec != nil {
		rec.cacheHit = true
	}
}

func (rec *requestRecord) addUsage(u usage, costMicroUSD int64) {
	if rec == nil {
		return
	}
	rec.promptTokens += u.prompt
	rec.outputTokens += u.completion
	rec.costMicroUSD += costMicroUSD
	rec.cachedTokens += u.cached
}

func (rec *requestRecord) markStreamCut() {
	if rec != nil {
		rec.streamCut = true
	}
}

func (rec *requestRecord) markRelayed() {
	if rec != nil {
		rec.relayed = true
	}
}

func (rec *requestRecord) deny(reason string) {
	if rec != nil {
		rec.denyReason = bounded(reason)
	}
}

func (rec *requestRecord) requestID() string {
	if rec == nil {
		return ""
	}
	return rec.id
}

func bounded(s string) string {
	if len(s) > maxLogFieldLen {
		return s[:maxLogFieldLen]
	}
	return s
}

// responseRecorder keeps what the request log needs of the response, and drops what the handler
// writes after the gateway answered for it (deadline, body slot, body timeout).
type responseRecorder struct {
	http.ResponseWriter
	guard     *deadlineGuard
	firstByte time.Time
	status    int
	sealed    bool
	failed    bool
}

func (w *responseRecorder) admit(status int) bool {
	if w.sealed || !w.guard.commit() {
		return false
	}
	// A 1xx response is not the response.
	if w.status == 0 && status >= http.StatusOK {
		w.status = status
		w.firstByte = time.Now()
	}
	return true
}

func (w *responseRecorder) WriteHeader(status int) {
	if status < http.StatusOK {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	if w.admit(status) {
		w.ResponseWriter.WriteHeader(status)
	}
}

func (w *responseRecorder) Write(b []byte) (int, error) {
	if !w.admit(http.StatusOK) {
		return len(b), nil
	}
	n, err := w.ResponseWriter.Write(b)
	if err != nil {
		w.failed = true
	}
	return n, err
}

func (w *responseRecorder) Flush() {
	f, ok := w.ResponseWriter.(http.Flusher)
	if ok && w.admit(http.StatusOK) {
		f.Flush()
	}
}

// beginRequest prepares the record, the response writer and the request of one request.
func (g *Gateway) beginRequest(w http.ResponseWriter, r *http.Request) (*requestRecord, *responseRecorder, *http.Request) {
	rec := &requestRecord{start: time.Now(), method: r.Method, path: bounded(r.URL.Path), route: routeUnknown, raw: w}
	rw := &responseRecorder{ResponseWriter: w}
	rec.writer = rw
	ctx := r.Context()
	if g.maxTotalDuration > 0 {
		ctx, rw.guard = startDeadline(ctx, g.maxTotalDuration)
	}
	rec.idHeader = g.cfg.requestIDHeader()
	if rec.idHeader == "" {
		rec.id = newRequestID()
	} else {
		rec.id = requestIDFor(r, rec.idHeader)
		rec.priorID = w.Header().Values(rec.idHeader)
		w.Header().Set(rec.idHeader, rec.id)
	}
	for _, name := range g.cfg.RequestLog.headers() {
		if v := r.Header.Values(name); len(v) > 0 {
			if rec.headers == nil {
				rec.headers = make(map[string]string)
			}
			rec.headers[http.CanonicalHeaderKey(name)] = bounded(strings.Join(v, ", "))
		}
	}
	return rec, rw, r.WithContext(context.WithValue(ctx, requestRecordKey{}, rec))
}

type requestLogLine struct {
	Headers        map[string]string        `json:"headers,omitempty"`
	Router         *requestLogRouter        `json:"router,omitempty"`
	UpstreamError  *requestLogUpstreamError `json:"upstreamError,omitempty"`
	Time           string                   `json:"time"`
	Log            string                   `json:"log"`
	Gateway        string                   `json:"gateway"`
	RequestID      string                   `json:"requestId"`
	Method         string                   `json:"method"`
	Path           string                   `json:"path"`
	Route          string                   `json:"route"`
	User           string                   `json:"user,omitempty"`
	Group          string                   `json:"group,omitempty"`
	Model          string                   `json:"model,omitempty"`
	ServedModel    string                   `json:"servedModel,omitempty"`
	Provider       string                   `json:"provider,omitempty"`
	Tier           string                   `json:"tier,omitempty"`
	RouterReason   string                   `json:"routerReason,omitempty"`
	Outcome        string                   `json:"outcome"`
	Reason         string                   `json:"reason,omitempty"`
	Attempts       int                      `json:"attempts"`
	Status         int                      `json:"status"`
	PromptTokens   int64                    `json:"promptTokens"`
	OutputTokens   int64                    `json:"completionTokens"`
	CostMicroUSD   int64                    `json:"costMicroUsd"`
	FirstByteMs    int64                    `json:"firstByteMs"`
	FirstOutputMs  int64                    `json:"firstOutputMs,omitempty"`
	DurationMs     int64                    `json:"durationMs"`
	Stream         bool                     `json:"stream"`
	StreamCut      bool                     `json:"streamCut,omitempty"`
	CacheHit       bool                     `json:"cacheHit,omitempty"`
	ClientCanceled bool                     `json:"clientCanceled"`
}

// releaseResponseID puts back what the response held before beginRequest, for a request that is
// not this gateway's.
func (rec *requestRecord) releaseResponseID(h http.Header) {
	if rec.idHeader == "" {
		return
	}
	h.Del(rec.idHeader)
	for _, v := range rec.priorID {
		h.Add(rec.idHeader, v)
	}
}

// finishRequest runs after recoverPanic, on every exit of ServeHTTP. client is the context of the
// request before the deadline, so a fired deadline does not read as a client cancel.
func (g *Gateway) finishRequest(rec *requestRecord, client context.Context) {
	rw := rec.writer
	defer rw.guard.stop()
	if rec.notOurs {
		return
	}
	fired := rw.guard.fired()
	if fired && !rw.sealed {
		g.answerDeadline(rec, rw)
	}
	canceled := !fired && (rw.failed || (client.Err() != nil && !rec.readCut))
	status := rw.status
	// net/http sends 200 for a handler that wrote nothing.
	if status == 0 && !canceled {
		status = http.StatusOK
	}
	stream := rec.stream || strings.HasPrefix(rw.Header().Get("Content-Type"), "text/event-stream")
	cut := stream && !canceled && (rec.streamCut || (!rec.returned && status < http.StatusBadRequest))
	outcome := outcomeOK
	switch {
	case !rec.returned:
		outcome = outcomePanic
	case fired:
		outcome = outcomeDeadline
	case canceled && !rec.answered:
		outcome = outcomeCanceled
	case g.deniedStatus(rec, status):
		outcome = outcomeDenied
	case status >= http.StatusBadRequest || cut:
		outcome = outcomeError
	}
	if outcome == outcomeDenied {
		g.recordDenial(rec, status)
	}
	elapsed := time.Since(rec.start)
	if metricsEnabled(g.cfg) {
		g.responses.observe(rec.route, codeClass(status, cut), stream, elapsed)
	}
	if !g.cfg.RequestLog.enabled() {
		return
	}
	line := requestLogLine{
		Time: rec.start.UTC().Format(time.RFC3339Nano), Log: "request", Gateway: g.name,
		RequestID: rec.id, Method: bounded(rec.method), Path: rec.path, Route: rec.route,
		User: rec.user, Group: rec.group, Model: rec.model, ServedModel: rec.servedModel,
		Provider: rec.provider, Tier: rec.tier, RouterReason: rec.routerReason, Outcome: outcome, Reason: rec.denyReason,
		Headers: rec.headers, Attempts: rec.attempts, Status: status,
		PromptTokens: rec.promptTokens, OutputTokens: rec.outputTokens, CostMicroUSD: rec.costMicroUSD,
		DurationMs: elapsed.Milliseconds(), Stream: stream, StreamCut: cut, CacheHit: rec.cacheHit,
		ClientCanceled: canceled, UpstreamError: rec.upstreamError,
	}
	if !rec.firstOutput.IsZero() {
		line.FirstOutputMs = rec.firstOutput.Sub(rec.start).Milliseconds()
	}
	if !rw.firstByte.IsZero() {
		line.FirstByteMs = rw.firstByte.Sub(rec.start).Milliseconds()
	}
	if rec.router != nil {
		rec.router.CachedPromptTokens = rec.cachedTokens
		line.Router = rec.router
	}
	b, err := json.Marshal(line)
	if err != nil {
		g.errorf("request log: %v", err)
		return
	}
	var out io.Writer = os.Stderr
	if g.requestOut != nil {
		out = g.requestOut
	}
	// One write per line keeps concurrent lines whole.
	_, _ = out.Write(append(b, '\n'))
}

// answerDeadline replaces whatever the handler tried to write after the deadline fired.
func (g *Gateway) answerDeadline(rec *requestRecord, rw *responseRecorder) {
	rw.guard.cancel()
	h := rw.Header()
	h.Del("Content-Length")
	h.Del("Content-Encoding")
	out := &responseRecorder{ResponseWriter: rw.ResponseWriter}
	const msg = "the request exceeded maxTotalDuration"
	if anthropicRoute(rec.route) {
		writeAnthropicError(out, http.StatusGatewayTimeout, "api_error", msg)
	} else {
		writeOAIError(out, http.StatusGatewayTimeout, "server_error", msg)
	}
	rw.status = out.status
	rw.firstByte = out.firstByte
	rw.sealed = true
	g.recordEvent(gatewayEvent{
		RequestID: rec.id, User: rec.user, Group: rec.group, Model: rec.model, Provider: rec.provider,
		Route: rec.route, Kind: eventKindTimeout, Status: http.StatusGatewayTimeout, Message: msg,
	})
}

func anthropicRoute(route string) bool {
	return route == routeMessages || route == routeCountTokens
}

// deniedStatus reports whether status is a refusal of this gateway: no key, no access, or a model
// that no provider was asked for.
func (g *Gateway) deniedStatus(rec *requestRecord, status int) bool {
	if rec.relayed || rec.provider != "" {
		return false
	}
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return true
	case http.StatusNotFound:
		return rec.model != ""
	}
	return false
}

// recordDenial is rate-gated for each status, so a flood of bad keys cannot push every other
// event out of the ring.
func (g *Gateway) recordDenial(rec *requestRecord, status int) {
	gate := &g.unauthorizedGate
	reason := "invalid or missing API key"
	switch status {
	case http.StatusForbidden:
		gate, reason = &g.forbiddenGate, "access denied"
	case http.StatusNotFound:
		gate, reason = &g.unknownModelGate, "unknown model"
	}
	log, suppressed := gate.shouldLog(time.Now())
	if !log {
		return
	}
	if rec.denyReason != "" {
		reason = rec.denyReason
	}
	g.recordEvent(gatewayEvent{
		RequestID: rec.id, User: rec.user, Group: rec.group, Model: rec.model,
		Route: rec.route, Kind: eventKindDenied, Status: status, Message: reason + suppressedSuffix(suppressed),
	})
}
