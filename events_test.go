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

func TestEventRing_Snapshot_Empty(t *testing.T) {
	r := &eventRing{}
	got := r.snapshot(50)
	if len(got) != 0 {
		t.Errorf("len(got) = %d, want 0", len(got))
	}
}

// --- eventLog: push-rate throttle per replica ---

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

// The stored Redis payload is the API view.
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

// --- recordUpstreamEvent: error classification ---

// Timeouts record 504. A *providerHTTPError records only at 429 or 500 and above. *translateError and
// context.Canceled record nothing. Anything else records 502 with a sanitized message.
func TestRecordUpstreamEvent_Classification(t *testing.T) {
	// Built with net/url: a literal userinfo URL trips secret scanners.
	credentialBaseURL := (&url.URL{
		Scheme: "https",
		User:   url.UserPassword("secretuser", "secretpass"),
		Host:   "openai.invalid",
	}).String()

	// A timeout error embeds the dialled URL, so userinfo and "?key=" must both be scrubbed. A
	// separate provider keeps the "openai" cases unaffected.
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
			// The timeout branch must sanitize too.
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

// recordProxyEvent records status 0, 429 and 500 or above. A client cancel records nothing.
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

// The first user scope and the first group scope win.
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

// newEventsTestConfig has one openai provider, user "alice" (the test sets Limits) and "admin1", an
// admin.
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

// --- rate_limit and budget events from a real admission rejection ---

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

// --- upstream event from a real provider 500 ---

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

// --- unpriced event from pricingWarn ---

func TestAdminEvents_UnpricedEvent(t *testing.T) {
	// warnedModels is process-global, so reset it, or an earlier test suppresses this warning.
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

// Without Redis the source is "replica" and not degraded.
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

// An event from another replica must come through the shared Redis list.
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

// An error reply to LRANGE falls back to the ring with Degraded true, which means that Redis is
// configured but the read failed.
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

// While the store-down latch is open, LRANGE is skipped, or each poll costs respCallTimeout. The fake
// server would answer with a marker event, so a wrong call shows as source "redis".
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
	// recordStoreFailure opens the latch, as a live outage does.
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
