package lb_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-kit/kit/sd"
	"github.com/go-kit/kit/sd/lb"
)

type nonRetryableError struct{}

func (nonRetryableError) Error() string   { return "do not retry me" }
func (nonRetryableError) Retryable() bool { return false }

// A failed attempt that is still in flight when the overall timeout elapses
// must have its context canceled, otherwise the goroutine (and its
// connection) leaks and the backend may still execute the write.
func TestRetryCancelsInFlightAttempt(t *testing.T) {
	canceled := make(chan struct{})
	ep := func(ctx context.Context, _ interface{}) (interface{}, error) {
		<-ctx.Done()
		close(canceled)
		return nil, ctx.Err()
	}
	retry := lb.NewRetryingEndpoint(
		25*time.Millisecond,
		lb.NewRoundRobin(sd.FixedEndpointer{0: ep}),
	)
	if _, err := retry(context.Background(), struct{}{}); err != context.DeadlineExceeded {
		t.Fatalf("want DeadlineExceeded, have %v", err)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("in-flight attempt was not canceled after the retry call returned")
	}
}

// Only one attempt must be in flight at a time, and every attempt spawned
// before the timeout must be canceled (not left running in the background).
// The old implementation reused one context and one result channel across
// attempts and never canceled the abandoned goroutines.
func TestRetryNoLeakedAttemptGoroutines(t *testing.T) {
	const total = 6
	inFlight := make(chan struct{}, total)
	finished := make(chan struct{}, total)
	var calls int32
	ep := func(ctx context.Context, _ interface{}) (interface{}, error) {
		select {
		case inFlight <- struct{}{}:
		default:
			t.Error("more than one attempt in flight at the same time")
		}
		defer func() {
			<-inFlight
			finished <- struct{}{}
		}()
		calls++
		if calls < total {
			return nil, errors.New("fast failure")
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	retry := lb.NewRetryingEndpoint(
		50*time.Millisecond,
		lb.NewRoundRobin(sd.FixedEndpointer{0: ep}),
		lb.WithMaxAttempts(total),
	)
	if _, err := retry(context.Background(), struct{}{}); err != context.DeadlineExceeded {
		t.Fatalf("want DeadlineExceeded, have %v", err)
	}
	for i := 0; i < total; i++ {
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Fatalf("leaked attempt goroutine: only %d of %d finished", i, total)
		}
	}
}

func TestRetryStopsOnNonRetryableError(t *testing.T) {
	var attempts int
	ep := func(context.Context, interface{}) (interface{}, error) {
		attempts++
		return nil, nonRetryableError{}
	}
	retry := lb.NewRetryingEndpoint(
		time.Second,
		lb.NewRoundRobin(sd.FixedEndpointer{0: ep}),
		lb.WithMaxAttempts(5),
	)
	_, err := retry(context.Background(), struct{}{})
	if attempts != 1 {
		t.Fatalf("want 1 attempt for non-retryable error, have %d", attempts)
	}
	re, ok := err.(lb.RetryError)
	if !ok {
		t.Fatalf("want RetryError, have %T", err)
	}
	if _, ok := re.Final.(nonRetryableError); !ok {
		t.Fatalf("want nonRetryableError as final error, have %v", re.Final)
	}
}

func TestRetryLegacyCallbackAlsoHonorsNonRetryable(t *testing.T) {
	var attempts int
	ep := func(context.Context, interface{}) (interface{}, error) {
		attempts++
		return nil, nonRetryableError{}
	}
	retry := lb.Retry(
		5,
		time.Second,
		lb.NewRoundRobin(sd.FixedEndpointer{0: ep}),
	)
	if _, err := retry(context.Background(), struct{}{}); err == nil {
		t.Fatal("expected error")
	}
	if attempts != 1 {
		t.Fatalf("want 1 attempt for non-retryable error, have %d", attempts)
	}
}

func TestRetryExponentialBackoffIsBounded(t *testing.T) {
	var attempts int
	ep := func(context.Context, interface{}) (interface{}, error) {
		attempts++
		if attempts == 3 {
			return struct{}{}, nil
		}
		return nil, errors.New("boom")
	}
	retry := lb.NewRetryingEndpoint(
		5*time.Second,
		lb.NewRoundRobin(sd.FixedEndpointer{0: ep}),
		lb.WithMaxAttempts(3),
		lb.WithBackoff(lb.ExponentialBackoff(20*time.Millisecond, 2)),
	)
	start := time.Now()
	if _, err := retry(context.Background(), struct{}{}); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	if attempts != 3 {
		t.Fatalf("want 3 attempts, have %d", attempts)
	}
	// Two full-jitter waits, each strictly below 20ms and 40ms.
	if max := 60 * time.Millisecond; elapsed >= max {
		t.Fatalf("backoff too large: elapsed %v >= %v", elapsed, max)
	}
}

func TestRetryBackoffIsCancelable(t *testing.T) {
	ep := func(context.Context, interface{}) (interface{}, error) {
		return nil, errors.New("boom")
	}
	retry := lb.NewRetryingEndpoint(
		time.Second,
		lb.NewRoundRobin(sd.FixedEndpointer{0: ep}),
		lb.WithMaxAttempts(100),
		lb.WithBackoff(lb.ExponentialBackoff(time.Hour, 2)),
	)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := retry(ctx, struct{}{})
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("want Canceled, have %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("retry did not return while backing off after context cancel")
	}
}
