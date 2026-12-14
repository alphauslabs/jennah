package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
	lifecyclepg "github.com/alphauslabs/jennah/pkg/lifecycle/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// GetTable reads one logical table from the catalog, returning ErrTableNotFound
// if absent.
func (s *Store) GetTable(ctx context.Context, enterpriseID, datasetID, logical string) (*dsstore.Table, error) {
	tables, err := s.ListTablesStrong(ctx, enterpriseID, datasetID)
	if err != nil {
		return nil, err
	}
	for _, t := range tables {
		if t.LogicalName == logical {
			return t, nil
		}
	}
	return nil, dsstore.ErrTableNotFound
}

// ListTables lists all live catalog tables for (enterpriseID, datasetID).
func (s *Store) ListTables(ctx context.Context, enterpriseID, datasetID string) ([]*dsstore.Table, error) {
	return s.ListTablesStrong(ctx, enterpriseID, datasetID)
}

// ListTablesCached returns the live catalog tables directly from PostgreSQL
// (fromCache=false).
func (s *Store) ListTablesCached(ctx context.Context, enterpriseID, datasetID string, _ time.Time) ([]*dsstore.Table, bool, error) {
	tables, err := s.ListTablesStrong(ctx, enterpriseID, datasetID)
	return tables, false, err
}

// ListTablesStrong reads the dataset's full schema catalog (tables, columns,
// and indexes) at one REPEATABLE READ snapshot.
func (s *Store) ListTablesStrong(ctx context.Context, enterpriseID, datasetID string) ([]*dsstore.Table, error) {
	tx, err := s.cp.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tRows, err := tx.Query(ctx,
		`SELECT logical_name, physical_name, primary_key, status, status_detail
		 FROM dataset_tables
		 WHERE enterprise_id = $1 AND dataset_id = $2 AND deleted_at IS NULL
		 ORDER BY logical_name COLLATE "C" ASC`,
		enterpriseID, datasetID,
	)
	if err != nil {
		return nil, err
	}
	var out []*dsstore.Table
	byLogical := map[string]*dsstore.Table{}
	for tRows.Next() {
		t := &dsstore.Table{EnterpriseID: enterpriseID, DatasetID: datasetID}
		var detail *string
		if err := tRows.Scan(&t.LogicalName, &t.PhysicalName, &t.PrimaryKey, &t.Status, &detail); err != nil {
			tRows.Close()
			return nil, err
		}
		t.StatusDetail = stringVal(detail)
		out = append(out, t)
		byLogical[t.LogicalName] = t
	}
	tRows.Close()
	if err := tRows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}

	cRows, err := tx.Query(ctx,
		`SELECT logical_name, column_name, column_type, nullable, managed, vector_dims, source_column, embedding_gen
		 FROM dataset_columns
		 WHERE enterprise_id = $1 AND dataset_id = $2 AND deleted_at IS NULL
		 ORDER BY logical_name COLLATE "C" ASC, column_name COLLATE "C" ASC`,
		enterpriseID, datasetID,
	)
	if err != nil {
		return nil, err
	}
	for cRows.Next() {
		var logical string
		var col dsstore.ColumnDecl
		var dims *int64
		var srcCol, embGen *string
		if err := cRows.Scan(&logical, &col.Name, &col.Type, &col.Nullable, &col.Managed, &dims, &srcCol, &embGen); err != nil {
			cRows.Close()
			return nil, err
		}
		if dims != nil {
			col.VectorDims = *dims
		}
		col.SourceColumn = stringVal(srcCol)
		col.EmbeddingGen = stringVal(embGen)
		if t, ok := byLogical[logical]; ok {
			t.Columns = append(t.Columns, col)
		}
	}
	cRows.Close()
	if err := cRows.Err(); err != nil {
		return nil, err
	}

	iRows, err := tx.Query(ctx,
		`SELECT logical_name, index_name, physical_name, columns, is_unique, status
		 FROM dataset_indexes
		 WHERE enterprise_id = $1 AND dataset_id = $2 AND deleted_at IS NULL
		 ORDER BY logical_name COLLATE "C" ASC, index_name COLLATE "C" ASC`,
		enterpriseID, datasetID,
	)
	if err != nil {
		return nil, err
	}
	for iRows.Next() {
		var logical string
		var ix dsstore.IndexDecl
		if err := iRows.Scan(&logical, &ix.Name, &ix.PhysicalName, &ix.Columns, &ix.Unique, &ix.Status); err != nil {
			iRows.Close()
			return nil, err
		}
		if t, ok := byLogical[logical]; ok {
			t.Indexes = append(t.Indexes, ix)
		}
	}
	iRows.Close()
	if err := iRows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// CountTables returns the number of live tables in the dataset.
