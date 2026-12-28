package gateway

import (
	"context"
	"time"

	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/redact"
	"github.com/golang/glog"
)

// CaptureTableName is the required logical table name inside an enterprise's
// captureDataset where governed gateway traces are persisted.
const CaptureTableName = "gateway_traces"

// DefaultMetricsTableName is the default logical table name inside an
// enterprise's captureDataset where passive OTLP metrics are persisted.
const DefaultMetricsTableName = "otel_metrics"

// MetricRow is one flattened OTLP metric data point persisted into an
// enterprise's <captureDataset>.<metricsTable> Dataset table.
type MetricRow struct {
	MetricID       string
	RecordedAt     time.Time
	StartTime      time.Time
	MetricName     string
	MetricType     string
	Unit           string
	ValueDouble    float64
	ValueInt       int64
	SessionID      string
	UserEmail      string
	Model          string
	AttributesJSON string
}

// DatasetCapturer writes opt-in governed gateway traces into the caller
// enterprise's own Jennah Dataset, passing any captured prompt or response text
// through Scrubber first.
type DatasetCapturer struct {
	Datasets dsstore.Backend
	Scrubber redact.Scrubber
}

// NewDatasetCapturer builds a DatasetCapturer. Passing a nil scrubber defaults
// explicitly to redact.None{} so unredacted paths remain greppable.
func NewDatasetCapturer(ds dsstore.Backend, scrubber redact.Scrubber) *DatasetCapturer {
	if scrubber == nil {
		scrubber = redact.None{}
	}
	return &DatasetCapturer{
		Datasets: ds,
		Scrubber: scrubber,
	}
}

// RedactionActive reports whether a non-noop redact.Scrubber is configured.
func (c *DatasetCapturer) RedactionActive() bool {
	if c == nil || c.Scrubber == nil {
		return false
	}
	_, isNone := c.Scrubber.(redact.None)
	return !isNone
}

// Capture persists one trace row into <ev.CaptureDataset>.gateway_traces scoped
// strictly to ev.EnterpriseID. Prompt and response text are omitted unless
// captureBodies is true. Missing datasets, missing gateway_traces tables, or
// dataset write errors are logged and never fail OTLP ingestion.
func (c *DatasetCapturer) Capture(ctx context.Context, ev gatewaystore.Event, captureBodies bool, promptText, responseText string) {
	if c == nil || c.Datasets == nil || ev.CaptureDataset == "" || ev.EnterpriseID == "" {
		return
	}

	placement, err := c.Datasets.Resolve(ctx, ev.EnterpriseID, ev.CaptureDataset)
	if err != nil || placement == nil {
		glog.Warningf("gateway capture: dataset %q not found in enterprise %s (skipping): %v",
			ev.CaptureDataset, ev.EnterpriseID, err)
		return
	}

	tables, fromCache, err := c.Datasets.ListTablesCached(ctx, ev.EnterpriseID, ev.CaptureDataset, placement.CreatedAt)
	if err != nil {
		glog.Warningf("gateway capture: list catalog for %s failed in enterprise %s (skipping): %v",
			ev.CaptureDataset, ev.EnterpriseID, err)
		return
	}
	cat := dsstore.NewCatalog(c.Datasets, ev.EnterpriseID, ev.CaptureDataset, tables, placement.CreatedAt, fromCache)
	tbl, err := cat.Table(CaptureTableName)
	if err != nil || tbl == nil || tbl.Status != dsstore.SchemaReady {
		if cerr := cat.Confirm(ctx); cerr == nil {
			tbl, err = cat.Table(CaptureTableName)
		}
	}
	if err != nil || tbl == nil || tbl.Status != dsstore.SchemaReady {
		glog.Warningf("gateway capture: table %s.%s not ready in enterprise %s (skipping): %v",
			ev.CaptureDataset, CaptureTableName, ev.EnterpriseID, err)
		return
	}

	var scrubbedPrompt, scrubbedResp string
	var redactionCount int64
	scrubber := c.Scrubber
	if scrubber == nil {
		scrubber = redact.None{}
	}
	if captureBodies {
		var n1, n2 int
		scrubbedPrompt, n1 = scrubber.Scrub(promptText)
		scrubbedResp, n2 = scrubber.Scrub(responseText)
		redactionCount = int64(n1 + n2)
	}

	row := map[string]any{
		"event_id":        ev.EventID,
		"occurred_at":     ev.OccurredAt.UTC(),
		"trace_id":        ev.TraceID,
		"actor_id":        ev.ActorID,
		"key_id":          ev.KeyID,
		"model":           ev.Model,
		"policy_id":       ev.PolicyID,
		"http_status":     int64(ev.HTTPStatus),
		"latency_ms":      int64(ev.LatencyMS),
		"input_tokens":    ev.InputTokens,
		"output_tokens":   ev.OutputTokens,
		"usd_micros":      ev.USDMicros,
		"prompt_text":     scrubbedPrompt,
		"response_text":   scrubbedResp,
		"redaction_count": redactionCount,
	}

	ops := []dsstore.RowOp{{
		Table: CaptureTableName,
		Type:  dsstore.OpUpsert,
		Row:   row,
	}}
	idemKey := "gw-trace-" + ev.EventID
	if _, err := c.Datasets.CommitData(ctx, placement.Database, ev.EnterpriseID, ev.CaptureDataset, cat, ops, false, idemKey); err != nil {
		glog.Warningf("gateway capture: commit to %s.%s failed for enterprise %s: %v",
			ev.CaptureDataset, CaptureTableName, ev.EnterpriseID, err)
	}
}

