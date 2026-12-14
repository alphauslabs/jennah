package dsstore

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
)

// TableSchemaChange describes a validated table creation or additive evolution
// in backend-neutral terms so each storage driver can render its own DDL dialect.
type TableSchemaChange struct {
	EnterpriseID    string
	DatasetID       string
	LogicalName     string
	PhysicalName    string
	Creating        bool
	Decl            *TableDecl
	Managed         []ColumnDecl
	AddedColumns    []ColumnDecl
	AddedIndexes    []IndexDecl
	RetentionChange *RetentionChange
}

// Backend is the storage contract for the application datastore across Spanner
// and PostgreSQL implementations.
type Backend interface {
	// Dataset directory and lifecycle.
	Resolve(ctx context.Context, enterpriseID, datasetID string) (*Placement, error)
	InsertDataset(ctx context.Context, d *Dataset) error
	GetDataset(ctx context.Context, enterpriseID, datasetID string) (*Dataset, error)
	ListDatasets(ctx context.Context, enterpriseID string, pageSize int32, pageToken string, visible authz.SelectorSet) ([]*Dataset, string, error)
	CountDatasets(ctx context.Context, enterpriseID string) (int64, error)
	CountDatasetsOn(ctx context.Context, database string) (int64, error)
	SetDatasetStatusWithIntent(ctx context.Context, enterpriseID, datasetID, status, detail string, intent *lifecycle.IntentRecord) error
	DropDatasetTables(ctx context.Context, d *Dataset) (int64, []string, error)
	FinishTeardownWithResolve(ctx context.Context, d *Dataset, resolve *lifecycle.IntentResolve) (int64, []string, error)
	InvalidateCatalog(enterpriseID, datasetID string)

	// Schema catalog and DDL evolution.
	GetTable(ctx context.Context, enterpriseID, datasetID, logical string) (*Table, error)
	ListTables(ctx context.Context, enterpriseID, datasetID string) ([]*Table, error)
	ListTablesCached(ctx context.Context, enterpriseID, datasetID string, generation time.Time) (tables []*Table, fromCache bool, err error)
	ListTablesStrong(ctx context.Context, enterpriseID, datasetID string) ([]*Table, error)
	CountTables(ctx context.Context, enterpriseID, datasetID string) (int64, error)
	CountIndexes(ctx context.Context, enterpriseID, datasetID string) (int64, error)
	RecordTableCatalog(ctx context.Context, t *Table) error
	SetTableStatus(ctx context.Context, enterpriseID, datasetID, logical, status, detail string) error
	BeginSchemaDeclare(ctx context.Context, enterpriseID, datasetID, logical string, newIndexes []IndexDecl, intent *lifecycle.IntentRecord) error
	SettleTable(ctx context.Context, t *Table, promoteIndexes []string, resolve *lifecycle.IntentResolve) error
	SettleIndexes(ctx context.Context, enterpriseID, datasetID, logical string, promoteIndexes, withdrawIndexes []string, resolve *lifecycle.IntentResolve) error
	PromoteTableWithResolve(ctx context.Context, enterpriseID, datasetID, logical string, indexes []string, resolve *lifecycle.IntentResolve) error
	InFlightDeclarations(ctx context.Context, enterpriseID, datasetID string, cutoff time.Time) ([]string, error)
	IssueTableChange(ctx context.Context, dbPath, label string, ch TableSchemaChange) (*SchemaOp, error)
	WaitDDL(ctx context.Context, sop *SchemaOp, budget time.Duration) error
	WaitDDLAll(ctx context.Context, ops []*SchemaOp, budget time.Duration) []error
	ReadRetentions(ctx context.Context, dbPath string, tables []*Table) (map[string]*Retention, error)
	IndexStates(ctx context.Context, dbPath string, t *Table, names []string) (map[string]IndexState, error)
	DeclaredState(ctx context.Context, dbPath string, t *Table) (tablePresent, built bool, err error)
	ConfirmDeclared(ctx context.Context, dbPath string, t *Table) (bool, error)

	// Data transport and commit idempotency.
	CommitData(ctx context.Context, dbPath, enterpriseID, datasetID string, res Resolver, ops []RowOp, rejectOnTruncation bool, idempotencyKey string) (*CommitReceipt, error)
	QueryData(ctx context.Context, dbPath, enterpriseID, datasetID string, res Resolver, q *Query, staleness ReadStaleness) ([]map[string]ColumnValue, time.Time, error)
	VectorSearch(ctx context.Context, dbPath, enterpriseID, datasetID string, res Resolver, vq *VectorQuery, modelWidth int64, staleness ReadStaleness) ([]VectorMatch, time.Time, error)
	PurgeDatasetCommitKeys(ctx context.Context, dbPath, enterpriseID, datasetID string) error
}

var _ Backend = (*Store)(nil)

// EmbedResult is the output of generating a document embedding outside SQL
// (used by non-Spanner backends that do not have Spanner ML.PREDICT).
type EmbedResult struct {
	Values     []float32
	Truncated  bool
	TokenCount int64
}

