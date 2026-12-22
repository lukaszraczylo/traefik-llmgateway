package traefikllmgateway

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- histogramQuantile ---

func TestHistogramQuantile_NoObservationsReturnsZeroNotOverflow(t *testing.T) {
	t.Parallel()
	bounds := []float64{1, 2, 3}
	counts := []int64{0, 0, 0, 0} // 3 buckets + overflow, all empty
	ms, overflow := histogramQuantile(bounds, counts, 0.5)
	if ms != 0 || overflow {
		t.Errorf("histogramQuantile(empty) = (%v, %v), want (0, false)", ms, overflow)
	}
}

func TestHistogramQuantile_InterpolatesWithinBucket(t *testing.T) {
	t.Parallel()
	bounds := []float64{1, 2, 3}
	// Every observation lands in bucket 0 (0, 1] seconds.
	counts := []int64{10, 0, 0, 0}
	ms, overflow := histogramQuantile(bounds, counts, 0.5)
	if overflow {
		t.Fatal("overflow = true, want false")
	}
	want := 500.0 // midpoint of (0, 1]s in ms
	if math.Abs(ms-want) > 1e-9 {
		t.Errorf("histogramQuantile(bucket0, q=0.5) = %v ms, want %v", ms, want)
	}
}

func TestHistogramQuantile_SpansTwoBuckets(t *testing.T) {
	t.Parallel()
	bounds := []float64{1, 2, 3}
	// 5 observations in (0,1], 5 in (1,2]: the p50 rank (target=5) lands
	// exactly at the boundary between the two buckets.
	counts := []int64{5, 5, 0, 0}
	ms, overflow := histogramQuantile(bounds, counts, 0.5)
	if overflow {
		t.Fatal("overflow = true, want false")
	}
	if math.Abs(ms-1000) > 1e-9 {
		t.Errorf("histogramQuantile(boundary) = %v ms, want 1000", ms)
	}
	// p90: target=9, cum after bucket0=5, falls in bucket1 (1,2], frac=(9-5)/5=0.8
	p90, overflow := histogramQuantile(bounds, counts, 0.9)
	if overflow {
		t.Fatal("overflow = true, want false")
	}
	want := (1 + 0.8*(2-1)) * 1000
	if math.Abs(p90-want) > 1e-9 {
		t.Errorf("histogramQuantile(q=0.9) = %v ms, want %v", p90, want)
	}
}

func TestHistogramQuantile_OverflowBucket(t *testing.T) {
	t.Parallel()
	bounds := []float64{1, 2, 3}
	// Every observation is past the largest bound.
	counts := []int64{0, 0, 0, 7}
	ms, overflow := histogramQuantile(bounds, counts, 0.99)
	if !overflow {
		t.Fatal("overflow = false, want true")
	}
	if ms != 3000 {
		t.Errorf("histogramQuantile(overflow) = %v ms, want 3000 (largest bound in ms)", ms)
	}
}

func TestHistogramQuantile_RealLatencyBounds(t *testing.T) {
	t.Parallel()
	n := len(latencyBucketBounds) + 1
	counts := make([]int64, n)
	counts[3] = 1 // latencyBucketBounds[3] == 1 (index for the 1s bound)
	ms, overflow := histogramQuantile(latencyBucketBounds, counts, 0.5)
	if overflow {
		t.Fatal("overflow = true, want false")
	}
	// Single observation in bucket (0.5, 1]s: midpoint interpolation.
	wantLow, wantHigh := 500.0, 1000.0
	if ms < wantLow || ms > wantHigh {
		t.Errorf("histogramQuantile(real bounds) = %v ms, want in [%v, %v]", ms, wantLow, wantHigh)
	}
}

// --- HTTP endpoint ---

func TestAdminPerformance_GateMatrix(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	h, _ := newAdminGatewayHandle(t, cfg)

	path := adminPerformancePath + "?kind=provider&window=day"
	cases := []struct {
		name   string
		apiKey string
		want   int
	}{
		{"unauthenticated", "", http.StatusUnauthorized},
		{"non-admin", "sk-alice", http.StatusForbidden},
		{"admin", "sk-admin1", http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, adminRequest(http.MethodGet, path, c.apiKey))
			if rec.Code != c.want {
				t.Errorf("status = %d, want %d, body=%s", rec.Code, c.want, rec.Body.String())
			}
		})
	}
}

