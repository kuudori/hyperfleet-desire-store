// Package oteltest provides local OTLP receivers for telemetry tests.
package oteltest

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	collectortracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// ClearEnv unsets every OTEL_* variable and HYPERFLEET_TRACING_ENABLED for the
// test, so settings inherited from the shell cannot change its result.
func ClearEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "OTEL_") || name == "HYPERFLEET_TRACING_ENABLED" {
			t.Setenv(name, "") // restores the value after the test
			require.NoError(t, os.Unsetenv(name))
		}
	}
}

// Receiver records span names sent to an OTLP gRPC or HTTP/protobuf endpoint.
type Receiver struct {
	collectortracepb.UnimplementedTraceServiceServer
	mu    sync.Mutex
	names []string
}

// Record appends all span names from req to the receiver.
func (r *Receiver) Record(req *collectortracepb.ExportTraceServiceRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rs := range req.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			for _, sp := range ss.GetSpans() {
				r.names = append(r.names, sp.GetName())
			}
		}
	}
}

// Export implements collectortracepb.TraceServiceServer.
func (r *Receiver) Export(
	_ context.Context, req *collectortracepb.ExportTraceServiceRequest,
) (*collectortracepb.ExportTraceServiceResponse, error) {
	r.Record(req)
	return &collectortracepb.ExportTraceServiceResponse{}, nil
}

// SpanNames returns a snapshot of the recorded span names.
func (r *Receiver) SpanNames() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.names...)
}

// StartGRPCServer starts an OTLP gRPC receiver and returns its endpoint URL.
func StartGRPCServer(t *testing.T) (string, *Receiver) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	receiver := &Receiver{}
	collectortracepb.RegisterTraceServiceServer(srv, receiver)
	go func() {
		if serveErr := srv.Serve(lis); serveErr != nil && !errors.Is(serveErr, grpc.ErrServerStopped) {
			t.Errorf("gRPC receiver serve error: %v", serveErr)
		}
	}()
	t.Cleanup(srv.Stop)
	return "http://" + lis.Addr().String(), receiver
}

// StartHTTPServer starts an OTLP HTTP/protobuf receiver and returns its /v1/traces URL.
func StartHTTPServer(t *testing.T) (string, *Receiver) {
	t.Helper()
	receiver := &Receiver{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req collectortracepb.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		receiver.Record(&req)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1/traces", receiver
}
