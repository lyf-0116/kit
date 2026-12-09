package proto

import (
	"context"
	"errors"
	"net/http"

	httptransport "github.com/go-kit/kit/transport/http"
	"google.golang.org/protobuf/proto"
)

// EncodeProtoResponse is an EncodeResponseFunc that serializes the response as Protobuf.
// Many Proto-over-HTTP services can use it as a sensible default. If the response
// implements Headerer, the provided headers will be applied to the response. If the
// response implements StatusCoder, the provided StatusCode will be used instead of 200.
func EncodeProtoResponse(ctx context.Context, w http.ResponseWriter, pres interface{}) error {
	res, ok := pres.(proto.Message)
	if !ok {
		return errors.New("response does not implement proto.Message")
	}
	code := http.StatusOK
	if sc, ok := pres.(httptransport.StatusCoder); ok {
		code = sc.StatusCode()
	}

	if code == http.StatusNoContent {
		w.Header().Set("Content-Type", "application/x-protobuf")
		applyProtoResponseHeaders(w.Header(), pres)
		w.WriteHeader(code)
		return nil
	}

	body, err := proto.Marshal(res)
	if err != nil {
		return err
	}

	w.Header().Set("Content-Type", "application/x-protobuf")
	applyProtoResponseHeaders(w.Header(), pres)
	w.WriteHeader(code)
	if res == nil {
		return nil
	}
	_, err = w.Write(body)
	if err != nil {
		return err
	}
	return nil
}

func applyProtoResponseHeaders(dst http.Header, pres interface{}) {
	if headerer, ok := pres.(httptransport.Headerer); ok {
		for key, values := range headerer.Headers() {
			for _, value := range values {
				dst.Add(key, value)
			}
		}
	}
}