func TestAdminPerformance_ParamValidation(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	h, _ := newAdminGatewayHandle(t, cfg)

	cases := []struct {
		name string
		qs   string
		want int
	}{
		{"unknown kind", "?kind=bogus&window=day", http.StatusBadRequest},
		{"month window rejected", "?kind=provider&window=month", http.StatusBadRequest},
		{"invalid series", "?kind=provider&window=day&series=2", http.StatusBadRequest},
		{"series without exactly one id", "?kind=provider&window=day&series=1&id=alpha&id=zeta", http.StatusBadRequest},
		{"series with zero ids", "?kind=provider&window=day&series=1", http.StatusBadRequest},
		// P1 fix (admin dashboard redesign verify round): exactly one raw
		// id given (satisfying the len(rawIDs)!=1 check above) that does
		// not resolve to a real provider/model — ids ends up empty, and
		// ids[0] used to panic (recovered as a 500 by errors.go, but still
		// a logged panic) instead of this 400.
		{"series with unknown provider id", "?kind=provider&window=day&series=1&id=nope", http.StatusBadRequest},
		{"series with unknown model id", "?kind=model&window=day&series=1&id=nope/x", http.StatusBadRequest},
		{"valid provider", "?kind=provider&window=day", http.StatusOK},
		{"valid model", "?kind=model&window=hour", http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, adminRequest(http.MethodGet, adminPerformancePath+c.qs, "sk-admin1"))
			if rec.Code != c.want {
				t.Errorf("status = %d, want %d, body=%s", rec.Code, c.want, rec.Body.String())
			}
		})
	}
}

func TestAdminPerformance_TooManyIDsIs400(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	h, _ := newAdminGatewayHandle(t, cfg)

	q := "?kind=provider&window=day"
	for i := 0; i <= adminPerfMaxIDs; i++ {
		q += "&id=alpha"
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminPerformancePath+q, "sk-admin1"))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 (over adminPerfMaxIDs)", rec.Code)
	}
}

// TestAdminPerformance_AttemptsAlwaysLatencyGated seeds provider attempt/
// fail counters (always-on) and latency buckets (opt-in), then confirms:
// with stats.latency OFF, Attempts/Failures are populated but every
// latency field stays zero/nil and LatencyEnabled is false; with it ON,
// the percentile fields populate too.
func TestAdminPerformance_AttemptsAlwaysLatencyGated(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 9, 23, 10, 0, 0, 0, time.UTC)
	store := &countingMultiStore{values: map[string]int64{
		windowKey(kindProvider, "alpha", metricProvAttempt, windowDay, fixedNow):        10,
		windowKey(kindProvider, "alpha", metricProvFail, windowDay, fixedNow):           2,
		windowKey(kindProvider, "alpha", latencyDurationMetric(3), windowDay, fixedNow): 4, // bucket for bound index 3
	}}

	// Latency OFF (default).
	cfg := newAdminTestConfig()
	h, gw := newAdminGatewayHandle(t, cfg)
	gw.limiter = newLimiter(store, true)
	gw.limiter.nowFn = func() time.Time { return fixedNow }

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminPerformancePath+"?kind=provider&window=day&id=alpha", "sk-admin1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var got adminPerfResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.LatencyEnabled {
		t.Error("LatencyEnabled = true, want false (stats.latency off)")
	}
	if len(got.Rows) != 1 {
		t.Fatalf("Rows = %+v, want exactly 1", got.Rows)
	}
	row := got.Rows[0]
	if row.Attempts != 10 || row.Failures != 2 {
		t.Errorf("Attempts/Failures = %d/%d, want 10/2 (always-on)", row.Attempts, row.Failures)
	}
	if row.P50Ms != nil || row.Count != 0 {
		t.Errorf("P50Ms/Count = %v/%d, want nil/0 with latency stats off", row.P50Ms, row.Count)
	}

	// Latency ON.
	cfg2 := newAdminTestConfig()
	cfg2.Admin.Stats = &AdminStatsConfig{Latency: true}
	h2, gw2 := newAdminGatewayHandle(t, cfg2)
	gw2.limiter = newLimiter(store, true)
	gw2.limiter.nowFn = func() time.Time { return fixedNow }

	rec2 := httptest.NewRecorder()
	h2.ServeHTTP(rec2, adminRequest(http.MethodGet, adminPerformancePath+"?kind=provider&window=day&id=alpha", "sk-admin1"))
	if rec2.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec2.Code, rec2.Body.String())
	}
	var got2 adminPerfResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &got2); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !got2.LatencyEnabled {
		t.Error("LatencyEnabled = false, want true (stats.latency on)")
	}
	if len(got2.Rows) != 1 {
		t.Fatalf("Rows = %+v, want exactly 1", got2.Rows)
	}
	row2 := got2.Rows[0]
	if row2.Count != 4 {
		t.Errorf("Count = %d, want 4", row2.Count)
	}
	if row2.P50Ms == nil {
		t.Error("P50Ms = nil, want populated with latency observations present")
	}
}

