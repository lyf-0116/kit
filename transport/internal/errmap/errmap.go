package errmap

import (
	"errors"
	"net/http"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// StatusCoder is the protocol-independent HTTP status interface used by the
// HTTP transport encoders.
type StatusCoder interface {
	StatusCode() int
}

// Headerer provides response headers that should be carried by a transport.
type Headerer interface {
	Headers() http.Header
}

// GRPCStatusProvider is implemented by errors that already carry a gRPC status.
type GRPCStatusProvider interface {
	GRPCStatus() *status.Status
}

// ErrorCoder provides a protocol-specific JSON-RPC error code.
type ErrorCoder interface {
	ErrorCode() int
}

// HTTPStatus returns the canonical HTTP status carried by err, including a
// status coder reached through an error wrapper.
func HTTPStatus(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var coder StatusCoder
	if errors.As(err, &coder) {
		return coder.StatusCode(), true
	}
	return 0, false
}

// Headers returns the headers carried by err, if any.
func Headers(err error) http.Header {
	if err == nil {
		return nil
	}
	var headerer Headerer
	if errors.As(err, &headerer) {
		return headerer.Headers()
	}
	return nil
}

// GRPCStatus returns an existing gRPC status carried by err, if any.
func GRPCStatus(err error) *status.Status {
	if err == nil {
		return nil
	}
	var provider GRPCStatusProvider
	if errors.As(err, &provider) {
		return provider.GRPCStatus()
	}
	return nil
}

// JSONRPCErrorCode returns an explicit JSON-RPC error code carried by err.
func JSONRPCErrorCode(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var coder ErrorCoder
	if errors.As(err, &coder) {
		return coder.ErrorCode(), true
	}
	return 0, false
}

// JSONRPCCode maps an error to the code used by the JSON-RPC encoder. Explicit
// JSON-RPC codes retain precedence. An HTTP status is used as the shared
// canonical code so the same authentication failure has the same numeric
// classification on HTTP and JSON-RPC bodies.
func JSONRPCCode(err error, fallback int) int {
	if code, ok := JSONRPCErrorCode(err); ok {
		return code
	}
	if code, ok := HTTPStatus(err); ok {
		return code
	}
	return fallback
}

// GRPCCode maps an error to the canonical gRPC code used by the gRPC transport.
func GRPCCode(err error) codes.Code {
	if grpcStatus := GRPCStatus(err); grpcStatus != nil {
		return grpcStatus.Code()
	}
	if httpStatus, ok := HTTPStatus(err); ok {
		return HTTPToGRPCCode(httpStatus)
	}
	if jsonrpcCode, ok := JSONRPCErrorCode(err); ok {
		return JSONRPCToGRPCCode(jsonrpcCode)
	}
	return codes.Unknown
}

// GRPCError wraps an error while exposing the mapped gRPC status. The original
// error remains reachable through Unwrap for errors.Is and errors.As.
type GRPCError struct {
	err    error
	status *status.Status
}

func (e *GRPCError) Error() string {
	return e.err.Error()
}

func (e *GRPCError) Unwrap() error {
	return e.err
}

func (e *GRPCError) GRPCStatus() *status.Status {
	return e.status
}

// AsGRPCError converts err to an error that gRPC encodes with the mapped
// canonical status instead of collapsing every unmapped error to Unknown.
func AsGRPCError(err error) error {
	if err == nil {
		return nil
	}
	grpcStatus := GRPCStatus(err)
	if grpcStatus == nil {
		grpcStatus = status.New(GRPCCode(err), err.Error())
	}
	return &GRPCError{err: err, status: grpcStatus}
}

// HTTPToGRPCCode applies the stable HTTP-to-gRPC classification used by the
// transports. Authentication is the cross-protocol case required by callers.
func HTTPToGRPCCode(httpStatus int) codes.Code {
	switch httpStatus {
	case http.StatusBadRequest:
		return codes.InvalidArgument
	case http.StatusUnauthorized:
		return codes.Unauthenticated
	case http.StatusForbidden:
		return codes.PermissionDenied
	case http.StatusNotFound:
		return codes.NotFound
	case http.StatusConflict:
		return codes.Aborted
	case http.StatusPreconditionFailed:
		return codes.FailedPrecondition
	case http.StatusRequestTimeout:
		return codes.DeadlineExceeded
	case http.StatusTooManyRequests:
		return codes.ResourceExhausted
	case http.StatusInternalServerError:
		return codes.Internal
	case http.StatusNotImplemented:
		return codes.Unimplemented
	case http.StatusServiceUnavailable:
		return codes.Unavailable
	case http.StatusGatewayTimeout:
		return codes.DeadlineExceeded
	default:
		if httpStatus >= 500 {
			return codes.Internal
		}
		return codes.Unknown
	}
}

// JSONRPCToGRPCCode maps the standard JSON-RPC reserved error range and common
// application codes to gRPC classifications.
func JSONRPCToGRPCCode(code int) codes.Code {
	switch code {
	case -32700, -32600, -32602:
		return codes.InvalidArgument
	case -32601:
		return codes.Unimplemented
	case -32603:
		return codes.Internal
	case http.StatusUnauthorized:
		return codes.Unauthenticated
	case http.StatusForbidden:
		return codes.PermissionDenied
	case http.StatusNotFound:
		return codes.NotFound
	case http.StatusTooManyRequests:
		return codes.ResourceExhausted
	default:
		if code >= 400 && code < 600 {
			return HTTPToGRPCCode(code)
		}
		return codes.Unknown
	}
}
