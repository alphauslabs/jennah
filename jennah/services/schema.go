package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Schema-catalog handlers (add-app-datastore §4).
//
// The order of operations is the whole security story and is invariant:
// VALIDATE everything, CHECK the ceilings, MINT the physical identifiers, ISSUE
// the DDL, then RECORD the catalog. A declaration refused at any step before
// issuance leaves the schema untouched, so a caller can correct and retry without
// first repairing a half-applied change.

// ready resolves the caller and the dataset's placement in one step, so every
// schema RPC starts from a dataset that exists, is reachable, and is in a state
// that accepts a schema change.
func (s *schemaService) ready(ctx context.Context, datasetID string) (*authctx.Identity, *dsstore.Placement, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if s.appdata.DatasetStore == nil || s.appdata.Config.Datastore == nil {
		return nil, nil, status.Error(codes.FailedPrecondition, "The application datastore is not configured.")
	}
	if datasetID == "" {
		return nil, nil, status.Error(codes.InvalidArgument, "The dataset_id field is missing.")
	}
	// The selector interceptor already matched datasetID against the caller's
	// dataset reach (the request names one), so reaching here means the caller may
	// touch it. What is still unknown is whether it exists.
	p, err := s.appdata.DatasetStore.Resolve(ctx, id.EnterpriseID, datasetID)
	if err != nil {
		return nil, nil, datasetErr("schema", id.EnterpriseID, err)
	}
	if p.Status != dsstore.StatusActive {
		return nil, nil, status.Errorf(codes.FailedPrecondition,
			"The dataset is %s and cannot accept schema changes yet.", p.Status)
	}
	return id, p, nil
}

