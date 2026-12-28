package otlphttp

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	// DefaultMaxRequestBytes is the default raw and gzip-decompressed body size
	// cap for OTLP/HTTP requests (8 MiB, matching gRPC MaxRecvMsgSize).
	DefaultMaxRequestBytes = 8 << 20

	TracesPath  = "/v1/traces"
	LogsPath    = "/v1/logs"
	MetricsPath = "/v1/metrics"

	HeaderGatewaySecret  = "x-jennah-gateway-secret"
	HeaderCaptureDataset = "x-jennah-capture-dataset"
	HeaderCaptureBodies  = "x-jennah-capture-bodies"

	protobufMediaType = "application/x-protobuf"
	jsonMediaType     = "application/json"
)

// AllowedHeaders lists the exact HTTP request headers forwarded to OTLP
// exporters as gRPC metadata.
var AllowedHeaders = []string{
	"authorization",
	HeaderGatewaySecret,
	HeaderCaptureDataset,
	HeaderCaptureBodies,
}

// Exporter is implemented both by *gateway.OTLPReceiver (in-process) and by
// jennah-proxy's gRPC forwarding adapter.
type Exporter interface {
	ExportTraces(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error)
	ExportLogs(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error)
	ExportMetrics(ctx context.Context, req *colmetricspb.ExportMetricsServiceRequest) (*colmetricspb.ExportMetricsServiceResponse, error)
}

var (
	errBodyTooLarge = errors.New("otlp request body exceeds maximum allowed size")
	jsonUnmarshaler = protojson.UnmarshalOptions{DiscardUnknown: true}
)

// NewHandler returns an http.Handler serving POST /v1/traces, POST /v1/logs,
// and POST /v1/metrics in application/x-protobuf or application/json with
// bounded gzip decompression.
func NewHandler(exporter Exporter, maxRequestBytes int) http.Handler {
	if maxRequestBytes <= 0 {
		maxRequestBytes = DefaultMaxRequestBytes
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case TracesPath, LogsPath, MetricsPath:
		default:
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if exporter == nil {
			http.Error(w, "OTLP ingestion is not configured", http.StatusNotImplemented)
			return
		}

		mediaType, err := parseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnsupportedMediaType)
			return
		}

		raw, err := readBoundedBody(r, int64(maxRequestBytes))
		if err != nil {
			if errors.Is(err, errBodyTooLarge) {
				http.Error(w, "OTLP request payload exceeds maximum size", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, fmt.Sprintf("invalid request body: %v", err), http.StatusBadRequest)
			return
		}

		ctx := withMetadata(r.Context(), r.Header)
		var respMsg proto.Message
		switch r.URL.Path {
		case TracesPath:
			var req coltracepb.ExportTraceServiceRequest
			if err := unmarshal(mediaType, raw, &req); err != nil {
				http.Error(w, fmt.Sprintf("invalid OTLP traces payload: %v", err), http.StatusBadRequest)
				return
			}
			respMsg, err = exporter.ExportTraces(ctx, &req)
		case LogsPath:
			var req collogspb.ExportLogsServiceRequest
			if err := unmarshal(mediaType, raw, &req); err != nil {
				http.Error(w, fmt.Sprintf("invalid OTLP logs payload: %v", err), http.StatusBadRequest)
				return
			}
			respMsg, err = exporter.ExportLogs(ctx, &req)
		case MetricsPath:
			var req colmetricspb.ExportMetricsServiceRequest
			if err := unmarshal(mediaType, raw, &req); err != nil {
				http.Error(w, fmt.Sprintf("invalid OTLP metrics payload: %v", err), http.StatusBadRequest)
				return
			}
			respMsg, err = exporter.ExportMetrics(ctx, &req)
		}
		if err != nil {
			writeGRPCError(w, err)
			return
		}

		out, err := marshal(mediaType, respMsg)
		if err != nil {
			http.Error(w, "failed to encode OTLP response", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", mediaType)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
	})
}

func parseMediaType(contentType string) (string, error) {
	if strings.TrimSpace(contentType) == "" {
		return "", fmt.Errorf("unsupported Content-Type %q: expected %s or %s", contentType, protobufMediaType, jsonMediaType)
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return "", fmt.Errorf("invalid Content-Type %q", contentType)
	}
	switch strings.ToLower(mediaType) {
	case protobufMediaType:
		return protobufMediaType, nil
	case jsonMediaType:
		return jsonMediaType, nil
	default:
		return "", fmt.Errorf("unsupported Content-Type %q: expected %s or %s", mediaType, protobufMediaType, jsonMediaType)
	}
}

func readBoundedBody(r *http.Request, maxBytes int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	defer r.Body.Close()

	var reader io.Reader = io.LimitReader(r.Body, maxBytes+1)
	encoding := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding")))
	switch encoding {
	case "", "identity":
	case "gzip":
		raw, err := io.ReadAll(reader)
		if err != nil {
			return nil, err
		}
		if int64(len(raw)) > maxBytes {
			return nil, errBodyTooLarge
		}
		gz, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("gzip decode: %w", err)
		}
		defer gz.Close()
		reader = io.LimitReader(gz, maxBytes+1)
	default:
		return nil, fmt.Errorf("unsupported Content-Encoding %q", encoding)
	}

	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errBodyTooLarge
	}
	return data, nil
}

func unmarshal(mediaType string, raw []byte, msg proto.Message) error {
	if mediaType == jsonMediaType {
		return jsonUnmarshaler.Unmarshal(raw, msg)
	}
	return proto.Unmarshal(raw, msg)
}

func marshal(mediaType string, msg proto.Message) ([]byte, error) {
	if mediaType == jsonMediaType {
		return protojson.Marshal(msg)
	}
	return proto.Marshal(msg)
}

func withMetadata(ctx context.Context, hdr http.Header) context.Context {
	md := metadata.MD{}
	for _, key := range AllowedHeaders {
		if vals := hdr.Values(key); len(vals) > 0 {
			md.Set(key, vals...)
		}
	}
	if len(md) == 0 {
		return ctx
	}
	return metadata.NewIncomingContext(ctx, md)
}

func writeGRPCError(w http.ResponseWriter, err error) {
	st, ok := status.FromError(err)
	if !ok {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	var code int
	switch st.Code() {
	case codes.Unauthenticated:
		code = http.StatusUnauthorized
	case codes.PermissionDenied:
		code = http.StatusForbidden
	case codes.InvalidArgument:
		code = http.StatusBadRequest
	case codes.ResourceExhausted:
		code = http.StatusTooManyRequests
	case codes.Unavailable:
		code = http.StatusServiceUnavailable
	case codes.Unimplemented:
		code = http.StatusNotImplemented
	default:
		code = http.StatusInternalServerError
	}
	http.Error(w, st.Message(), code)
}