// CaptureMetric persists one OTLP metric data point row into
// <datasetName>.<tableName> (defaulting tableName to DefaultMetricsTableName),
// scoped strictly to enterpriseID. Missing datasets, missing or unready tables,
// and write errors are logged and never fail OTLP ingestion.
func (c *DatasetCapturer) CaptureMetric(ctx context.Context, enterpriseID, datasetName, tableName string, row MetricRow) {
	if c == nil || c.Datasets == nil || datasetName == "" || enterpriseID == "" || row.MetricID == "" {
		return
	}
	if tableName == "" {
		tableName = DefaultMetricsTableName
	}

	placement, err := c.Datasets.Resolve(ctx, enterpriseID, datasetName)
	if err != nil || placement == nil {
		glog.Warningf("gateway capture: metrics dataset %q not found in enterprise %s (skipping): %v",
			datasetName, enterpriseID, err)
		return
	}

	tables, fromCache, err := c.Datasets.ListTablesCached(ctx, enterpriseID, datasetName, placement.CreatedAt)
	if err != nil {
		glog.Warningf("gateway capture: list catalog for %s failed in enterprise %s (skipping): %v",
			datasetName, enterpriseID, err)
		return
	}
	cat := dsstore.NewCatalog(c.Datasets, enterpriseID, datasetName, tables, placement.CreatedAt, fromCache)
	tbl, err := cat.Table(tableName)
	if err != nil || tbl == nil || tbl.Status != dsstore.SchemaReady {
		if cerr := cat.Confirm(ctx); cerr == nil {
			tbl, err = cat.Table(tableName)
		}
	}
	if err != nil || tbl == nil || tbl.Status != dsstore.SchemaReady {
		glog.Warningf("gateway capture: table %s.%s not ready in enterprise %s (skipping): %v",
			datasetName, tableName, enterpriseID, err)
		return
	}

	rec := map[string]any{
		"metric_id":       row.MetricID,
		"recorded_at":     row.RecordedAt.UTC(),
		"start_time":      row.StartTime.UTC(),
		"metric_name":     row.MetricName,
		"metric_type":     row.MetricType,
		"unit":            row.Unit,
		"value_double":    row.ValueDouble,
		"value_int":       row.ValueInt,
		"session_id":      row.SessionID,
		"user_email":      row.UserEmail,
		"model":           row.Model,
		"attributes_json": row.AttributesJSON,
	}

	ops := []dsstore.RowOp{{
		Table: tableName,
		Type:  dsstore.OpUpsert,
		Row:   rec,
	}}
	idemKey := "otel-metric-" + row.MetricID
	if _, err := c.Datasets.CommitData(ctx, placement.Database, enterpriseID, datasetName, cat, ops, false, idemKey); err != nil {
		glog.Warningf("gateway capture: commit metric to %s.%s failed for enterprise %s: %v",
			datasetName, tableName, enterpriseID, err)
	}
}