// DeclareTables validates, issues, and records a declaration.
func (s *schemaService) DeclareTables(ctx context.Context, in *datastorepb.DeclareTablesRequest) (*datastorepb.DeclareTablesResponse, error) {
	id, placement, err := s.ready(ctx, in.GetDatasetId())
	if err != nil {
		return nil, err
	}
	dsID := in.GetDatasetId()
	if len(in.GetTables()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "At least one table must be declared.")
	}
	// The registered model's output width governs managed vector columns: a
	// mismatched declaration produces a table that accepts no managed write at
	// all (verified live, §1.3), so it is refused here rather than at write time.
	// Zero means no model is registered on this configuration.
	var modelWidth int64
	if entry := s.appdata.Config.Datastore.Locations[placement.Location]; entry != nil && s.appdata.LocationEmbeddingReady(entry) {
		modelWidth = int64(entry.EmbeddingDimensions)
		if modelWidth <= 0 {
			modelWidth = agentstore.DefaultEmbeddingDimensions
		}
	}

	// 1. VALIDATE the whole request before anything else. A single bad table
	//    rejects the batch and changes nothing — partial application would leave a
	//    caller reasoning about which half of their declaration landed.
	decls := make([]*dsstore.TableDecl, 0, len(in.GetTables()))
	for _, t := range in.GetTables() {
		d, err := toTableDecl(t)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		if err := dsstore.ValidateTableDecl(d, modelWidth); err != nil {
			return nil, declErr(err)
		}
		decls = append(decls, d)
	}

	// AUTHORITATIVE, because this read PLANS rather than merely reports. Step 2 below
	// decides create-vs-evolve from it, and CreateTableDDL renders no IF NOT EXISTS:
	// a stale "this table does not exist" issues a CREATE against a table that does
	// exist, and the caller is told their valid declaration FAILED. Confirmation
	// cannot rescue that — the wrong answer here is a set, not a named absence.
	existing, err := s.appdata.DatasetStore.ListTablesStrong(ctx, id.EnterpriseID, dsID)
	if err != nil {
		glog.Errorf("DeclareTables: list catalog: ent=%s ds=%s: %v", id.EnterpriseID, dsID, err)
		return nil, status.Error(codes.Internal, "Failed to read the dataset's schema.")
	}
	have := map[string]*dsstore.Table{}
	for _, t := range existing {
		have[t.LogicalName] = t
	}
	// A retention lives only on the data plane (add-dataset-row-retention design
	// D5), so an evolution that sets one reads the table's current retention from
	// there to plan the change. Read once, for just the tables that need it.
	var needRetention []*dsstore.Table
	for _, d := range decls {
		if t, ok := have[d.Name]; ok && d.Retention != nil && t.Status == dsstore.SchemaReady {
			needRetention = append(needRetention, t)
		}
	}
	if len(needRetention) > 0 {
		rets, err := s.appdata.DatasetStore.ReadRetentions(ctx, placement.Database, needRetention)
		if err != nil {
			glog.Errorf("DeclareTables: read retention: ent=%s ds=%s: %v", id.EnterpriseID, dsID, err)
			return nil, status.Error(codes.Internal, "Failed to read the dataset's schema.")
		}
		for _, t := range needRetention {
			t.Retention = rets[t.LogicalName]
		}
	}

	// 2. PLAN. Each declaration is either a create, an additive evolution, or a
	//    no-op. Destructive changes are refused here, before any DDL exists.
	type plan struct {
		decl      *dsstore.TableDecl
		physical  string
		hasChange bool
		change    dsstore.TableSchemaChange
		creating  bool
		columns   []dsstore.ColumnDecl // the full column set to record
		// resolve resolves this table's declare intent, committed with the catalog
		// rows so "the catalog reflects the change" and "the declaration finished" are
		// one fact. Nil when the declaration issues no DDL (a re-declaration that is a
		// genuine no-op), because there is no window to cover.
		resolve *lifecycle.IntentResolve
		// inFlight marks a declaration that arrived while this table's PREVIOUS
		// declaration is still applying. It issues nothing and reports the in-flight
		// status; see the plan loop for why it cannot be treated as either case.
		inFlight bool
		// op is this table's issued-but-not-waited-on schema change. Nil when the
		// plan issues no DDL.
		op *dsstore.SchemaOp
		// newIndexes are the indexes an EVOLUTION adds to an existing table. Each is
		// recorded PENDING before the DDL is issued and settled on its own, because
		// the table stays READY and in use while they are built (design D1/D2).
		newIndexes []dsstore.IndexDecl
		// pendingIndexes names indexes an earlier declaration added that are still
		// building, for a re-declaration that is otherwise a no-op.
		pendingIndexes []string
		// retention is what this declaration does to the table's retention, nil for
		// nothing. retentionOnly marks an evolution whose only DDL is the retention
		// change: it records no intent and settles nothing in the catalog, because
		// the catalog holds no retention (add-dataset-row-retention design D3, D5).
		retention     *dsstore.RetentionChange
		retentionOnly bool
		// addsColumns marks an evolution that adds columns, whose settle must record
		// them; an index-only evolution leaves the table row alone.
		addsColumns bool
	}
	var plans []plan
	newTables, newIndexes, newColumns := int64(0), int64(0), int64(0)
	for _, d := range decls {
		physical := dsstore.MintTableName(id.EnterpriseID, dsID, d.Name)
		prev, exists := have[d.Name]
		// A previous declaration of this table is still applying. This is NEITHER of
		// the two cases below, and collapsing it into one of them is how a table gets
		// marked ready while its schema change is still in flight: the evolve path
		// would find the declaration unchanged, plan no DDL, call it a genuine no-op,
		// and then record the row READY on the strength of having done nothing.
		//
		// So it is its own case: report what is happening and issue nothing.
		if exists && prev.Status == dsstore.SchemaPending {
			plans = append(plans, plan{decl: d, physical: prev.PhysicalName, inFlight: true, columns: prev.Columns})
			continue
		}
		// A previous declaration FAILED. Re-issue it rather than treating the row as a
		// settled table to evolve — that path would find the declaration unchanged,
		// plan nothing, and record READY for a table whose CREATE never applied.
		//
		// Re-issuing is safe because it is the same statement: if the object turns out
		// to exist after all, AlreadyExists is idempotent success.
		reissue := exists && prev.Status == dsstore.SchemaFailed
		if reissue {
			exists = false
			physical = prev.PhysicalName
		}
		if !exists {
			if err := dsstore.ValidateRetention(d, nil); err != nil {
				return nil, declErr(err)
			}
			managed := dsstore.ManagedColumnsFor(d.Columns)
			var createRetention *dsstore.RetentionChange
			if d.Retention != nil && d.Retention.Days > 0 {
				// A new table has no rows to remove.
				to := *d.Retention
				createRetention = &dsstore.RetentionChange{To: &to}
			}
			ch := dsstore.TableSchemaChange{
				Creating:        true,
				EnterpriseID:    id.EnterpriseID,
				DatasetID:       dsID,
				LogicalName:     d.Name,
				PhysicalName:    physical,
				Decl:            d,
				Managed:         managed,
				RetentionChange: createRetention,
			}
			plans = append(plans, plan{decl: d, physical: physical, hasChange: true, change: ch, creating: true,
				columns: append(append([]dsstore.ColumnDecl{}, d.Columns...), managed...), retention: createRetention})
			// A re-issue consumes no NEW budget: its catalog row already exists and is
			// already counted by CountTables, so counting it again would refuse a retry
			// on the strength of the very row the retry is trying to settle.
			if !reissue {
				newTables++
				newIndexes += int64(len(d.Indexes))
			}
			if n := int64(len(d.Columns) + len(managed)); n > newColumns {
				newColumns = n
			}
			continue
		}
		ddl, added, addedIx, err := dsstore.DiffDeclaration(prev, d)
		if err != nil {
			return nil, declErr(err)
		}
		if len(ddl) == 0 {
			// Re-declaring an unchanged table is a genuine no-op, not a rewrite. An
			// index an earlier declaration added may still be building; it is carried so
			// the response reports it rather than calling the table settled.
			plans = append(plans, plan{decl: d, physical: prev.PhysicalName, creating: false, columns: prev.Columns,
				pendingIndexes: prev.PendingIndexes()})
			continue
		}
		merged := append(append([]dsstore.ColumnDecl{}, prev.Columns...), added...)
		ret := dsstore.RetentionChangeOf(prev.Retention, d.Retention)
		ch := dsstore.TableSchemaChange{
			Creating:        false,
			EnterpriseID:    id.EnterpriseID,
			DatasetID:       dsID,
			LogicalName:     d.Name,
			PhysicalName:    prev.PhysicalName,
			Decl:            d,
			AddedColumns:    added,
			AddedIndexes:    addedIx,
			RetentionChange: ret,
		}
		plans = append(plans, plan{decl: d, physical: prev.PhysicalName, hasChange: true, change: ch, creating: false, columns: merged,
			newIndexes: addedIx, addsColumns: len(added) > 0,
			retention: ret, retentionOnly: ret != nil && len(added) == 0 && len(addedIx) == 0})
		// An evolution's new indexes spend index budget exactly as a create's do. The
		// count they are added to (CountIndexes) already includes every index row,
		// PENDING ones too, so two declarations inside one build cannot both pass.
		newIndexes += int64(len(addedIx))
		// The width is checked only when this evolution widens the table: an index
		// added to a table at its column ceiling adds no column.
		if n := int64(len(merged)); len(added) > 0 && n > newColumns {
			newColumns = n
		}
	}

	// 3. CEILINGS, checked at the control plane against what the declaration WOULD
	//    produce, so exhaustion returns ResourceExhausted with no DDL issued — never
	//    a raw backend failure a caller cannot act on.
	if err := s.checkSchemaCeilings(ctx, id.EnterpriseID, dsID, newTables, newIndexes, newColumns); err != nil {
		return nil, err
	}

	// 4. BEGIN, per table: record the intent, record a PENDING catalog row for a
	//    table being created, and ISSUE the schema change WITHOUT waiting for it.
	//
	//    Issuing every table's change before waiting on any is what bounds the call.
	//    Waiting per table made a declaration's wall clock the SUM of its tables'
	//    schema changes, so a batch large enough to matter could not finish inside any
	//    caller's deadline however generous the per-table budget was.
	//
	//    One consequence is deliberate: a failure no longer suppresses the tables
	//    after it, because by then they are all issued. That is the better behavior
	//    and the reason the batching was per-table to begin with — each table reports
	//    its own outcome instead of being hidden behind an earlier one's.
	out := make([]*datastorepb.TableStatus, 0, len(plans))
	failed := make([]error, len(plans))
	// The budget is a deadline for the WHOLE declaration, started here — before the
	// first schema change is issued — and not a fresh allowance handed to the wait.
	//
	// Measured on a live instance: one UpdateDatabaseDdl round trip costs about 1.7
	// SECONDS, not the sub-second this originally assumed, and the issue phase is
	// sequential. Issuing alone therefore grows at ~1.7s per table, so a budget that
	// began at the wait would let a six-table declaration spend ten seconds issuing
	// and then a full budget waiting — landing past the client deadline the budget
	// exists to stay inside, which is the exact failure this change removes.
	declareStart := time.Now()
	for i := range plans {
		p := &plans[i]
		if p.inFlight || !p.hasChange {
			continue
		}
		// 4a. INTENT, before the DDL is issued.
		//
		// The window it covers is the one that cannot be closed by ordering: the DDL
		// lands on the data plane and the catalog row lands in MainDB, and Spanner
		// DDL cannot join a transaction. Spanner widens it further: UpdateDatabaseDdl
		// applies statements sequentially and can partially succeed, so a batched
		// table+index declaration can leave the table created and the index missing.
		//
		// The intent makes an object created by a declaration that did not complete
		// ATTRIBUTABLE instead of anonymous. It is its own commit rather than being
		// joined to something, because there is nothing transactional to join — which
		// is precisely why the window exists.
		//
		// Reconciliation REPORTS such an object and does not drop it: removal would
		// be a destructive schema change on a live tenant's dataset inferred from the
		// absence of a catalog row, so it stays an explicitly authorized operator
		// action. Discoverability is the guarantee; erasure is not.
		// A retention-only change records no intent: the catalog holds no
		// retention, so there is no catalog-versus-data-plane window to cover and
		// nothing for reconciliation to settle (add-dataset-row-retention D3).
		if !p.retentionOnly {
			key, kerr := lifecycle.SubjectKey(dsID, p.decl.Name)
			if kerr != nil {
				glog.Errorf("DeclareTables: subject key: ent=%s ds=%s table=%s: %v", id.EnterpriseID, dsID, p.decl.Name, kerr)
				return nil, status.Error(codes.Internal, "Failed to begin the schema change.")
			}
			intent := &lifecycle.IntentRecord{
				EnterpriseID: id.EnterpriseID,
				Kind:         lifecycle.SubjectSchema,
				Key:          key,
				Operation:    lifecycle.OpDeclare,
				Scope:        placement.Database,
				Deadline:     lifecycle.Deadline(time.Now()),
			}
			err = s.appdata.DatasetStore.BeginSchemaDeclare(ctx, id.EnterpriseID, dsID, p.decl.Name, p.newIndexes, intent)
			if err != nil {
				glog.Errorf("DeclareTables: record intent: ent=%s ds=%s table=%s: %v", id.EnterpriseID, dsID, p.decl.Name, err)
				return nil, status.Error(codes.Internal, "Failed to begin the schema change.")
			}
			p.resolve = &lifecycle.IntentResolve{
				EnterpriseID: id.EnterpriseID,
				Kind:         lifecycle.SubjectSchema,
				Key:          key,
			}
		}

		// 4b. The PENDING row, for a table being CREATED, before its DDL is issued.
		//
		// This inverts the old record-after-apply ordering, and the invariant that
		// ordering protected is now held by the status gate instead: the row exists,
		// but a non-READY row does not resolve, so the catalog still never advertises
		// a table the database lacks. What the row buys is a poll target — a caller
		// cannot poll GetSchema for a table that has no catalog row at all.
		//
		// ONLY for a create. An evolution's table is already READY and in use, and
		// flipping it to PENDING would make an existing, working table stop resolving
		// for as long as an ADDITIVE change took to apply — an availability regression
		// on an operation that is transparent today. An evolution therefore keeps its
		// row READY and records its new columns only once the change has landed.
		if p.creating {
			if err := s.appdata.DatasetStore.RecordTableCatalog(ctx, &dsstore.Table{
				EnterpriseID: id.EnterpriseID, DatasetID: dsID,
				LogicalName: p.decl.Name, PhysicalName: p.physical, PrimaryKey: p.decl.PrimaryKey,
				Status: dsstore.SchemaPending, StatusDetail: "the schema change is being applied",
				Columns: p.columns, Indexes: p.decl.Indexes,
			}); err != nil {
				glog.Errorf("DeclareTables: record pending: ent=%s ds=%s table=%s: %v", id.EnterpriseID, dsID, p.decl.Name, err)
				return nil, status.Error(codes.Internal, "Failed to begin the schema change.")
			}
		}

		// 4c. ISSUE, without waiting.
		sop, err := s.appdata.DatasetStore.IssueTableChange(ctx, placement.Database, "declare "+p.decl.Name, p.change)
		if err != nil {
			glog.Errorf("DeclareTables: issue: ent=%s ds=%s table=%s: %v", id.EnterpriseID, dsID, p.decl.Name, err)
			failed[i] = err
			continue
		}
		p.op = sop
	}

	// 5. WAIT, on every issued change at once and under what REMAINS of the
	//    declaration's budget, so the whole call is bounded by it rather than by the
	//    number of tables.
	//
	//    A remainder that has already run out is not an error: the wait returns
	//    immediately, every table reports PENDING, and the caller polls. That is the
	//    designed outcome for a declaration too large to settle inside one request,
	//    and it is strictly better than overrunning the caller's deadline to produce
	//    the same answer.
	ops := make([]*dsstore.SchemaOp, len(plans))
	for i := range plans {
		ops[i] = plans[i].op
	}
	remaining := dsstore.DeclareWaitBudget - time.Since(declareStart)
	if remaining < 0 {
		remaining = 0
	}
	if remaining < dsstore.DeclareWaitBudget {
		glog.Infof("DeclareTables: ent=%s ds=%s: issuing consumed %v of the %v budget; %v remains for the wait",
			id.EnterpriseID, dsID, time.Since(declareStart).Round(time.Millisecond),
			dsstore.DeclareWaitBudget, remaining.Round(time.Millisecond))
	}
	waitErrs := s.appdata.DatasetStore.WaitDDLAll(ctx, ops, remaining)

	// 6. SETTLE. Each table reports its own outcome, and the catalog is written to
	//    match it.
	for i := range plans {
		p := &plans[i]
		st := &datastorepb.TableStatus{Name: p.decl.Name, Status: datastorepb.SchemaStatus_SCHEMA_STATUS_READY}
		werr := waitErrs[i]
		if failed[i] != nil {
			werr = failed[i]
		}
		switch {
		case p.inFlight:
			// A previous declaration of this table is still applying. Nothing was
			// issued and nothing is recorded; the caller is told to keep polling.
			st.Status = datastorepb.SchemaStatus_SCHEMA_STATUS_PENDING
			st.StatusDetail = "a previous declaration of this table is still being applied"

		case !p.hasChange && len(p.pendingIndexes) > 0:
			// A no-op re-declaration of a table whose earlier-added index is still
			// building. Nothing was issued; reporting READY would tell the caller the
			// index it declared is usable when it is not.
			st.Status = datastorepb.SchemaStatus_SCHEMA_STATUS_PENDING
			st.StatusDetail = pendingIndexDetail(p.pendingIndexes)

		case werr != nil && !errors.Is(werr, dsstore.ErrSchemaChangeInFlight) && len(p.newIndexes) > 0:
			// A failed evolution that was creating indexes. Settled per index from what
			// the data plane holds, never from the error: a batch applies its statements
			// in order and can stop part-way, so an index before the failing statement
			// may have been built.
			glog.Errorf("DeclareTables: apply: ent=%s ds=%s table=%s: %v", id.EnterpriseID, dsID, p.decl.Name, werr)
			st.Status = datastorepb.SchemaStatus_SCHEMA_STATUS_FAILED
			st.StatusDetail = s.settleFailedIndexes(ctx, id.EnterpriseID, dsID, placement.Database, p.decl.Name,
				p.newIndexes, p.addsColumns, p.resolve)

		case errors.Is(werr, dsstore.ErrSchemaChangeInFlight):
			// The budget elapsed. This is NOT a failure: Spanner holds the operation
			// and will apply it. The row stays PENDING and the intent stays
			// UNRESOLVED, which is what lets a poll or the reconciliation sweep
			// settle it — including for a caller that never polls again.
			st.Status = datastorepb.SchemaStatus_SCHEMA_STATUS_PENDING
			st.StatusDetail = "the schema change is still being applied"
			if p.retentionOnly {
				// The table stays READY and in use; only its retention is applying.
				st.StatusDetail = "the retention change is still being applied"
			}
			if !p.creating && len(p.newIndexes) > 0 {
				// The new index rows stay PENDING: GetSchema promotes them once built,
				// and the reconciler settles them past their deadline.
				st.StatusDetail = pendingIndexDetail(indexNames(p.newIndexes))
			}

		case werr != nil:
			glog.Errorf("DeclareTables: apply: ent=%s ds=%s table=%s: %v", id.EnterpriseID, dsID, p.decl.Name, werr)
			st.Status = datastorepb.SchemaStatus_SCHEMA_STATUS_FAILED
			st.StatusDetail = "the schema change could not be applied"
			if p.retentionOnly {
				st.StatusDetail = "the retention change could not be applied; the table is unchanged and still in use"
			}
			// The stored status is only touched for a CREATE, where the row is this
			// declaration's own and FAILED is the truth about it: it makes a later
			// GetSchema report the failure rather than an absent table, and makes a
			// re-declaration re-issue rather than treat the row as settled.
			//
			// A failed EVOLUTION must leave the row alone. The table itself is intact
			// and in use — only the column being added did not land — and marking it
			// FAILED would stop it resolving, taking a working table offline to record
			// that an additive change to it did not happen. The failure is reported to
			// the caller; the intent stays unresolved for reconciliation.
			if p.creating {
				_ = s.appdata.DatasetStore.SetTableStatus(ctx, id.EnterpriseID, dsID, p.decl.Name, dsstore.SchemaFailed, "apply failed")
			}

		case p.retentionOnly:
			// Landed. Nothing to record: the retention is read from the data plane.

		case p.creating:
			// Landed. The catalog row and the intent's resolution are written in ONE
			// transaction, so "the catalog reflects the change" and "the declaration
			// finished" are one fact rather than two that can disagree.
			if err := s.appdata.DatasetStore.SettleTable(ctx, &dsstore.Table{
				EnterpriseID: id.EnterpriseID, DatasetID: dsID,
				LogicalName: p.decl.Name, PhysicalName: p.physical, PrimaryKey: p.decl.PrimaryKey,
				Status: dsstore.SchemaReady, Columns: p.columns, Indexes: p.decl.Indexes,
			}, nil, p.resolve); err != nil {
				glog.Errorf("DeclareTables: record: ent=%s ds=%s table=%s: %v", id.EnterpriseID, dsID, p.decl.Name, err)
				return nil, status.Error(codes.Internal, "The tables were created but the catalog could not be updated.")
			}

		case p.addsColumns:
			// An evolution that added columns landed. It records the columns that
			// landed and promotes EXACTLY the indexes it created, with the intent's
			// resolution, in one transaction.
			//
			// It does not pass the declaration's index list. Doing so recorded every
			// declared index as present although this path never issued a CREATE INDEX
			// for any of them, so the catalog advertised indexes the data plane lacked.
			// The new index rows already exist (recorded PENDING before the DDL), so
			// promoting them is an update, never an insert.
			if err := s.appdata.DatasetStore.SettleTable(ctx, &dsstore.Table{
				EnterpriseID: id.EnterpriseID, DatasetID: dsID,
				LogicalName: p.decl.Name, PhysicalName: p.physical, PrimaryKey: p.decl.PrimaryKey,
				Status: dsstore.SchemaReady, Columns: p.columns,
			}, indexNames(p.newIndexes), p.resolve); err != nil {
				glog.Errorf("DeclareTables: record: ent=%s ds=%s table=%s: %v", id.EnterpriseID, dsID, p.decl.Name, err)
				return nil, status.Error(codes.Internal, "The tables were created but the catalog could not be updated.")
			}

		default:
			// An evolution that only added indexes landed: promote them and resolve the
			// intent in one commit, without rewriting the table row.
			if err := s.appdata.DatasetStore.SettleIndexes(ctx, id.EnterpriseID, dsID, p.decl.Name,
				indexNames(p.newIndexes), nil, p.resolve); err != nil {
				glog.Errorf("DeclareTables: promote indexes: ent=%s ds=%s table=%s: %v", id.EnterpriseID, dsID, p.decl.Name, err)
				return nil, status.Error(codes.Internal, "The indexes were created but the catalog could not be updated.")
			}
		}
		if p.retention != nil && st.Status != datastorepb.SchemaStatus_SCHEMA_STATUS_FAILED {
			st.RetentionChange = &datastorepb.RetentionChange{
				From: retentionPB(p.retention.From), To: retentionPB(p.retention.To), RemovesRows: p.retention.RemovesRows,
			}
		}
		out = append(out, st)
	}
	glog.Infof("DeclareTables: ent=%s ds=%s tables=%d", id.EnterpriseID, dsID, len(plans))
	return &datastorepb.DeclareTablesResponse{Tables: out}, nil
}

