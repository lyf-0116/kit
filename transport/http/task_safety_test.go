package http_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	httptransport "github.com/go-kit/kit/transport/http"
)

type taskBadJSONResponse struct {
	Unsupported chan int
}

type taskHeaderTrackingRecorder struct {
	*httptest.ResponseRecorder
	wroteHeader bool
}

func (r *taskHeaderTrackingRecorder) WriteHeader(code int) {
	r.wroteHeader = true
	r.ResponseRecorder.WriteHeader(code)
}

func TestEncodeJSONResponseDoesNotCommitBeforeMarshal(t *testing.T) {
	recorder := &taskHeaderTrackingRecorder{ResponseRecorder: httptest.NewRecorder()}
	err := httptransport.EncodeJSONResponse(context.Background(), recorder, taskBadJSONResponse{})
	if err == nil {
		t.Fatal("expected JSON encoding error")
	}
	if recorder.wroteHeader {
		t.Fatal("WriteHeader was called before JSON encoding succeeded")
	}
	if recorder.Body.Len() != 0 {
		t.Fatalf("recorder body = %q, want empty before encoding succeeds", recorder.Body.String())
	}
}

func TestServerSerializationFailureReturnsCompleteError(t *testing.T) {
	handler := httptransport.NewServer(
		func(context.Context, interface{}) (interface{}, error) {
			return taskBadJSONResponse{}, nil
		},
		func(context.Context, *http.Request) (interface{}, error) { return struct{}{}, nil },
		httptransport.EncodeJSONResponse,
	)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/orders", nil)
	handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body=%q", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "unsupported type") {
		t.Fatalf("error body = %q, want original serialization error", body)
	}
}

func TestServerSerializationFailureFinalizerUsesErrorStatusOnce(t *testing.T) {
	finalizerCode := make(chan int, 1)
	handler := httptransport.NewServer(
		func(context.Context, interface{}) (interface{}, error) {
			return taskBadJSONResponse{}, nil
		},
		func(context.Context, *http.Request) (interface{}, error) { return struct{}{}, nil },
		httptransport.EncodeJSONResponse,
		httptransport.ServerFinalizer(func(_ context.Context, code int, _ *http.Request) {
			finalizerCode <- code
		}),
	)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/orders", nil))

	if code := <-finalizerCode; code != http.StatusInternalServerError {
		t.Fatalf("finalizer code = %d, want 500", code)
	}
	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("recorder code = %d, want first and final status 500", recorder.Code)
	}
}
