package main

import (
	"context"
	"net/http"
	"strings"

	"github.com/alphauslabs/jennah/pkg/otlphttp"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

func isOTLPPath(path string) bool {
	switch path {
	case otlphttp.TracesPath, otlphttp.LogsPath, otlphttp.MetricsPath:
		return true
	default:
		return false
	}
}

func unconfiguredOTLPHandler() http.Handler {
	return otlphttp.NewHandler(nil, otlphttp.DefaultMaxRequestBytes)
}

func newOTLPHandler(endpoint string) (http.Handler, func() error, error) {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return unconfiguredOTLPHandler(), nil, nil
	}
	conn, err := grpc.NewClient(endpoint,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(
			grpc.MaxCallSendMsgSize(otlphttp.DefaultMaxRequestBytes),
			grpc.MaxCallRecvMsgSize(otlphttp.DefaultMaxRequestBytes),
		),
	)
	if err != nil {
		return nil, nil, err
	}
	exp := &grpcOTLPExporter{
		traces:  coltracepb.NewTraceServiceClient(conn),
		logs:    collogspb.NewLogsServiceClient(conn),
		metrics: colmetricspb.NewMetricsServiceClient(conn),
	}
	return otlphttp.NewHandler(exp, otlphttp.DefaultMaxRequestBytes), conn.Close, nil
}

type grpcOTLPExporter struct {
	traces  coltracepb.TraceServiceClient
	logs    collogspb.LogsServiceClient
	metrics colmetricspb.MetricsServiceClient
}

func outgoingOTLPContext(ctx context.Context) context.Context {
	inMD, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ctx
	}
	outMD := metadata.MD{}
	for _, key := range otlphttp.AllowedHeaders {
		if vals := inMD.Get(key); len(vals) > 0 {
			outMD.Set(key, vals...)
		}
	}
	if len(outMD) == 0 {
		return ctx
	}
	return metadata.NewOutgoingContext(ctx, outMD)
}

func (g *grpcOTLPExporter) ExportTraces(ctx context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	return g.traces.Export(outgoingOTLPContext(ctx), req)
}

func (g *grpcOTLPExporter) ExportLogs(ctx context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	return g.logs.Export(outgoingOTLPContext(ctx), req)
}

func (g *grpcOTLPExporter) ExportMetrics(ctx context.Context, req *colmetricspb.ExportMetricsServiceRequest) (*colmetricspb.ExportMetricsServiceResponse, error) {
	return g.metrics.Export(outgoingOTLPContext(ctx), req)
}
