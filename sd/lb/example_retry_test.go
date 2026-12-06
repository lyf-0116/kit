package lb_test

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-kit/kit/endpoint"
	"github.com/go-kit/kit/ratelimit"
	"github.com/go-kit/kit/sd"
	"github.com/go-kit/kit/sd/lb"
)

// permanentError is an application error that must never be retried.
type permanentError struct{}

func (permanentError) Error() string   { return "permanent failure" }
func (permanentError) Retryable() bool { return false }

// This example shows how to stop the retry loop on errors that must never be
// replayed, such as rate-limit rejections or an open circuit breaker, instead
// of burning attempts against a downstream that already said "stop".
func ExampleShouldRetry() {
	limited := func(context.Context, interface{}) (interface{}, error) {
		return nil, ratelimit.ErrLimited
	}
	permanent := func(context.Context, interface{}) (interface{}, error) {
		return nil, permanentError{}
	}

	retry := lb.NewRetryingEndpoint(
		time.Second,
		lb.NewRoundRobin(sd.FixedEndpointer{0: limited, 1: permanent}),
		lb.WithMaxAttempts(5),
		lb.WithBackoff(lb.ExponentialBackoff(10*time.Millisecond, 2)),
		lb.WithShouldRetry(func(err error) bool {
			if errors.Is(err, ratelimit.ErrLimited) {
				return false
			}
			return lb.ShouldRetry(err)
		}),
	)

	var _ endpoint.Endpoint = retry
	fmt.Println("configured")
	// Output: configured
}
