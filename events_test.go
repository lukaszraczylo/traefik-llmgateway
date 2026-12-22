package traefikllmgateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// --- eventRing: cap, order, copy semantics ---

// TestEventRing_AddSnapshot_OrderAndCap proves add overwrites the oldest
// entry once the ring exceeds eventRingCap, and snapshot returns the
// survivors newest-first.
func TestEventRing_AddSnapshot_OrderAndCap(t *testing.T) {
	r := &eventRing{}
	const total = eventRingCap + 10
	for i := 0; i < total; i++ {
		r.add(gatewayEvent{Message: fmt.Sprintf("event-%d", i)})
	}

	got := r.snapshot(eventRingCap)
	if len(got) != eventRingCap {
		t.Fatalf("len(got) = %d, want %d", len(got), eventRingCap)
	}
	if want := fmt.Sprintf("event-%d", total-1); got[0].Message != want {
		t.Errorf("got[0] = %q, want %q (newest first)", got[0].Message, want)
	}
	if want := fmt.Sprintf("event-%d", total-eventRingCap); got[len(got)-1].Message != want {
		t.Errorf("got[last] = %q, want %q (oldest surviving entry after the first 10 were overwritten)", got[len(got)-1].Message, want)
	}
}

// TestEventRing_Snapshot_LimitTruncates proves limit caps how many of the
// most recent entries snapshot returns, still newest-first.
func TestEventRing_Snapshot_LimitTruncates(t *testing.T) {
	r := &eventRing{}
	for i := 0; i < 10; i++ {
		r.add(gatewayEvent{Message: fmt.Sprintf("e%d", i)})
	}
	got := r.snapshot(3)
	if len(got) != 3 {
		t.Fatalf("len(got) = %d, want 3", len(got))
	}
	want := []string{"e9", "e8", "e7"}
	for i, w := range want {
		if got[i].Message != w {
			t.Errorf("got[%d] = %q, want %q", i, got[i].Message, w)
		}
	}
}

// TestEventRing_Snapshot_ReturnsFreshCopy proves a caller mutating its own
// snapshot slice never corrupts the ring's own backing array.
func TestEventRing_Snapshot_ReturnsFreshCopy(t *testing.T) {
	r := &eventRing{}
	r.add(gatewayEvent{Message: "orig"})

	got := r.snapshot(1)
	got[0].Message = "mutated"

	again := r.snapshot(1)
	if again[0].Message != "orig" {
		t.Errorf("snapshot()[0].Message = %q after an external mutation, want %q (snapshot must copy)", again[0].Message, "orig")
	}
}

// TestEventRing_Snapshot_Empty proves an empty ring answers a limit
// request with an empty, non-panicking slice.
func TestEventRing_Snapshot_Empty(t *testing.T) {
	r := &eventRing{}
	got := r.snapshot(50)
	if len(got) != 0 {
		t.Errorf("len(got) = %d, want 0", len(got))
	}
}

// --- eventLog: push-rate throttle (Q3: 50/s/replica) ---

// TestEventLog_AllowPush_ThrottledAt50PerSecond proves eventPushPerSecond
// pushes are allowed within one second, the next is throttled, and a new
// second resets the window.
func TestEventLog_AllowPush_ThrottledAt50PerSecond(t *testing.T) {
	el := &eventLog{}
	now := time.Date(2026, 9, 23, 9, 0, 0, 0, time.UTC)

	for i := 0; i < eventPushPerSecond; i++ {
		if !el.allowPush(now) {
			t.Fatalf("push %d within the same second should be allowed", i)
		}
	}
	if el.allowPush(now) {
		t.Error("a push beyond eventPushPerSecond within the same second must be throttled")
	}
	if !el.allowPush(now.Add(time.Second)) {
		t.Error("a new second must reset the throttle window")
	}
}

// --- gatewayEvent: JSON round trip (Redis storage shape == API shape) ---