func (s *Store) CountTables(ctx context.Context, enterpriseID, datasetID string) (int64, error) {
	var n int64
	err := s.cp.QueryRow(ctx,
		`SELECT COUNT(*) FROM dataset_tables
		 WHERE enterprise_id = $1 AND dataset_id = $2 AND deleted_at IS NULL`,
		enterpriseID, datasetID,
	).Scan(&n)
	return n, err
}

// CountIndexes returns the number of live secondary indexes in the dataset.
func (s *Store) CountIndexes(ctx context.Context, enterpriseID, datasetID string) (int64, error) {
	var n int64
	err := s.cp.QueryRow(ctx,
		`SELECT COUNT(*) FROM dataset_indexes
		 WHERE enterprise_id = $1 AND dataset_id = $2 AND deleted_at IS NULL`,
		enterpriseID, datasetID,
	).Scan(&n)
	return n, err
}

func recordTableInTx(ctx context.Context, tx pgx.Tx, t *dsstore.Table) error {
	if _, err := tx.Exec(ctx,
		`INSERT INTO dataset_tables
		 (enterprise_id, dataset_id, logical_name, physical_name, primary_key, status, status_detail, created_at, updated_at, deleted_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, now(), now(), NULL)
		 ON CONFLICT (enterprise_id, dataset_id, logical_name) DO UPDATE
		 SET physical_name = EXCLUDED.physical_name,
		     primary_key   = EXCLUDED.primary_key,
		     status        = EXCLUDED.status,
		     status_detail = EXCLUDED.status_detail,
		     updated_at    = now(),
		     deleted_at    = NULL`,
		t.EnterpriseID, t.DatasetID, t.LogicalName, t.PhysicalName, t.PrimaryKey, t.Status, t.StatusDetail,
	); err != nil {
		return err
	}

	for _, c := range t.Columns {
		var dims *int64
		if c.VectorDims > 0 {
			d := c.VectorDims
			dims = &d
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO dataset_columns
			 (enterprise_id, dataset_id, logical_name, column_name, physical_name, column_type,
			  nullable, managed, vector_dims, source_column, embedding_gen, created_at, deleted_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, now(), NULL)
			 ON CONFLICT (enterprise_id, dataset_id, logical_name, column_name) DO UPDATE
			 SET physical_name = EXCLUDED.physical_name,
			     column_type   = EXCLUDED.column_type,
			     nullable      = EXCLUDED.nullable,
			     managed       = EXCLUDED.managed,
			     vector_dims   = EXCLUDED.vector_dims,
			     source_column = EXCLUDED.source_column,
			     embedding_gen = EXCLUDED.embedding_gen,
			     deleted_at    = NULL`,
			t.EnterpriseID, t.DatasetID, t.LogicalName, c.Name, dsstore.PhysicalColumnName(c.Name), c.Type,
			c.Nullable, c.Managed, dims, nullString(c.SourceColumn), nullString(c.EmbeddingGen),
		); err != nil {
			return err
		}
	}

	for _, ix := range t.Indexes {
		phys := ix.PhysicalName
		if phys == "" {
			phys = dsstore.MintIndexName(t.EnterpriseID, t.DatasetID, t.LogicalName, ix.Name)
		}
		st := ix.Status
		if st == "" {
			st = t.Status
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO dataset_indexes
			 (enterprise_id, dataset_id, logical_name, index_name, physical_name, columns, is_unique, status, created_at, deleted_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now(), NULL)
			 ON CONFLICT (enterprise_id, dataset_id, logical_name, index_name) DO UPDATE
			 SET physical_name = EXCLUDED.physical_name,
			     columns       = EXCLUDED.columns,
			     is_unique     = EXCLUDED.is_unique,
			     status        = EXCLUDED.status,
			     deleted_at    = NULL`,
			t.EnterpriseID, t.DatasetID, t.LogicalName, ix.Name, phys, ix.Columns, ix.Unique, st,
		); err != nil {
			return err
		}
	}
	return nil
}

