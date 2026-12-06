package lb

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/go-kit/kit/endpoint"
)

// RetryError is an error wrapper that is used by the retry mechanism. All
// errors returned by the retry mechanism via its endpoint will be RetryErrors.
type RetryError struct {
	RawErrors []error // all errors encountered from endpoints directly
	Final     error   // the final, terminating error
}

func (e RetryError) Error() string {
	var suffix string
	if len(e.RawErrors) > 1 {
		a := make([]string, len(e.RawErrors)-1)
		for i := 0; i < len(e.RawErrors)-1; i++ { // last one is Final
			a[i] = e.RawErrors[i].Error()
		}
		suffix = fmt.Sprintf(" (previously: %s)", strings.Join(a, "; "))
	}
	return fmt.Sprintf("%v%s", e.Final, suffix)
}

// Callback is a function that is given the current attempt count and the error
// received from the underlying endpoint. It should return whether the Retry
// function should continue trying to get a working endpoint, and a custom error
// if desired. The error message may be nil, but a true/false is always
// expected. In all cases, if the replacement error is supplied, the received
// error will be replaced in the calling context.
type Callback func(n int, received error) (keepTrying bool, replacement error)

// Retry wraps a service load balancer and returns an endpoint oriented load
// balancer for the specified service method. Requests to the endpoint will be
// automatically load balanced via the load balancer. Requests that return
// errors will be retried until they succeed, up to max times, or until the
// timeout is elapsed, whichever comes first.
func Retry(max int, timeout time.Duration, b Balancer) endpoint.Endpoint {
	return RetryWithCallback(timeout, b, maxRetries(max))
}

func maxRetries(max int) Callback {
	return func(n int, err error) (keepTrying bool, replacement error) {
		return n < max, nil
	}
}

func alwaysRetry(int, error) (keepTrying bool, replacement error) {
	return true, nil
}

// Retryable describes an error that knows whether another attempt makes
// sense. Permanent rejections (rate limiting, an open circuit breaker, bad
// requests, ...) should implement this interface and return false, so the
// retry layer fails fast instead of replaying traffic at a downstream that
// is already telling us to stop.
type Retryable interface {
	Retryable() bool
}

// ShouldRetry reports whether an error returned by an endpoint attempt is
// eligible for another attempt. Errors implementing Retryable are honored
// directly; every other error (context deadlines, transport failures, a
// Balancer with no endpoints, ...) is assumed retryable.
func ShouldRetry(err error) bool {
	var r Retryable
	if errors.As(err, &r) {
		return r.Retryable()
	}
	return true
}

// Backoff computes the time to wait before attempt n (zero based) starts. It
// is consulted only after a failed, retryable attempt.
type Backoff interface {
	Backoff(n int) time.Duration
}

// BackoffFunc is an adapter to allow the use of ordinary functions as Backoff
// implementations.
type BackoffFunc func(n int) time.Duration

// Backoff implements Backoff.
func (f BackoffFunc) Backoff(n int) time.Duration { return f(n) }

// NoBackoff returns immediately between attempts. It preserves the historical
// busy-retry behavior of Retry and RetryWithCallback.
func NoBackoff() Backoff { return BackoffFunc(func(int) time.Duration { return 0 }) }

// ExponentialBackoff returns a "full jitter" exponential backoff:
//
//	uniformly random in [0, base*factor^n] for attempt n
//
// Jitter spreads retries across callers so that many requests failing in the
// same fault window do not wake up and re-hit the downstream in lockstep.
// A factor <= 0 is treated as 2.
func ExponentialBackoff(base time.Duration, factor float64) Backoff {
	if factor <= 0 {
		factor = 2
	}
	return BackoffFunc(func(n int) time.Duration {
		ceiling := float64(base)
		for i := 0; i < n; i++ {
			ceiling *= factor
			if ceiling >= float64(math.MaxInt64) {
				ceiling = float64(math.MaxInt64) - 1
				break
			}
		}
		if ceiling <= 0 {
			return 0
		}
		return time.Duration(jitter.Int63n(int64(ceiling)))
	})
}

var jitter = newLockedRand()

type lockedRand struct {
	mu sync.Mutex
	r  *rand.Rand
}

func newLockedRand() *lockedRand {
	return &lockedRand{r: rand.New(rand.NewSource(time.Now().UnixNano()))}
}

func (l *lockedRand) Int63n(n int64) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.r.Int63n(n)
}

// RetryOption customizes a retrying endpoint built with NewRetryingEndpoint.
type RetryOption func(*retryConfig)

type retryConfig struct {
	// maxAttempts <= 0 means the number of attempts is governed solely by
	// the callback (legacy RetryWithCallback behavior) or the timeout.
	maxAttempts int
	backoff     Backoff
	shouldRetry func(error) bool
	callback    Callback
}

