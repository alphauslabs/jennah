package mcpsurface

// The dataset tools (rebuild-mcp-surface): read-only access to the application
// datasets a credential reaches. There is no dataset write tool: a model reads
// the records here and changes them, if at all, through the code that owns them.
//
// Filters and ordering use the same grammar `jnh datasets query` does
// (internal/dsquery), bound against the table's declared columns, so a predicate
// means the same thing wherever it is written.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/dsquery"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Page caps for the dataset tools (design D5).
const (
	listDatasetsMax = 100
	queryRowsMax    = 100
)

// --- list ---------------------------------------------------------------------

type ListDatasetsInput struct {
	Prefix    string `json:"prefix,omitempty" jsonschema:"only datasets whose id starts with this, such as guardrail."`
	PageToken string `json:"pageToken,omitempty" jsonschema:"the nextPageToken of an earlier call"`
}

type DatasetSummary struct {
	DatasetID   string `json:"datasetId"`
	DisplayName string `json:"displayName,omitempty"`
}

type ListDatasetsOutput struct {
	Datasets      []DatasetSummary `json:"datasets"`
	NextPageToken string           `json:"nextPageToken,omitempty" jsonschema:"set when more datasets remain; pass it back for the next page"`
}

func (s *surface) listDatasets(ctx context.Context, _ *mcp.CallToolRequest, in ListDatasetsInput) (*mcp.CallToolResult, ListDatasetsOutput, error) {
	r, err := s.b.ListDatasets(ctx, listDatasetsMax, strings.TrimSpace(in.PageToken))
	if err != nil {
		return nil, ListDatasetsOutput{}, toolError("list datasets", err)
	}
	prefix := strings.TrimSpace(in.Prefix)
	out := ListDatasetsOutput{Datasets: []DatasetSummary{}, NextPageToken: r.GetNextPageToken()}
	for _, d := range r.GetDatasets() {
		if prefix != "" && !strings.HasPrefix(d.GetDatasetId(), prefix) {
			continue
		}
		out.Datasets = append(out.Datasets, DatasetSummary{DatasetID: d.GetDatasetId(), DisplayName: d.GetDisplayName()})
	}
	return nil, out, nil
}

// --- describe -----------------------------------------------------------------

type DescribeDatasetInput struct {
	DatasetID string `json:"datasetId" jsonschema:"the dataset to describe, as list_datasets gave it"`
}

type ColumnInfo struct {
	Name        string `json:"name"`
	Type        string `json:"type" jsonschema:"string, int64, float64, bool, timestamp, date, bytes, json, or vector"`
	Nullable    bool   `json:"nullable"`
	Description string `json:"description,omitempty"`
}

type TableInfo struct {
	Name          string       `json:"name"`
	Description   string       `json:"description,omitempty"`
	Columns       []ColumnInfo `json:"columns"`
	PrimaryKey    []string     `json:"primaryKey"`
	RetentionDays int32        `json:"retentionDays,omitempty" jsonschema:"rows older than this many days are removed, by the retention column"`
	Ready         bool         `json:"ready" jsonschema:"false while the table is still being created or changed"`
}

type DescribeDatasetOutput struct {
	DatasetID string      `json:"datasetId"`
	Tables    []TableInfo `json:"tables"`
}

func (s *surface) describeDataset(ctx context.Context, _ *mcp.CallToolRequest, in DescribeDatasetInput) (*mcp.CallToolResult, DescribeDatasetOutput, error) {
	id := strings.TrimSpace(in.DatasetID)
	if id == "" {
		return nil, DescribeDatasetOutput{}, fmt.Errorf("datasetId is required: list_datasets gives the ids this credential reads")
	}
	r, err := s.b.GetSchema(ctx, id)
	if err != nil {
		return nil, DescribeDatasetOutput{}, toolError("describe dataset", err)
	}
	out := DescribeDatasetOutput{DatasetID: id, Tables: []TableInfo{}}
	for _, t := range r.GetTables() {
		ti := TableInfo{
			Name:       t.GetName(),
			PrimaryKey: t.GetPrimaryKey(),
			Ready:      t.GetStatus() == datastorepb.SchemaStatus_SCHEMA_STATUS_READY,
			Columns:    []ColumnInfo{},
		}
		if rt := t.GetRetention(); rt != nil {
			ti.RetentionDays = rt.GetDays()
		}
		for _, c := range t.GetColumns() {
			ti.Columns = append(ti.Columns, ColumnInfo{Name: c.GetName(), Type: dsquery.TypeLabel(c.GetType()), Nullable: c.GetNullable()})
		}
		out.Tables = append(out.Tables, ti)
	}
	return nil, out, nil
}

// --- query --------------------------------------------------------------------

