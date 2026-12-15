package services

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/golang/glog"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The row-transport handlers (add-app-datastore §5).
//
// v1 ACCESS CONTROL IS THREE INDEPENDENT LAYERS and every request passes all of
// them; none substitutes for another, and there is deliberately no fourth per-row
// layer (design D7):
//
//  1. TENANCY — EnterpriseId from the verified credential and DatasetId from the
//     route, injected into every emitted statement by the compiler. Neither is ever
//     read from a request body: `resolve` below takes them from authctx and the
//     route only, so a body field naming either is simply ignored.
//  2. PERMISSION — datastore.data:read / :write, enforced by authorizemw from the
//     method→permission registry before this code runs.
//  3. SELECTOR — a dataset selector matching the route's DatasetId, enforced by the
//     selector interceptor, which fires on the presence of dataset_id.
//
// All three apply identically to every principal: a human on a JWT and an agent on
// an API key resolve to the same enterprise-scoped identity and pass the same
// checks, with no separate principal model.

// resolve performs the tenancy half: caller identity, dataset placement, and the
// dataset's catalog, which is what turns logical names into minted identifiers.
func (s *dataService) resolve(ctx context.Context, datasetID string) (*authctx.Identity, *dsstore.Placement, dsstore.Resolver, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, nil, nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if s.appdata.DatasetStore == nil || s.appdata.Config.Datastore == nil {
		return nil, nil, nil, status.Error(codes.FailedPrecondition, "The application datastore is not configured.")
	}
	if datasetID == "" {
		return nil, nil, nil, status.Error(codes.InvalidArgument, "The dataset_id field is missing.")
	}
	// PLACEMENT FIRST, THEN THE CATALOG — and these are deliberately NOT concurrent.
	//
	// They were, briefly. The two lookups are genuinely independent (the catalog is
	// keyed by (EnterpriseId, DatasetId) and does not need the resolved database), so
	// overlapping them shaved a control-plane round trip off the request. The catalog
	// cache takes that back, because it cannot look anything up without the dataset's
	// GENERATION and only the placement carries it (see dsstore.Placement.CreatedAt).
	//
	// The trade is small and was measured: the overlap only ever paid on a placement
	// cache MISS — on a hit there was nothing to overlap — and on that same miss path
	// the catalog has no generation to hit on either, so both orderings cost two reads.
	// In exchange the catalog read disappears entirely in steady state.
	//
	// Sequential also restores the error precedence for free: placement's refusal is
	// returned before the catalog is consulted at all, so a nonexistent or inactive
	// dataset no longer spends a wasted catalog read to say so.
	p, err := s.appdata.DatasetStore.Resolve(ctx, id.EnterpriseID, datasetID)
	if err != nil {
		return nil, nil, nil, datasetErr("data", id.EnterpriseID, err)
	}
	if p.Status != dsstore.StatusActive {
		return nil, nil, nil, status.Errorf(codes.FailedPrecondition, "The dataset is %s and cannot serve data.", p.Status)
	}
	tables, fromCache, err := s.appdata.DatasetStore.ListTablesCached(ctx, id.EnterpriseID, datasetID, p.CreatedAt)
	if err != nil {
		glog.Errorf("data: read catalog: ent=%s ds=%s: %v", id.EnterpriseID, datasetID, err)
		return nil, nil, nil, status.Error(codes.Internal, "Failed to read the dataset's schema.")
	}
	// A CONFIRMING resolver, not a plain one. The listing above is read at bounded
	// staleness OR served from this node's catalog cache, so either way it can be
	// missing a table or column the caller declared moments ago; the resolver is what
	// lets a refusal be re-checked authoritatively once before it is returned, instead
	// of reporting not-found for a completed write.
	//
	// fromCache is threaded through because it decides whether that re-check happens at
	// all on a deployment configured for strong reads. See dsstore.NewCatalog.
	return id, p, dsstore.NewCatalog(s.appdata.DatasetStore, id.EnterpriseID, datasetID, tables, p.CreatedAt, fromCache), nil
}

// CommitData applies structured row operations in one transaction.
func (s *dataService) CommitData(ctx context.Context, in *datastorepb.CommitDataRequest) (*datastorepb.CommitDataResponse, error) {
	id, placement, res, err := s.resolve(ctx, in.GetDatasetId())
	if err != nil {
		return nil, err
	}
	ops := make([]dsstore.RowOp, 0, len(in.GetOperations()))
	for _, o := range in.GetOperations() {
		op, err := toRowOp(o)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		ops = append(ops, op)
	}
	receipt, err := s.appdata.DatasetStore.CommitData(ctx, placement.Database, id.EnterpriseID, in.GetDatasetId(),
		res, ops, in.GetRejectOnTruncation(), in.GetIdempotencyKey())
	if err != nil {
		return nil, dataErr("CommitData", id.EnterpriseID, err)
	}
	resp := &datastorepb.CommitDataResponse{
		CommitTimestamp: timestamppb.New(receipt.CommitTimestamp),
		RowsByTable:     receipt.RowsByTable,
	}
	for _, tr := range receipt.Truncations {
		rep := &datastorepb.TruncationReport{
			Table:      tr.Table,
			Column:     tr.Column,
			TokenCount: tr.TokenCount,
			PrimaryKey: map[string]*datastorepb.Value{},
		}
		for k, v := range tr.PrimaryKey {
			if pv, err := toProtoValue(v); err == nil {
				rep.PrimaryKey[k] = pv
			}
		}
		resp.Truncations = append(resp.Truncations, rep)
	}
	return resp, nil
}

// toProtoValue converts a native Go value back to its typed proto form, for the
// primary key echoed on a truncation report.
func toProtoValue(v any) (*datastorepb.Value, error) {
	switch x := v.(type) {
	case nil:
		return &datastorepb.Value{Kind: &datastorepb.Value_NullValue{NullValue: true}}, nil
	case string:
		return &datastorepb.Value{Kind: &datastorepb.Value_StringValue{StringValue: x}}, nil
	case int64:
		return &datastorepb.Value{Kind: &datastorepb.Value_Int64Value{Int64Value: x}}, nil
	case float64:
		return &datastorepb.Value{Kind: &datastorepb.Value_Float64Value{Float64Value: x}}, nil
	case bool:
		return &datastorepb.Value{Kind: &datastorepb.Value_BoolValue{BoolValue: x}}, nil
	case time.Time:
		return &datastorepb.Value{Kind: &datastorepb.Value_TimestampValue{TimestampValue: timestamppb.New(x)}}, nil
	case []byte:
		return &datastorepb.Value{Kind: &datastorepb.Value_BytesValue{BytesValue: x}}, nil
	default:
		return nil, fmt.Errorf("unsupported key type %T", v)
	}
}

