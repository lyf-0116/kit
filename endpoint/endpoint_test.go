package endpoint_test

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/kit/endpoint"
)

type traceKey struct{}

type traceEvent struct {
	sequence int
	at       time.Time
	name     string
}

type trace struct {
	mu     sync.Mutex
	events []traceEvent
}

func (t *trace) record(event string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.events = append(t.events, traceEvent{
		sequence: len(t.events),
		at:       time.Now(),
		name:     event,
	})
}

func (t *trace) snapshot() []traceEvent {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]traceEvent(nil), t.events...)
}

func eventNames(events []traceEvent) []string {
	names := make([]string, len(events))
	for i, event := range events {
		names[i] = event.name
	}
	return names
}

func assertOrderedEvents(t *testing.T, events []traceEvent) {
	t.Helper()
	for i, event := range events {
		if event.sequence != i {
			t.Fatalf("event %d has sequence %d", i, event.sequence)
		}
		if i > 0 && event.at.Before(events[i-1].at) {
			t.Fatalf("event %d timestamp is before its predecessor", i)
		}
	}
}

func tracedMiddleware(name string) endpoint.Middleware {
	return func(next endpoint.Endpoint) endpoint.Endpoint {
		return func(ctx context.Context, request interface{}) (interface{}, error) {
			ctx.Value(traceKey{}).(*trace).record(name + " enter")
			response, err := next(ctx, request)
			ctx.Value(traceKey{}).(*trace).record(name + " leave")
			return response, err
		}
	}
}

func tracedEndpoint(ctx context.Context, request interface{}) (interface{}, error) {
	ctx.Value(traceKey{}).(*trace).record("endpoint")
	return request, nil
}

func newTraceContext() (context.Context, *trace) {
	tr := &trace{}
	return context.WithValue(context.Background(), traceKey{}, tr), tr
}

func assertEvents(t *testing.T, got, want []string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected event sequence\n got: %v\nwant: %v", got, want)
	}
}

func countPrefix(events []string, prefix string) int {
	count := 0
	for _, event := range events {
		if strings.HasPrefix(event, prefix) {
			count++
		}
	}
	return count
}

func TestChainExecutesEachMiddlewareOnceAcrossRepeatedWrapping(t *testing.T) {
	for round := 0; round < 500; round++ {
		middlewares := []endpoint.Middleware{
			tracedMiddleware("one"),
			tracedMiddleware("two"),
			tracedMiddleware("three"),
			tracedMiddleware("four"),
			tracedMiddleware("five"),
		}
		chain := endpoint.Chain(middlewares[0], middlewares[1:]...)
		e := chain(chain(endpoint.Endpoint(tracedEndpoint)))

		ctx, tr := newTraceContext()
		if _, err := e(ctx, struct{}{}); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}

		want := []string{
			"one enter",
			"two enter",
			"three enter",
			"four enter",
			"five enter",
			"endpoint",
			"five leave",
			"four leave",
			"three leave",
			"two leave",
			"one leave",
		}
		events := tr.snapshot()
		assertOrderedEvents(t, events)
		assertEvents(t, eventNames(events), want)
		for _, name := range []string{"one", "two", "three", "four", "five"} {
			if got := countPrefix(eventNames(events), name+" "); got != 2 {
				t.Fatalf("round %d: middleware %s recorded %d events, want 2", round, name, got)
			}
		}
		if got := countPrefix(eventNames(events), "endpoint"); got != 1 {
			t.Fatalf("round %d: endpoint called %d times, want 1", round, got)
		}
	}
}

func TestChainDeduplicatesOverlappingServiceWrappers(t *testing.T) {
	one := tracedMiddleware("one")
	two := tracedMiddleware("two")
	three := tracedMiddleware("three")
	four := tracedMiddleware("four")
	five := tracedMiddleware("five")

	serviceA := endpoint.Chain(one, two, three)
	serviceB := endpoint.Chain(three, four, five)
	e := serviceB(serviceA(endpoint.Endpoint(tracedEndpoint)))

	ctx, tr := newTraceContext()
	if _, err := e(ctx, struct{}{}); err != nil {
		t.Fatal(err)
	}

	events := tr.snapshot()
	assertOrderedEvents(t, events)
	assertEvents(t, eventNames(events), []string{
		"three enter",
		"four enter",
		"five enter",
		"one enter",
		"two enter",
		"endpoint",
		"two leave",
		"one leave",
		"five leave",
		"four leave",
		"three leave",
	})
}

func TestChainSkipsNilMiddlewares(t *testing.T) {
	one := tracedMiddleware("one")
	two := tracedMiddleware("two")
	e := endpoint.Chain(nil, one, nil, two, nil)(endpoint.Endpoint(tracedEndpoint))

	ctx, tr := newTraceContext()
	if _, err := e(ctx, struct{}{}); err != nil {
		t.Fatal(err)
	}

	events := tr.snapshot()
	assertOrderedEvents(t, events)
	assertEvents(t, eventNames(events), []string{
		"one enter",
		"two enter",
		"endpoint",
		"two leave",
		"one leave",
	})
}

func TestChainHandlesNilEndpointReturnedByMiddleware(t *testing.T) {
	one := tracedMiddleware("one")
	broken := func(endpoint.Endpoint) endpoint.Endpoint { return nil }
	e := endpoint.Chain(one, broken)(endpoint.Endpoint(tracedEndpoint))

	ctx, tr := newTraceContext()
	_, err := e(ctx, struct{}{})
	if err == nil {
		t.Fatal("expected an error for a middleware that returns a nil endpoint")
	}
	if !strings.Contains(err.Error(), "nil endpoint") {
		t.Fatalf("unexpected error: %v", err)
	}

	events := tr.snapshot()
	assertOrderedEvents(t, events)
	assertEvents(t, eventNames(events), []string{
		"one enter",
		"one leave",
	})
}

func TestChainHandlesNilEndpoint(t *testing.T) {
	one := tracedMiddleware("one")
	e := endpoint.Chain(one)(nil)

	ctx, tr := newTraceContext()
	_, err := e(ctx, struct{}{})
	if err == nil {
		t.Fatal("expected an error for a nil endpoint")
	}
	if !strings.Contains(err.Error(), "nil endpoint") {
		t.Fatalf("unexpected error: %v", err)
	}

	events := tr.snapshot()
	assertOrderedEvents(t, events)
	assertEvents(t, eventNames(events), []string{
		"one enter",
		"one leave",
	})
}

func benchmarkMiddleware() endpoint.Middleware {
	return func(next endpoint.Endpoint) endpoint.Endpoint {
		return func(ctx context.Context, request interface{}) (interface{}, error) {
			return next(ctx, request)
		}
	}
}

func BenchmarkChainFiveLayersDeduped(b *testing.B) {
	chain := endpoint.Chain(
		benchmarkMiddleware(),
		benchmarkMiddleware(),
		benchmarkMiddleware(),
		benchmarkMiddleware(),
		benchmarkMiddleware(),
	)
	e := chain(chain(endpoint.Nop))
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = e(ctx, struct{}{})
	}
}
