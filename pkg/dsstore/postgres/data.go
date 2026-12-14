package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// CommitData applies all operations atomically in one PostgreSQL transaction
// clamped to (enterpriseID, datasetID), with optional idempotency-key replay.
func (s *Store) CommitData(ctx context.Context, dbPath, enterpriseID, datasetID string, res dsstore.Resolver, ops []dsstore.RowOp, rejectOnTruncation bool, idempotencyKey string) (*dsstore.CommitReceipt, error) {
	if len(idempotencyKey) > dsstore.MaxIdempotencyKeyLen {
		return nil, fmt.Errorf("%w: %d characters exceeds the %d-character maximum",
			dsstore.ErrInvalidIdempotencyKey, len(idempotencyKey), dsstore.MaxIdempotencyKeyLen)
	}
	if len(ops) == 0 {
		return &dsstore.CommitReceipt{RowsByTable: map[string]int64{}}, nil
	}
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, err
	}

	type resolvedOp struct {
		op       dsstore.RowOp
		table    *dsstore.Table
		generate []dsstore.ColumnDecl
	}
	buildPlan := func() ([]resolvedOp, error) {
		plan := make([]resolvedOp, 0, len(ops))
		for _, op := range ops {
			t, err := res.Table(op.Table)
			if err != nil {
				if errors.Is(err, dsstore.ErrTablePending) {
					return nil, err
				}
				return nil, fmt.Errorf("%w: %q", dsstore.ErrUncatalogedTable, op.Table)
			}
			if err := dsstore.ValidateRowOp(t, op); err != nil {
				return nil, err
			}
			if err := dsstore.ValidateExpectation(op); err != nil {
				return nil, err
			}
			if len(op.SetExpressions) > 0 && idempotencyKey == "" {
				return nil, fmt.Errorf("%w: table %q carries a column expression, whose repetition would change the result; supply an idempotency key so a resend after an unknown outcome cannot apply it twice",
					dsstore.ErrInvalidQuery, op.Table)
			}
			gen, err := dsstore.PlanVectors(t, op)
			if err != nil {
				return nil, err
			}
			plan = append(plan, resolvedOp{op: op, table: t, generate: gen})
		}
		return plan, nil
	}

	plan, err := buildPlan()
	if err != nil && dsstore.ConfirmMiss(ctx, res, err) {
		plan, err = buildPlan()
	}
	if err != nil {
		return nil, err
	}

	fingerprint := ""
	if idempotencyKey != "" {
		fingerprint = dsstore.CommitFingerprint(ops, rejectOnTruncation)
	}

	// Pre-generate any managed vector columns outside the DB transaction.
	preparedRows := make([]map[string]any, len(plan))
	var truncations []dsstore.Truncation
	for i, r := range plan {
		if r.op.Type != dsstore.OpInsert && r.op.Type != dsstore.OpUpsert {
			continue
		}
		vals := make(map[string]any, len(r.op.Row)+len(r.generate)*3)
		for k, v := range r.op.Row {
			vals[k] = v
		}
		for _, vcol := range r.generate {
			if s.embedder == nil {
				return nil, fmt.Errorf("managed embedding requested for table %q column %q, but no embedder is configured", r.op.Table, vcol.Name)
			}
			srcVal, _ := r.op.Row[vcol.SourceColumn].(string)
			emb, err := s.embedder.EmbedDocument(ctx, dbPath, srcVal)
			if err != nil {
				return nil, fmt.Errorf("embed table %q column %q: %w", r.op.Table, vcol.Name, err)
			}
			if int64(len(emb.Values)) != vcol.VectorDims {
				return nil, fmt.Errorf("embedder returned width %d for column %q (expected %d)", len(emb.Values), vcol.Name, vcol.VectorDims)
			}
			vals[vcol.Name] = emb.Values
			vals[dsstore.ManagedTruncatedColumn(vcol.Name)] = emb.Truncated
			vals[dsstore.ManagedTokenCountColumn(vcol.Name)] = emb.TokenCount
			if emb.Truncated {
				pk := make(map[string]any, len(r.table.PrimaryKey))
				for _, k := range r.table.PrimaryKey {
					pk[k] = r.op.Row[k]
				}
				truncations = append(truncations, dsstore.Truncation{
					Table:      r.op.Table,
					Column:     vcol.Name,
					PrimaryKey: pk,
					TokenCount: emb.TokenCount,
				})
			}
		}
		preparedRows[i] = vals
	}
	if len(truncations) > 0 && rejectOnTruncation {
		return nil, fmt.Errorf("%w: %d managed embedding(s) truncated", dsstore.ErrTruncated, len(truncations))
	}

	tx, err := dp.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var commitTS time.Time
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&commitTS); err != nil {
		return nil, err
	}

	if idempotencyKey != "" {
		if _, err := tx.Exec(ctx,
			`INSERT INTO dataset_commit_keys (enterprise_id, dataset_id, idempotency_key, fingerprint, commit_timestamp)
			 VALUES ($1, $2, $3, $4, $5)`,
			enterpriseID, datasetID, idempotencyKey, fingerprint, commitTS,
		); err != nil {
			if isUniqueViolation(err) {
				_ = tx.Rollback(ctx)
				return s.replayCommitReceipt(ctx, dp, enterpriseID, datasetID, idempotencyKey, fingerprint)
			}
			return nil, err
		}
	}

	counts := map[string]int64{}
	for i, r := range plan {
		switch r.op.Type {
		case dsstore.OpInsert, dsstore.OpUpsert:
			stmt, err := compileInsertOrUpsert(enterpriseID, datasetID, r.table, r.op, preparedRows[i])
			if err != nil {
				return nil, err
			}
			if _, err := execCompiledDML(ctx, tx, stmt); err != nil {
				if r.op.Type == dsstore.OpInsert && isUniqueViolation(err) {
					return nil, dsstore.NewRowExistsError(i, r.op.Table, err)
				}
				return nil, err
			}
			counts[r.op.Table]++

		case dsstore.OpUpdate:
			stmt, err := compileUpdate(res, enterpriseID, datasetID, r.op.Table, r.op.Row, r.op.SetExpressions, r.op.Where)
			if err != nil {
				return nil, err
			}
			n, err := execCompiledDML(ctx, tx, stmt)
			if err != nil {
				if len(r.op.SetExpressions) > 0 && isNumericOverflow(err) {
					return nil, dsstore.FormatOverflowError(r.op)
				}
				return nil, err
			}
			if err := dsstore.CheckExpectation(i, r.op, n); err != nil {
				return nil, err
			}
			counts[r.op.Table] += n

		case dsstore.OpDelete:
			stmt, err := compileDelete(res, enterpriseID, datasetID, r.op.Table, r.op.Where)
			if err != nil {
				return nil, err
			}
			n, err := execCompiledDML(ctx, tx, stmt)
			if err != nil {
				return nil, err
			}
			if err := dsstore.CheckExpectation(i, r.op, n); err != nil {
				return nil, err
			}
			counts[r.op.Table] += n
		}
	}

	if idempotencyKey != "" {
		blob, err := dsstore.MarshalStoredReceipt(counts, truncations)
		if err != nil {
			return nil, fmt.Errorf("marshal commit receipt for key %q: %w", idempotencyKey, err)
		}
		if _, err := tx.Exec(ctx,
			`UPDATE dataset_commit_keys SET receipt = $4::jsonb
			 WHERE enterprise_id = $1 AND dataset_id = $2 AND idempotency_key = $3`,
			enterpriseID, datasetID, idempotencyKey, string(blob),
		); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &dsstore.CommitReceipt{
		CommitTimestamp: commitTS,
		RowsByTable:     counts,
		Truncations:     truncations,
	}, nil
}