// errNoSnapshot reports that the instant a query's leading section read at could
// not be established, so no later section can be pinned to it.
var errNoSnapshot = errors.New("the read snapshot could not be established")

// readSnapshot hands out the timestamp bound for each successive read of ONE
// query, so every section observes ONE instant.
//
// The leading read gets the caller's bound verbatim. Every read after it is
// pinned to spanner.ReadTimestamp of the instant that leading read resolved to.
// That is the only mechanism which holds in every mode: Spanner permits BOUNDED
// staleness solely on single-use read-only transactions, so the sections cannot
// share one multi-use transaction the way the memory plane's do. Two independent
// single-use reads land on two instants — even under exact staleness, where
// `now - d` is resolved per read — which is what made this query's own
// read_timestamp describe only half of its answer.
//
// It is a type rather than an `if` between the two present sections because
// add-app-datastore-graph adds a third to this same envelope: a third section
// takes its bound from here and inherits the pin, where pairwise threading would
// reintroduce the skew the day it lands.
type readSnapshot struct {
	bound dsstore.ReadStaleness

	// observed records that a read has already been handed a bound, and pinned
	// the instant it resolved to. observed without pinned is the case where a
	// read happened but reported no instant.
	observed bool
	pinned   time.Time
}

// next returns the timestamp bound for the next read of this query. It fails,
// rather than returning an unpinned bound, once a read has happened but reported
// no instant: a caller cannot tell silently skewed sections from a consistent
// result, so the platform must not hand them the former as the latter.
func (r *readSnapshot) next() (dsstore.ReadStaleness, error) {
	if !r.observed {
		return r.bound, nil
	}
	if r.pinned.IsZero() {
		return dsstore.ReadStaleness{}, errNoSnapshot
	}
	return dsstore.ReadTimestamp(r.pinned), nil
}

// observe records the instant a read resolved to. Only the leading read's instant
// is retained — it is the one every later read is pinned to.
func (r *readSnapshot) observe(ts time.Time) {
	r.observed = true
	if r.pinned.IsZero() && !ts.IsZero() {
		r.pinned = ts
	}
}

// instant is the timestamp every section of this query was evaluated at, or zero
// if none was established. It is what the response reports.
func (r *readSnapshot) instant() time.Time { return r.pinned }

// QueryData evaluates a structured query at one snapshot.
func (s *dataService) QueryData(ctx context.Context, in *datastorepb.QueryDataRequest) (*datastorepb.QueryDataResponse, error) {
	// Query admission (add-free-tier, design D6b), before the dataset is resolved.
	if err := s.appdata.QueryGate.Admit(ctx, 1); err != nil {
		return nil, err
	}
	id, placement, res, err := s.resolve(ctx, in.GetDatasetId())
	if err != nil {
		return nil, err
	}
	if in.GetRelational() == nil && in.GetVector() == nil {
		return nil, status.Error(codes.InvalidArgument, "At least one query section must be supplied.")
	}
	if in.GetStaleness() != nil && !s.appdata.StorageCapabilities().PhysicalTimeTravel {
		return nil, status.Error(codes.Unimplemented, "Read staleness bounds are not supported by the active storage backend.")
	}
	bound, err := toStaleness(in.GetStaleness(), time.Now())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	// Every section's read is issued through this, so all of them observe one
	// instant and the response's read_timestamp describes the whole query.
	snap := &readSnapshot{bound: bound}

	// The VECTOR section, which leads when present.
	var vectorResult *datastorepb.VectorResult
	if vs := in.GetVector(); vs != nil {
		vq, err := toVectorQuery(vs)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
		vq.Limit = clampQueryLimit(ctx, vq.Limit)
		vb, err := snap.next()
		if err != nil {
			return nil, snapshotErr("QueryData", id.EnterpriseID, err)
		}
		matches, ts, err := s.appdata.DatasetStore.VectorSearch(ctx, placement.Database, id.EnterpriseID, in.GetDatasetId(),
			res, vq, s.modelWidth(placement), vb)
		if err != nil {
			return nil, dataErr("QueryData", id.EnterpriseID, err)
		}
		snap.observe(ts)
		vectorResult = &datastorepb.VectorResult{}
		for _, m := range matches {
			pr, perr := toProtoRow(m.Row)
			if perr != nil {
				glog.Errorf("QueryData: encode vector row: ent=%s: %v", id.EnterpriseID, perr)
				return nil, status.Error(codes.Internal, "A result row could not be encoded.")
			}
			vectorResult.Matches = append(vectorResult.Matches, &datastorepb.VectorMatch{Row: pr, Distance: m.Distance})
		}
	}
	rel := in.GetRelational()
	if rel == nil {
		resp := &datastorepb.QueryDataResponse{Vector: vectorResult}
		if inst := snap.instant(); !inst.IsZero() {
			resp.ReadTimestamp = timestamppb.New(inst)
		}
		return resp, nil
	}
	q, err := toQuery(rel)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	// The query's resolved ordering, which is also its paging key
	// (fix-keyset-order-agreement D1). Resolved BEFORE the read, because rebuilding a
	// continuation needs each term's declared type (decoded as whatever JSON produced,
	// an INT64 comes back float64 and cannot represent every value it was minted
	// from) and the query shape the token must have been minted for. This resolution
	// happens BEFORE the store's own compile, so it is its own seam: a miss here would
	// return not-found without the store ever getting the chance to confirm it.
	// Confirmed once, exactly like the compile sites.
	ord, oerr := dsstore.ResolveOrdering(res, q)
	if oerr != nil && dsstore.ConfirmMiss(ctx, res, oerr) {
		ord, oerr = dsstore.ResolveOrdering(res, q)
	}
	if oerr != nil {
		return nil, dataErr("QueryData", id.EnterpriseID, oerr)
	}
	if tok := rel.GetPageToken(); tok != "" {
		if err := resumeAt(q, tok, ord); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%v", err)
		}
	}
	// The tier's parameter-class ceiling. Clamped rather than refused: asking for
	// more rows than the plan allows is served short, not rejected. One row beyond
	// the limit is fetched so exhaustion is distinguishable from a full page.
	q.Limit = clampQueryLimit(ctx, q.Limit)
	q.Limit++

	// Pinned to the vector section's instant when that section led, so the two
	// halves cannot disagree about what was committed between them.
	rb, err := snap.next()
	if err != nil {
		return nil, snapshotErr("QueryData", id.EnterpriseID, err)
	}
	rows, readTS, err := s.appdata.DatasetStore.QueryData(ctx, placement.Database, id.EnterpriseID, in.GetDatasetId(), res, q, rb)
	if err != nil {
		return nil, dataErr("QueryData", id.EnterpriseID, err)
	}
	snap.observe(readTS)
	// Trim the probe row and mint the continuation from the last row actually
	// served, so a token always points at a row the caller received.
	next := ""
	if int64(len(rows)) >= q.Limit {
		rows = rows[:q.Limit-1]
		if len(rows) > 0 {
			tok, cerr := encodeCursor(rows[len(rows)-1], ord)
			if cerr != nil {
				// NEVER an empty token (fix-query-projection D2). An absent token means
				// EXHAUSTED, so serving this page without one would present a partial
				// enumeration as a complete one — the same defect an uninterpretable
				// caller-supplied token is already refused for.
				return nil, cursorErr("QueryData", id.EnterpriseID, cerr)
			}
			next = tok
		}
	}
	// The paging key is the platform's mechanism, not part of the caller's contract,
	// so it comes off every row before the response is built. Stripped AFTER minting,
	// and after the trim, so what is removed is removed from exactly the rows served.
	stripKeysetColumns(rows)
	out := make([]*datastorepb.Row, 0, len(rows))
	for _, r := range rows {
		pr, err := toProtoRow(r)
		if err != nil {
			glog.Errorf("QueryData: encode row: ent=%s: %v", id.EnterpriseID, err)
			return nil, status.Error(codes.Internal, "A result row could not be encoded.")
		}
		out = append(out, pr)
	}
	resp := &datastorepb.QueryDataResponse{
		Relational:    &datastorepb.RelationalResult{Rows: out},
		Vector:        vectorResult,
		NextPageToken: next,
	}
	if inst := snap.instant(); !inst.IsZero() {
		resp.ReadTimestamp = timestamppb.New(inst)
	}
	return resp, nil
}

