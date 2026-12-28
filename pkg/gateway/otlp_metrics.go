package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/golang/glog"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ExportMetrics processes an OTLP ExportMetricsServiceRequest batch.
// Valid authenticated exports always return OK without mutating GatewayEvents,
// GatewayUsageDaily, or GatewayBudgetUsage (preventing double-counting for
// claude_code.token.usage and claude_code.cost.usage). When a capture dataset
// is configured, metric data points are forwarded idempotently to
// DatasetCapturer.CaptureMetric.
func (r *OTLPReceiver) ExportMetrics(ctx context.Context, req *colmetricspb.ExportMetricsServiceRequest) (*colmetricspb.ExportMetricsServiceResponse, error) {
	gw, err := r.cfg.Auth.Authenticate(ctx)
	if err != nil {
		return nil, err
	}
	if gw.EnterpriseID != "" {
		if err := r.checkPlan(ctx, gw.EnterpriseID); err != nil {
			return nil, err
		}
	}

	var rejected, mismatched, planDenied, accepted int64
	var lastPlanErr error
	plans := newOTLPPlanMemo(r)
	tableName := r.cfg.OTLPSink.MetricsTable
	if tableName == "" {
		tableName = DefaultMetricsTableName
	}

	for _, rm := range req.GetResourceMetrics() {
		resAttrs := attrsToMap(rm.GetResource().GetAttributes())
		if gw.EnterpriseID != "" && gw.TokenID != "" && r.cfg.Store != nil {
			if ver := gatewaystore.NormalizeGatewayVersion(firstString(resAttrs, "service.version")); ver != "" {
				r.recordVersion(gw, ver)
			}
		}
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				points := extractMetricPoints(m)
				for _, pt := range points {
					attrs := mergeAttrs(resAttrs, pt.attrs)
					orgID, _, mismatch, skip := r.resolveAttribution(gw, attrs)
					if mismatch {
						mismatched++
						continue
					}
					if skip {
						continue
					}
					if gw.EnterpriseID == "" {
						if err := plans.check(ctx, orgID); err != nil {
							if status.Code(err) == codes.PermissionDenied {
								planDenied++
								lastPlanErr = err
							} else {
								rejected++
							}
							continue
						}
					}
					accepted++

					if isDoubleCountedClaudeMetric(m.GetName()) {
						// Explicitly avoid updating GatewayUsageDaily or
						// GatewayBudgetUsage; still allow Dataset capture if configured.
					}

					dataset, _ := r.resolveCapture(ctx, attrs)
					if dataset == "" || r.cfg.Capturer == nil {
						continue
					}
					attrsJSON := canonicalAttrsJSON(attrs)
					recordedAt := r.cfg.Now().UTC()
					if pt.timeUnixNano > 0 {
						recordedAt = time.Unix(0, int64(pt.timeUnixNano)).UTC()
					}
					var startTime time.Time
					if pt.startTimeUnixNano > 0 {
						startTime = time.Unix(0, int64(pt.startTimeUnixNano)).UTC()
					}
					metricID := deterministicMetricID(orgID, m.GetName(), pt.startTimeUnixNano, pt.timeUnixNano, attrsJSON)
					row := MetricRow{
						MetricID:       metricID,
						RecordedAt:     recordedAt,
						StartTime:      startTime,
						MetricName:     m.GetName(),
						MetricType:     pt.metricType,
						Unit:           m.GetUnit(),
						ValueDouble:    pt.valDouble,
						ValueInt:       pt.valInt,
						SessionID:      firstString(attrs, "session.id"),
						UserEmail:      firstString(attrs, "user.email", HeaderActorID, "jennah.actor_id", "actor_id"),
						Model:          firstString(attrs, "model", "gen_ai.request.model", "gen_ai.response.model"),
						AttributesJSON: attrsJSON,
					}
					r.cfg.Capturer.CaptureMetric(ctx, orgID, dataset, tableName, row)
				}
			}
		}
	}

	if planDenied > 0 && accepted == 0 && mismatched == 0 && rejected == 0 && lastPlanErr != nil {
		return nil, lastPlanErr
	}

	resp := &colmetricspb.ExportMetricsServiceResponse{}
	var problems []string
	if mismatched > 0 {
		glog.Warningf("gateway otlp metrics: rejected %d data points naming another enterprise from gateway token %s of enterprise %s",
			mismatched, gw.TokenID, gw.EnterpriseID)
		problems = append(problems, "one or more data points do not belong to this gateway's enterprise")
	}
	if planDenied > 0 {
		problems = append(problems, "one or more data points belong to an enterprise whose plan no longer includes the agent gateway")
	}
	if rejected > 0 {
		problems = append(problems, "one or more data points failed to process")
	}
	if len(problems) > 0 {
		resp.PartialSuccess = &colmetricspb.ExportMetricsPartialSuccess{
			RejectedDataPoints: rejected + mismatched + planDenied,
			ErrorMessage:       strings.Join(problems, "; "),
		}
	}
	return resp, nil
}