func (s *Store) replayCommitReceipt(ctx context.Context, dp *pgxpool.Pool, enterpriseID, datasetID, key, fingerprint string) (*dsstore.CommitReceipt, error) {
	var storedFP string
	var ts time.Time
	var raw *string
	err := dp.QueryRow(ctx,
		`SELECT fingerprint, commit_timestamp, receipt::text
		 FROM dataset_commit_keys
		 WHERE enterprise_id = $1 AND dataset_id = $2 AND idempotency_key = $3`,
		enterpriseID, datasetID, key,
	).Scan(&storedFP, &ts, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("idempotency key %q collided but its record is absent", key)
	}
	if err != nil {
		return nil, err
	}
	if storedFP != fingerprint {
		return nil, fmt.Errorf("%w: %q", dsstore.ErrIdempotencyKeyReused, key)
	}
	if raw == nil || *raw == "" {
		return nil, fmt.Errorf("idempotency key %q has no recorded receipt", key)
	}
	return dsstore.UnmarshalStoredReceipt([]byte(*raw), ts)
}

// QueryData evaluates a structured relational query over one REPEATABLE READ
// PostgreSQL snapshot.
func (s *Store) QueryData(ctx context.Context, dbPath, enterpriseID, datasetID string, res dsstore.Resolver, q *dsstore.Query, _ dsstore.ReadStaleness) ([]map[string]dsstore.ColumnValue, time.Time, error) {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, time.Time{}, err
	}
	stmt, err := compileSelect(res, enterpriseID, datasetID, q)
	if err != nil && dsstore.ConfirmMiss(ctx, res, err) {
		stmt, err = compileSelect(res, enterpriseID, datasetID, q)
	}
	if err != nil {
		return nil, time.Time{}, err
	}

	tx, err := dp.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, time.Time{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var readTS time.Time
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&readTS); err != nil {
		return nil, time.Time{}, err
	}
	rows, err := queryCompiled(ctx, tx, stmt)
	if err != nil {
		return nil, time.Time{}, err
	}
	return rows, readTS, nil
}