// snapshotErr maps a failure to establish the query's one instant. It is neither
// the caller's error nor a backend condition known to be transient, and the
// message names no internals.
func snapshotErr(op, entID string, err error) error {
	glog.Errorf("%s: ent=%s: %v", op, entID, err)
	return status.Error(codes.Internal, "The query's read snapshot could not be established.")
}

// cursorErr maps a failure to mint a continuation token.
//
// It is Internal because the caller cannot have caused it: the paging key is
// projected from the catalog by the compiler, so a row that reaches here without one
// is a platform defect, not a request the caller could have written differently.
// What matters is that it is an ERROR AT ALL — the failure it replaces was silently
// swallowed into an empty token, which the caller would have read as exhaustion.
func cursorErr(op, entID string, err error) error {
	glog.Errorf("%s: mint continuation: ent=%s: %v", op, entID, err)
	return status.Error(codes.Internal, "The continuation token for this page could not be produced.")
}

// stripKeysetColumns removes the aliased paging-key columns the compiler projected,
// so a caller receives exactly the columns it asked for and cannot come to depend on
// a key column it projected around.
//
// Removal is by the SAME minting function that produced the aliases
// (dsstore.KeysetColumn), so there is one owner of what the set is. It cannot
// remove a caller's column: the managed namespace is closed to logical names.
//
// The compiler projects one alias per ordering term, contiguously from 0, so the set
// is read off the row itself rather than recomputed: there is no second derivation
// of the ordering here to disagree with the compile's, and an ordering wider than
// the root key (a caller's sort column, a fan-out join's key) is stripped like any
// other.
func stripKeysetColumns(rows []map[string]dsstore.ColumnValue) {
	for _, r := range rows {
		for i := 0; ; i++ {
			k := dsstore.KeysetColumn(i)
			if _, ok := r[k]; !ok {
				break
			}
			delete(r, k)
		}
	}
}

// clampQueryLimit bounds a requested row count by the tier's ceiling, reusing the
// same clamp helper the memory query uses so the two surfaces cannot drift on what
// "served short" means.
func clampQueryLimit(ctx context.Context, requested int64) int64 {
	const defaultLimit = 100
	if requested <= 0 {
		requested = defaultLimit
	}
	st, ok := entitlements.From(ctx)
	if !ok {
		return requested
	}
	return entitlements.ClampParam(entitlements.LimitDataQueryResults, st.Tier, requested, st.Ent().MaxDataQueryResults)
}

// datasetReadWindow is how far back a dataset read may be pinned or staled.
//
// Spanner's version_retention_period governs the real limit. This platform never
// sets it — no DDL, migration, config, or deployment manifest names it — so it is
// Spanner's ONE-HOUR DEFAULT on every data-plane database by construction. This
// constant therefore sits BELOW that hour rather than at it, for two reasons: the
// window keeps sliding while a request is served, so a bound judged legal at the
// edge can fall outside it by the time the read executes; and the headroom is what
// gives a page walk pinned to its first page's timestamp a usable lifetime, which
// is the difference between one clean refusal up front and a failure partway
// through an enumeration.
//
// IF THE RETENTION PERIOD IS EVER CHANGED, THIS CONSTANT MOVES WITH THAT DDL.
// Erring low only refuses reads Spanner might have served — visible and
// correctable. Erring high relays a storage error the caller cannot act on.
const datasetReadWindow = 50 * time.Minute

// datasetReadSkew is the whole tolerance for a read timestamp in the future: it
// exists for clock skew between a caller and the platform, nothing more. The
// documented usage — pin to a timestamp a previous response reported — always
// yields an instant already past, so this should never be load-bearing.
const datasetReadSkew = 5 * time.Second