// TestAdminPerformance_ModelKindHasNoTimeoutsFailovers pins that
// kind=model rows never populate Timeouts/Failovers (plan §1.2: no
// per-model scope tracks either).
func TestAdminPerformance_ModelKindHasNoTimeoutsFailovers(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 9, 23, 10, 0, 0, 0, time.UTC)
	store := &countingMultiStore{values: map[string]int64{
		windowKey(kindProviderModel, "alpha/a-model-1", metricProvAttempt, windowDay, fixedNow): 3,
	}}
	cfg := newAdminTestConfig()
	h, gw := newAdminGatewayHandle(t, cfg)
	gw.limiter = newLimiter(store, true)
	gw.limiter.nowFn = func() time.Time { return fixedNow }

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminPerformancePath+"?kind=model&window=day&id=alpha/a-model-1", "sk-admin1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var got adminPerfResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Rows) != 1 {
		t.Fatalf("Rows = %+v, want exactly 1", got.Rows)
	}
	if got.Rows[0].Timeouts != 0 || got.Rows[0].Failovers != 0 {
		t.Errorf("Timeouts/Failovers = %d/%d, want 0/0 for kind=model", got.Rows[0].Timeouts, got.Rows[0].Failovers)
	}
	if got.Rows[0].Attempts != 3 {
		t.Errorf("Attempts = %d, want 3", got.Rows[0].Attempts)
	}
}

// TestAdminPerformance_DefaultProviderIDsAreAllConfigured pins the
// "provider default = all configured" rule (plan §1.3(vi)).
func TestAdminPerformance_DefaultProviderIDsAreAllConfigured(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	h, _ := newAdminGatewayHandle(t, cfg)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminPerformancePath+"?kind=provider&window=day", "sk-admin1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var got adminPerfResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Rows) != 2 {
		t.Fatalf("Rows = %+v, want 2 (both configured providers)", got.Rows)
	}
}

// TestAdminPerformance_SeriesModeBucketPerPoint pins series=1's shape:
// Points has exactly `span` entries, one per bucket, ID set to the
// bucket label, Rows left empty.
func TestAdminPerformance_SeriesModeBucketPerPoint(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 9, 23, 10, 0, 0, 0, time.UTC)
	yesterday := fixedNow.AddDate(0, 0, -1)
	store := &countingMultiStore{values: map[string]int64{
		windowKey(kindProvider, "alpha", metricProvAttempt, windowDay, fixedNow):  5,
		windowKey(kindProvider, "alpha", metricProvAttempt, windowDay, yesterday): 9,
	}}
	cfg := newAdminTestConfig()
	h, gw := newAdminGatewayHandle(t, cfg)
	gw.limiter = newLimiter(store, true)
	gw.limiter.nowFn = func() time.Time { return fixedNow }

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminPerformancePath+"?kind=provider&window=day&span=2&series=1&id=alpha", "sk-admin1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var got adminPerfResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Rows) != 0 {
		t.Errorf("Rows = %+v, want empty in series mode", got.Rows)
	}
	if len(got.Points) != 2 || len(got.Buckets) != 2 {
		t.Fatalf("Points/Buckets = %d/%d, want 2/2", len(got.Points), len(got.Buckets))
	}
	if got.Points[0].ID != got.Buckets[0] || got.Points[1].ID != got.Buckets[1] {
		t.Errorf("Points ID mismatch with Buckets: points=%+v buckets=%v", got.Points, got.Buckets)
	}
	if got.Points[0].Attempts != 9 || got.Points[1].Attempts != 5 {
		t.Errorf("Points attempts = [%d, %d], want [9, 5] (oldest first)", got.Points[0].Attempts, got.Points[1].Attempts)
	}

	// "rows" must always be present in the raw JSON, never omitted/null,
	// even in series=1 mode where it is semantically empty — a client
	// that always does `for (const r of resp.rows)` without a null check
	// must never see this one field be the exception.
	if !strings.Contains(rec.Body.String(), `"rows":[]`) {
		t.Errorf("series=1 response body does not contain a non-null empty \"rows\":[] field: %s", rec.Body.String())
	}
}

func TestAdminPerformance_StoreDownIs503(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	h, gw := newAdminGatewayHandle(t, cfg)
	gw.limiter = newLimiter(alwaysErrStore{}, false)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminPerformancePath+"?kind=provider&window=day", "sk-admin1"))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503, body=%s", rec.Code, rec.Body.String())
	}
}