// TestGatewayEvent_JSONRoundTrip proves every field survives a
// marshal/unmarshal cycle unchanged — the exact contract eventLog.push/
// read depend on (the stored Redis payload IS the API view, with no
// translation step).
func TestGatewayEvent_JSONRoundTrip(t *testing.T) {
	ev := gatewayEvent{
		Time:     time.Date(2026, 9, 23, 9, 0, 0, 0, time.UTC),
		Replica:  "pod-1",
		Instance: "llmgw",
		User:     "alice",
		Group:    "eng",
		Model:    "openai/gpt-4o",
		Provider: "openai",
		Route:    routeChatCompletions,
		Kind:     eventKindUpstream,
		Message:  "upstream connection error",
		Status:   http.StatusBadGateway,
	}
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var got gatewayEvent
	if unmarshalErr := json.Unmarshal(b, &got); unmarshalErr != nil {
		t.Fatalf("Unmarshal: %v", unmarshalErr)
	}
	gotB, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("re-Marshal: %v", err)
	}
	if string(gotB) != string(b) {
		t.Errorf("round trip mismatch:\n got %s\nwant %s", gotB, b)
	}
}

// TestGatewayEvent_JSON_OmitsOptionalFields proves a minimal event (no
// Instance/User/Group/Model/Provider/Status) omits those keys entirely,
// matching gatewayEvent's own omitempty tags — Route/Kind/Message/Time/
// Replica are the only fields a minimal event (e.g. the capacity hook)
// always carries.
func TestGatewayEvent_JSON_OmitsOptionalFields(t *testing.T) {
	ev := gatewayEvent{Route: routeCapacity, Kind: eventKindCapacity, Message: "server is at capacity; try again shortly"}
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	for _, absent := range []string{`"instance"`, `"user"`, `"group"`, `"model"`, `"provider"`, `"status"`} {
		if strings.Contains(string(b), absent) {
			t.Errorf("JSON = %s, must omit %s for an unset optional field", b, absent)
		}
	}
	for _, present := range []string{`"time"`, `"replica"`, `"route"`, `"kind"`, `"message"`} {
		if !strings.Contains(string(b), present) {
			t.Errorf("JSON = %s, must always include %s", b, present)
		}
	}
}

// --- recordUpstreamEvent: error classification (F3 hook 2) ---