// toStaleness maps the request's read-staleness choice to a Spanner bound. Absent
// means a strong, externally consistent read — the default, and the right one
// unless latency demands otherwise.
//
// The choice is judged HERE, against the window the platform can actually serve,
// so a bound outside it is refused as an invalid argument naming that window
// rather than relayed as a Spanner storage error naming internals the caller can
// neither act on nor distinguish from a genuine backend fault. now is a parameter
// so the judgement is testable without a clock.
func toStaleness(s *datastorepb.ReadStaleness, now time.Time) (dsstore.ReadStaleness, error) {
	if s == nil {
		return dsstore.StrongRead(), nil
	}
	switch m := s.GetMode().(type) {
	case *datastorepb.ReadStaleness_MaxStaleness:
		d := m.MaxStaleness.AsDuration()
		if err := checkStalenessOffset(d); err != nil {
			return dsstore.ReadStaleness{}, err
		}
		return dsstore.MaxStaleness(d), nil
	case *datastorepb.ReadStaleness_ExactStaleness:
		d := m.ExactStaleness.AsDuration()
		if err := checkStalenessOffset(d); err != nil {
			return dsstore.ReadStaleness{}, err
		}
		return dsstore.ExactStaleness(d), nil
	case *datastorepb.ReadStaleness_ReadTimestamp:
		t := m.ReadTimestamp.AsTime()
		if t.Before(now.Add(-datasetReadWindow)) {
			return dsstore.ReadStaleness{}, fmt.Errorf("read_timestamp is older than the %v a dataset read can reach back; pin to an instant within that window", datasetReadWindow)
		}
		if t.After(now.Add(datasetReadSkew)) {
			return dsstore.ReadStaleness{}, fmt.Errorf("read_timestamp is in the future; a read can only be pinned to an instant that has already passed")
		}
		return dsstore.ReadTimestamp(t), nil
	default:
		return dsstore.ReadStaleness{}, fmt.Errorf("staleness is set but names no mode")
	}
}

// checkStalenessOffset judges a staleness duration against the servable window.
// Zero keeps its own meaning — a legal bound, and not this change's business to
// redefine as either a refusal or a strong read.
func checkStalenessOffset(d time.Duration) error {
	if d < 0 {
		return fmt.Errorf("staleness must not be negative")
	}
	if d > datasetReadWindow {
		return fmt.Errorf("staleness of %v exceeds the %v a dataset read can reach back", d, datasetReadWindow)
	}
	return nil
}

// modelWidth is the embedding width registered for the dataset's location, or
// zero when no model is registered.
func (s *dataService) modelWidth(p *dsstore.Placement) int64 {
	// Shared with PlatformService.ListLocations, which publishes this same number as
	// the width a managed vector column must declare. The constraint announced and
	// the constraint enforced are one resolution, not two that agree by inspection.
	return managedEmbeddingWidth(s.appdata.Config.Datastore.Locations[p.Location])
}

// toVectorQuery converts the proto vector section to the compiler's form.
func toVectorQuery(v *datastorepb.VectorQuery) (*dsstore.VectorQuery, error) {
	vq := &dsstore.VectorQuery{
		Table:     v.GetTable(),
		Column:    v.GetColumn(),
		QueryText: v.GetQueryText(),
		Select:    v.GetSelect(),
		Limit:     int64(v.GetLimit()),
		Embedding: v.GetEmbedding().GetValues(),
	}
	if vq.Table == "" || vq.Column == "" {
		return nil, fmt.Errorf("the vector section must name a table and a column")
	}
	for _, p := range v.GetWhere() {
		pred, err := toPredicate(p)
		if err != nil {
			return nil, err
		}
		vq.Where = append(vq.Where, pred)
	}
	return vq, nil
}

// toQuery converts the proto relational section to the compiler's form.
func toQuery(r *datastorepb.RelationalQuery) (*dsstore.Query, error) {
	q := &dsstore.Query{
		Table:  r.GetTable(),
		Select: r.GetSelect(),
		Limit:  int64(r.GetLimit()),
	}
	if q.Table == "" {
		return nil, fmt.Errorf("the relational section names no table")
	}
	for _, p := range r.GetWhere() {
		pred, err := toPredicate(p)
		if err != nil {
			return nil, err
		}
		q.Where = append(q.Where, pred)
	}
	for _, j := range r.GetJoins() {
		join := dsstore.Join{
			Table:       j.GetTable(),
			RightColumn: j.GetRightColumn(),
			LeftOuter:   j.GetType() == datastorepb.JoinType_JOIN_TYPE_LEFT,
		}
		// The left side may name a table already in the query; an unqualified name
		// means the root.
		lt, lc := splitQualifiedName(j.GetLeftColumn())
		join.Left.Table, join.Left.Column = lt, lc
		q.Joins = append(q.Joins, join)
	}
	for _, o := range r.GetOrderBy() {
		t, c := splitQualifiedName(o.GetColumn())
		q.OrderBy = append(q.OrderBy, dsstore.OrderBy{Table: t, Column: c, Descending: o.GetDescending()})
	}
	// The continuation is decoded by the CALLER of toQuery, not here: rebuilding
	// the key needs the ordering's declared types, and the catalog lookup that
	// supplies them is the handler's. See resumeAt.
	return q, nil
}

// resumeAt rebuilds a query's continuation key from an opaque token, decoded
// against the query's resolved ordering.
//
// Refused rather than silently restarting: a silent restart hands a caller walking
// to exhaustion a partial listing that looks complete. A token from a different
// query shape gets its own message because the caller can act on it, but neither
// message names anything the caller did not supply.
func resumeAt(q *dsstore.Query, tok string, ord *dsstore.Ordering) error {
	after, err := decodeCursor(tok, ord)
	switch {
	case errors.Is(err, errCursorShape):
		return fmt.Errorf("invalid page_token: it was issued for a query with a different order_by or joins; supply it only with the query that produced it, or restart the walk without one")
	case errors.Is(err, errCursorLegacyShape):
		return fmt.Errorf("invalid page_token: it was issued by an earlier release whose continuation cannot resume a walk with this order_by or joins; restart the walk without one")
	case err != nil:
		return fmt.Errorf("invalid page_token")
	}
	q.After = after
	return nil
}

func toPredicate(p *datastorepb.Predicate) (dsstore.Predicate, error) {
	var zero dsstore.Predicate
	op, ok := operatorOf(p.GetOperator())
	if !ok {
		return zero, fmt.Errorf("predicate on %q uses an unsupported operator", p.GetColumn())
	}
	v, err := fromProtoValue(p.GetValue())
	if err != nil {
		return zero, fmt.Errorf("predicate on %q: %v", p.GetColumn(), err)
	}
	t, c := splitQualifiedName(p.GetColumn())
	return dsstore.Predicate{Table: t, Column: c, Op: op, Value: v}, nil
}