// Embedder generates embeddings for managed vector columns and text-only
// vector searches on backends without in-database model inference.
type Embedder interface {
	EmbedDocument(ctx context.Context, dbPath, content string) (EmbedResult, error)
	EmbedQuery(ctx context.Context, dbPath, query string) ([]float32, error)
}

// RecordTableCatalog writes a table's catalog rows without extra mutations.
func (s *Store) RecordTableCatalog(ctx context.Context, t *Table) error {
	return s.RecordTable(ctx, t)
}

// IssueTableChange renders Spanner DDL for ch and issues it asynchronously.
func (s *Store) IssueTableChange(ctx context.Context, dbPath, label string, ch TableSchemaChange) (*SchemaOp, error) {
	var stmts []string
	if ch.Creating {
		if ch.Decl == nil {
			return nil, fmt.Errorf("create table change for %q has nil Decl", ch.LogicalName)
		}
		stmts = append(stmts, CreateTableDDL(ch.PhysicalName, ch.Decl, ch.Managed))
		for _, ix := range ch.Decl.Indexes {
			stmts = append(stmts, CreateIndexDDL(MintIndexName(ch.EnterpriseID, ch.DatasetID, ch.LogicalName, ix.Name), ch.PhysicalName, ix))
		}
	} else {
		for _, c := range ch.AddedColumns {
			stmts = append(stmts, AddColumnDDL(ch.PhysicalName, c))
		}
		for _, ix := range ch.AddedIndexes {
			stmts = append(stmts, CreateIndexDDL(MintIndexName(ch.EnterpriseID, ch.DatasetID, ch.LogicalName, ix.Name), ch.PhysicalName, ix))
		}
		if ch.RetentionChange != nil {
			stmts = append(stmts, RetentionDDL(ch.PhysicalName, ch.RetentionChange))
		}
	}
	return s.IssueDDL(ctx, dbPath, label, stmts)
}

// NewSettledSchemaOp returns a SchemaOp representing synchronous DDL that has
// already landed (used by transactional-DDL backends such as PostgreSQL).
func NewSettledSchemaOp(label string) *SchemaOp {
	return &SchemaOp{label: label}
}

// Shared validation, planning, and encoding helpers exported for alternate
// backend implementations so Spanner and PostgreSQL share one rule set.

func ValidateRowOp(t *Table, op RowOp) error { return validateRowOp(t, op) }

func ValidateExpectation(op RowOp) error { return validateExpectation(op) }

func PlanVectors(t *Table, op RowOp) ([]ColumnDecl, error) { return planVectors(t, op) }

func CheckExpectation(idx int, op RowOp, n int64) error { return checkExpectation(idx, op, n) }

func CommitFingerprint(ops []RowOp, rejectOnTruncation bool) string {
	return commitFingerprint(ops, rejectOnTruncation)
}

func ResolveTable(res Resolver, logical string, notFound error) (*Table, error) {
	return resolveTable(res, logical, notFound)
}

func IsValidOperator(op Operator) bool { return validOperators[op] }

func IsClampColumn(logical string) bool { return isClampColumn(logical) }

func SplitQualified(s string) (table, column string) { return splitQualified(s) }

func PhysicalIndexName(t *Table, ix IndexDecl) string { return physicalIndexName(t, ix) }

// FormatOverflowError wraps an arithmetic overflow on op's SetExpressions
// without disclosing any backend SQL text or stored column values.
func FormatOverflowError(op RowOp) error {
	cols := make([]string, 0, len(op.SetExpressions))
	for name := range op.SetExpressions {
		cols = append(cols, name)
	}
	sort.Strings(cols)
	parts := make([]string, 0, len(cols))
	for _, col := range cols {
		e := op.SetExpressions[col]
		sym := "+"
		if e.Operator == ExprSubtract {
			sym = "-"
		}
		parts = append(parts, fmt.Sprintf("%s = %s %s %v", col, col, sym, e.Operand))
	}
	return fmt.Errorf("%w: table %q, %s: the result lies outside the range of %s",
		ErrArithmeticOverflow, op.Table, strings.Join(parts, ", "), TypeInt64)
}

// MarshalStoredReceipt encodes a commit receipt's replayable payload as JSON.
func MarshalStoredReceipt(rowsByTable map[string]int64, truncations []Truncation) ([]byte, error) {
	return json.Marshal(storedReceipt{
		RowsByTable: rowsByTable,
		Truncations: truncations,
	})
}

// UnmarshalStoredReceipt decodes a stored commit receipt payload.
func UnmarshalStoredReceipt(blob []byte, commitTS time.Time) (*CommitReceipt, error) {
	var sr storedReceipt
	if err := json.Unmarshal(blob, &sr); err != nil {
		return nil, err
	}
	if sr.RowsByTable == nil {
		sr.RowsByTable = map[string]int64{}
	}
	return &CommitReceipt{
		CommitTimestamp: commitTS,
		RowsByTable:     sr.RowsByTable,
		Truncations:     sr.Truncations,
	}, nil
}

// DefaultListPageSize and MaxListPageSize expose ListDatasets pagination bounds.
const (
	DefaultListPageSize = defaultListPageSize
	MaxListPageSize     = maxListPageSize
)

// EmbeddingModelName exposes the platform embedding model name for managed writes.
const EmbeddingModelName = embeddingModelName
