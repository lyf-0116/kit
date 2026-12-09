package proto

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/protobuf/proto"
)

type taskHeaderProtoResponse struct {
	*Cat
	headers http.Header
}

func (r *taskHeaderProtoResponse) Headers() http.Header {
	return r.headers
}

func (r *taskHeaderProtoResponse) StatusCode() int {
	return http.StatusOK
}

func TestEncodeProtoResponseCarriesResponseHeaders(t *testing.T) {
	response := &taskHeaderProtoResponse{
		Cat: &Cat{Name: "order-cat", Age: 7, Breed: "cicada"},
		headers: http.Header{
			"X-Task-Exit":  []string{"protobuf"},
			"X-Task-Multi": []string{"one", "two"},
		},
	}
	recorder := httptest.NewRecorder()

	if err := EncodeProtoResponse(context.Background(), recorder, response); err != nil {
		t.Fatalf("EncodeProtoResponse returned error: %v", err)
	}

	if contentType := recorder.Header().Get("Content-Type"); contentType != "application/x-protobuf" {
		t.Fatalf("Content-Type = %q, want application/x-protobuf", contentType)
	}
	if got := recorder.Header().Get("X-Task-Exit"); got != "protobuf" {
		t.Fatalf("X-Task-Exit = %q, want protobuf", got)
	}
	if values := recorder.Header().Values("X-Task-Multi"); len(values) != 2 || values[0] != "one" || values[1] != "two" {
		t.Fatalf("X-Task-Multi = %v, want [one two]", values)
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}

	var decoded Cat
	if err := proto.Unmarshal(recorder.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("proto.Unmarshal: %v", err)
	}
	if !proto.Equal(&decoded, response.Cat) {
		t.Fatalf("decoded cat = %+v, want %+v", &decoded, response.Cat)
	}
}