// TestRecordUpstreamEvent_Classification drives every classification
// branch recordUpstreamEvent's own doc comment promises: a wrapped
// errProviderTimeout or context.DeadlineExceeded is a timeout/504; a
// *providerHTTPError is an upstream event only at 429 or >=500, never at
// an ordinary 4xx; *translateError and context.Canceled record nothing;
// anything else is upstream/502 with the message scrubbed via
// sanitizeProviderErr — proven here with a genuine credential-bearing
// *url.Error, matching the plan's own risk-section requirement (§6).
func TestRecordUpstreamEvent_Classification(t *testing.T) {
	// Built via net/url, not a literal credential-shaped string constant
	// (matches TestAdminOverview_BaseURLStripsCredentials' own reasoning,
	// admin_test.go): this is a fabricated test fixture, not a real
	// credential, but a literal userinfo URL string in source still
	// trips generic secret scanners.
	credentialBaseURL := (&url.URL{
		Scheme: "https",
		User:   url.UserPassword("secretuser", "secretpass"),
		Host:   "openai.invalid",
	}).String()

	// credentialAndKeyBaseURL additionally carries a "?key=" query
	// parameter — the timeout branch's own risk (verify-dash-backend.md
	// finding 2): before this fix only the generic (502) branch ran
	// lastErr through sanitizeProviderErr, so a timeout error embedding
	// this same base URL leaked BOTH the userinfo and any query-string
	// credential riding it (net/http embeds the dialed URL verbatim in a
	// *url.Error on a context-deadline failure). A separate provider
	// ("openai-keyed") carries this BaseURL so the existing "openai"
	// cases above are unaffected.
	credentialAndKeyBaseURL := (&url.URL{
		Scheme:   "https",
		User:     url.UserPassword("secretuser", "secretpass"),
		Host:     "openai.invalid",
		RawQuery: "key=leakyquerykey",
	}).String()

	cfg := CreateConfig()
	cfg.Providers = map[string]*ProviderConfig{
		"openai":       {Type: "openai", BaseURL: credentialBaseURL, APIKey: "sk"},
		"openai-keyed": {Type: "openai", BaseURL: credentialAndKeyBaseURL, APIKey: "sk"},
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw := h.(*Gateway)
	gw.events.spawn = func(f func()) { f() } // deterministic: no Redis configured anyway, but keep this test independent of that fact

	watchdogTimeout := fmt.Errorf("%w: chat/completions: no upstream progress for 5m0s", errProviderTimeout)

	cases := []struct {
		err        error
		name       string
		provider   string // "" defaults to "openai" below
		wantMsgHas string
		wantKind   string
		wantStatus int
		wantEvent  bool
	}{
		{name: "wrapped errProviderTimeout -> timeout/504", err: watchdogTimeout, wantEvent: true, wantKind: eventKindTimeout, wantStatus: http.StatusGatewayTimeout},
		{name: "context.DeadlineExceeded -> timeout/504", err: fmt.Errorf("dial: %w", context.DeadlineExceeded), wantEvent: true, wantKind: eventKindTimeout, wantStatus: http.StatusGatewayTimeout},
		{name: "providerHTTPError 429 -> upstream/429", err: &providerHTTPError{status: http.StatusTooManyRequests}, wantEvent: true, wantKind: eventKindUpstream, wantStatus: http.StatusTooManyRequests},
		{name: "providerHTTPError 500 -> upstream/500", err: &providerHTTPError{status: http.StatusInternalServerError}, wantEvent: true, wantKind: eventKindUpstream, wantStatus: http.StatusInternalServerError},
		{name: "providerHTTPError 404 -> no event (ordinary client error)", err: &providerHTTPError{status: http.StatusNotFound}, wantEvent: false},
		{name: "providerHTTPError 400 -> no event (ordinary client error)", err: &providerHTTPError{status: http.StatusBadRequest}, wantEvent: false},
		{name: "translateError -> no event", err: &translateError{msg: "bad field"}, wantEvent: false},
		{name: "context.Canceled -> no event", err: context.Canceled, wantEvent: false},
		{name: "nil err -> no event", err: nil, wantEvent: false},
		{
			name:       "generic connection error -> upstream/502, credential scrubbed",
			err:        &url.Error{Op: "Get", URL: credentialBaseURL + "/v1/chat/completions", Err: errors.New("connection refused")},
			wantEvent:  true,
			wantKind:   eventKindUpstream,
			wantStatus: http.StatusBadGateway,
			wantMsgHas: "connection refused",
		},
		{
			// Finding 2 fix (verify-dash-backend.md): a *url.Error
			// wrapping context.DeadlineExceeded — net/http's own shape
			// for a context-deadline failure mid-dial — used to skip
			// sanitizeProviderErr entirely on the timeout branch, so
			// BOTH the userinfo (secretuser:secretpass@) and the
			// "?key=" query credential embedded in the dialed URL
			// leaked verbatim into the event feed.
			name:       "timeout: *url.Error wrapping DeadlineExceeded, userinfo and ?key= scrubbed",
			provider:   "openai-keyed",
			err:        &url.Error{Op: "Get", URL: credentialAndKeyBaseURL + "/v1/chat/completions", Err: context.DeadlineExceeded},
			wantEvent:  true,
			wantKind:   eventKindTimeout,
			wantStatus: http.StatusGatewayTimeout,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			provider := c.provider
			if provider == "" {
				provider = "openai"
			}
			before := len(gw.events.ring.snapshot(eventRingCap))
			gw.recordUpstreamEvent(nil, "openai/gpt-4o", provider, routeChatCompletions, c.err)
			after := gw.events.ring.snapshot(eventRingCap)

			if !c.wantEvent {
				if len(after) != before {
					t.Fatalf("recorded an event for err=%v, want none: %+v", c.err, after[0])
				}
				return
			}
			if len(after) != before+1 {
				t.Fatalf("did not record an event for err=%v", c.err)
			}
			got := after[0] // newest first
			if got.Kind != c.wantKind {
				t.Errorf("Kind = %q, want %q", got.Kind, c.wantKind)
			}
			if got.Status != c.wantStatus {
				t.Errorf("Status = %d, want %d", got.Status, c.wantStatus)
			}
			if c.wantMsgHas != "" && !strings.Contains(got.Message, c.wantMsgHas) {
				t.Errorf("Message = %q, want it to contain %q", got.Message, c.wantMsgHas)
			}
			for _, leaked := range []string{"secretuser", "secretpass", "leakyquerykey"} {
				if strings.Contains(got.Message, leaked) {
					t.Errorf("Message leaks credential material %q: %q", leaked, got.Message)
				}
			}
		})
	}
}