type QueryRowsInput struct {
	DatasetID string   `json:"datasetId" jsonschema:"the dataset to read"`
	Table     string   `json:"table" jsonschema:"the table to read, as describe_dataset gave it"`
	Where     []string `json:"where,omitempty" jsonschema:"filters, each column<op>value with op one of =, <, <=, >, >=; all must hold"`
	OrderBy   []string `json:"orderBy,omitempty" jsonschema:"columns to order by, each column or column:desc"`
	Select    []string `json:"select,omitempty" jsonschema:"columns to return; leave out for all"`
	Limit     int      `json:"limit,omitempty" jsonschema:"rows to return, at most 100; defaults to 20"`
	PageToken string   `json:"pageToken,omitempty" jsonschema:"the nextPageToken of an earlier call with the same query"`
}

type QueryRowsOutput struct {
	Rows          []map[string]any `json:"rows" jsonschema:"each row as an object keyed by column; a JSON column is its parsed value"`
	More          bool             `json:"more" jsonschema:"true when more rows match than were returned"`
	NextPageToken string           `json:"nextPageToken,omitempty" jsonschema:"pass back with the same query for the next rows"`
	ReadAt        string           `json:"readAt,omitempty" jsonschema:"the instant the rows were read"`
}

const defaultQueryRows = 20

func (s *surface) queryRows(ctx context.Context, _ *mcp.CallToolRequest, in QueryRowsInput) (*mcp.CallToolResult, QueryRowsOutput, error) {
	id, table := strings.TrimSpace(in.DatasetID), strings.TrimSpace(in.Table)
	if id == "" || table == "" {
		return nil, QueryRowsOutput{}, fmt.Errorf("datasetId and table are required: describe_dataset lists a dataset's tables")
	}
	schema, err := s.b.GetSchema(ctx, id)
	if err != nil {
		return nil, QueryRowsOutput{}, toolError("query rows", err)
	}
	cols, err := dsquery.TableColumns(schema, table)
	if err != nil {
		return nil, QueryRowsOutput{}, err
	}
	where, err := dsquery.Predicates(in.Where, cols)
	if err != nil {
		return nil, QueryRowsOutput{}, err
	}
	order, err := dsquery.OrderBy(in.OrderBy, cols, table)
	if err != nil {
		return nil, QueryRowsOutput{}, err
	}
	if err := dsquery.CheckColumns(in.Select, cols, table); err != nil {
		return nil, QueryRowsOutput{}, err
	}
	limit := in.Limit
	switch {
	case limit <= 0:
		limit = defaultQueryRows
	case limit > queryRowsMax:
		limit = queryRowsMax
	}
	r, err := s.b.QueryData(ctx, &datastorepb.QueryDataRequest{
		DatasetId: id,
		Relational: &datastorepb.RelationalQuery{
			Table:     table,
			Select:    in.Select,
			Where:     where,
			OrderBy:   order,
			Limit:     int32(limit),
			PageToken: strings.TrimSpace(in.PageToken),
		},
	})
	if err != nil {
		return nil, QueryRowsOutput{}, toolError("query rows", err)
	}
	out := QueryRowsOutput{Rows: []map[string]any{}, NextPageToken: r.GetNextPageToken(), ReadAt: formatTimestamp(r.GetReadTimestamp())}
	out.More = out.NextPageToken != ""
	for _, row := range r.GetRelational().GetRows() {
		m := map[string]any{}
		for k, v := range row.GetColumns() {
			m[k] = plainValue(v)
		}
		out.Rows = append(out.Rows, m)
	}
	return nil, out, nil
}

// plainValue renders a typed value as plain JSON a model reads directly: a
// timestamp as RFC 3339, a JSON column as its parsed value, bytes as base64.
func plainValue(v *datastorepb.Value) any {
	switch k := v.GetKind().(type) {
	case *datastorepb.Value_StringValue:
		return k.StringValue
	case *datastorepb.Value_Int64Value:
		return k.Int64Value
	case *datastorepb.Value_Float64Value:
		return k.Float64Value
	case *datastorepb.Value_BoolValue:
		return k.BoolValue
	case *datastorepb.Value_TimestampValue:
		return k.TimestampValue.AsTime().UTC().Format(time.RFC3339Nano)
	case *datastorepb.Value_DateValue:
		return k.DateValue
	case *datastorepb.Value_BytesValue:
		return base64.StdEncoding.EncodeToString(k.BytesValue)
	case *datastorepb.Value_JsonValue:
		var parsed any
		if err := json.Unmarshal([]byte(k.JsonValue), &parsed); err == nil {
			return parsed
		}
		return k.JsonValue
	case *datastorepb.Value_VectorValue:
		return fmt.Sprintf("<vector of %d>", len(k.VectorValue.GetValues()))
	}
	return nil
}
