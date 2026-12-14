package dsstore

import (
	"context"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
)

func recordIntentMutation(in *lifecycle.IntentRecord) *spanner.Mutation {
	if in == nil {
		return nil
	}
	return lifecycle.RecordMutation(in.EnterpriseID, in.Kind, in.Key, in.Operation, in.Scope, in.Deadline)
}

func resolveIntentMutation(res *lifecycle.IntentResolve) *spanner.Mutation {
	if res == nil {
		return nil
	}
	return lifecycle.ResolveMutation(res.EnterpriseID, res.Kind, res.Key)
}

// BeginSchemaDeclare atomically records any pending new index rows alongside
// the schema declare lifecycle intent before DDL is issued.
func (s *Store) BeginSchemaDeclare(ctx context.Context, enterpriseID, datasetID, logical string, newIndexes []IndexDecl, intent *lifecycle.IntentRecord) error {
	var extra []*spanner.Mutation
	if m := recordIntentMutation(intent); m != nil {
		extra = append(extra, m)
	}
	if len(newIndexes) > 0 {
		return s.RecordIndexes(ctx, enterpriseID, datasetID, logical, newIndexes, extra...)
	}
	if len(extra) == 0 {
		return nil
	}
	return s.ApplyMutations(ctx, extra...)
}

// SettleTable atomically writes a table's catalog rows, flips any newly built
// evolution indexes to READY, and resolves the optional declare intent.
func (s *Store) SettleTable(ctx context.Context, t *Table, promoteIndexes []string, resolve *lifecycle.IntentResolve) error {
	extra := make([]*spanner.Mutation, 0, len(promoteIndexes)+1)
	for _, ix := range promoteIndexes {
		extra = append(extra, IndexStatusMutation(t.EnterpriseID, t.DatasetID, t.LogicalName, ix, SchemaReady))
	}
	if m := resolveIntentMutation(resolve); m != nil {
		extra = append(extra, m)
	}
	return s.RecordTable(ctx, t, extra...)
}

// SettleIndexes atomically flips promoteIndexes to READY, withdraws
// withdrawIndexes known absent from the data plane, and resolves the optional
// declare intent without touching the parent table row.
func (s *Store) SettleIndexes(ctx context.Context, enterpriseID, datasetID, logical string, promoteIndexes, withdrawIndexes []string, resolve *lifecycle.IntentResolve) error {
	extra := make([]*spanner.Mutation, 0, len(withdrawIndexes)+1)
	for _, ix := range withdrawIndexes {
		extra = append(extra, WithdrawIndexMutation(enterpriseID, datasetID, logical, ix))
	}
	if m := resolveIntentMutation(resolve); m != nil {
		extra = append(extra, m)
	}
	return s.PromoteIndexes(ctx, enterpriseID, datasetID, logical, promoteIndexes, extra...)
}

// PromoteTableWithResolve promotes a pending table and its pending indexes to
// READY and resolves the optional declare intent in one commit.
func (s *Store) PromoteTableWithResolve(ctx context.Context, enterpriseID, datasetID, logical string, indexes []string, resolve *lifecycle.IntentResolve) error {
	return s.PromoteTable(ctx, enterpriseID, datasetID, logical, indexes, resolveIntentMutation(resolve))
}

// SetDatasetStatusWithIntent updates a dataset's lifecycle status and records
// the optional lifecycle intent in one commit.
func (s *Store) SetDatasetStatusWithIntent(ctx context.Context, enterpriseID, datasetID, status, detail string, intent *lifecycle.IntentRecord) error {
	if m := recordIntentMutation(intent); m != nil {
		return s.SetDatasetStatus(ctx, enterpriseID, datasetID, status, detail, m)
	}
	return s.SetDatasetStatus(ctx, enterpriseID, datasetID, status, detail)
}

// FinishTeardownWithResolve completes dataset teardown and resolves the
// optional lifecycle intent with the tombstone commit.
func (s *Store) FinishTeardownWithResolve(ctx context.Context, d *Dataset, resolve *lifecycle.IntentResolve) (int64, []string, error) {
	if m := resolveIntentMutation(resolve); m != nil {
		return s.FinishTeardown(ctx, d, m)
	}
	return s.FinishTeardown(ctx, d)
}