// TestRecordProxyEvent_Classification covers recordProxyEvent's own
// status-based rule (F3 hook 3): 0/429/>=500 record an event, everything
// else (including a client-canceled result) does not.
func TestRecordProxyEvent_Classification(t *testing.T) {
	g := &Gateway{name: "llmgw", replica: "test-replica"}
	g.events = &eventLog{ring: &eventRing{}, nowFn: time.Now, spawn: func(f func()) { f() }}

	cases := []struct {
		wantKind   string
		result     proxyResult
		wantStatus int
		wantEvent  bool
	}{
		{result: proxyResult{status: 0}, wantEvent: true, wantKind: eventKindUpstream, wantStatus: http.StatusBadGateway},
		{result: proxyResult{status: http.StatusTooManyRequests}, wantEvent: true, wantKind: eventKindUpstream, wantStatus: http.StatusTooManyRequests},
		{result: proxyResult{status: http.StatusBadGateway}, wantEvent: true, wantKind: eventKindUpstream, wantStatus: http.StatusBadGateway},
		{result: proxyResult{status: http.StatusOK}, wantEvent: false},
		{result: proxyResult{status: http.StatusNotFound}, wantEvent: false},
		{result: proxyResult{status: 0, clientCanceled: true}, wantEvent: false},
		{result: proxyResult{status: http.StatusInternalServerError, clientCanceled: true}, wantEvent: false},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("status=%d canceled=%v", c.result.status, c.result.clientCanceled), func(t *testing.T) {
			before := len(g.events.ring.snapshot(eventRingCap))
			g.recordProxyEvent(nil, "openai", routePassthrough, c.result)
			after := g.events.ring.snapshot(eventRingCap)
			if !c.wantEvent {
				if len(after) != before {
					t.Fatalf("recorded an event for %+v, want none", c.result)
				}
				return
			}
			if len(after) != before+1 {
				t.Fatalf("did not record an event for %+v", c.result)
			}
			got := after[0]
			if got.Kind != c.wantKind || got.Status != c.wantStatus {
				t.Errorf("got Kind=%q Status=%d, want Kind=%q Status=%d", got.Kind, got.Status, c.wantKind, c.wantStatus)
			}
		})
	}
}

// TestApplyScopeAttribution_FirstUserAndGroupWin proves
// applyScopeAttribution takes the FIRST user-kind and FIRST group-kind
// scope, ignoring a later total/other scope, matching
// buildLimitScopes/withTotalScope's own user-then-group-then-total order.
func TestApplyScopeAttribution_FirstUserAndGroupWin(t *testing.T) {
	scopes := []limitScope{
		{kind: "user", id: "alice"},
		{kind: "group", id: "eng"},
		{kind: totalScopeKind, id: totalScopeID},
	}
	var ev gatewayEvent
	applyScopeAttribution(&ev, scopes)
	if ev.User != "alice" || ev.Group != "eng" {
		t.Errorf("ev = %+v, want User=alice Group=eng", ev)
	}
}