// operatorOf maps the proto operator to the compiler's closed set. An operator the
// proto adds later but the compiler does not implement is refused rather than
// defaulted to equality.
func operatorOf(o datastorepb.Predicate_Operator) (dsstore.Operator, bool) {
	switch o {
	case datastorepb.Predicate_OPERATOR_UNSPECIFIED, datastorepb.Predicate_OPERATOR_EQUALS:
		return dsstore.OpEquals, true
	case datastorepb.Predicate_OPERATOR_LESS_THAN:
		return dsstore.OpLessThan, true
	case datastorepb.Predicate_OPERATOR_LESS_THAN_OR_EQUAL:
		return dsstore.OpLessThanOrEqual, true
	case datastorepb.Predicate_OPERATOR_GREATER_THAN:
		return dsstore.OpGreaterThan, true
	case datastorepb.Predicate_OPERATOR_GREATER_THAN_OR_EQUAL:
		return dsstore.OpGreaterThanOrEqual, true
	default:
		return "", false
	}
}

func toRowOp(o *datastorepb.RowOperation) (dsstore.RowOp, error) {
	var zero dsstore.RowOp
	op := dsstore.RowOp{Table: o.GetTable(), Row: map[string]any{}, AllRows: o.GetAllRows()}
	switch o.GetType() {
	case datastorepb.OperationType_OPERATION_TYPE_INSERT:
		op.Type = dsstore.OpInsert
	case datastorepb.OperationType_OPERATION_TYPE_UPSERT:
		op.Type = dsstore.OpUpsert
	case datastorepb.OperationType_OPERATION_TYPE_UPDATE:
		op.Type = dsstore.OpUpdate
	case datastorepb.OperationType_OPERATION_TYPE_DELETE:
		op.Type = dsstore.OpDelete
	default:
		return zero, fmt.Errorf("operation on %q names no type", o.GetTable())
	}
	for name, v := range o.GetRow().GetColumns() {
		val, err := fromProtoValue(v)
		if err != nil {
			return zero, fmt.Errorf("table %q column %q: %v", o.GetTable(), name, err)
		}
		op.Row[name] = val
	}
	for _, p := range o.GetWhere() {
		pred, err := toPredicate(p)
		if err != nil {
			return zero, err
		}
		op.Where = append(op.Where, pred)
	}
	expect, err := toExpectation(o.GetExpect())
	if err != nil {
		return zero, fmt.Errorf("table %q: %v", o.GetTable(), err)
	}
	op.Expect = expect
	for name, e := range o.GetSetExpressions() {
		expr, err := toColumnExpression(e)
		if err != nil {
			return zero, fmt.Errorf("table %q column %q: %v", o.GetTable(), name, err)
		}
		if op.SetExpressions == nil {
			op.SetExpressions = map[string]dsstore.ColumnExpression{}
		}
		op.SetExpressions[name] = expr
	}
	return op, nil
}

// toColumnExpression translates one wire expression. Every rule about WHICH column
// may be a target belongs to dsstore.validateRowOp, which enforces it identically
// for the literal map - this converts, and refuses only what cannot be converted.
func toColumnExpression(e *datastorepb.ColumnExpression) (dsstore.ColumnExpression, error) {
	var zero dsstore.ColumnExpression
	if e == nil {
		return zero, errors.New("expression is empty")
	}
	var op dsstore.ExprOp
	switch e.GetOperator() {
	case datastorepb.ColumnExpression_OPERATOR_ADD:
		op = dsstore.ExprAdd
	case datastorepb.ColumnExpression_OPERATOR_SUBTRACT:
		op = dsstore.ExprSubtract
	default:
		// Never defaulted to ADD. Guessing the operator would store a number the
		// caller cannot re-derive from what they sent.
		return zero, errors.New("expression names no operator")
	}
	operand, err := fromProtoValue(e.GetOperand())
	if err != nil {
		return zero, err
	}
	return dsstore.ColumnExpression{Column: e.GetColumn(), Operator: op, Operand: operand}, nil
}

// toExpectation converts the proto precondition to the store's form.
//
// The oneof is read through the wrapper type rather than through GetExactly,
// because a message carrying `exactly: 0` and a message carrying nothing both
// answer 0 to that accessor — and exactly-zero is assert-absence, one of the
// conditions this field exists to make expressible. Reading the branch is what
// keeps the presence the message shape was chosen for.
//
// WHERE the expectation may appear is not decided here: the store refuses a
// misplaced one before it opens a transaction, alongside the rest of the
// pre-transaction validation, so there is one place that answers the question.
func toExpectation(x *datastorepb.RowExpectation) (*dsstore.RowExpectation, error) {
	if x == nil {
		return nil, nil
	}
	switch k := x.GetKind().(type) {
	case *datastorepb.RowExpectation_Exactly:
		return &dsstore.RowExpectation{Kind: dsstore.ExpectExactly, Count: k.Exactly}, nil
	case *datastorepb.RowExpectation_AtLeastOne:
		if !k.AtLeastOne {
			// `at_least_one: false` states no condition. Treated as no precondition
			// rather than as "affect no rows", which is what `exactly: 0` says and
			// which a caller who meant it would have written.
			return nil, nil
		}
		return &dsstore.RowExpectation{Kind: dsstore.ExpectAtLeastOne}, nil
	default:
		// An empty RowExpectation is a caller who set the field and said nothing in
		// it. Refused rather than read as no precondition: the difference between
		// "no condition" and "a condition I failed to state" is exactly what a
		// caller cannot recover from a silent acceptance.
		return nil, fmt.Errorf("expect names no kind")
	}
}