// GetSchema returns the dataset's logical schema and its usage against the tier's
// ceilings.
func (s *schemaService) GetSchema(ctx context.Context, in *datastorepb.GetSchemaRequest) (*datastorepb.GetSchemaResponse, error) {
	id, placement, err := s.ready(ctx, in.GetDatasetId())
	if err != nil {
		return nil, err
	}
	// AUTHORITATIVE: here the SET is the answer. A schema listing short by the table
	// the caller just declared is indistinguishable from a complete one, so there is
	// no specific absence to confirm — and a caller polling this surface to learn
	// when its declaration is READY is precisely the caller a stale set misleads.
	tables, err := s.appdata.DatasetStore.ListTablesStrong(ctx, id.EnterpriseID, in.GetDatasetId())
	if err != nil {
		glog.Errorf("GetSchema: ent=%s ds=%s: %v", id.EnterpriseID, in.GetDatasetId(), err)
		return nil, status.Error(codes.Internal, "Failed to read the dataset's schema.")
	}
	// CONFIRM AND PROMOTE, before reporting. A caller polling this surface is asking
	// whether its declaration has landed, so this is the one place where answering
	// the question and settling it are the same act: checking the data plane here
	// makes the poll self-healing at the instant the caller asks, rather than leaving
	// a landed declaration PENDING until the next reconciliation sweep.
	//
	// Best-effort by design. A confirmation that cannot be made — the data plane is
	// unreachable, the read fails — leaves the entry PENDING and reports it as such,
	// which is true. Failing the whole schema read because one entry could not be
	// confirmed would take a working surface down over a table that is merely late.
	s.confirmPending(ctx, id.EnterpriseID, in.GetDatasetId(), tables)

	// RETENTION, read from the data plane, which is the only place it is stored
	// (add-dataset-row-retention design D5), so what is reported is what Spanner
	// applies. Only READY tables have a physical table to ask about. Best-effort
	// like confirmation: an unreadable data plane omits retention rather than
	// failing a schema read that is otherwise answerable from the catalog.
	var physical []*dsstore.Table
	for _, t := range tables {
		if t.Status == dsstore.SchemaReady {
			physical = append(physical, t)
		}
	}
	if len(physical) > 0 {
		rets, rerr := s.appdata.DatasetStore.ReadRetentions(ctx, placement.Database, physical)
		if rerr != nil {
			glog.Errorf("GetSchema: read retention ent=%s ds=%s: %v", id.EnterpriseID, in.GetDatasetId(), rerr)
		} else {
			for _, t := range physical {
				t.Retention = rets[t.LogicalName]
			}
		}
	}

	// The response lists the SERVED view (design D4): an index is listed only once it
	// is built, and a table with one still building names it in its status detail
	// (set by confirmPending). Usage counts the OPERATIONAL view, because a pending
	// index already spends index budget.
	out := make([]*datastorepb.TableSchema, 0, len(tables))
	for _, t := range tables {
		out = append(out, toTableSchemaProto(t.Served()))
	}
	usage := &datastorepb.SchemaUsage{Tables: int64(len(tables))}
	for _, t := range tables {
		usage.Indexes += int64(len(t.Indexes))
	}
	if st, ok := entitlements.From(ctx); ok {
		e := st.Ent()
		usage.MaxTables, usage.MaxIndexes, usage.MaxColumnsPerTable = e.MaxTablesPerDataset, e.MaxIndexesPerDataset, e.MaxColumnsPerTable
	}
	return &datastorepb.GetSchemaResponse{Tables: out, Usage: usage}, nil
}