// TestAdminPerformance_SeriesModeLatencyOn_BatchesIntoOneRoundTrip is P6
// (admin dashboard redesign verify round): perfSeries used to read every
// metric via its OWN storeGetMulti round trip — a provider's series=1 with
// latency on cost 4 core + 28 latency metrics = 32 sequential round trips.
// They now batch into one chunked pipeline: (4+28)*48 = 1,536 keys, under
// usageModelsChunkKeys (1,600) — exactly 1 round trip.
func TestAdminPerformance_SeriesModeLatencyOn_BatchesIntoOneRoundTrip(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 9, 23, 10, 0, 0, 0, time.UTC)
	store := &countingMultiStore{values: map[string]int64{}}
	cfg := newAdminTestConfig()
	cfg.Admin.Stats = &AdminStatsConfig{Latency: true}
	h, gw := newAdminGatewayHandle(t, cfg)
	gw.limiter = newLimiter(store, true)
	gw.limiter.nowFn = func() time.Time { return fixedNow }

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminPerformancePath+"?kind=provider&window=hour&span=48&series=1&id=alpha", "sk-admin1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	if store.getMultiCalls != 1 {
		t.Errorf("getMultiCalls = %d, want 1 (batched into one chunked pipeline, not 32 sequential round trips)", store.getMultiCalls)
	}
}

// TestAdminUsageModels_DetailKeyCap_AccountsForExtraMetrics is P7 (admin
// dashboard redesign verify round): this cap used to check len(ids)*span
// alone, regardless of detail mode — but detail mode reads up to 7
// metrics per id (req/tokin/tokout/cost + r402 + chit/csave when cache is
// configured), not the 1 the plain check assumed. A catalog/span
// combination whose SINGLE-metric size fits under adminMaxKeysPerRequest
// but whose true 7-metric detail read does not must 400, and the
// identical catalog/span in non-detail mode (truly 1 metric) must still
// be allowed through.
func TestAdminUsageModels_DetailKeyCap_AccountsForExtraMetrics(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	models := make([]string, 200)
	for i := range models {
		models[i] = fmt.Sprintf("m%03d", i)
	}
	cfg.Providers["alpha"].Models = models
	cfg.Cache = CacheConfig{Enabled: true, TTL: "1m"}
	ln := newBehavioralRedisServer(t)
	cfg.Redis = &RedisConfig{Address: ln.Addr().String()}
	h, _ := newAdminGatewayHandle(t, cfg)

	// 201 catalog ids (200 alpha + 1 zeta) * span 48 = 9,648 keys for a
	// single metric — under adminMaxKeysPerRequest (64,000) alone, but
	// 9,648*7 = 67,536 once detail mode's true metric count is accounted
	// for, which is over it.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageModelsPath+"?metric=req&window=hour&span=48&detail=1", "sk-admin1"))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("detail status = %d, want 400 (range too large once detail mode's extra metrics are accounted for)", rec.Code)
	}

	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, adminRequest(http.MethodGet, adminUsageModelsPath+"?metric=req&window=hour&span=48", "sk-admin1"))
	if rec2.Code != http.StatusOK {
		t.Errorf("non-detail status = %d, want 200 (same catalog/span, single metric, must not be rejected)", rec2.Code)
	}
}

// --- gate ---

func TestAdminUsageSeries_GateMatrix(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	h, _ := newAdminGatewayHandle(t, cfg)

	path := adminUsageSeriesPath + "?scope=total&metric=req&window=day"
	cases := []struct {
		name   string
		apiKey string
		want   int
	}{
		{"unauthenticated", "", http.StatusUnauthorized},
		{"non-admin", "sk-alice", http.StatusForbidden},
		{"admin", "sk-admin1", http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, adminRequest(http.MethodGet, path, c.apiKey))
			if rec.Code != c.want {
				t.Errorf("status = %d, want %d, body=%s", rec.Code, c.want, rec.Body.String())
			}
		})
	}
}

// --- param validation ---

func TestAdminUsageSeries_ParamValidation(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	h, _ := newAdminGatewayHandle(t, cfg)

	cases := []struct {
		name string
		qs   string
		want int
	}{
		{"no scope", "?metric=req&window=day", http.StatusBadRequest},
		{"unknown window", "?scope=total&metric=req&window=fortnight", http.StatusBadRequest},
		{"unknown metric", "?scope=total&metric=bogus&window=day", http.StatusBadRequest},
		{"invalid span", "?scope=total&metric=req&window=day&span=0", http.StatusBadRequest},
		{"invalid offset", "?scope=total&metric=req&window=day&span=30&offset=10", http.StatusBadRequest},
		{"malformed scope prefix", "?scope=bogus&metric=req&window=day", http.StatusOK}, // skipped, not fatal
		{"metric invalid for scope kind", "?scope=provider:alpha&metric=req&window=day", http.StatusBadRequest},
		{"valid", "?scope=total&metric=req&window=day", http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageSeriesPath+c.qs, "sk-admin1"))
			if rec.Code != c.want {
				t.Errorf("status = %d, want %d, body=%s", rec.Code, c.want, rec.Body.String())
			}
		})
	}
}