// fromProtoValue converts a typed proto value to its Spanner-bindable Go form.
// An unset value is an error rather than a silent NULL: "I did not set this" and
// "write NULL here" are different intentions and the proto distinguishes them.
func fromProtoValue(v *datastorepb.Value) (any, error) {
	if v == nil {
		return nil, fmt.Errorf("no value supplied")
	}
	switch k := v.GetKind().(type) {
	case *datastorepb.Value_NullValue:
		return nil, nil
	case *datastorepb.Value_StringValue:
		return k.StringValue, nil
	case *datastorepb.Value_Int64Value:
		return k.Int64Value, nil
	case *datastorepb.Value_Float64Value:
		return k.Float64Value, nil
	case *datastorepb.Value_BoolValue:
		return k.BoolValue, nil
	case *datastorepb.Value_TimestampValue:
		return k.TimestampValue.AsTime(), nil
	case *datastorepb.Value_DateValue:
		return k.DateValue, nil
	case *datastorepb.Value_BytesValue:
		return k.BytesValue, nil
	case *datastorepb.Value_JsonValue:
		return dsstore.JSONValue(k.JsonValue), nil
	case *datastorepb.Value_VectorValue:
		return k.VectorValue.GetValues(), nil
	default:
		return nil, fmt.Errorf("value names no kind")
	}
}

// toProtoRow converts a backend-neutral result row to its proto form.
func toProtoRow(m map[string]dsstore.ColumnValue) (*datastorepb.Row, error) {
	out := &datastorepb.Row{Columns: map[string]*datastorepb.Value{}}
	for name, cv := range m {
		v, err := columnValueToProto(cv)
		if err != nil {
			return nil, fmt.Errorf("column %q: %w", name, err)
		}
		out.Columns[name] = v
	}
	return out, nil
}

// columnValueToProto converts one decoded dsstore.ColumnValue into the typed
// proto value.
func columnValueToProto(cv dsstore.ColumnValue) (*datastorepb.Value, error) {
	if cv.Type == "" {
		return nil, fmt.Errorf("result value carries no type")
	}
	if cv.Null {
		switch cv.Type {
		case dsstore.TypeString, dsstore.TypeInt64, dsstore.TypeFloat64, dsstore.TypeBool,
			dsstore.TypeTimestamp, dsstore.TypeDate, dsstore.TypeBytes, dsstore.TypeJSON, dsstore.TypeVector:
			return &datastorepb.Value{Kind: &datastorepb.Value_NullValue{NullValue: true}}, nil
		default:
			return nil, fmt.Errorf("unsupported result type %s", cv.Type)
		}
	}
	switch cv.Type {
	case dsstore.TypeString:
		return &datastorepb.Value{Kind: &datastorepb.Value_StringValue{StringValue: cv.String}}, nil
	case dsstore.TypeInt64:
		return &datastorepb.Value{Kind: &datastorepb.Value_Int64Value{Int64Value: cv.Int64}}, nil
	case dsstore.TypeFloat64:
		return &datastorepb.Value{Kind: &datastorepb.Value_Float64Value{Float64Value: cv.Float64}}, nil
	case dsstore.TypeBool:
		return &datastorepb.Value{Kind: &datastorepb.Value_BoolValue{BoolValue: cv.Bool}}, nil
	case dsstore.TypeTimestamp:
		return &datastorepb.Value{Kind: &datastorepb.Value_TimestampValue{TimestampValue: timestamppb.New(cv.Timestamp)}}, nil
	case dsstore.TypeDate:
		return &datastorepb.Value{Kind: &datastorepb.Value_DateValue{DateValue: cv.Date}}, nil
	case dsstore.TypeBytes:
		return &datastorepb.Value{Kind: &datastorepb.Value_BytesValue{BytesValue: cv.Bytes}}, nil
	case dsstore.TypeJSON:
		return &datastorepb.Value{Kind: &datastorepb.Value_JsonValue{JsonValue: cv.JSON}}, nil
	case dsstore.TypeVector:
		return &datastorepb.Value{Kind: &datastorepb.Value_VectorValue{VectorValue: &datastorepb.VectorValue{Values: cv.Vector}}}, nil
	default:
		return nil, fmt.Errorf("unsupported result type %s", cv.Type)
	}
}

// cursor is the opaque keyset continuation: the last served row's value for each
// term of the query's resolved ordering. It is OPAQUE to the caller and untrusted on
// the way back in: decoding only ever produces values bound into an additional
// predicate, never anything that could widen the clamp.
//
// Shape is the ordering's fingerprint (fix-keyset-order-agreement D5). It is its own
// field beside Key, not folded into it, so that a build without it still decodes a
// new token: encoding/json ignores a field it does not know, so on rollback a token
// minted under the root key alone resumes exactly as one minted by that build would.
// A token with no Shape was minted before the binding existed; see decodeCursor.
type cursor struct {
	Key   []any  `json:"k"`
	Shape string `json:"f,omitempty"`
}

// errCursorShape / errCursorLegacyShape are decodeCursor's two refusals of a token
// for the query it was supplied with, distinguished so resumeAt can say which.
var (
	errCursorShape       = errors.New("cursor was minted for a different ordering or join list")
	errCursorLegacyShape = errors.New("cursor predates the shape binding and the ordering is not the root key")
)