// newEventsTestConfig builds a Config with Admin enabled, one openai-type
// provider pointed at upstreamURL, and two users: "alice" (an ordinary
// caller, Limits left to the test to set) and "admin1" (Admin: true, for
// reading GET /admin/api/events). Callers may mutate the returned Config
// (in particular cfg.Users.Inline[0].Limits) before calling New.
func newEventsTestConfig(upstreamURL string) *Config {
	cfg := CreateConfig()
	cfg.Admin = &AdminConfig{Enabled: true}
	cfg.Providers = map[string]*ProviderConfig{
		"openai": {Type: "openai", BaseURL: upstreamURL, APIKey: "sk-up", Models: []string{"gpt-test"}},
	}
	cfg.Groups = map[string]*GroupConfig{"default": {}}
	cfg.Users = &UsersConfig{Inline: []*UserConfig{
		{Name: "alice", Group: "default", APIKey: "sk-alice", Limits: &LimitsConfig{}},
		{Name: "admin1", Group: "default", APIKey: "sk-admin1", Admin: true},
	}}
	return cfg
}

// getAdminEvents drives GET /admin/api/events?limit=... as sk-admin1 and
// decodes the response.
func getAdminEvents(t *testing.T, h http.Handler, query string) adminEventsResponse {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, adminEventsPath+query, nil)
	req.Header.Set("Authorization", "Bearer sk-admin1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s%s: status = %d, want 200, body=%s", adminEventsPath, query, rec.Code, rec.Body.String())
	}
	var got adminEventsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return got
}

// --- gate (spec §4, same as every other /admin/api/* route) ---

func TestAdminEvents_Gate(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer srv.Close()
	cfg := newEventsTestConfig(srv.URL)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, adminEventsPath, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated: status = %d, want 401", rec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, adminEventsPath, nil)
	req.Header.Set("Authorization", "Bearer sk-alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("non-admin: status = %d, want 403", rec.Code)
	}

	got := getAdminEvents(t, h, "")
	if got.Events == nil {
		t.Error("Events must never be nil")
	}
	if got.Capacity != eventRingCap {
		t.Errorf("Capacity = %d, want %d", got.Capacity, eventRingCap)
	}
}

// --- limit validation ---

func TestAdminEvents_LimitValidation(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer srv.Close()
	cfg := newEventsTestConfig(srv.URL)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for _, tc := range []struct{ name, query string }{
		{"zero", "?limit=0"},
		{"negative", "?limit=-1"},
		{"over max", fmt.Sprintf("?limit=%d", adminEventsMaxLimit+1)},
		{"not a number", "?limit=lots"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, adminEventsPath+tc.query, nil)
			req.Header.Set("Authorization", "Bearer sk-admin1")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400, body=%s", rec.Code, rec.Body.String())
			}
		})
	}

	got := getAdminEvents(t, h, fmt.Sprintf("?limit=%d", adminEventsMaxLimit))
	if got.Events == nil {
		t.Error("Events must never be nil at the max limit")
	}
}

// --- hook 1: rate_limit / budget events via a real admission rejection ---