func TestAdminUsageSeries_TooManyScopesIs400(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	h, _ := newAdminGatewayHandle(t, cfg)

	q := "?metric=req&window=day"
	for i := 0; i <= adminSeriesMaxScopes; i++ {
		q += "&scope=total"
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageSeriesPath+q, "sk-admin1"))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 (over adminSeriesMaxScopes)", rec.Code)
	}
}

// TestAdminUsageSeries_UnknownScopeSkippedNotFailed pins the "skip,
// don't fail the whole request" contract for an unrecognized scope id
// (parseSeriesScope ok but no matching user/group/model/provider).
func TestAdminUsageSeries_UnknownScopeSkippedNotFailed(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	h, _ := newAdminGatewayHandle(t, cfg)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageSeriesPath+"?scope=user:ghost&scope=total&metric=req&window=day", "sk-admin1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var got adminSeriesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Series) != 1 || got.Series[0].Scope != "total" {
		t.Errorf("Series = %+v, want exactly [total]", got.Series)
	}
	if len(got.Unknown) != 1 || got.Unknown[0] != "user:ghost" {
		t.Errorf("Unknown = %v, want [user:ghost]", got.Unknown)
	}
}

// TestAdminUsageSeries_BucketAlignmentWithOffset seeds two adjacent day
// buckets with distinct known values and asserts an offset=1 request
// reads the OLDER bucket, not the current one — the core offset
// contract every stats_read.go endpoint shares.
func TestAdminUsageSeries_BucketAlignmentWithOffset(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 9, 23, 10, 0, 0, 0, time.UTC)
	yesterday := fixedNow.AddDate(0, 0, -1)

	store := &countingMultiStore{values: map[string]int64{
		windowKey(totalScopeKind, totalScopeID, metricReq, windowDay, fixedNow):  111,
		windowKey(totalScopeKind, totalScopeID, metricReq, windowDay, yesterday): 222,
	}}
	cfg := newAdminTestConfig()
	h, gw := newAdminGatewayHandle(t, cfg)
	gw.limiter = newLimiter(store, true)
	gw.limiter.nowFn = func() time.Time { return fixedNow }

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageSeriesPath+"?scope=total&metric=req&window=day&span=1&offset=1", "sk-admin1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var got adminSeriesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Offset != 1 {
		t.Errorf("Offset = %d, want 1", got.Offset)
	}
	if len(got.Series) != 1 || len(got.Series[0].Points) != 1 || got.Series[0].Points[0] != 222 {
		t.Errorf("Series = %+v, want one point = 222 (yesterday's bucket)", got.Series)
	}
	if len(got.Buckets) != 1 || got.Buckets[0] != bucketFor(yesterday, windowDay) {
		t.Errorf("Buckets = %v, want [%s]", got.Buckets, bucketFor(yesterday, windowDay))
	}
}

// TestAdminUsageSeries_StoreDownIs503 pins the 503 contract via a store
// that always errors (fail-closed path).
func TestAdminUsageSeries_StoreDownIs503(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	h, gw := newAdminGatewayHandle(t, cfg)
	gw.limiter = newLimiter(alwaysErrStore{}, false)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageSeriesPath+"?scope=total&metric=req&window=day", "sk-admin1"))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503, body=%s", rec.Code, rec.Body.String())
	}
}

// TestAdminUsageSeries_LatchedFailOpenIs503 pins the "fail-open serves
// zeros from the fallback, but configuredStoreDown must still answer 503"
// rule every admin stats reader in this package shares (currentUsage's
// own doc comment, limits.go): a store that errors, with failOpen=true,
// must NOT silently render a fail-open zero-series as real data.
func TestAdminUsageSeries_LatchedFailOpenIs503(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	h, gw := newAdminGatewayHandle(t, cfg)
	gw.limiter = newLimiter(alwaysErrStore{}, true)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageSeriesPath+"?scope=total&metric=req&window=day", "sk-admin1"))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503 (latched store-down, not a fail-open zero-series), body=%s", rec.Code, rec.Body.String())
	}
}

// TestAdminUsageSeries_ProviderAndProvmodelScopes exercises the two scope
// kinds unique to this endpoint (parseSeriesScope/seriesScopeExists),
// beyond what GET /admin/api/usage/history ever accepted.
func TestAdminUsageSeries_ProviderAndProvmodelScopes(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	h, _ := newAdminGatewayHandle(t, cfg)

	cases := []struct {
		name string
		qs   string
		want int
	}{
		{"known provider", "?scope=provider:alpha&metric=attempt&window=day", http.StatusOK},
		{"unknown provider", "?scope=provider:ghost&metric=attempt&window=day", http.StatusOK}, // skipped -> unknown
		{"known provmodel", "?scope=provmodel:alpha/a-model-1&metric=attempt&window=day", http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageSeriesPath+c.qs, "sk-admin1"))
			if rec.Code != c.want {
				t.Errorf("status = %d, want %d, body=%s", rec.Code, c.want, rec.Body.String())
			}
		})
	}
}