// encodeCursor mints the continuation from the PAGING ALIASES the compiler
// projects, not from the caller's own result columns.
//
// That indirection is the fix (fix-query-projection D1). Reading the key under its
// own name meant reading whatever the caller had chosen to project, so a projection
// omitting a key column could not mint a token at all, and the arity check on the
// way back in would not catch it, because no token was produced to check.
//
// One value per ordering term, read from KeysetColumn(i) for term i, which is the
// alias the compiler projected that term under. A NULL travels as JSON null.
func encodeCursor(row map[string]dsstore.ColumnValue, ord *dsstore.Ordering) (string, error) {
	c := cursor{Shape: ord.Fingerprint()}
	for i, term := range ord.Terms {
		cv, ok := row[dsstore.KeysetColumn(i)]
		if !ok {
			return "", fmt.Errorf("paging value for ordering term %q.%q missing from the result", term.Table, term.Column.Name)
		}
		v, err := columnValueToProto(cv)
		if err != nil {
			return "", err
		}
		native, err := fromProtoValue(v)
		if err != nil {
			return "", err
		}
		c.Key = append(c.Key, native)
	}
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// decodeCursor rebuilds the continuation key from an opaque token, decoded
// against the DECLARED types of the query's ordering terms rather than against
// whatever json.Unmarshal produced (add-commit-preconditions D7).
//
// The token must have been minted for this query's shape (fix-keyset-order-agreement
// D5): one whose fingerprint differs is refused, because its values are positional
// against an ordering the server no longer has, and would be compared against
// unrelated columns. A token with NO fingerprint was minted by the build before the
// binding, when every cursor carried the root key alone. Its values are a correct
// position in exactly one shape, an ordering that is the root key ascending in
// declared order, so it is accepted there (and decoded exactly as that build did) and
// refused under any other, where resuming it is the wrong-rows defect itself.
//
// Untyped, every number in a key came back float64, and the compiler bound that
// float64 against a column of the declared type. GoogleSQL coerces, so an
// ordinary walk resumed correctly — but float64 has 53 bits of mantissa, so an
// INT64 key above 2^53 resumed at a NEIGHBOURING value and silently skipped or
// repeated rows at the tail of an enumeration. Nothing in the response
// distinguished a walk that resumed correctly from one that resumed one row off.
//
// The FORMAT is unchanged, deliberately: the token is still base64(json({"k":…})),
// so a token minted before this decodes after it. Encoding the key as typed proto
// values would be cleaner and self-describing, and was rejected for now because it
// changes the wire bytes — and decodeCursor's refusal is indistinguishable from a
// corrupt token, so an in-flight walk would break on deploy with an unexplainable
// `invalid page_token`. json.Number preserves the literal, which gets exactness
// without a flag day.
func decodeCursor(tok string, ord *dsstore.Ordering) ([]any, error) {
	b, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return nil, err
	}
	var c cursor
	dec := json.NewDecoder(bytes.NewReader(b))
	// The literal, not a float64 approximation of it. This is the whole fix.
	dec.UseNumber()
	if err := dec.Decode(&c); err != nil {
		return nil, err
	}
	if len(c.Key) == 0 {
		return nil, fmt.Errorf("cursor carries no key")
	}
	switch {
	case c.Shape == "" && !ord.IsRootKey():
		return nil, errCursorLegacyShape
	case c.Shape != "" && c.Shape != ord.Fingerprint():
		return nil, errCursorShape
	}
	// Arity is checked HERE as well as in the compiler, because a key of the wrong
	// length cannot be typed at all: there is no term to type its extra or missing
	// element against.
	if len(c.Key) != len(ord.Terms) {
		return nil, fmt.Errorf("cursor carries %d values, but the ordering has %d terms", len(c.Key), len(ord.Terms))
	}
	out := make([]any, len(c.Key))
	for i, term := range ord.Terms {
		if c.Key[i] == nil {
			// A NULL is a position only for a term that can hold one; for any other it
			// is not a value this walk minted.
			if !term.Nullable {
				return nil, fmt.Errorf("cursor value %d is NULL for a term that cannot hold NULL", i)
			}
			continue
		}
		v, err := keyValue(c.Key[i], term.Column)
		if err != nil {
			return nil, fmt.Errorf("cursor value for %q.%q: %w", term.Table, term.Column.Name, err)
		}
		out[i] = v
	}
	return out, nil
}

// keyValue converts one decoded cursor element to the Go value its declared
// column type binds as.
//
// A mismatch is an error rather than a best-effort coercion. The token is opaque
// and untrusted on the way back in, and a value that cannot be typed against its
// column is not a key this walk ever minted — resuming from a guess at what it
// meant is how an enumeration silently restarts.
func keyValue(raw any, c dsstore.ColumnDecl) (any, error) {
	num, isNum := raw.(json.Number)
	switch c.Type {
	case dsstore.TypeString, dsstore.TypeDate:
		// DATE travels as its ISO-8601 string, which is the form the compiler binds.
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("want a string for a %s column, got %T", c.Type, raw)
		}
		return s, nil
	case dsstore.TypeInt64:
		if !isNum {
			return nil, fmt.Errorf("want a number for an INT64 column, got %T", raw)
		}
		// ParseInt over the literal: exact for every int64, and an error rather than
		// a rounding for a fractional or out-of-range value.
		n, err := num.Int64()
		if err != nil {
			return nil, fmt.Errorf("%q is not an INT64 value", num.String())
		}
		return n, nil
	case dsstore.TypeFloat64:
		if !isNum {
			return nil, fmt.Errorf("want a number for a FLOAT64 column, got %T", raw)
		}
		f, err := num.Float64()
		if err != nil {
			return nil, fmt.Errorf("%q is not a FLOAT64 value", num.String())
		}
		return f, nil
	case dsstore.TypeBool:
		b, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("want a boolean for a BOOL column, got %T", raw)
		}
		return b, nil
	case dsstore.TypeTimestamp:
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("want a timestamp string for a TIMESTAMP column, got %T", raw)
		}
		ts, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return nil, fmt.Errorf("%q is not an RFC-3339 timestamp", s)
		}
		return ts, nil
	case dsstore.TypeBytes:
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("want a base64 string for a BYTES column, got %T", raw)
		}
		// encoding/json renders []byte with standard base64, so it is read back the
		// same way.
		by, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return nil, fmt.Errorf("not a base64 BYTES value")
		}
		return by, nil
	default:
		// VECTOR and JSON cannot be primary-key columns, so reaching here means the
		// catalog and this switch disagree — refused rather than passed through
		// untyped.
		return nil, fmt.Errorf("a %s column cannot carry a paging key", c.Type)
	}
}

func splitQualifiedName(s string) (table, column string) {
	for i := 0; i < len(s); i++ {
		if s[i] == '.' {
			return s[:i], s[i+1:]
		}
	}
	return "", s
}

