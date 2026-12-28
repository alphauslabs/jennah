package otlphttp

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type stubExporter struct {
	tracesErr  error
	logsErr    error
	metricsErr error
	lastMD     metadata.MD
	calls      []string
}

func (s *stubExporter) record(ctx context.Context, name string) {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		s.lastMD = md.Copy()
	} else {
		s.lastMD = nil
	}
	s.calls = append(s.calls, name)
}

func (s *stubExporter) ExportTraces(ctx context.Context, _ *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	s.record(ctx, "traces")
	return &coltracepb.ExportTraceServiceResponse{}, s.tracesErr
}

func (s *stubExporter) ExportLogs(ctx context.Context, _ *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	s.record(ctx, "logs")
	return &collogspb.ExportLogsServiceResponse{}, s.logsErr
}

func (s *stubExporter) ExportMetrics(ctx context.Context, _ *colmetricspb.ExportMetricsServiceRequest) (*colmetricspb.ExportMetricsServiceResponse, error) {
	s.record(ctx, "metrics")
	return &colmetricspb.ExportMetricsServiceResponse{}, s.metricsErr
}

func gzipBytes(t *testing.T, b []byte) []byte {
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

func TestHandlerEncodingsLimitsAndErrors(t *testing.T) {
	exp := &stubExporter{}
	h := NewHandler(exp, 1024)

	// Protobuf + gzip traces.
	rawProto, _ := proto.Marshal(&coltracepb.ExportTraceServiceRequest{})
	req := httptest.NewRequest(http.MethodPost, TracesPath, bytes.NewReader(gzipBytes(t, rawProto)))
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Authorization", "Bearer jennah_gw_abc")
	req.Header.Set("X-Ignored", "nope")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/x-protobuf" {
		t.Fatalf("gzip protobuf traces = %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	if exp.lastMD.Get("authorization")[0] != "Bearer jennah_gw_abc" || len(exp.lastMD.Get("x-ignored")) != 0 {
		t.Fatalf("unexpected forwarded metadata: %v", exp.lastMD)
	}

	// JSON logs.
	rawJSON, _ := protojson.Marshal(&collogspb.ExportLogsServiceRequest{})
	req = httptest.NewRequest(http.MethodPost, LogsPath, bytes.NewReader(rawJSON))
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("json logs = %d %q", w.Code, w.Header().Get("Content-Type"))
	}

	// Metrics protobuf.
	rawMetrics, _ := proto.Marshal(&colmetricspb.ExportMetricsServiceRequest{})
	req = httptest.NewRequest(http.MethodPost, MetricsPath, bytes.NewReader(rawMetrics))
	req.Header.Set("Content-Type", "application/x-protobuf")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("protobuf metrics = %d", w.Code)
	}

	// Oversized raw body -> 413.
	req = httptest.NewRequest(http.MethodPost, TracesPath, bytes.NewReader(make([]byte, 2048)))
	req.Header.Set("Content-Type", "application/x-protobuf")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized raw = %d, want 413", w.Code)
	}

	// Oversized gzip-decompressed body -> 413.
	req = httptest.NewRequest(http.MethodPost, TracesPath, bytes.NewReader(gzipBytes(t, make([]byte, 2048))))
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Content-Encoding", "gzip")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized gzip = %d, want 413", w.Code)
	}

	// Unsupported media type -> 415.
	req = httptest.NewRequest(http.MethodPost, MetricsPath, bytes.NewReader([]byte("ok")))
	req.Header.Set("Content-Type", "text/plain")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain = %d, want 415", w.Code)
	}

	// Non-POST -> 405.
	req = httptest.NewRequest(http.MethodGet, TracesPath, nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d, want 405", w.Code)
	}

	// Nil exporter -> 501.
	req = httptest.NewRequest(http.MethodPost, TracesPath, bytes.NewReader(rawProto))
	req.Header.Set("Content-Type", "application/x-protobuf")
	w = httptest.NewRecorder()
	NewHandler(nil, 1024).ServeHTTP(w, req)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("nil exporter = %d, want 501", w.Code)
	}

	// gRPC-to-HTTP error mapping.
	for code, wantHTTP := range map[codes.Code]int{
		codes.Unauthenticated:   http.StatusUnauthorized,
		codes.PermissionDenied:  http.StatusForbidden,
		codes.InvalidArgument:   http.StatusBadRequest,
		codes.ResourceExhausted: http.StatusTooManyRequests,
		codes.Unavailable:       http.StatusServiceUnavailable,
		codes.Unimplemented:     http.StatusNotImplemented,
	} {
		exp.tracesErr = status.Error(code, "boom")
		req = httptest.NewRequest(http.MethodPost, TracesPath, bytes.NewReader(rawProto))
		req.Header.Set("Content-Type", "application/x-protobuf")
		w = httptest.NewRecorder()
		h.ServeHTTP(w, req)
		body, _ := io.ReadAll(w.Body)
		if w.Code != wantHTTP {
			t.Fatalf("code %s -> HTTP %d (%q), want %d", code, w.Code, string(body), wantHTTP)
		}
	}
}