// TestAdminUsageSeries_ChunksAtUsageModelsChunkKeys is P6 (admin
// dashboard redesign verify round): this endpoint's own storeGetMulti
// used to build ONE unbounded pipeline for the whole request regardless
// of how many scopes*span keys that worked out to; it is now chunked at
// usageModelsChunkKeys keys per round trip (chunkedGetMulti, limits.go).
// adminSeriesMaxScopes repeated "total" scopes (a scope kind with no
// existence check, so this needs no catalog/user fixture) at the maximum
// hour span (48) is 100*48 = 4,800 keys — 3 chunked round trips, never 1.
func TestAdminUsageSeries_ChunksAtUsageModelsChunkKeys(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 9, 23, 10, 0, 0, 0, time.UTC)
	store := &countingMultiStore{values: map[string]int64{}}
	cfg := newAdminTestConfig()
	h, gw := newAdminGatewayHandle(t, cfg)
	gw.limiter = newLimiter(store, true)
	gw.limiter.nowFn = func() time.Time { return fixedNow }

	qs := "?metric=req&window=hour&span=48"
	for i := 0; i < adminSeriesMaxScopes; i++ {
		qs += "&scope=total"
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageSeriesPath+qs, "sk-admin1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}

	totalKeys := adminSeriesMaxScopes * 48
	wantCalls := (totalKeys + usageModelsChunkKeys - 1) / usageModelsChunkKeys
	if store.getMultiCalls != wantCalls {
		t.Errorf("getMultiCalls = %d, want %d (%d keys chunked at %d/call)", store.getMultiCalls, wantCalls, totalKeys, usageModelsChunkKeys)
	}
	if store.getMultiCalls <= 1 {
		t.Error("want more than 1 round trip — otherwise this test proves nothing about chunking")
	}
}

// --- gate ---

func TestAdminUsageTotals_GateMatrix(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	h, _ := newAdminGatewayHandle(t, cfg)

	path := adminUsageTotalsPath + "?kind=user"
	cases := []struct {
		name   string
		apiKey string
		want   int
	}{
		{"unauthenticated", "", http.StatusUnauthorized},
		{"non-admin", "sk-alice", http.StatusForbidden},
		{"admin", "sk-admin1", http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, adminRequest(http.MethodGet, path, c.apiKey))
			if rec.Code != c.want {
				t.Errorf("status = %d, want %d, body=%s", rec.Code, c.want, rec.Body.String())
			}
		})
	}
}

// --- kind matrix / param validation ---

func TestAdminUsageTotals_KindMatrix(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	h, _ := newAdminGatewayHandle(t, cfg)

	cases := []struct {
		name string
		qs   string
		want int
	}{
		{"unknown kind", "?kind=bogus", http.StatusBadRequest},
		{"user", "?kind=user", http.StatusOK},
		{"group", "?kind=group", http.StatusOK},
		{"usermodel missing user", "?kind=usermodel", http.StatusBadRequest},
		{"usermodel disabled", "?kind=usermodel&user=alice", http.StatusNotFound},
		{"modeluser missing model", "?kind=modeluser", http.StatusBadRequest},
		{"modeluser disabled", "?kind=modeluser&model=alpha/a-model-1", http.StatusNotFound},
		{"targetcaller", "?kind=targetcaller", http.StatusOK},
		{"invalid window for usermodel", "?kind=targetcaller&window=hour", http.StatusBadRequest},
		{"invalid metrics", "?kind=user&metrics=bogus", http.StatusBadRequest},
		{"invalid limit", "?kind=user&limit=0", http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageTotalsPath+c.qs, "sk-admin1"))
			if rec.Code != c.want {
				t.Errorf("status = %d, want %d, body=%s", rec.Code, c.want, rec.Body.String())
			}
		})
	}
}

// TestAdminUsageTotals_UserModelEnabled404sWhenOff pins that BOTH
// usermodel and modeluser 404 while admin.stats.userModel is off — the
// default (DECISIONS Q4) — and both succeed once it is on.
func TestAdminUsageTotals_UserModelEnabled404sWhenOff(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	h, _ := newAdminGatewayHandle(t, cfg)

	for _, qs := range []string{"?kind=usermodel&user=alice", "?kind=modeluser&model=alpha/a-model-1"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageTotalsPath+qs, "sk-admin1"))
		if rec.Code != http.StatusNotFound {
			t.Errorf("qs=%q: status = %d, want 404 (userModel stats off)", qs, rec.Code)
		}
	}

	cfg2 := newAdminTestConfig()
	cfg2.Admin.Stats = &AdminStatsConfig{UserModel: true}
	h2, _ := newAdminGatewayHandle(t, cfg2)
	for _, qs := range []string{"?kind=usermodel&user=alice", "?kind=modeluser&model=alpha/a-model-1"} {
		rec := httptest.NewRecorder()
		h2.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageTotalsPath+qs, "sk-admin1"))
		if rec.Code != http.StatusOK {
			t.Errorf("qs=%q: status = %d, want 200 (userModel stats on), body=%s", qs, rec.Code, rec.Body.String())
		}
	}
}

