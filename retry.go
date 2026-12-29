package traefikllmgateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"strconv"
	"time"
)

// Defaults of an enabled Retry block. Attempts counts retries after the first
// try: 1 means two tries.
const (
	defaultRetryAttempts = 1
	defaultRetryBackoff  = "250ms"
)

// maxRetryAttempts is the highest RetryConfig.Attempts: 3 retries, four tries.
const maxRetryAttempts = 3

// maxRetryWait caps the computed exponential backoff. A Retry-After wait has
// its own cap, maxRetryAfterWait.
const maxRetryWait = 2 * time.Second

// maxRetryAfterWait caps a wait that the upstream asks for in Retry-After. It
// is larger than maxRetryWait so that an overloaded provider is never retried
// sooner than it asked. The wait aborts with ctx.
const maxRetryAfterWait = 30 * time.Second

// retryJitterFn applies equal jitter to a computed backoff, so that failed
// requests do not retry in lockstep; the wait stays at least d/2. do never
// applies it to a Retry-After wait, which jitter could shorten. It is a
// variable so that tests can replace it.
var retryJitterFn = func(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	half := d / 2
	// #nosec G404 -- this randomness spreads retry timing to break up a
	// synchronized herd; it guards no secret and gates no decision, so a
	// predictable draw grants an attacker nothing. crypto/rand would add
	// a syscall per retry wait and an error path, for no security gain.
	return half + time.Duration(rand.Int63n(int64(d-half)+1))
}

// retryDrainLimit caps the bytes drained from a discarded body, enough for
// connection reuse.
const retryDrainLimit = 64 << 10

// retryPolicy retries on the same provider. attempts counts retries, not tries
// (see totalTries). A nil or disabled policy tries once. waitFn is a field so
// that tests do not wait.
type retryPolicy struct {
	waitFn   func(context.Context, time.Duration) bool
	backoff  time.Duration
	attempts int
	enabled  bool
}

// totalTries is 1 for a nil or disabled policy, else attempts+1. It is never
// below 1, because do would then return (nil, nil).
func (p *retryPolicy) totalTries() int {
	if p == nil || !p.enabled {
		return 1
	}
	retries := p.attempts
	if retries < 1 {
		retries = 1
	}
	return retries + 1
}

// defaultWaitFn waits d or until ctx ends, and returns false in the second
// case. This also bounds newGateway's synchronous warmFill.
func defaultWaitFn(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// newRetryPolicy validates rc. A disabled block is not validated. Attempts is
// retries (default 1, range 1 to maxRetryAttempts); Backoff must be a positive
// duration.
func newRetryPolicy(rc RetryConfig) (*retryPolicy, error) {
	if !rc.Enabled {
		return &retryPolicy{enabled: false, waitFn: defaultWaitFn}, nil
	}

	attempts := rc.Attempts
	if attempts == 0 {
		attempts = defaultRetryAttempts
	}
	if attempts < 1 || attempts > maxRetryAttempts {
		return nil, fmt.Errorf("llmgateway: retry.attempts (retries after the first try) must be between 1 and %d, got %d", maxRetryAttempts, attempts)
	}

	backoffStr := rc.Backoff
	if backoffStr == "" {
		backoffStr = defaultRetryBackoff
	}
	backoff, err := time.ParseDuration(backoffStr)
	if err != nil {
		return nil, fmt.Errorf("llmgateway: retry.backoff: %w", err)
	}
	if backoff <= 0 {
		return nil, fmt.Errorf("llmgateway: retry.backoff must be positive, got %q", backoffStr)
	}

	return &retryPolicy{enabled: true, attempts: attempts, backoff: backoff, waitFn: defaultWaitFn}, nil
}

// isTransient reports a failure worth a retry: a transport error (not
// cancellation, deadline or errRequestBuildFailed), a 429 or a 5xx. Other 4xx
// and translate errors are never retried.
func isTransient(resp *http.Response, err error) bool {
	if err != nil {
		if errors.Is(err, errRequestBuildFailed) {
			return false
		}
		return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
	}
	if resp == nil {
		return false
	}
	return resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError
}

// waitBefore returns the wait after attempt (1-based), and whether it came from
// Retry-After. A 429 with a whole-second, non-negative Retry-After wins, capped
// at maxRetryAfterWait. Everything else, including the HTTP-date form, uses
// backoff*2^(attempt-1) capped at maxRetryWait.
func (p *retryPolicy) waitBefore(attempt int, resp *http.Response) (wait time.Duration, fromRetryAfter bool) {
	if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			if secs, err := strconv.Atoi(ra); err == nil && secs >= 0 {
				// Clamp a longer Retry-After, do not discard it: the ladder
				// would retry sooner than asked.
				raWait := time.Duration(secs) * time.Second
				if raWait > maxRetryAfterWait {
					raWait = maxRetryAfterWait
				}
				return raWait, true
			}
		}
	}

	// Compare before the shift so that a large backoff cannot overflow.
	if p.backoff >= maxRetryWait {
		return maxRetryWait, false
	}
	wait = p.backoff * time.Duration(int64(1)<<uint(attempt-1))
	if wait > maxRetryWait {
		wait = maxRetryWait
	}
	return wait, false
}

// drainAndClose drains (up to retryDrainLimit) and closes a discarded body, so
// the connection can be reused.
func drainAndClose(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, retryDrainLimit))
	_ = resp.Body.Close()
}

// do calls call up to totalTries times while isTransient, and returns the last
// result. When ctx ends during a wait, it returns ctx.Err() and not the drained
// response, whose body is closed. Every call is reported to the context's
// attemptRecorder, so retries count as attempts.
func (p *retryPolicy) do(ctx context.Context, call func() (*http.Response, error)) (*http.Response, error) {
	tries := p.totalTries()
	rec := attemptRecorderFromContext(ctx)

	var resp *http.Response
	var err error
	for attempt := 1; attempt <= tries; attempt++ {
		resp, err = call()
		if rec != nil {
			rec(resp, err)
		}
		if !isTransient(resp, err) || attempt == tries {
			return resp, err
		}

		// Jitter only the computed backoff, never a Retry-After wait.
		wait, fromRetryAfter := p.waitBefore(attempt, resp)
		if !fromRetryAfter {
			wait = retryJitterFn(wait)
		}
		drainAndClose(resp)
		if !p.waitFn(ctx, wait) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return resp, err
		}
	}
	return resp, err
}
