package endpoint

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"sync"
	"unsafe"
)

// Endpoint is the fundamental building block of servers and clients.
// It represents a single RPC method.
type Endpoint func(ctx context.Context, request interface{}) (response interface{}, err error)

// Nop is an endpoint that does nothing and returns a nil error.
// Useful for tests.
func Nop(context.Context, interface{}) (interface{}, error) { return struct{}{}, nil }

// Middleware is a chainable behavior modifier for endpoints.
type Middleware func(Endpoint) Endpoint

// Chain is a helper function for composing middlewares. Requests will
// traverse them in the order they're declared. That is, the first middleware
// is treated as the outermost middleware.
//
// A middleware that occurs more than once in a request's composed chain is
// executed at most once for that request. This makes separately wrapped copies
// of the same endpoint safe to nest without duplicating middleware effects.
func Chain(outer Middleware, others ...Middleware) Middleware {
	middlewares := make([]Middleware, 0, len(others)+1)
	if outer != nil {
		middlewares = append(middlewares, outer)
	}
	for _, middleware := range others {
		if middleware != nil {
			middlewares = append(middlewares, middleware)
		}
	}

	return func(next Endpoint) Endpoint {
		if next == nil {
			next = nilEndpoint("next")
		}
		for i := len(middlewares) - 1; i >= 0; i-- {
			next = applyOnce(middlewares[i], next)
		}
		return next
	}
}

type middlewareIdentity struct {
	code uintptr
	data unsafe.Pointer
}

// identify distinguishes middleware instances. The code pointer alone cannot:
// factories often return distinct closures that share the same function code.
func identify(middleware Middleware) middlewareIdentity {
	return middlewareIdentity{
		code: reflect.ValueOf(middleware).Pointer(),
		data: *(*unsafe.Pointer)(unsafe.Pointer(&middleware)),
	}
}

type executionLedger struct {
	mu   sync.Mutex
	seen map[middlewareIdentity]struct{}
}

func (l *executionLedger) enter(id middlewareIdentity) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.seen[id]; ok {
		return false
	}
	l.seen[id] = struct{}{}
	return true
}

type ledgerContextKey struct{}

func applyOnce(middleware Middleware, next Endpoint) Endpoint {
	id := identify(middleware)
	wrapped := middleware(next)
	if wrapped == nil {
		wrapped = nilEndpoint(middlewareName(middleware))
	}

	return func(ctx context.Context, request interface{}) (interface{}, error) {
		defer runtime.KeepAlive(middleware)
		if ctx == nil {
			ctx = context.Background()
		}
		ledger, ok := ctx.Value(ledgerContextKey{}).(*executionLedger)
		if !ok {
			ledger = &executionLedger{seen: make(map[middlewareIdentity]struct{}, 8)}
			ctx = context.WithValue(ctx, ledgerContextKey{}, ledger)
		}
		if !ledger.enter(id) {
			return next(ctx, request)
		}
		return wrapped(ctx, request)
	}
}

func middlewareName(middleware Middleware) string {
	if fn := runtime.FuncForPC(reflect.ValueOf(middleware).Pointer()); fn != nil {
		return fn.Name()
	}
	return "unknown middleware"
}

func nilEndpoint(layer string) Endpoint {
	return func(context.Context, interface{}) (interface{}, error) {
		return nil, fmt.Errorf("endpoint: nil endpoint at %s", layer)
	}
}

// Failer may be implemented by Go kit response types that contain business
// logic error details. If Failed returns a non-nil error, the Go kit transport
// layer may interpret this as a business logic error, and may encode it
// differently than a regular, successful response.
//
// It's not necessary for your response types to implement Failer, but it may
// help for more sophisticated use cases. The addsvc example shows how Failer
// should be used by a complete application.
type Failer interface {
	Failed() error
}