// checkSchemaCeilings enforces the per-dataset counted ceilings. Every one is
// report-only today, so this records an overage rather than refusing until the
// limits are flipped on measured usage.
//
// The column ceiling is PER TABLE, so it is checked against the largest table the
// declaration would produce rather than against a dataset-wide total.
func (s *schemaService) checkSchemaCeilings(ctx context.Context, entID, dsID string, newTables, newIndexes, maxColumns int64) error {
	if err := checkCeilingN(ctx, entitlements.LimitTablesPerDataset,
		func(e entitlements.Entitlements) int64 { return e.MaxTablesPerDataset },
		func(ctx context.Context) (int64, error) { return s.appdata.DatasetStore.CountTables(ctx, entID, dsID) },
		newTables, "tables in this dataset"); err != nil {
		return err
	}
	if err := checkCeilingN(ctx, entitlements.LimitIndexesPerDataset,
		func(e entitlements.Entitlements) int64 { return e.MaxIndexesPerDataset },
		func(ctx context.Context) (int64, error) { return s.appdata.DatasetStore.CountIndexes(ctx, entID, dsID) },
		newIndexes, "indexes in this dataset"); err != nil {
		return err
	}
	// Columns are counted from the declaration itself, not from storage: the
	// ceiling bounds one table's width, and the widest table in this request is
	// exactly what would breach it.
	return checkCeilingN(ctx, entitlements.LimitColumnsPerTable,
		func(e entitlements.Entitlements) int64 { return e.MaxColumnsPerTable },
		func(context.Context) (int64, error) { return 0, nil },
		maxColumns, "columns in one table")
}

