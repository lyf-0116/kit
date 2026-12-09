package errmap

import (
	"errors"
	"net/http"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type testAuthError struct{}

func (testAuthError) Error() string        { return "unauthorized" }
func (testAuthError) StatusCode() int      { return http.StatusUnauthorized }
func (testAuthError) Headers() http.Header { return http.Header{"X-Test": []string{"yes"}} }

type testJSONRPCError struct{}

func (testJSONRPCError) Error() string  { return "rpc" }
func (testJSONRPCError) ErrorCode() int { return -32001 }

func TestJSONRPCCodeUsesHTTPStatusAsCanonicalCode(t *testing.T) {
	if got := JSONRPCCode(testAuthError{}, -32603); got != http.StatusUnauthorized {
		t.Fatalf("code = %d, want 401", got)
	}
}

func TestJSONRPCCodeKeepsExplicitErrorCodePrecedence(t *testing.T) {
	if got := JSONRPCCode(testJSONRPCError{}, -32603); got != -32001 {
		t.Fatalf("code = %d, want -32001", got)
	}
}

func TestJSONRPCCodeFallsBackToInternalError(t *testing.T) {
	if got := JSONRPCCode(errors.New("plain"), -32603); got != -32603 {
		t.Fatalf("code = %d, want -32603", got)
	}
}

func TestGRPCCodeMapsUnauthorized(t *testing.T) {
	if got := GRPCCode(testAuthError{}); got != codes.Unauthenticated {
		t.Fatalf("gRPC code = %s, want Unauthenticated", got)
	}
}

func TestGRPCErrorPreservesOriginalAndStatus(t *testing.T) {
	original := testAuthError{}
	wrapped := AsGRPCError(original)
	grpcStatus, ok := status.FromError(wrapped)
	if !ok {
		t.Fatal("wrapped error does not expose a gRPC status")
	}
	if grpcStatus.Code() != codes.Unauthenticated {
		t.Fatalf("code = %s, want Unauthenticated", grpcStatus.Code())
	}
	if !errors.Is(wrapped, original) {
		t.Fatal("original error is not reachable through errors.Is")
	}
	if headers := Headers(wrapped); headers.Get("X-Test") != "yes" {
		t.Fatalf("headers = %v, want X-Test=yes", headers)
	}
}

func TestGRPCErrorPreservesExistingStatus(t *testing.T) {
	original := status.Error(codes.PermissionDenied, "forbidden")
	wrapped := AsGRPCError(original)
	if got := GRPCCode(wrapped); got != codes.PermissionDenied {
		t.Fatalf("code = %s, want PermissionDenied", got)
	}
}