func defaultRetryConfig() retryConfig {
	return retryConfig{
		maxAttempts: 3,
		backoff:     NoBackoff(),
		shouldRetry: ShouldRetry,
	}
}

// WithMaxAttempts caps the number of attempts. A non-positive value is
// ignored.
func WithMaxAttempts(max int) RetryOption {
	return func(c *retryConfig) {
		if max > 0 {
			c.maxAttempts = max
		}
	}
}

// WithBackoff sets the wait strategy between failed, retryable attempts.
func WithBackoff(b Backoff) RetryOption {
	return func(c *retryConfig) {
		if b != nil {
			c.backoff = b
		}
	}
}

// WithShouldRetry overrides the default ShouldRetry classification.
func WithShouldRetry(fn func(error) bool) RetryOption {
	return func(c *retryConfig) {
		if fn != nil {
			c.shouldRetry = fn
		}
	}
}

// withCallback selects the legacy Callback decision path and removes the
// attempt cap, leaving the callback and timeout in control.
func withCallback(cb Callback) RetryOption {
	return func(c *retryConfig) {
		c.callback = cb
		c.maxAttempts = 0
	}
}

// NewRetryingEndpoint wraps a Balancer in an endpoint that load balances
// each attempt and retries failed attempts.
//
// Each attempt runs in its own goroutine with its own cancelable context
// (derived from the overall timeout context) and its own result channel.
// When an attempt is abandoned its context is canceled immediately, so an
// in-flight request is unblocked and its connection can be returned to the
// pool instead of leaking. The wait between attempts is itself cancelable
// via the timeout context. Errors classified as non-retryable terminate the
// loop without another call.
//
// Retries can re-execute an operation against the backend, so only
// idempotent operations should be retried; non-idempotent writes need an
// application-level idempotency key deduplicated by the server.
func NewRetryingEndpoint(timeout time.Duration, b Balancer, opts ...RetryOption) endpoint.Endpoint {
	if b == nil {
		panic("nil Balancer")
	}
	cfg := defaultRetryConfig()
	for _, opt := range opts {
		opt(&cfg)
	}
	return func(ctx context.Context, request interface{}) (interface{}, error) {
		if timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		return retryLoop(ctx, request, b, cfg)
	}
}

// RetryWithCallback wraps a service load balancer and returns an endpoint
// oriented load balancer for the specified service method. Requests to the
// endpoint will be automatically load balanced via the load balancer.
// Requests that return errors will be retried until they succeed, up to max
// times, until the callback returns false, or until the timeout is elapsed,
// whichever comes first.
func RetryWithCallback(timeout time.Duration, b Balancer, cb Callback) endpoint.Endpoint {
	if cb == nil {
		cb = alwaysRetry
	}
	if b == nil {
		panic("nil Balancer")
	}
	return NewRetryingEndpoint(timeout, b, withCallback(cb))
}

type attemptResult struct {
	response interface{}
	err      error
}

func retryLoop(ctx context.Context, request interface{}, b Balancer, cfg retryConfig) (interface{}, error) {
	final := RetryError{}

	for attempt := 0; ; attempt++ {
		ep, err := b.Endpoint()
		if err == nil {
			attemptCtx, cancel := context.WithCancel(ctx)
			// Buffered so the attempt goroutine can always send its result
			// and exit, even after the context was canceled.
			resCh := make(chan attemptResult, 1)
			go func() {
				response, err := ep(attemptCtx, request)
				resCh <- attemptResult{response: response, err: err}
			}()

			select {
			case <-ctx.Done():
				// Cancel the abandoned attempt so an in-flight request
				// unwinds and its connection is released instead of leaking.
				cancel()
				return nil, ctx.Err()

			case res := <-resCh:
				// The attempt has finished; cancel is still required to free
				// the context's resources.
				cancel()
				if res.err == nil {
					return res.response, nil
				}
				err = res.err
			}
		}

		final.RawErrors = append(final.RawErrors, err)

		// Permanent rejections (an open circuit breaker, rate limiting, ...)
		// are never retried, on either the option or legacy callback path.
		keepTrying := cfg.shouldRetry(err)
		var replacement error
		if cfg.callback != nil {
			cbRetry, cbReplacement := cfg.callback(attempt+1, err)
			keepTrying = keepTrying && cbRetry
			replacement = cbReplacement
		}
		if replacement != nil {
			err = replacement
		}

		if !keepTrying || (cfg.maxAttempts > 0 && attempt+1 >= cfg.maxAttempts) {
			final.Final = err
			return nil, final
		}

		if wait := cfg.backoff.Backoff(attempt); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
}