// toTableDecl converts a proto declaration to its validated store form. It
// rejects a request setting a field this version does not honor, rather than
// ignoring it: a silently-dropped declaration produces a schema the caller
// believes it asked for and did not get.
func toTableDecl(t *datastorepb.TableDeclaration) (*dsstore.TableDecl, error) {
	d := &dsstore.TableDecl{Name: t.GetName(), PrimaryKey: t.GetPrimaryKey()}
	for _, c := range t.GetColumns() {
		typ, ok := columnTypeName(c.GetType())
		if !ok {
			return nil, fmt.Errorf("column %q declares no type", c.GetName())
		}
		col := dsstore.ColumnDecl{Name: c.GetName(), Type: typ, Nullable: c.GetNullable()}
		if v := c.GetVector(); v != nil {
			col.VectorDims = int64(v.GetDimensions())
			col.SourceColumn = v.GetSourceColumn()
			if col.SourceColumn != "" {
				// The generation is assigned by the platform, never by the caller: it is
				// what makes a later re-embed scopable, so a caller-chosen value would
				// let two different models claim the same generation.
				col.EmbeddingGen = currentEmbeddingGeneration
			}
		}
		d.Columns = append(d.Columns, col)
	}
	for _, ix := range t.GetIndexes() {
		d.Indexes = append(d.Indexes, dsstore.IndexDecl{Name: ix.GetName(), Columns: ix.GetColumns(), Unique: ix.GetUnique()})
	}
	// Unset means "keep" (add-dataset-row-retention design D1), so only a set
	// message becomes a Retention; days 0 is a removal.
	if r := t.GetRetention(); r != nil {
		d.Retention = &dsstore.Retention{Column: r.GetColumn(), Days: int(r.GetDays())}
	}
	return d, nil
}