func TestAdminEvents_RateLimitEvent(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer srv.Close()
	cfg := newEventsTestConfig(srv.URL)
	cfg.Users.Inline[0].Limits = &LimitsConfig{RequestsPerMinute: 1}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	body := map[string]any{"model": "gpt-test", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))
	if rec1.Code != http.StatusOK {
		t.Fatalf("1st call: status = %d, want 200, body=%s", rec1.Code, rec1.Body.String())
	}
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("2nd call: status = %d, want 429 (over requestsPerMinute:1), body=%s", rec2.Code, rec2.Body.String())
	}

	got := getAdminEvents(t, h, "?limit=10")
	if len(got.Events) == 0 {
		t.Fatal("want at least one event")
	}
	ev := got.Events[0] // newest first
	if ev.Kind != eventKindRateLimit {
		t.Errorf("Kind = %q, want %q", ev.Kind, eventKindRateLimit)
	}
	if ev.Route != routeChatCompletions {
		t.Errorf("Route = %q, want %q", ev.Route, routeChatCompletions)
	}
	if ev.User != "alice" {
		t.Errorf("User = %q, want %q", ev.User, "alice")
	}
	if ev.Status != http.StatusTooManyRequests {
		t.Errorf("Status = %d, want 429", ev.Status)
	}
}

func TestAdminEvents_BudgetEvent(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":5,"completion_tokens":5}}`))
	}))
	defer srv.Close()
	cfg := newEventsTestConfig(srv.URL)
	cfg.Users.Inline[0].Limits = &LimitsConfig{TokensPerDay: 1} // the 1st call's own 10 reported tokens already exceeds this
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	body := map[string]any{"model": "gpt-test", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))
	if rec1.Code != http.StatusOK {
		t.Fatalf("1st call: status = %d, want 200, body=%s", rec1.Code, rec1.Body.String())
	}
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))
	if rec2.Code != http.StatusTooManyRequests {
		t.Fatalf("2nd call: status = %d, want 429 (over tokensPerDay:1 budget), body=%s", rec2.Code, rec2.Body.String())
	}

	got := getAdminEvents(t, h, "?limit=10")
	if len(got.Events) == 0 {
		t.Fatal("want at least one event")
	}
	if got.Events[0].Kind != eventKindBudget {
		t.Errorf("Kind = %q, want %q", got.Events[0].Kind, eventKindBudget)
	}
}

// --- hook 2: upstream event via a real 500 from the provider ---

func TestAdminEvents_UpstreamEvent(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	}))
	defer srv.Close()
	cfg := newEventsTestConfig(srv.URL)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	body := map[string]any{"model": "gpt-test", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newUnifiedRequest(t, http.MethodPost, "/v1/chat/completions", "sk-alice", body))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (provider's own status forwarded), body=%s", rec.Code, rec.Body.String())
	}

	got := getAdminEvents(t, h, "?limit=10")
	if len(got.Events) == 0 {
		t.Fatal("want at least one event")
	}
	ev := got.Events[0]
	if ev.Kind != eventKindUpstream {
		t.Errorf("Kind = %q, want %q", ev.Kind, eventKindUpstream)
	}
	if ev.Status != http.StatusInternalServerError {
		t.Errorf("Status = %d, want 500", ev.Status)
	}
	if ev.Provider != "openai" {
		t.Errorf("Provider = %q, want %q", ev.Provider, "openai")
	}
	if ev.User != "alice" {
		t.Errorf("User = %q, want %q", ev.User, "alice")
	}
}

// --- hook 4: unpriced event via pricingWarn ---