// RecordTableCatalog writes a table's catalog rows in one transaction.
func (s *Store) RecordTableCatalog(ctx context.Context, t *dsstore.Table) error {
	tx, err := s.cp.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := recordTableInTx(ctx, tx, t); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SetTableStatus updates a table's apply status in dataset_tables.
func (s *Store) SetTableStatus(ctx context.Context, enterpriseID, datasetID, logical, statusVal, detail string) error {
	_, err := s.cp.Exec(ctx,
		`UPDATE dataset_tables
		 SET status = $4, status_detail = $5, updated_at = now()
		 WHERE enterprise_id = $1 AND dataset_id = $2 AND logical_name = $3`,
		enterpriseID, datasetID, logical, statusVal, detail,
	)
	return err
}

// BeginSchemaDeclare records pending new evolution indexes and the optional
// lifecycle intent atomically before DDL is issued.
func (s *Store) BeginSchemaDeclare(ctx context.Context, enterpriseID, datasetID, logical string, newIndexes []dsstore.IndexDecl, intent *lifecycle.IntentRecord) error {
	if len(newIndexes) == 0 && intent == nil {
		return nil
	}
	tx, err := s.cp.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, ix := range newIndexes {
		phys := ix.PhysicalName
		if phys == "" {
			phys = dsstore.MintIndexName(enterpriseID, datasetID, logical, ix.Name)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO dataset_indexes
			 (enterprise_id, dataset_id, logical_name, index_name, physical_name, columns, is_unique, status, created_at, deleted_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now(), NULL)
			 ON CONFLICT (enterprise_id, dataset_id, logical_name, index_name) DO UPDATE
			 SET physical_name = EXCLUDED.physical_name,
			     columns       = EXCLUDED.columns,
			     is_unique     = EXCLUDED.is_unique,
			     status        = EXCLUDED.status,
			     deleted_at    = NULL`,
			enterpriseID, datasetID, logical, ix.Name, phys, ix.Columns, ix.Unique, dsstore.SchemaPending,
		); err != nil {
			return err
		}
	}
	if intent != nil {
		if err := lifecyclepg.RecordExec(ctx, tx, *intent); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// SettleTable writes the table's catalog rows, promotes promoteIndexes to
// READY, and resolves the optional declare intent in one transaction.
func (s *Store) SettleTable(ctx context.Context, t *dsstore.Table, promoteIndexes []string, resolve *lifecycle.IntentResolve) error {
	tx, err := s.cp.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := recordTableInTx(ctx, tx, t); err != nil {
		return err
	}
	for _, ix := range promoteIndexes {
		if _, err := tx.Exec(ctx,
			`UPDATE dataset_indexes SET status = $5
			 WHERE enterprise_id = $1 AND dataset_id = $2 AND logical_name = $3 AND index_name = $4`,
			t.EnterpriseID, t.DatasetID, t.LogicalName, ix, dsstore.SchemaReady,
		); err != nil {
			return err
		}
	}
	if resolve != nil {
		if err := lifecyclepg.ResolveExec(ctx, tx, *resolve); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// SettleIndexes promotes promoteIndexes to READY, withdraws withdrawIndexes,
// and resolves the optional declare intent in one transaction.
func (s *Store) SettleIndexes(ctx context.Context, enterpriseID, datasetID, logical string, promoteIndexes, withdrawIndexes []string, resolve *lifecycle.IntentResolve) error {
	tx, err := s.cp.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, ix := range promoteIndexes {
		if _, err := tx.Exec(ctx,
			`UPDATE dataset_indexes SET status = $5
			 WHERE enterprise_id = $1 AND dataset_id = $2 AND logical_name = $3 AND index_name = $4`,
			enterpriseID, datasetID, logical, ix, dsstore.SchemaReady,
		); err != nil {
			return err
		}
	}
	for _, ix := range withdrawIndexes {
		if _, err := tx.Exec(ctx,
			`DELETE FROM dataset_indexes
			 WHERE enterprise_id = $1 AND dataset_id = $2 AND logical_name = $3 AND index_name = $4`,
			enterpriseID, datasetID, logical, ix,
		); err != nil {
			return err
		}
	}
	if resolve != nil {
		if err := lifecyclepg.ResolveExec(ctx, tx, *resolve); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// PromoteTableWithResolve flips a pending table and its indexes to READY and
// resolves the optional declare intent in one transaction.
func (s *Store) PromoteTableWithResolve(ctx context.Context, enterpriseID, datasetID, logical string, indexes []string, resolve *lifecycle.IntentResolve) error {
	tx, err := s.cp.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`UPDATE dataset_tables SET status = $4, status_detail = '', updated_at = now()
		 WHERE enterprise_id = $1 AND dataset_id = $2 AND logical_name = $3`,
		enterpriseID, datasetID, logical, dsstore.SchemaReady,
	); err != nil {
		return err
	}
	for _, ix := range indexes {
		if _, err := tx.Exec(ctx,
			`UPDATE dataset_indexes SET status = $5
			 WHERE enterprise_id = $1 AND dataset_id = $2 AND logical_name = $3 AND index_name = $4`,
			enterpriseID, datasetID, logical, ix, dsstore.SchemaReady,
		); err != nil {
			return err
		}
	}
	if resolve != nil {
		if err := lifecyclepg.ResolveExec(ctx, tx, *resolve); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// InFlightDeclarations lists pending tables and pending indexes on ready tables
// created/updated after cutoff, oldest first.
func (s *Store) InFlightDeclarations(ctx context.Context, enterpriseID, datasetID string, cutoff time.Time) ([]string, error) {
	rows, err := s.cp.Query(ctx,
		`SELECT name FROM (
		   SELECT logical_name AS name, updated_at AS since
		   FROM dataset_tables
		   WHERE enterprise_id = $1 AND dataset_id = $2
		     AND status = $3 AND deleted_at IS NULL AND updated_at > $5
		   UNION ALL
		   SELECT (i.logical_name || ' (index ' || i.index_name || ')') AS name, i.created_at AS since
		   FROM dataset_indexes i
		   JOIN dataset_tables t
		     ON t.enterprise_id = i.enterprise_id AND t.dataset_id = i.dataset_id AND t.logical_name = i.logical_name
		   WHERE i.enterprise_id = $1 AND i.dataset_id = $2
		     AND i.status = $3 AND t.status = $4
		     AND i.deleted_at IS NULL AND t.deleted_at IS NULL
		     AND i.created_at > $5
		 ) AS inflight
		 ORDER BY since ASC`,
		enterpriseID, datasetID, dsstore.SchemaPending, dsstore.SchemaReady, cutoff,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// IssueTableChange renders PostgreSQL 16 DDL for ch and applies it
// transactionally on the data-plane database, returning a settled SchemaOp.
func (s *Store) IssueTableChange(ctx context.Context, dbPath, label string, ch dsstore.TableSchemaChange) (*dsstore.SchemaOp, error) {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, err
	}

	var stmts []string
	var retChange *dsstore.RetentionChange
	if ch.Creating {
		if ch.Decl == nil {
			return nil, fmt.Errorf("create table change for %q has nil Decl", ch.LogicalName)
		}
		stmts = append(stmts, createTableDDL(ch.PhysicalName, ch.Decl, ch.Managed))
		for _, ix := range ch.Decl.Indexes {
			stmts = append(stmts, createIndexDDL(dsstore.MintIndexName(ch.EnterpriseID, ch.DatasetID, ch.LogicalName, ix.Name), ch.PhysicalName, ix))
		}
		if ch.Decl.Retention != nil && ch.Decl.Retention.Days > 0 {
			to := *ch.Decl.Retention
			retChange = &dsstore.RetentionChange{To: &to}
		}
	} else {
		for _, c := range ch.AddedColumns {
			stmts = append(stmts, addColumnDDL(ch.PhysicalName, c))
		}
		for _, ix := range ch.AddedIndexes {
			stmts = append(stmts, createIndexDDL(dsstore.MintIndexName(ch.EnterpriseID, ch.DatasetID, ch.LogicalName, ix.Name), ch.PhysicalName, ix))
		}
		retChange = ch.RetentionChange
	}
	if len(stmts) == 0 && retChange == nil {
		return nil, nil
	}

	tx, err := dp.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := execDDLStatements(ctx, tx, stmts); err != nil {
		return nil, err
	}
	if retChange != nil {
		if retChange.To == nil {
			if _, err := tx.Exec(ctx,
				`DELETE FROM dataset_table_retentions WHERE physical_table = $1`,
				ch.PhysicalName,
			); err != nil {
				return nil, err
			}
		} else {
			if _, err := tx.Exec(ctx,
				`INSERT INTO dataset_table_retentions (physical_table, retention_column, retention_days, updated_at)
				 VALUES ($1, $2, $3, now())
				 ON CONFLICT (physical_table) DO UPDATE
				 SET retention_column = EXCLUDED.retention_column,
				     retention_days   = EXCLUDED.retention_days,
				     updated_at       = now()`,
				ch.PhysicalName, retChange.To.Column, retChange.To.Days,
			); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return dsstore.NewSettledSchemaOp(label), nil
}

// WaitDDL is a no-op because PostgreSQL DDL commits synchronously in IssueTableChange.
func (s *Store) WaitDDL(_ context.Context, _ *dsstore.SchemaOp, _ time.Duration) error {
	return nil
}

// WaitDDLAll returns nil errors for all settled PostgreSQL SchemaOps.
func (s *Store) WaitDDLAll(_ context.Context, ops []*dsstore.SchemaOp, _ time.Duration) []error {
	return make([]error, len(ops))
}

// ReadRetentions reads the active retention policies for tables from
// dataset_table_retentions on the data plane, keyed by logical table name.
func (s *Store) ReadRetentions(ctx context.Context, dbPath string, tables []*dsstore.Table) (map[string]*dsstore.Retention, error) {
	out := map[string]*dsstore.Retention{}
	if len(tables) == 0 {
		return out, nil
	}
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(tables))
	byPhys := make(map[string]string, len(tables))
	for _, t := range tables {
		names = append(names, t.PhysicalName)
		byPhys[t.PhysicalName] = t.LogicalName
	}
	rows, err := dp.Query(ctx,
		`SELECT physical_table, retention_column, retention_days
		 FROM dataset_table_retentions
		 WHERE physical_table = ANY($1::text[])`,
		names,
	)
	if isUndefinedTable(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var phys, col string
		var days int
		if err := rows.Scan(&phys, &col, &days); err != nil {
			return nil, err
		}
		if logical, ok := byPhys[phys]; ok && days > 0 {
			out[logical] = &dsstore.Retention{Column: col, Days: days}
		}
	}
	return out, rows.Err()
}

// IndexStates reports the data-plane state of each named index of t.
func (s *Store) IndexStates(ctx context.Context, dbPath string, t *dsstore.Table, names []string) (map[string]dsstore.IndexState, error) {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	byKey := map[string]string{}
	keys := make([]string, 0, len(names))
	for _, ix := range t.Indexes {
		if !want[ix.Name] {
			continue
		}
		k := pgIdentKey(dsstore.PhysicalIndexName(t, ix))
		byKey[k] = ix.Name
		keys = append(keys, k)
	}
	states, err := presentIndexesInPG(ctx, dp, keys)
	if err != nil {
		return nil, err
	}
	out := make(map[string]dsstore.IndexState, len(byKey))
	for k, logical := range byKey {
		out[logical] = states[k]
	}
	return out, nil
}

// DeclaredState reports whether t's physical table exists and whether every
// declared index is built on the data plane.
func (s *Store) DeclaredState(ctx context.Context, dbPath string, t *dsstore.Table) (tablePresent, built bool, err error) {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return false, false, err
	}
	present, err := presentTablesInPG(ctx, dp, []*dsstore.Table{t})
	if err != nil {
		return false, false, err
	}
	if !present[t.PhysicalName] {
		return false, false, nil
	}
	if len(t.Indexes) == 0 {
		return true, true, nil
	}
	keys := make([]string, 0, len(t.Indexes))
	for _, ix := range t.Indexes {
		keys = append(keys, pgIdentKey(dsstore.PhysicalIndexName(t, ix)))
	}
	states, err := presentIndexesInPG(ctx, dp, keys)
	if err != nil {
		return true, false, err
	}
	for _, k := range keys {
		if states[k] != dsstore.IndexBuilt {
			return true, false, nil
		}
	}
	return true, true, nil
}

// ConfirmDeclared reports whether t's physical table and all declared indexes
// exist and are built on the data plane.
func (s *Store) ConfirmDeclared(ctx context.Context, dbPath string, t *dsstore.Table) (bool, error) {
	_, built, err := s.DeclaredState(ctx, dbPath, t)
	return built, err
}

func presentTablesInPG(ctx context.Context, dp *pgxpool.Pool, tables []*dsstore.Table) (map[string]bool, error) {
	out := make(map[string]bool, len(tables))
	if len(tables) == 0 {
		return out, nil
	}
	byKey := make(map[string]string, len(tables))
	keys := make([]string, 0, len(tables))
	for _, t := range tables {
		k := pgIdentKey(t.PhysicalName)
		byKey[k] = t.PhysicalName
		keys = append(keys, k)
	}
	rows, err := dp.Query(ctx,
		`SELECT c.relname
		 FROM pg_class c
		 JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = current_schema()
		   AND c.relkind IN ('r', 'p')
		   AND c.relname = ANY($1::text[])`,
		keys,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var rel string
		if err := rows.Scan(&rel); err != nil {
			return nil, err
		}
		if full, ok := byKey[rel]; ok {
			out[full] = true
		}
	}
	return out, rows.Err()
}

func presentIndexesInPG(ctx context.Context, dp *pgxpool.Pool, keys []string) (map[string]dsstore.IndexState, error) {
	out := make(map[string]dsstore.IndexState, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	rows, err := dp.Query(ctx,
		`SELECT c.relname, i.indisvalid, i.indisready
		 FROM pg_class c
		 JOIN pg_namespace n ON n.oid = c.relnamespace
		 JOIN pg_index i ON i.indexrelid = c.oid
		 WHERE n.nspname = current_schema()
		   AND c.relkind = 'i'
		   AND c.relname = ANY($1::text[])`,
		keys,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var rel string
		var valid, ready bool
		if err := rows.Scan(&rel, &valid, &ready); err != nil {
			return nil, err
		}
		if valid && ready {
			out[rel] = dsstore.IndexBuilt
		} else {
			out[rel] = dsstore.IndexBuilding
		}
	}
	return out, rows.Err()
}