// retentionPB renders a store retention for the API; nil stays unset.
func retentionPB(r *dsstore.Retention) *datastorepb.RowRetention {
	if r == nil {
		return nil
	}
	return &datastorepb.RowRetention{Column: r.Column, Days: int32(r.Days)}
}

// currentEmbeddingGeneration names the model application vector columns are
// embedded under. It is a platform constant so every column declared today is
// comparable; a model change mints a new generation rather than silently
// re-labelling old vectors.
const currentEmbeddingGeneration = "gemini-embedding-001"

func columnTypeName(t datastorepb.ColumnType) (string, bool) {
	switch t {
	case datastorepb.ColumnType_COLUMN_TYPE_STRING:
		return dsstore.TypeString, true
	case datastorepb.ColumnType_COLUMN_TYPE_INT64:
		return dsstore.TypeInt64, true
	case datastorepb.ColumnType_COLUMN_TYPE_FLOAT64:
		return dsstore.TypeFloat64, true
	case datastorepb.ColumnType_COLUMN_TYPE_BOOL:
		return dsstore.TypeBool, true
	case datastorepb.ColumnType_COLUMN_TYPE_TIMESTAMP:
		return dsstore.TypeTimestamp, true
	case datastorepb.ColumnType_COLUMN_TYPE_DATE:
		return dsstore.TypeDate, true
	case datastorepb.ColumnType_COLUMN_TYPE_BYTES:
		return dsstore.TypeBytes, true
	case datastorepb.ColumnType_COLUMN_TYPE_JSON:
		return dsstore.TypeJSON, true
	case datastorepb.ColumnType_COLUMN_TYPE_VECTOR:
		return dsstore.TypeVector, true
	default:
		return "", false
	}
}

func protoColumnType(t string) datastorepb.ColumnType {
	switch t {
	case dsstore.TypeString:
		return datastorepb.ColumnType_COLUMN_TYPE_STRING
	case dsstore.TypeInt64:
		return datastorepb.ColumnType_COLUMN_TYPE_INT64
	case dsstore.TypeFloat64:
		return datastorepb.ColumnType_COLUMN_TYPE_FLOAT64
	case dsstore.TypeBool:
		return datastorepb.ColumnType_COLUMN_TYPE_BOOL
	case dsstore.TypeTimestamp:
		return datastorepb.ColumnType_COLUMN_TYPE_TIMESTAMP
	case dsstore.TypeDate:
		return datastorepb.ColumnType_COLUMN_TYPE_DATE
	case dsstore.TypeBytes:
		return datastorepb.ColumnType_COLUMN_TYPE_BYTES
	case dsstore.TypeJSON:
		return datastorepb.ColumnType_COLUMN_TYPE_JSON
	case dsstore.TypeVector:
		return datastorepb.ColumnType_COLUMN_TYPE_VECTOR
	default:
		return datastorepb.ColumnType_COLUMN_TYPE_UNSPECIFIED
	}
}