func TestAdminEvents_UnpricedEvent(t *testing.T) {
	// warnedModels is a process-global dedup set (pricing.go) — reset
	// around this test exactly like TestGateway_PricingWarn_LogsUnderOwnInstance
	// (llmgateway_test.go) does, so a prior test's own warning for the
	// same model id can't suppress this one.
	warnedModelsMu.Lock()
	prevWarned, prevCapNotified := warnedModels, warnCapNotified
	warnedModels = map[string]bool{}
	warnCapNotified = false
	warnedModelsMu.Unlock()
	t.Cleanup(func() {
		warnedModelsMu.Lock()
		warnedModels, warnCapNotified = prevWarned, prevCapNotified
		warnedModelsMu.Unlock()
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer srv.Close()
	cfg := newEventsTestConfig(srv.URL)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw := h.(*Gateway)

	const model = "totally-unpriced-model-for-admin-events-test"
	costMicrosKnownFor(model, usage{prompt: 1}, nil, gw.pricingWarn)

	got := getAdminEvents(t, h, "?limit=10")
	if len(got.Events) == 0 {
		t.Fatal("want at least one event")
	}
	ev := got.Events[0]
	if ev.Kind != eventKindUnpriced {
		t.Errorf("Kind = %q, want %q", ev.Kind, eventKindUnpriced)
	}
	if ev.Route != routePricing {
		t.Errorf("Route = %q, want %q", ev.Route, routePricing)
	}
	if ev.Model != model {
		t.Errorf("Model = %q, want %q", ev.Model, model)
	}
}

// --- source/degraded: local ring vs Redis-backed list ---

// TestAdminEvents_RingFallback_NoRedisConfigured proves the local ring
// always answers, labeled source "replica", not degraded, when Redis is
// simply not configured (the common single-replica/no-Redis deployment).
func TestAdminEvents_RingFallback_NoRedisConfigured(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer srv.Close()
	cfg := newEventsTestConfig(srv.URL)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw := h.(*Gateway)
	gw.events.ring.add(gatewayEvent{Route: routeCapacity, Kind: eventKindCapacity, Message: "seed"})

	got := getAdminEvents(t, h, "")
	if got.Source != "replica" {
		t.Errorf("Source = %q, want %q", got.Source, "replica")
	}
	if got.Degraded {
		t.Error("Degraded must be false when Redis was never configured")
	}
	if len(got.Events) != 1 || got.Events[0].Message != "seed" {
		t.Errorf("Events = %+v, want the ring's own seeded entry", got.Events)
	}
}

// TestAdminEvents_RedisSource drives a real GET /admin/api/events against
// a scripted fake RESP server (F3, v0.3 dashboard task): the response
// carries a fixture event whose Replica ("other-pod") differs from this
// process's own — proving the multi-replica point of the feature: a
// dashboard reading through ANY replica sees every replica's events via
// the shared Redis-backed list, not just its own local ring.
func TestAdminEvents_RedisSource(t *testing.T) {
	t.Parallel()
	fixture := gatewayEvent{
		Time: time.Date(2026, 9, 23, 9, 0, 0, 0, time.UTC), Replica: "other-pod", Instance: "llmgw-other",
		User: "bob", Route: routeChatCompletions, Kind: eventKindRateLimit,
		Message: `user "bob" exceeded requests-per-minute limit (1)`, Status: http.StatusTooManyRequests,
	}
	payload, err := json.Marshal(fixture)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}

	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"LRANGE", eventsRedisKey, "0", "49"}, reply: []byte(fmt.Sprintf("*1\r\n$%d\r\n%s\r\n", len(payload), payload))},
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer srv.Close()
	cfg := newEventsTestConfig(srv.URL)
	cfg.Redis = &RedisConfig{Address: ln.Addr().String()}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	got := getAdminEvents(t, h, "")
	if got.Source != "redis" {
		t.Errorf("Source = %q, want %q", got.Source, "redis")
	}
	if got.Degraded {
		t.Error("Degraded must be false on a successful redis read")
	}
	if len(got.Events) != 1 {
		t.Fatalf("Events = %+v, want exactly the 1 fixture entry", got.Events)
	}
	if got.Events[0].Replica != "other-pod" || got.Events[0].Message != fixture.Message {
		t.Errorf("Events[0] = %+v, want the fixture read back from redis", got.Events[0])
	}
}

