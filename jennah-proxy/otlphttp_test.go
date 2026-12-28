package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/alphauslabs/jennah/pkg/otlphttp"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type stubGRPCOTLP struct {
	coltracepb.UnimplementedTraceServiceServer
	collogspb.UnimplementedLogsServiceServer
	colmetricspb.UnimplementedMetricsServiceServer

	mu     sync.Mutex
	calls  []string
	lastMD metadata.MD
}

func (s *stubGRPCOTLP) record(ctx context.Context, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, name)
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		s.lastMD = md.Copy()
	} else {
		s.lastMD = nil
	}
}

type stubLogsSvc struct {
	collogspb.UnimplementedLogsServiceServer
	parent *stubGRPCOTLP
}

func (s stubLogsSvc) Export(ctx context.Context, _ *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	s.parent.record(ctx, "logs")
	return &collogspb.ExportLogsServiceResponse{}, nil
}

type stubMetricsSvc struct {
	colmetricspb.UnimplementedMetricsServiceServer
	parent *stubGRPCOTLP
}

func (s stubMetricsSvc) Export(ctx context.Context, _ *colmetricspb.ExportMetricsServiceRequest) (*colmetricspb.ExportMetricsServiceResponse, error) {
	s.parent.record(ctx, "metrics")
	return &colmetricspb.ExportMetricsServiceResponse{}, nil
}

func (s *stubGRPCOTLP) Export(ctx context.Context, _ *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	s.record(ctx, "traces")
	return &coltracepb.ExportTraceServiceResponse{}, nil
}

func gzipData(t *testing.T, b []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestProxyOTLPUnconfiguredAndCORS(t *testing.T) {
	mux := withCORS(newMuxWithOAuthAndOTLP(&authHandlers{}, &billingHandlers{}, nil, http.NotFoundHandler(), nil, http.NotFoundHandler()), "https://app.example.com")

	for _, path := range []string{"/v1/traces", "/v1/logs", "/v1/metrics"} {
		// Preflight OPTIONS emits no CORS headers.
		optReq := httptest.NewRequest(http.MethodOptions, path, nil)
		optReq.Header.Set("Origin", "https://app.example.com")
		optW := httptest.NewRecorder()
		mux.ServeHTTP(optW, optReq)
		if got := optW.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("OPTIONS %s emitted Access-Control-Allow-Origin=%q", path, got)
		}

		// POST returns 501 when -otlp-endpoint is unset.
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(nil))
		req.Header.Set("Origin", "https://app.example.com")
		req.Header.Set("Content-Type", "application/x-protobuf")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusNotImplemented {
			t.Fatalf("POST %s unconfigured = %d, want 501", path, w.Code)
		}
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("POST %s emitted Access-Control-Allow-Origin=%q", path, got)
		}
	}
}

func TestProxyOTLPForwardingAndHeaderAllowlist(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stub := &stubGRPCOTLP{}
	gs := grpc.NewServer()
	coltracepb.RegisterTraceServiceServer(gs, stub)
	collogspb.RegisterLogsServiceServer(gs, stubLogsSvc{parent: stub})
	colmetricspb.RegisterMetricsServiceServer(gs, stubMetricsSvc{parent: stub})
	go func() { _ = gs.Serve(lis) }()
	defer gs.Stop()

	h, closeFn, err := newOTLPHandler(lis.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()

	mux := withCORS(newMuxWithOAuthAndOTLP(&authHandlers{}, &billingHandlers{}, nil, http.NotFoundHandler(), h, http.NotFoundHandler()), "")

	// Traces: protobuf + gzip + allowlisted headers.
	rawTrace, _ := proto.Marshal(&coltracepb.ExportTraceServiceRequest{})
	req := httptest.NewRequest(http.MethodPost, otlphttp.TracesPath, bytes.NewReader(gzipData(t, rawTrace)))
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Authorization", "Bearer jennah_gw_123")
	req.Header.Set(otlphttp.HeaderCaptureDataset, "ds1")
	req.Header.Set(otlphttp.HeaderCaptureBodies, "true")
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("X-Custom-Secret", "no")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("traces forward = %d %s", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	md := stub.lastMD.Copy()
	stub.mu.Unlock()
	if got := md.Get("authorization"); len(got) != 1 || got[0] != "Bearer jennah_gw_123" {
		t.Fatalf("authorization metadata = %v", got)
	}
	if got := md.Get(otlphttp.HeaderCaptureDataset); len(got) != 1 || got[0] != "ds1" {
		t.Fatalf("capture dataset metadata = %v", got)
	}
	if got := md.Get(otlphttp.HeaderCaptureBodies); len(got) != 1 || got[0] != "true" {
		t.Fatalf("capture bodies metadata = %v", got)
	}
	if len(md.Get("cookie")) != 0 || len(md.Get("x-custom-secret")) != 0 {
		t.Fatalf("non-allowlisted headers leaked: %v", md)
	}

	// Logs: JSON.
	rawLogs, _ := protojson.Marshal(&collogspb.ExportLogsServiceRequest{})
	req = httptest.NewRequest(http.MethodPost, otlphttp.LogsPath, bytes.NewReader(rawLogs))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("logs forward = %d %s", w.Code, w.Body.String())
	}

	// Metrics: protobuf.
	rawMetrics, _ := proto.Marshal(&colmetricspb.ExportMetricsServiceRequest{})
	req = httptest.NewRequest(http.MethodPost, otlphttp.MetricsPath, bytes.NewReader(rawMetrics))
	req.Header.Set("Content-Type", "application/x-protobuf")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("metrics forward = %d %s", w.Code, w.Body.String())
	}

	stub.mu.Lock()
	gotCalls := append([]string(nil), stub.calls...)
	stub.mu.Unlock()
	if len(gotCalls) != 3 || gotCalls[0] != "traces" || gotCalls[1] != "logs" || gotCalls[2] != "metrics" {
		t.Fatalf("forwarded calls = %v, want [traces logs metrics]", gotCalls)
	}
}
