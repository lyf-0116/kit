package http

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestInterceptingWriterKeepsFirstStatus(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := &interceptingWriter{ResponseWriter: recorder, code: 200}

	writer.WriteHeader(401)
	writer.WriteHeader(500)

	if writer.code != http.StatusUnauthorized {
		t.Fatalf("intercepted code = %d, want first status 401", writer.code)
	}
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("recorder code = %d, want first status 401", recorder.Code)
	}
}
