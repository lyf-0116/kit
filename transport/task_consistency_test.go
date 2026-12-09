package transport_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/go-kit/kit/endpoint"
	grpctransport "github.com/go-kit/kit/transport/grpc"
	"github.com/go-kit/kit/transport/grpc/_grpc_test/pb"
	httptransport "github.com/go-kit/kit/transport/http"
	jsonrpc "github.com/go-kit/kit/transport/http/jsonrpc"
)

type taskAuthError struct {
	message string
	headers http.Header
}

func (e *taskAuthError) Error() string {
	return e.message
}

func (e *taskAuthError) StatusCode() int {
	return http.StatusUnauthorized
}

func (e *taskAuthError) Headers() http.Header {
	return e.headers
}

type taskRoundState struct {
	mu      sync.Mutex
	message string
	header  string
}

func (s *taskRoundState) set(message, header string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.message = message
	s.header = header
}

func (s *taskRoundState) current() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.message, s.header
}

func (s *taskRoundState) endpoint(context.Context, interface{}) (interface{}, error) {
	message, header := s.current()
	return nil, &taskAuthError{
		message: message,
		headers: http.Header{
			"X-Task-Error": []string{header},
		},
	}
}

type taskInventoryBinding struct {
	pb.UnimplementedTestServer
	handler grpctransport.Handler
}

func (b *taskInventoryBinding) Test(ctx context.Context, req *pb.TestRequest) (*pb.TestResponse, error) {
	_, response, err := b.handler.ServeGRPC(ctx, req)
	if err != nil {
		return nil, err
	}
	return response.(*pb.TestResponse), nil
}

type taskJSONRPCErrorResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func TestTaskThreeExitsConsistency(t *testing.T) {
	state := &taskRoundState{}
	authEndpoint := endpoint.Endpoint(state.endpoint)

	orderHandler := httptransport.NewServer(
		authEndpoint,
		func(context.Context, *http.Request) (interface{}, error) { return struct{}{}, nil },
		httptransport.EncodeJSONResponse,
	)
	orderServer := httptest.NewServer(orderHandler)
	defer orderServer.Close()

	settlementHandler := jsonrpc.NewServer(jsonrpc.EndpointCodecMap{
		"settle": {
			Endpoint: authEndpoint,
			Decode:   func(context.Context, json.RawMessage) (interface{}, error) { return struct{}{}, nil },
			Encode:   func(context.Context, interface{}) (json.RawMessage, error) { return json.RawMessage(`null`), nil },
		},
	})
	settlementServer := httptest.NewServer(settlementHandler)
	defer settlementServer.Close()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer()
	inventoryHandler := grpctransport.NewServer(
		authEndpoint,
		func(context.Context, interface{}) (interface{}, error) { return nil, nil },
		func(context.Context, interface{}) (interface{}, error) { return &pb.TestResponse{}, nil },
	)
	pb.RegisterTestServer(grpcServer, &taskInventoryBinding{handler: inventoryHandler})
	go func() { _ = grpcServer.Serve(listener) }()
	defer grpcServer.Stop()

	grpcConn, err := grpc.Dial(listener.Addr().String(), grpc.WithInsecure())
	if err != nil {
		t.Fatal(err)
	}
	defer grpcConn.Close()
	inventoryClient := pb.NewTestClient(grpcConn)

	httpClient := &http.Client{Timeout: 10 * time.Second}
	lengths := []int{0, 1, 64, 256, 1024, 2048}
	round := 0

	for _, length := range lengths {
		for repeat := 0; repeat < 10; repeat++ {
			round++
			message := strings.Repeat("a", length)
			header := fmt.Sprintf("unauthorized-%d-%d", length, repeat)
			state.set(message, header)

			orderResp, err := httpClient.Get(orderServer.URL)
			if err != nil {
				t.Fatalf("round %d order request: %v", round, err)
			}
			orderBody, readErr := io.ReadAll(orderResp.Body)
			_ = orderResp.Body.Close()
			if readErr != nil {
				t.Fatalf("round %d read order body: %v", round, readErr)
			}
			if orderResp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("round %d order status = %d, want 401; body=%q", round, orderResp.StatusCode, orderBody)
			}
			if got := orderResp.Header.Get("X-Task-Error"); got != header {
				t.Fatalf("round %d order header = %q, want %q", round, got, header)
			}
			if string(orderBody) != message {
				t.Fatalf("round %d order body length = %d, want %d", round, len(orderBody), length)
			}

			rpcRequest := `{"jsonrpc":"2.0","id":7,"method":"settle","params":{}}`
			rpcResp, err := httpClient.Post(settlementServer.URL, "application/json", strings.NewReader(rpcRequest))
			if err != nil {
				t.Fatalf("round %d settlement request: %v", round, err)
			}
			rpcBody, readErr := io.ReadAll(rpcResp.Body)
			_ = rpcResp.Body.Close()
			if readErr != nil {
				t.Fatalf("round %d read settlement body: %v", round, readErr)
			}
			if rpcResp.StatusCode != http.StatusOK {
				t.Fatalf("round %d JSON-RPC HTTP status = %d, want 200", round, rpcResp.StatusCode)
			}
			if contentType := rpcResp.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "application/json") {
				t.Fatalf("round %d JSON-RPC content type = %q", round, contentType)
			}
			if got := rpcResp.Header.Get("X-Task-Error"); got != header {
				t.Fatalf("round %d JSON-RPC header = %q, want %q", round, got, header)
			}
			var rpcResponse taskJSONRPCErrorResponse
			if err := json.Unmarshal(rpcBody, &rpcResponse); err != nil {
				t.Fatalf("round %d decode JSON-RPC %q: %v", round, rpcBody, err)
			}
			if rpcResponse.Error == nil {
				t.Fatalf("round %d JSON-RPC missing error: %s", round, rpcBody)
			}
			if rpcResponse.Error.Code != http.StatusUnauthorized {
				t.Fatalf("round %d JSON-RPC code = %d, want 401", round, rpcResponse.Error.Code)
			}
			if rpcResponse.Error.Message != message {
				t.Fatalf("round %d JSON-RPC message length = %d, want %d", round, len(rpcResponse.Error.Message), length)
			}

			var grpcHeaders metadata.MD
			_, grpcErr := inventoryClient.Test(context.Background(), &pb.TestRequest{A: "order", B: int64(round)}, grpc.Header(&grpcHeaders))
			if grpcErr == nil {
				t.Fatalf("round %d gRPC expected error", round)
			}
			grpcStatus := status.Convert(grpcErr)
			if grpcStatus.Code() != codes.Unauthenticated {
				t.Fatalf("round %d gRPC code = %s, want Unauthenticated; err=%v", round, grpcStatus.Code(), grpcErr)
			}
			if grpcStatus.Message() != message {
				t.Fatalf("round %d gRPC message length = %d, want %d", round, len(grpcStatus.Message()), length)
			}
			if values := grpcHeaders.Get("x-task-error"); len(values) == 0 || values[0] != header {
				t.Fatalf("round %d gRPC metadata = %v, want %q", round, grpcHeaders.Get("x-task-error"), header)
			}
		}
	}
}