// TestAdminUsageTotals_UsermodelTwoPhaseRead seeds one candidate model
// with nonzero req in the cheap-phase covering window, and one with none
// at all, then confirms only the nonzero candidate's actual umodel
// counter is read and returned — the zero-req model never reaches the
// second (per-user) phase at all, pinning the "usermodel candidates via
// cheap phase... then umodel keys for nonzero candidates" optimization
// (plan §1.3(v)).
func TestAdminUsageTotals_UsermodelTwoPhaseRead(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 9, 23, 10, 0, 0, 0, time.UTC)
	cfg := newAdminTestConfig()
	cfg.Admin.Stats = &AdminStatsConfig{UserModel: true}
	// Single-model catalog per provider keeps the cheap-phase scope small
	// and the assertion unambiguous.
	cfg.Providers["alpha"].Models = []string{"a-model-1"}
	cfg.Providers["zeta"].Models = []string{"z-model"}

	h, gw := newAdminGatewayHandle(t, cfg)

	monthAnchor := historyStepBack(fixedNow, windowMonth, 0)
	umodelID := userModelScopeID("alice", "alpha/a-model-1")

	store := &countingMultiStore{values: map[string]int64{
		// Cheap phase: alpha/a-model-1 has usage this month, zeta/z-model
		// does not (absent key == 0 already, nothing to seed).
		windowKey(kindModel, "alpha/a-model-1", metricReq, windowMonth, monthAnchor): 5,
		// Second phase: alice's own umodel counters for that one candidate.
		windowKey(kindUserModel, umodelID, metricReq, windowDay, fixedNow):    3,
		windowKey(kindUserModel, umodelID, metricCost, windowDay, fixedNow):   9000,
		windowKey(kindUserModel, umodelID, metricTokIn, windowDay, fixedNow):  0,
		windowKey(kindUserModel, umodelID, metricTokOut, windowDay, fixedNow): 0,
	}}
	gw.limiter = newLimiter(store, true)
	gw.limiter.nowFn = func() time.Time { return fixedNow }

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageTotalsPath+"?kind=usermodel&user=alice&window=day", "sk-admin1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var got adminTotalsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got.Rows) != 1 {
		t.Fatalf("Rows = %+v, want exactly 1 row (alpha/a-model-1)", got.Rows)
	}
	row := got.Rows[0]
	if row.ID != "alpha/a-model-1" {
		t.Errorf("Rows[0].ID = %q, want alpha/a-model-1", row.ID)
	}
	if row.Values[metricReq] != 3 || row.Values[metricCost] != 9000 {
		t.Errorf("Rows[0].Values = %+v, want req=3 cost=9000", row.Values)
	}
}

// TestAdminUsageTotals_DropsAllZeroRows pins "Drop all-zero rows" (plan
// §1.3(v)) for the user kind.
func TestAdminUsageTotals_DropsAllZeroRows(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 9, 23, 10, 0, 0, 0, time.UTC)
	cfg := newAdminTestConfig()
	h, gw := newAdminGatewayHandle(t, cfg)

	store := &countingMultiStore{values: map[string]int64{
		windowKey("user", "alice", metricReq, windowDay, fixedNow): 4,
		// admin1's own row: every requested metric stays 0 (unseeded).
	}}
	gw.limiter = newLimiter(store, true)
	gw.limiter.nowFn = func() time.Time { return fixedNow }

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageTotalsPath+"?kind=user&window=day", "sk-admin1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var got adminTotalsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, row := range got.Rows {
		if row.ID == "admin1" {
			t.Errorf("all-zero row for admin1 present, want dropped: %+v", row)
		}
	}
}

// TestAdminUsageTotals_StoreDownIs503 mirrors the series/models endpoints'
// own store-failure contract.
func TestAdminUsageTotals_StoreDownIs503(t *testing.T) {
	t.Parallel()
	cfg := newAdminTestConfig()
	h, gw := newAdminGatewayHandle(t, cfg)
	gw.limiter = newLimiter(alwaysErrStore{}, false)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageTotalsPath+"?kind=user", "sk-admin1"))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503, body=%s", rec.Code, rec.Body.String())
	}
}

