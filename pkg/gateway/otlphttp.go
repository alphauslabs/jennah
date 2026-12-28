package gateway

import (
	"net/http"

	"github.com/alphauslabs/jennah/pkg/otlphttp"
)

// DefaultOTLPMaxRequestBytes is the default raw and gzip-decompressed body size
// cap for OTLP/HTTP requests (8 MiB, matching gRPC MaxRecvMsgSize).
const (
	DefaultOTLPMaxRequestBytes = otlphttp.DefaultMaxRequestBytes
	OTLPTracesPath             = otlphttp.TracesPath
	OTLPLogsPath               = otlphttp.LogsPath
	OTLPMetricsPath            = otlphttp.MetricsPath
)

// OTLPAllowedHeaders lists the exact HTTP request headers forwarded to OTLP
// exporters as gRPC metadata.
var OTLPAllowedHeaders = otlphttp.AllowedHeaders

// OTLPExporter is implemented both by *OTLPReceiver (in-process) and by
// jennah-proxy's gRPC forwarding adapter.
type OTLPExporter = otlphttp.Exporter

// NewOTLPHTTPHandler returns an http.Handler serving POST /v1/traces,
// POST /v1/logs, and POST /v1/metrics in application/x-protobuf or
// application/json with bounded gzip decompression.
func NewOTLPHTTPHandler(exporter OTLPExporter, maxRequestBytes int) http.Handler {
	return otlphttp.NewHandler(exporter, maxRequestBytes)
}
