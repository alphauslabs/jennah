package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
	lifecyclepg "github.com/alphauslabs/jennah/pkg/lifecycle/postgres"
	"github.com/alphauslabs/jennah/pkg/pagetoken"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// DataPlanePoolFn resolves a data-plane database path or DSN key to a
// PostgreSQL pool. When nil in New, the control-plane pool is reused.
type DataPlanePoolFn func(ctx context.Context, dbPath string) (*pgxpool.Pool, error)

// Store implements dsstore.Backend over PostgreSQL 16+ with pgvector.
type Store struct {
	cp       *pgxpool.Pool
	dp       DataPlanePoolFn
	embedder dsstore.Embedder
}

var _ dsstore.Backend = (*Store)(nil)

// New returns a PostgreSQL dsstore backed by cp for control-plane directory
// and catalog tables and dp for data-plane databases. If dp is nil, cp is
// reused for both planes.
func New(cp *pgxpool.Pool, dp DataPlanePoolFn) *Store {
	if dp == nil {
		dp = func(context.Context, string) (*pgxpool.Pool, error) {
			return cp, nil
		}
	}
	return &Store{cp: cp, dp: dp}
}

// SetEmbedder installs the optional embedding provider for managed vector
// columns and text-only vector searches.
func (s *Store) SetEmbedder(e dsstore.Embedder) { s.embedder = e }

// InvalidateCatalog is a no-op on PostgreSQL when no local catalog cache is attached.
func (s *Store) InvalidateCatalog(_, _ string) {}

func (s *Store) dataPool(ctx context.Context, dbPath string) (*pgxpool.Pool, error) {
	p, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("data-plane pool for %s: %w", dbPath, err)
	}
	return p, nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func isNumericOverflow(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "22003"
}

func isUndefinedTable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}

func stringVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func nullString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func formatVector(v []float32) string {
	var b strings.Builder
	b.Grow(len(v)*10 + 2)
	b.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(f), 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// Resolve returns the dataset's placement from dataset_directory.
func (s *Store) Resolve(ctx context.Context, enterpriseID, datasetID string) (*dsstore.Placement, error) {
	d, err := s.GetDataset(ctx, enterpriseID, datasetID)
	if err != nil {
		return nil, err
	}
	return &dsstore.Placement{
		Database:  d.Database,
		Location:  d.Location,
		Status:    d.Status,
		CreatedAt: d.CreatedAt,
	}, nil
}

// InsertDataset registers a new dataset or reclaims a previously tombstoned ID.
func (s *Store) InsertDataset(ctx context.Context, d *dsstore.Dataset) error {
	tx, err := s.cp.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var deletedAt *time.Time
	err = tx.QueryRow(ctx,
		`SELECT deleted_at FROM dataset_directory
		 WHERE enterprise_id = $1 AND dataset_id = $2
		 FOR UPDATE`,
		d.EnterpriseID, d.DatasetID,
	).Scan(&deletedAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if err := tx.QueryRow(ctx,
			`INSERT INTO dataset_directory
			 (enterprise_id, dataset_id, display_name, location, database, status, status_detail, created_at, updated_at, deleted_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, now(), now(), NULL)
			 RETURNING created_at, updated_at`,
			d.EnterpriseID, d.DatasetID, d.DisplayName, d.Location, d.Database, d.Status, d.StatusDetail,
		).Scan(&d.CreatedAt, &d.UpdatedAt); err != nil {
			if isUniqueViolation(err) {
				return dsstore.ErrDatasetExists
			}
			return err
		}
	case err != nil:
		return err
	default:
		if deletedAt == nil {
			return dsstore.ErrDatasetExists
		}
		if err := tx.QueryRow(ctx,
			`UPDATE dataset_directory
			 SET display_name = $3, location = $4, database = $5, status = $6, status_detail = $7,
			     created_at = now(), updated_at = now(), deleted_at = NULL
			 WHERE enterprise_id = $1 AND dataset_id = $2
			 RETURNING created_at, updated_at`,
			d.EnterpriseID, d.DatasetID, d.DisplayName, d.Location, d.Database, d.Status, d.StatusDetail,
		).Scan(&d.CreatedAt, &d.UpdatedAt); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// GetDataset reads one live dataset clamped to enterpriseID.
func (s *Store) GetDataset(ctx context.Context, enterpriseID, datasetID string) (*dsstore.Dataset, error) {
	var d dsstore.Dataset
	var displayName, detail *string
	err := s.cp.QueryRow(ctx,
		`SELECT enterprise_id, dataset_id, display_name, location, database, status, status_detail, created_at, updated_at
		 FROM dataset_directory
		 WHERE enterprise_id = $1 AND dataset_id = $2 AND deleted_at IS NULL`,
		enterpriseID, datasetID,
	).Scan(&d.EnterpriseID, &d.DatasetID, &displayName, &d.Location, &d.Database, &d.Status, &detail, &d.CreatedAt, &d.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, dsstore.ErrDatasetNotFound
	}
	if err != nil {
		return nil, err
	}
	d.DisplayName = stringVal(displayName)
	d.StatusDetail = stringVal(detail)
	return &d, nil
}

// ListDatasets returns keyset-paginated live datasets visible under visible.
func (s *Store) ListDatasets(ctx context.Context, enterpriseID string, pageSize int32, pageToken string, visible authz.SelectorSet) ([]*dsstore.Dataset, string, error) {
	limit := int64(pageSize)
	switch {
	case limit <= 0:
		limit = dsstore.DefaultListPageSize
	case limit > dsstore.MaxListPageSize:
		limit = dsstore.MaxListPageSize
	}
	after := ""
	if pageToken != "" {
		raw, err := pagetoken.Decode(pageToken)
		if err != nil {
			return nil, "", status.Error(codes.InvalidArgument, pagetoken.Message)
		}
		after = string(raw)
	}
	if visible.IsEmpty() {
		return []*dsstore.Dataset{}, "", nil
	}

	lo, hi := visible.Bound()
	ranges := visible.KeyRanges()
	rangeLos := make([]string, 0, len(ranges))
	rangeHis := make([]string, 0, len(ranges))
	for _, r := range ranges {
		rangeLos = append(rangeLos, r.Lo)
		rangeHis = append(rangeHis, r.Hi)
	}
	exacts := visible.Exacts()
	if exacts == nil {
		exacts = []string{}
	}

	rows, err := s.cp.Query(ctx,
		`SELECT enterprise_id, dataset_id, display_name, location, database, status, status_detail, created_at, updated_at
		 FROM dataset_directory
		 WHERE enterprise_id = $1
		   AND dataset_id COLLATE "C" > $2 COLLATE "C"
		   AND deleted_at IS NULL
		   AND dataset_id COLLATE "C" >= $3 COLLATE "C"
		   AND dataset_id COLLATE "C" < $4 COLLATE "C"
		   AND ($5
		        OR dataset_id = ANY($6::text[])
		        OR EXISTS (SELECT 1 FROM unnest($7::text[], $8::text[]) AS r(rlo, rhi)
		                   WHERE dataset_id COLLATE "C" >= r.rlo COLLATE "C"
		                     AND dataset_id COLLATE "C" < r.rhi COLLATE "C"))
		 ORDER BY dataset_id COLLATE "C" ASC
		 LIMIT $9`,
		enterpriseID, after, lo, hi, visible.IsBlanket(), exacts, rangeLos, rangeHis, limit+1,
	)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	out := make([]*dsstore.Dataset, 0, limit)
	for rows.Next() {
		var d dsstore.Dataset
		var displayName, detail *string
		if err := rows.Scan(&d.EnterpriseID, &d.DatasetID, &displayName, &d.Location, &d.Database, &d.Status, &detail, &d.CreatedAt, &d.UpdatedAt); err != nil {
			return nil, "", err
		}
		d.DisplayName = stringVal(displayName)
		d.StatusDetail = stringVal(detail)
		out = append(out, &d)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}

	next := ""
	if int64(len(out)) > limit {
		out = out[:limit]
		next = pagetoken.Encode([]byte(out[len(out)-1].DatasetID))
	}
	return out, next, nil
}

// CountDatasets returns the number of live datasets in enterpriseID.
func (s *Store) CountDatasets(ctx context.Context, enterpriseID string) (int64, error) {
	var n int64
	err := s.cp.QueryRow(ctx,
		`SELECT COUNT(*) FROM dataset_directory
		 WHERE enterprise_id = $1 AND deleted_at IS NULL`,
		enterpriseID,
	).Scan(&n)
	return n, err
}

// CountDatasetsOn returns how many live datasets sit on the given data-plane
// database across all enterprises. Used exclusively by dsstore.Placer for
// fleet capacity placement and exempted in TestEveryPostgresStatementClampsTenancy.
func (s *Store) CountDatasetsOn(ctx context.Context, database string) (int64, error) {
	var n int64
	err := s.cp.QueryRow(ctx,
		`SELECT COUNT(*) FROM dataset_directory
		 WHERE database = $1 AND deleted_at IS NULL`,
		database,
	).Scan(&n)
	return n, err
}

// SetDatasetStatusWithIntent updates status and atomically records an optional
// lifecycle intent inside one control-plane transaction.
func (s *Store) SetDatasetStatusWithIntent(ctx context.Context, enterpriseID, datasetID, statusVal, detail string, intent *lifecycle.IntentRecord) error {
	tx, err := s.cp.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`UPDATE dataset_directory
		 SET status = $3, status_detail = $4, updated_at = now()
		 WHERE enterprise_id = $1 AND dataset_id = $2`,
		enterpriseID, datasetID, statusVal, detail,
	); err != nil {
		return err
	}
	if intent != nil {
		if err := lifecyclepg.RecordExec(ctx, tx, *intent); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// DropDatasetTables drops all physical indexes, user tables, and retention
// rows belonging to d on its data-plane database.
func (s *Store) DropDatasetTables(ctx context.Context, d *dsstore.Dataset) (int64, []string, error) {
	tables, err := s.ListTablesStrong(ctx, d.EnterpriseID, d.DatasetID)
	if err != nil {
		return 0, nil, err
	}
	if len(tables) == 0 {
		return 0, nil, nil
	}
	dp, err := s.dataPool(ctx, d.Database)
	if err != nil {
		return 0, nil, err
	}

	present, err := presentTablesInPG(ctx, dp, tables)
	if err != nil {
		return 0, nil, err
	}

	var dropList []*dsstore.Table
	var skipped []string
	for _, t := range tables {
		if present[t.PhysicalName] {
			dropList = append(dropList, t)
		} else {
			skipped = append(skipped, t.LogicalName)
		}
	}
	if len(dropList) == 0 {
		return 0, skipped, nil
	}

	tx, err := dp.Begin(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := dropTablesInTx(ctx, tx, dropList); err != nil {
		return 0, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, nil, err
	}
	return int64(len(dropList)), skipped, nil
}

// FinishTeardownWithResolve drops physical dataset tables, purges commit keys
// and catalog entries, tombstones the directory row, and resolves the optional
// lifecycle intent atomically.
func (s *Store) FinishTeardownWithResolve(ctx context.Context, d *dsstore.Dataset, resolve *lifecycle.IntentResolve) (int64, []string, error) {
	dropped, skipped, err := s.DropDatasetTables(ctx, d)
	if err != nil {
		return 0, nil, err
	}
	if err := s.PurgeDatasetCommitKeys(ctx, d.Database, d.EnterpriseID, d.DatasetID); err != nil {
		return 0, nil, err
	}

	tx, err := s.cp.Begin(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`DELETE FROM dataset_tables WHERE enterprise_id = $1 AND dataset_id = $2`,
		d.EnterpriseID, d.DatasetID,
	); err != nil {
		return 0, nil, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE dataset_directory
		 SET deleted_at = now(), updated_at = now()
		 WHERE enterprise_id = $1 AND dataset_id = $2`,
		d.EnterpriseID, d.DatasetID,
	); err != nil {
		return 0, nil, err
	}
	if resolve != nil {
		if err := lifecyclepg.ResolveExec(ctx, tx, *resolve); err != nil {
			return 0, nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, nil, err
	}
	return dropped, skipped, nil
}