func toTableSchemaProto(t *dsstore.Table) *datastorepb.TableSchema {
	p := &datastorepb.TableSchema{
		Name:       t.LogicalName,
		PrimaryKey: t.PrimaryKey,
		Status:     schemaStatusProto(t.Status),
		// StatusDetail is echoed as stored; it is platform-written, never caller
		// input, so there is nothing to sanitize.
		StatusDetail: t.StatusDetail,
		Retention:    retentionPB(t.Retention),
	}
	for _, c := range t.Columns {
		cs := &datastorepb.ColumnSchema{
			Name:     c.Name,
			Type:     protoColumnType(c.Type),
			Nullable: c.Nullable,
			Managed:  c.Managed,
		}
		if c.Type == dsstore.TypeVector {
			cs.Vector = &datastorepb.VectorOptions{
				Dimensions:          int32(c.VectorDims),
				SourceColumn:        c.SourceColumn,
				EmbeddingGeneration: c.EmbeddingGen,
			}
		}
		p.Columns = append(p.Columns, cs)
	}
	for _, ix := range t.Indexes {
		p.Indexes = append(p.Indexes, &datastorepb.IndexDeclaration{Name: ix.Name, Columns: ix.Columns, Unique: ix.Unique})
	}
	return p
}

func schemaStatusProto(s string) datastorepb.SchemaStatus {
	switch s {
	case dsstore.SchemaReady:
		return datastorepb.SchemaStatus_SCHEMA_STATUS_READY
	case dsstore.SchemaPending:
		return datastorepb.SchemaStatus_SCHEMA_STATUS_PENDING
	case dsstore.SchemaFailed:
		return datastorepb.SchemaStatus_SCHEMA_STATUS_FAILED
	default:
		return datastorepb.SchemaStatus_SCHEMA_STATUS_UNSPECIFIED
	}
}

// declErr maps a catalog error to a gRPC status. Validation is InvalidArgument
// (the caller can fix it); a destructive change is FailedPrecondition (the
// declaration is well-formed, the current state forbids it) — the distinction
// matters because only one of the two is worth retrying unchanged.
func declErr(err error) error {
	switch {
	case errors.Is(err, dsstore.ErrInvalidDeclaration):
		return status.Errorf(codes.InvalidArgument, "%v", err)
	case errors.Is(err, dsstore.ErrDestructiveChange):
		return status.Errorf(codes.FailedPrecondition,
			"%v. This version applies additive changes only; dropping or retyping requires an explicit migration.", err)
	default:
		glog.Errorf("DeclareTables: %v", err)
		return status.Error(codes.Internal, "The declaration could not be processed.")
	}
}

// settleFailedIndexes settles the indexes a FAILED evolution was creating, from what
// the data plane holds rather than from the error, and returns the status detail
// naming the indexes that were not created.
//
//   - BUILT (an earlier statement of the batch landed before the failing one): promoted.
//   - ABSENT (the failing statement, or one after it that never ran): the catalog row
//     is withdrawn. Nothing physical is dropped, because there is nothing to drop.
//   - Still BUILDING, or a confirmation that could not be read: left PENDING. That is
//     an unknown, not an absence, and GetSchema or the reconciler settles it later.
//
// The table row is never touched: the table is intact and in use. The intent is
// resolved with the same commit only when everything the declaration did is accounted
// for: no index left PENDING, and no column in the batch (a column that did not land
// is the failed-column-evolution case, which stays for reconciliation as before).
func (s *schemaService) settleFailedIndexes(ctx context.Context, entID, dsID, dbPath, table string,
	ixs []dsstore.IndexDecl, addsColumns bool, resolve *lifecycle.IntentResolve) string {
	const generic = "the schema change could not be applied"
	probe := &dsstore.Table{EnterpriseID: entID, DatasetID: dsID, LogicalName: table, Indexes: ixs}
	states, err := s.appdata.DatasetStore.IndexStates(ctx, dbPath, probe, indexNames(ixs))
	if err != nil {
		glog.Errorf("DeclareTables: settle failed indexes: ent=%s ds=%s table=%s: %v", entID, dsID, table, err)
		return generic
	}
	var built []string
	var withdraw []string
	var failed []dsstore.IndexDecl
	building := false
	for _, ix := range ixs {
		switch states[ix.Name] {
		case dsstore.IndexBuilt:
			built = append(built, ix.Name)
		case dsstore.IndexAbsent:
			withdraw = append(withdraw, ix.Name)
			failed = append(failed, ix)
		default:
			building = true
		}
	}
	var res *lifecycle.IntentResolve
	if !building && !addsColumns {
		res = resolve
	}
	if err := s.appdata.DatasetStore.SettleIndexes(ctx, entID, dsID, table, built, withdraw, res); err != nil {
		glog.Errorf("DeclareTables: settle failed indexes: ent=%s ds=%s table=%s: %v", entID, dsID, table, err)
		return generic
	}
	if len(failed) == 0 {
		return generic
	}
	detail := generic
	for _, ix := range failed {
		detail += fmt.Sprintf("; index %q was not created", ix.Name)
		if ix.Unique {
			detail += " (a unique index cannot be built while existing rows hold duplicate values for its columns)"
		}
	}
	return detail
}

// indexNames returns the logical names of ixs.
func indexNames(ixs []dsstore.IndexDecl) []string {
	out := make([]string, 0, len(ixs))
	for _, ix := range ixs {
		out = append(out, ix.Name)
	}
	return out
}

// pendingIndexDetail is the status detail of a READY table with indexes still
// building. The table stays READY (it is usable); the detail is what tells a poller
// the declaration has not finished.
func pendingIndexDetail(names []string) string {
	if len(names) == 1 {
		return fmt.Sprintf("index %q is being built", names[0])
	}
	q := make([]string, 0, len(names))
	for _, n := range names {
		q = append(q, fmt.Sprintf("%q", n))
	}
	return "indexes " + strings.Join(q, ", ") + " are being built"
}