// VectorSearch evaluates an exact cosine KNN search over one REPEATABLE READ
// PostgreSQL snapshot.
func (s *Store) VectorSearch(ctx context.Context, dbPath, enterpriseID, datasetID string, res dsstore.Resolver, vq *dsstore.VectorQuery, modelWidth int64, _ dsstore.ReadStaleness) ([]dsstore.VectorMatch, time.Time, error) {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, time.Time{}, err
	}
	queryVec := vq.Embedding
	if len(queryVec) == 0 && vq.QueryText != "" {
		if s.embedder == nil {
			return nil, time.Time{}, fmt.Errorf("%w: no embedding provider configured", dsstore.ErrInvalidQuery)
		}
		vec, err := s.embedder.EmbedQuery(ctx, dbPath, vq.QueryText)
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("embed query text: %w", err)
		}
		if len(vec) == 0 {
			return nil, time.Time{}, fmt.Errorf("%w: the embedding model returned an empty vector for the query text", dsstore.ErrInvalidQuery)
		}
		queryVec = vec
	}

	stmt, err := compileVectorSearch(res, enterpriseID, datasetID, vq, modelWidth, queryVec)
	if err != nil && dsstore.ConfirmMiss(ctx, res, err) {
		stmt, err = compileVectorSearch(res, enterpriseID, datasetID, vq, modelWidth, queryVec)
	}
	if err != nil {
		return nil, time.Time{}, err
	}

	tx, err := dp.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, time.Time{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var readTS time.Time
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&readTS); err != nil {
		return nil, time.Time{}, err
	}
	rows, err := queryCompiled(ctx, tx, stmt)
	if err != nil {
		return nil, time.Time{}, err
	}
	out := make([]dsstore.VectorMatch, 0, len(rows))
	for _, m := range rows {
		var dist float64
		if cv, ok := m[dsstore.DistanceColumn]; ok && !cv.Null && cv.Type == dsstore.TypeFloat64 {
			dist = cv.Float64
		}
		delete(m, dsstore.DistanceColumn)
		out = append(out, dsstore.VectorMatch{Row: m, Distance: dist})
	}
	return out, readTS, nil
}

// PurgeDatasetCommitKeys removes all idempotency-key records for a dataset.
func (s *Store) PurgeDatasetCommitKeys(ctx context.Context, dbPath, enterpriseID, datasetID string) error {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return err
	}
	_, err = dp.Exec(ctx,
		`DELETE FROM dataset_commit_keys
		 WHERE enterprise_id = $1 AND dataset_id = $2`,
		enterpriseID, datasetID,
	)
	if isUndefinedTable(err) {
		return nil
	}
	return err
}

// SweepExpiredCommitKeys deletes commit-key records older than olderThan
// (replacing Spanner's ROW DELETION POLICY on DatasetCommitKeys).
func (s *Store) SweepExpiredCommitKeys(ctx context.Context, dbPath string, olderThan time.Duration) (int64, error) {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().UTC().Add(-olderThan)
	tag, err := dp.Exec(ctx,
		`DELETE FROM dataset_commit_keys WHERE commit_timestamp < $1`,
		cutoff,
	)
	if isUndefinedTable(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// SweepExpiredTableRows enforces declared per-table row retention policies in
// PostgreSQL (replacing Spanner's per-table ROW DELETION POLICY).
func (s *Store) SweepExpiredTableRows(ctx context.Context, dbPath string) (int64, error) {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return 0, err
	}
	rows, err := dp.Query(ctx,
		`SELECT physical_table, retention_column, retention_days
		 FROM dataset_table_retentions`,
	)
	if isUndefinedTable(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	type entry struct {
		table string
		col   string
		days  int
	}
	var entries []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.table, &e.col, &e.days); err != nil {
			rows.Close()
			return 0, err
		}
		if e.days > 0 {
			entries = append(entries, e)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	var total int64
	for _, e := range entries {
		tx, err := dp.Begin(ctx)
		if err != nil {
			return total, err
		}
		n, err := sweepRetentionTable(ctx, tx, e.table, e.col, e.days)
		if err != nil {
			_ = tx.Rollback(ctx)
			return total, err
		}
		if err := tx.Commit(ctx); err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}