func isDoubleCountedClaudeMetric(name string) bool {
	return name == "claude_code.token.usage" || name == "claude_code.cost.usage"
}

type metricPoint struct {
	metricType        string
	startTimeUnixNano uint64
	timeUnixNano      uint64
	valDouble         float64
	valInt            int64
	attrs             []*commonpb.KeyValue
}

func extractMetricPoints(m *metricspb.Metric) []metricPoint {
	var out []metricPoint
	switch data := m.GetData().(type) {
	case *metricspb.Metric_Gauge:
		for _, dp := range data.Gauge.GetDataPoints() {
			out = append(out, numberDataPoint("gauge", dp))
		}
	case *metricspb.Metric_Sum:
		for _, dp := range data.Sum.GetDataPoints() {
			out = append(out, numberDataPoint("sum", dp))
		}
	case *metricspb.Metric_Histogram:
		for _, dp := range data.Histogram.GetDataPoints() {
			out = append(out, metricPoint{
				metricType:        "histogram",
				startTimeUnixNano: dp.GetStartTimeUnixNano(),
				timeUnixNano:      dp.GetTimeUnixNano(),
				valDouble:         dp.GetSum(),
				valInt:            int64(dp.GetCount()),
				attrs:             dp.GetAttributes(),
			})
		}
	case *metricspb.Metric_ExponentialHistogram:
		for _, dp := range data.ExponentialHistogram.GetDataPoints() {
			out = append(out, metricPoint{
				metricType:        "exponential_histogram",
				startTimeUnixNano: dp.GetStartTimeUnixNano(),
				timeUnixNano:      dp.GetTimeUnixNano(),
				valDouble:         dp.GetSum(),
				valInt:            int64(dp.GetCount()),
				attrs:             dp.GetAttributes(),
			})
		}
	case *metricspb.Metric_Summary:
		for _, dp := range data.Summary.GetDataPoints() {
			out = append(out, metricPoint{
				metricType:        "summary",
				startTimeUnixNano: dp.GetStartTimeUnixNano(),
				timeUnixNano:      dp.GetTimeUnixNano(),
				valDouble:         dp.GetSum(),
				valInt:            int64(dp.GetCount()),
				attrs:             dp.GetAttributes(),
			})
		}
	}
	return out
}

func numberDataPoint(kind string, dp *metricspb.NumberDataPoint) metricPoint {
	pt := metricPoint{
		metricType:        kind,
		startTimeUnixNano: dp.GetStartTimeUnixNano(),
		timeUnixNano:      dp.GetTimeUnixNano(),
		attrs:             dp.GetAttributes(),
	}
	switch v := dp.GetValue().(type) {
	case *metricspb.NumberDataPoint_AsDouble:
		pt.valDouble = v.AsDouble
	case *metricspb.NumberDataPoint_AsInt:
		pt.valInt = v.AsInt
		pt.valDouble = float64(v.AsInt)
	}
	return pt
}

func anyValueToGo(v *commonpb.AnyValue) any {
	if v == nil {
		return nil
	}
	switch val := v.Value.(type) {
	case *commonpb.AnyValue_StringValue:
		return val.StringValue
	case *commonpb.AnyValue_BoolValue:
		return val.BoolValue
	case *commonpb.AnyValue_IntValue:
		return val.IntValue
	case *commonpb.AnyValue_DoubleValue:
		return val.DoubleValue
	case *commonpb.AnyValue_ArrayValue:
		out := make([]any, 0, len(val.ArrayValue.GetValues()))
		for _, item := range val.ArrayValue.GetValues() {
			out = append(out, anyValueToGo(item))
		}
		return out
	case *commonpb.AnyValue_KvlistValue:
		out := make(map[string]any, len(val.KvlistValue.GetValues()))
		for _, kv := range val.KvlistValue.GetValues() {
			out[kv.GetKey()] = anyValueToGo(kv.GetValue())
		}
		return out
	default:
		return nil
	}
}

func canonicalAttrsJSON(attrs map[string]*commonpb.AnyValue) string {
	if len(attrs) == 0 {
		return "{}"
	}
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// encoding/json sorts map[string]any keys lexicographically.
	m := make(map[string]any, len(attrs))
	for _, k := range keys {
		m[k] = anyValueToGo(attrs[k])
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func deterministicMetricID(enterpriseID, metricName string, startNS, endNS uint64, attrsJSON string) string {
	key := enterpriseID + "\x00" + metricName + "\x00" +
		strconv.FormatUint(startNS, 10) + "\x00" +
		strconv.FormatUint(endNS, 10) + "\x00" +
		attrsJSON
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16])
}
