package traefikllmgateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newAdmissionGateway(slots, waiters int) *Gateway {
	return &Gateway{
		bodyAdmission: make(chan struct{}, slots), bodyWaiting: make(chan struct{}, waiters),
	}
}

func claimForTest(ctx context.Context, g *Gateway) (*httptest.ResponseRecorder, func(), bool) {
	rec := httptest.NewRecorder()
	release, ok := g.acquireBodyAdmission(ctx, &statusTrackingWriter{ResponseWriter: rec}, writeOAIError)
	return rec, release, ok
}

func TestBodyAdmission_WaitsForASlot(t *testing.T) {
	t.Parallel()
	g := newAdmissionGateway(1, 1)
	g.bodyAdmission <- struct{}{}
	timer := time.AfterFunc(20*time.Millisecond, func() { <-g.bodyAdmission })
	defer timer.Stop()

	rec, release, ok := claimForTest(context.Background(), g)
	require.True(t, ok, rec.Body.String())
	assert.Len(t, g.bodyAdmission, 1)
	assert.Empty(t, g.bodyWaiting, "an admitted request leaves the queue")
	release()
	assert.Empty(t, g.bodyAdmission)
}

func TestBodyAdmission_RefusesAtOnceWhenTheQueueIsFull(t *testing.T) {
	t.Parallel()
	g := newAdmissionGateway(1, 1)
	g.bodyAdmission <- struct{}{}
	g.bodyWaiting <- struct{}{}

	start := time.Now()
	rec, release, ok := claimForTest(context.Background(), g)
	release()
	assert.False(t, ok)
	assert.Less(t, time.Since(start), bodyAdmissionWait/2)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.NotEmpty(t, rec.Header().Get("Retry-After"))
	assert.Len(t, g.bodyAdmission, 1, "a refusal releases no slot of another request")
}

func TestBodyAdmission_WaitEndsWithTheRequest(t *testing.T) {
	t.Parallel()
	g := newAdmissionGateway(1, 1)
	g.bodyAdmission <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, release, ok := claimForTest(ctx, g)
	release()
	assert.False(t, ok)
	assert.Less(t, time.Since(start), bodyAdmissionWait/2)
	assert.Empty(t, g.bodyWaiting)
	assert.Len(t, g.bodyAdmission, 1)
}

func TestBodyAdmission_BurstIsServedWithinTheCap(t *testing.T) {
	t.Parallel()
	const slots, burst = 3, 40
	g := newAdmissionGateway(slots, burst)
	var mu sync.Mutex
	held, most, served := 0, 0, 0
	var wg sync.WaitGroup
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, release, ok := claimForTest(context.Background(), g)
			defer release()
			if !ok {
				return
			}
			mu.Lock()
			held++
			served++
			if held > most {
				most = held
			}
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			held--
			mu.Unlock()
		}()
	}
	wg.Wait()
	assert.Equal(t, burst, served)
	assert.LessOrEqual(t, most, slots)
	assert.Empty(t, g.bodyAdmission)
	assert.Empty(t, g.bodyWaiting)
}