// TestAdminEvents_Degraded_OnLRangeError proves a Redis error reply to
// LRANGE (not just a dead connection) falls back to the local ring,
// labeled source "replica" with Degraded true — Redis IS configured, this
// particular read just failed, which is exactly what Degraded means
// (never "Redis not configured at all", eventLog.read's own doc comment).
func TestAdminEvents_Degraded_OnLRangeError(t *testing.T) {
	t.Parallel()
	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"LRANGE", eventsRedisKey, "0", "49"}, reply: []byte("-ERR wrongtype or similar\r\n")},
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer srv.Close()
	cfg := newEventsTestConfig(srv.URL)
	cfg.Redis = &RedisConfig{Address: ln.Addr().String()}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw := h.(*Gateway)
	gw.events.ring.add(gatewayEvent{Route: routeCapacity, Kind: eventKindCapacity, Message: "local-fallback-seed"})

	got := getAdminEvents(t, h, "")
	if got.Source != "replica" {
		t.Errorf("Source = %q, want %q (LRANGE errored, fall back to the local ring)", got.Source, "replica")
	}
	if !got.Degraded {
		t.Error("Degraded must be true: redis IS configured, but this read failed")
	}
	if len(got.Events) != 1 || got.Events[0].Message != "local-fallback-seed" {
		t.Errorf("Events = %+v, want the ring's own seeded entry", got.Events)
	}
}

// TestAdminEvents_Latched_SkipsLRANGE proves GET /admin/api/events answers
// from the local ring (source "replica", Degraded true) WITHOUT ever
// issuing LRANGE while the limiter's own store-down latch (limits.go's
// storeLatched) is open — item 3 fix (verify-dash-backend.md's lower-
// severity observation): before this fix, every admin poll during a
// store outage still paid LRANGE's own respCallTimeout before falling
// back, exactly like recordEvent already avoids paying for its own
// Redis mirror push while latched. The fake Redis server is scripted to
// answer LRANGE SUCCESSFULLY with a distinguishable fixture event, so a
// wrongly-issued LRANGE call would surface as source "redis" carrying
// that fixture — not silently indistinguishable from the correct skip,
// which also happens to report source "replica"/Degraded true.
func TestAdminEvents_Latched_SkipsLRANGE(t *testing.T) {
	t.Parallel()
	fixture := gatewayEvent{
		Time: time.Now(), Replica: "other-pod", Route: routeChatCompletions, Kind: eventKindRateLimit,
		Message: "SHOULD-NOT-BE-SEEN: LRANGE was issued while the store was latched down",
	}
	payload, err := json.Marshal(fixture)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}

	ln := newFakeListener(t)
	runFakeRESPServer(t, ln, []respStep{
		{wantArgs: []string{"SELECT", "0"}, reply: []byte("+OK\r\n")},
		{wantArgs: []string{"LRANGE", eventsRedisKey, "0", "49"}, reply: []byte(fmt.Sprintf("*1\r\n$%d\r\n%s\r\n", len(payload), payload))},
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer srv.Close()
	cfg := newEventsTestConfig(srv.URL)
	cfg.Redis = &RedisConfig{Address: ln.Addr().String()}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})
	h, err := New(context.Background(), next, cfg, "llmgw")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	gw := h.(*Gateway)
	gw.events.ring.add(gatewayEvent{Route: routeCapacity, Kind: eventKindCapacity, Message: "local-fallback-seed"})
	// Opens the SAME latch storeIncrMulti/storeGetMulti already respect
	// (limits.go's own storeLatched doc comment) — recordStoreFailure is
	// the real trigger a live store outage uses, not a hand-set field.
	gw.limiter.recordStoreFailure(errors.New("simulated store outage for this test"))

	got := getAdminEvents(t, h, "")
	if got.Source != "replica" {
		t.Errorf("Source = %q, want %q (latched: LRANGE must be skipped entirely, not merely tolerated if it failed)", got.Source, "replica")
	}
	if !got.Degraded {
		t.Error("Degraded must be true while the store is latched down")
	}
	if len(got.Events) != 1 || got.Events[0].Message != "local-fallback-seed" {
		t.Errorf("Events = %+v, want only the ring's own seeded entry — the fixture LRANGE would have answered must never appear", got.Events)
	}
}