// confirmPending confirms every PENDING entry in the listing against the data plane
// and promotes the ones whose objects are all there, mutating the listing in place so
// the caller's response reflects the promotion it just caused.
//
// It covers two kinds of pending work: a PENDING table (a create), and a READY table
// holding PENDING index rows (an index added to an existing table, design D7). The
// second never changes the table's status, which stays READY throughout the build.
//
// BEST EFFORT. Every failure path leaves the entry PENDING, which is the honest
// answer when the platform could not establish otherwise, and never fails the read:
// a schema listing that returns an error because one table could not be confirmed
// would be a worse surface than one that says "still applying".
//
// The intent is resolved in the same transaction as the promotion, so a confirmed
// declaration leaves nothing behind for reconciliation to rediscover.
func (s *schemaService) confirmPending(ctx context.Context, entID, dsID string, tables []*dsstore.Table) {
	var placement *dsstore.Placement
	// Resolved once, and only if there is something to confirm: the common listing
	// holds no pending work at all and must cost nothing extra.
	database := func() (string, bool) {
		if placement == nil {
			p, err := s.appdata.DatasetStore.Resolve(ctx, entID, dsID)
			if err != nil {
				glog.Errorf("GetSchema: confirm: resolve ent=%s ds=%s: %v", entID, dsID, err)
				return "", false
			}
			placement = p
		}
		return placement.Database, true
	}
	for _, t := range tables {
		switch {
		case t.Status == dsstore.SchemaPending:
			db, ok := database()
			if !ok {
				return
			}
			s.confirmPendingTable(ctx, entID, dsID, db, t)
		case t.Status == dsstore.SchemaReady && len(t.PendingIndexes()) > 0:
			db, ok := database()
			if !ok {
				// Unconfirmed, still reported: the detail is true whether or not the
				// data plane could be asked.
				t.StatusDetail = pendingIndexDetail(t.PendingIndexes())
				continue
			}
			s.confirmPendingIndexes(ctx, entID, dsID, db, t)
		}
	}
}

// confirmPendingTable confirms and promotes one PENDING table entry.
func (s *schemaService) confirmPendingTable(ctx context.Context, entID, dsID, db string, t *dsstore.Table) {
	ok, err := s.appdata.DatasetStore.ConfirmDeclared(ctx, db, t)
	if err != nil {
		glog.Errorf("GetSchema: confirm ent=%s ds=%s table=%s: %v", entID, dsID, t.LogicalName, err)
		return
	}
	if !ok {
		return
	}
	key, kerr := lifecycle.SubjectKey(dsID, t.LogicalName)
	if kerr != nil {
		glog.Errorf("GetSchema: confirm: subject key ent=%s ds=%s table=%s: %v", entID, dsID, t.LogicalName, kerr)
		return
	}
	// The indexes the create declared were confirmed built with the table and are
	// promoted with it; left PENDING they would be hidden from the served view.
	pending := t.PendingIndexes()
	if err := s.appdata.DatasetStore.PromoteTableWithResolve(ctx, entID, dsID, t.LogicalName, pending,
		&lifecycle.IntentResolve{EnterpriseID: entID, Kind: lifecycle.SubjectSchema, Key: key}); err != nil {
		glog.Errorf("GetSchema: promote ent=%s ds=%s table=%s: %v", entID, dsID, t.LogicalName, err)
		return
	}
	glog.Infof("GetSchema: promoted ent=%s ds=%s table=%s to READY", entID, dsID, t.LogicalName)
	// The caller's own response reflects the promotion its poll caused, rather
	// than reporting the state from a moment ago and making it poll again.
	t.Status = dsstore.SchemaReady
	t.StatusDetail = ""
	markIndexesReady(t, pending)
}

// confirmPendingIndexes promotes each PENDING index of a READY table that the data
// plane reports BUILT (INDEX_STATE = READ_WRITE), and names the ones still pending in
// the table's status detail. An index that is building, or not listed at all (its
// DDL may not be issued yet), is left PENDING: settling one that never lands is the
// reconciler's job past its deadline, not a poll's.
//
// The declare intent is resolved with the promotion that leaves nothing pending.
func (s *schemaService) confirmPendingIndexes(ctx context.Context, entID, dsID, db string, t *dsstore.Table) {
	pending := t.PendingIndexes()
	defer func() {
		if rest := t.PendingIndexes(); len(rest) > 0 {
			t.StatusDetail = pendingIndexDetail(rest)
		}
	}()
	states, err := s.appdata.DatasetStore.IndexStates(ctx, db, t, pending)
	if err != nil {
		glog.Errorf("GetSchema: confirm indexes ent=%s ds=%s table=%s: %v", entID, dsID, t.LogicalName, err)
		return
	}
	var built []string
	for _, name := range pending {
		if states[name] == dsstore.IndexBuilt {
			built = append(built, name)
		}
	}
	if len(built) == 0 {
		return
	}
	var resolve *lifecycle.IntentResolve
	if len(built) == len(pending) {
		key, kerr := lifecycle.SubjectKey(dsID, t.LogicalName)
		if kerr != nil {
			glog.Errorf("GetSchema: confirm indexes: subject key ent=%s ds=%s table=%s: %v", entID, dsID, t.LogicalName, kerr)
			return
		}
		resolve = &lifecycle.IntentResolve{EnterpriseID: entID, Kind: lifecycle.SubjectSchema, Key: key}
	}
	if err := s.appdata.DatasetStore.SettleIndexes(ctx, entID, dsID, t.LogicalName, built, nil, resolve); err != nil {
		glog.Errorf("GetSchema: promote indexes ent=%s ds=%s table=%s: %v", entID, dsID, t.LogicalName, err)
		return
	}
	glog.Infof("GetSchema: promoted ent=%s ds=%s table=%s indexes=%v to READY", entID, dsID, t.LogicalName, built)
	markIndexesReady(t, built)
}

// markIndexesReady reflects a promotion in the listing the caller is about to see.
func markIndexesReady(t *dsstore.Table, names []string) {
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	for i := range t.Indexes {
		if set[t.Indexes[i].Name] {
			t.Indexes[i].Status = dsstore.SchemaReady
		}
	}
}