// TestAdminUsageTotals_TargetCallerRowID pins the targetcaller row id
// shape ("mcp/{target}/{caller}" — plan's own "mcp/fetch/alice" example).
func TestAdminUsageTotals_TargetCallerRowID(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 9, 23, 10, 0, 0, 0, time.UTC)
	cfg := newAdminTestConfig()
	cfg.MCPServers = map[string]*TargetConfig{"fetch": {URL: "http://fetch.invalid"}}
	h, gw := newAdminGatewayHandle(t, cfg)

	id := targetCallerScopeID("mcp", "fetch", "alice")
	store := &countingMultiStore{values: map[string]int64{
		windowKey(kindTargetCaller, id, metricReq, windowDay, fixedNow): 2,
	}}
	gw.limiter = newLimiter(store, true)
	gw.limiter.nowFn = func() time.Time { return fixedNow }

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, adminRequest(http.MethodGet, adminUsageTotalsPath+"?kind=targetcaller&window=day", "sk-admin1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var got adminTotalsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	var found bool
	for _, row := range got.Rows {
		if row.ID == "mcp/fetch/alice" {
			found = true
			if row.Values[metricReq] != 2 {
				t.Errorf("row values = %+v, want req=2", row.Values)
			}
		}
	}
	if !found {
		t.Errorf("Rows = %+v, want a row id 'mcp/fetch/alice'", got.Rows)
	}
}

// TestReadSpanTotals_ChunksAtUsageModelsChunkKeys is P6/P12 (admin
// dashboard redesign verify round): readSpanTotals — the reader behind
// GET /admin/api/usage/totals' kind=user/group/usermodel/targetcaller
// rows and GET /admin/api/performance's own aggregate (series=0) mode —
// used to build ONE unbounded storeGetMulti pipeline covering its whole
// ids*metrics*span key set. It now delegates to the shared, chunked
// spanTotalsMulti reader (limits.go) that also backs admin.go's
// chunkedModelSpanTotals/Multi (TestChunkedModelSpanTotals_
// SplitsIntoMultipleRoundTrips, admin_test.go, pins that side).
func TestReadSpanTotals_ChunksAtUsageModelsChunkKeys(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 9, 23, 10, 0, 0, 0, time.UTC)
	const n = 200
	const span = 48
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("u%03d", i)
	}
	store := &countingMultiStore{values: map[string]int64{}}
	l := newLimiter(store, true)
	l.nowFn = func() time.Time { return fixedNow }
	gw := &Gateway{limiter: l}

	metrics := []string{metricProvAttempt, metricProvFail}
	got, ok := gw.readSpanTotals("user", ids, metrics, windowHour, fixedNow, span, 0)
	if !ok {
		t.Fatal("want ok=true")
	}
	if len(got) != n {
		t.Fatalf("len(got) = %d, want %d", len(got), n)
	}

	// wantCalls mirrors spanTotalsMulti's own chunk-by-ID-count math
	// (limits.go): perChunk = usageModelsChunkKeys / (span*len(metrics)),
	// truncated, so a chunk can carry fewer than usageModelsChunkKeys keys
	// when that division does not land evenly — chunking by whole ids,
	// never splitting one id's own key range across two round trips, so
	// the per-chunk key count is not always maximally packed.
	perChunk := usageModelsChunkKeys / (len(metrics) * span)
	wantCalls := (n + perChunk - 1) / perChunk
	if store.getMultiCalls != wantCalls {
		t.Errorf("getMultiCalls = %d, want %d (%d ids, %d ids/chunk)", store.getMultiCalls, wantCalls, n, perChunk)
	}
	if store.getMultiCalls <= 1 {
		t.Error("want more than 1 round trip — otherwise this test proves nothing about chunking")
	}
}

func tpmUsage(t *testing.T, limits *LimitsConfig) adminUsageEntryView {
	t.Helper()
	h, gw := exemptGateway(t, nil, limits, nil)
	require.Equal(t, http.StatusOK, memberLimitsChat(t, h, "sk-a").Code)
	return findUsageEntry(t, gw.buildAdminUsage().Users, "a")
}

func TestAdminUsage_TokensPerMinuteLive(t *testing.T) {
	e := tpmUsage(t, &LimitsConfig{TokensPerMinute: 1000})
	assert.GreaterOrEqual(t, e.TokensPerMinute, int64(1), "minute token counter must surface")
	raw, err := json.Marshal(e)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	assert.Contains(t, m, "tokensPerMinute")
}

func TestAdminUsage_TokensPerMinuteZeroWithoutLimit(t *testing.T) {
	e := tpmUsage(t, &LimitsConfig{RequestsPerDay: 100})
	assert.EqualValues(t, 0, e.TokensPerMinute)
}

func TestAdminUsageChunk_FitsKeyBudget(t *testing.T) {
	assert.LessOrEqual(t, adminUsageChunkScopes*usageKeysPerScope, usageModelsChunkKeys)
	assert.Equal(t, 13, usageKeysPerScope)
}