// dataErr maps a transport error to a gRPC status.
func dataErr(op, enterpriseID string, err error) error {
	var pe *dsstore.PreconditionError
	var re *dsstore.RowExistsError
	switch {
	case errors.Is(err, dsstore.ErrTablePending):
		// FailedPrecondition, and deliberately NOT the NotFound below. The table is in
		// the caller's catalog — they declared it — and the two conditions have
		// different remedies: this one clears by waiting, not-found clears by declaring
		// the table. Reporting an in-flight declaration as a missing table sends a
		// caller to re-declare something that is already on its way, which the schema
		// path then correctly refuses as in-flight.
		//
		// The code is what carries the distinction programmatically, as the contract
		// requires; the text says which way to act on it.
		return status.Errorf(codes.FailedPrecondition,
			"%v. The declaration is still being applied — poll the dataset's schema until the table reports READY, then retry.", err)
	case errors.Is(err, dsstore.ErrUncatalogedTable), errors.Is(err, dsstore.ErrTableNotFound):
		return status.Errorf(codes.NotFound, "%v", err)
	case errors.Is(err, dsstore.ErrColumnNotFound), errors.Is(err, dsstore.ErrInvalidQuery),
		errors.Is(err, dsstore.ErrVectorRequired), errors.Is(err, dsstore.ErrInvalidIdempotencyKey):
		return status.Errorf(codes.InvalidArgument, "%v", err)
	case errors.Is(err, dsstore.ErrInvalidJSON):
		// InvalidArgument, not the default Internal: the document is refused the same
		// way on every attempt, and Internal tells a sender to retry it forever.
		return status.Errorf(codes.InvalidArgument, "%v. The whole commit was refused and nothing was written.", err)
	case errors.Is(err, dsstore.ErrArithmeticOverflow):
		// OutOfRange, and NOT the default Internal. The request was well-formed and the
		// platform is working correctly - a value simply hit its type's ceiling, which
		// is the caller's to resolve and impossible to act on if it arrives as "the
		// request could not be completed". Nothing was written, so there is no partial
		// state to reconcile before retrying with a smaller operand or a wider design.
		return status.Errorf(codes.OutOfRange, "%v. The whole commit was refused and nothing was written.", err)
	case errors.Is(err, dsstore.ErrIdempotencyKeyReused):
		// InvalidArgument, not AlreadyExists. The request is wrong relative to the
		// caller's OWN history and must be changed rather than resolved by looking up
		// what already exists, and the actionable instruction is the one thing the
		// status code cannot carry.
		return status.Errorf(codes.InvalidArgument,
			"%v. Mint a new idempotency key for a different set of operations, or resend the original request unchanged to receive its receipt.", err)
	case errors.As(err, &pe):
		return preconditionErr(op, enterpriseID, pe)
	case errors.As(err, &re):
		return rowExistsErr(op, enterpriseID, re)
	case errors.Is(err, dsstore.ErrTruncated):
		// FailedPrecondition, not InvalidArgument: the request was well-formed and
		// the caller's own policy refused the outcome. Retrying it unchanged will
		// fail again; splitting the content will not.
		return status.Errorf(codes.FailedPrecondition,
			"%v. Split the source content and re-commit, or unset reject_on_truncation to accept the shortened embedding.", err)
	default:
		glog.Errorf("%s: enterprise=%s: %v", op, enterpriseID, err)
		return status.Error(codes.Internal, "The request could not be completed.")
	}
}

// preconditionViolationType is the PreconditionFailure.Violation type that marks
// an unmet commit expectation. It is the machine-readable half of the contract:
// the STATUS CODE says "a condition you set was not met", and this says WHICH
// kind — because reject-on-truncation reports the same code on the same method,
// and a compare-and-set loop that retries on the code alone would spin forever on
// a truncated embedding.
const preconditionViolationType = "ROW_EXPECTATION_NOT_MET"

// preconditionErr renders an unmet expectation as FailedPrecondition carrying a
// google.rpc.PreconditionFailure.
//
// NOT codes.Aborted, and the distinction is not stylistic. ABORTED on this
// platform means "the transaction conflicted; replay it", and the Spanner client
// library retries it automatically. A precondition failure must never be
// replayed: an unchanged replay fails identically, and a replay after the
// contended row changed again succeeds against a state the caller never
// evaluated. That is a lost update produced by the error code alone.
//
// The detail names the operation by INDEX into the request's operation list and
// the table by its LOGICAL name — a minted physical identifier never leaves the
// platform, and neither does anything about a table outside the caller's dataset,
// since the index and the name both come from what the caller sent.
// rowExistsErr renders the caller's own duplicate primary key as AlreadyExists,
// the answer insert-if-absent depends on.
//
// The message is COMPOSED, never forwarded. The backend's text names the minted
// physical table and a key that begins with EnterpriseId and DatasetId, none of
// which may leave the platform, so it is logged for operators and the caller gets
// only the logical table and operation index the store could attribute. No error
// detail is attached: AlreadyExists is unique on CommitData (a resent key answers
// with its receipt, a reused key with InvalidArgument, an unmet expectation with
// FailedPrecondition), so the code alone identifies the condition.
func rowExistsErr(op, enterpriseID string, re *dsstore.RowExistsError) error {
	glog.Infof("%s: enterprise=%s: row conflict: %v", op, enterpriseID, errors.Unwrap(re))
	const tail = " The whole commit was refused and nothing was written."
	switch {
	case re.OpIndex >= 0:
		return status.Errorf(codes.AlreadyExists,
			"operation %d: a row with this primary key already exists in table %q.%s", re.OpIndex, re.Table, tail)
	case re.Table != "":
		return status.Errorf(codes.AlreadyExists,
			"an insert into table %q names a primary key that already exists; the conflict could not be attributed to one operation.%s", re.Table, tail)
	}
	return status.Error(codes.AlreadyExists,
		"an insert in this commit names a primary key that already exists; the conflict could not be attributed to one operation or table."+tail)
}

func preconditionErr(op, enterpriseID string, pe *dsstore.PreconditionError) error {
	required := fmt.Sprintf("exactly %d", pe.Expected)
	if pe.Kind == dsstore.ExpectAtLeastOne {
		required = "at least 1"
	}
	st := status.Newf(codes.FailedPrecondition,
		"operation %d on table %q required %s affected rows and affected %d, so the commit was refused and nothing was written. Re-read the rows the condition names and decide again; do not retry unchanged.",
		pe.OpIndex, pe.Table, required, pe.Observed)
	detailed, derr := st.WithDetails(&errdetails.PreconditionFailure{
		Violations: []*errdetails.PreconditionFailure_Violation{{
			Type: preconditionViolationType,
			// Subject identifies WHAT failed, in a form a client can parse without
			// reading the description.
			Subject: fmt.Sprintf("operations/%d/table/%s", pe.OpIndex, pe.Table),
			Description: fmt.Sprintf("required=%s observed=%d",
				strings.ReplaceAll(required, " ", "_"), pe.Observed),
		}},
	})
	if derr != nil {
		// The detail could not be attached. The status still carries the right code
		// and message, which is strictly better than reporting Internal for a
		// condition the caller set and can act on.
		glog.Errorf("%s: enterprise=%s: attaching precondition detail: %v", op, enterpriseID, derr)
		return st.Err()
	}
	return detailed.Err()
}
