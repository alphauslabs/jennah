package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Dataset lifecycle handlers (add-app-datastore §3).
//
// EnterpriseId comes from the verified credential and DatasetId from the route,
// never from a request body — the same rule the agent plane applies, and the
// reason DatasetId can be a route parameter at all: it is an authorization
// narrowing WITHIN a trusted tenant, not a tenancy boundary. The boundary is
// EnterpriseId, and that never leaves the credential.

// visibleDatasets returns the caller's DATASET reach for a FILTERING path
// (ListDatasets), as resolved by the authorization interceptor.
//
// It reads the dataset namespace and nothing else: a principal with blanket AGENT
// reach and no dataset selectors sees no datasets. When nothing was resolved —
// which in the wired chain means the authorization interceptor did not run — the
// reach is EMPTY, so a listing returns nothing rather than everything. Same
// fail-closed direction as the interceptor.
func visibleDatasets(ctx context.Context) authz.SelectorSet {
	grants, _ := authz.SelectorsFromContext(ctx)
	return grants.For(authz.NamespaceDataset)
}

// canReachDataset reports whether the caller may act on datasetID, using the same
// rule as the selector interceptor. It exists for the handler-enforced path
// (CreateDataset, where the dataset does not exist yet and the interceptor
// deliberately defers) so the two paths cannot drift apart.
func canReachDataset(ctx context.Context, datasetID string) bool {
	return visibleDatasets(ctx).Match(datasetID)
}

// ready reports the caller identity and that the datastore is configured.
func (s *datasetService) ready(ctx context.Context) (*authctx.Identity, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if s.appdata.DatasetStore == nil || s.appdata.Config.Datastore == nil {
		return nil, status.Error(codes.FailedPrecondition, "The application datastore is not configured.")
	}
	return id, nil
}

// CreateDataset registers a dataset and places it on a data-plane database.
func (s *datasetService) CreateDataset(ctx context.Context, in *datastorepb.CreateDatasetRequest) (*datastorepb.CreateDatasetResponse, error) {
	id, err := s.ready(ctx)
	if err != nil {
		return nil, err
	}
	dsID := strings.TrimSpace(in.GetDatasetId())
	if dsID == "" {
		return nil, status.Error(codes.InvalidArgument, "The dataset_id field is required.")
	}
	// Charset validation is load-bearing for authorization, not cosmetic, and it is
	// the SAME validator the agent id uses rather than a second one: '.' is the
	// selector hierarchy separator, so an id allowed to carry a selector
	// metacharacter (a dataset literally named "acme.*") could be crafted to
	// collide with a pattern and widen access. It also bars '/', which would make
	// the dataset unreachable through the HTTP gateway, where dataset_id occupies a
	// single path segment.
	if !authz.IsValidResourceID(dsID) {
		return nil, status.Errorf(codes.InvalidArgument,
			"The dataset_id must be at most %d characters of lowercase letters, digits, '.', '_' or '-', "+
				"starting and ending with a letter or digit.", dsstore.MaxDatasetIDLen)
	}
	// Creating a dataset requires a selector that ALREADY covers the requested id.
	// Creation deliberately grants nothing: selectors live on roles and keys, so an
	// auto-grant would mutate a role shared by other members on the create path.
	// A caller whose role holds "analytics.*" may create analytics.q3 and use it
	// immediately; a plain member with no selectors creates nothing. This is the
	// handler half of the enforcement aclmw defers via HandlerEnforced.
	if !canReachDataset(ctx, dsID) {
		glog.Infof("CreateDataset: DENY ent=%s dataset=%s: no selector covers the id", id.EnterpriseID, dsID)
		return nil, status.Error(codes.PermissionDenied, "You do not have access to datasets with that ID.")
	}
	cfgID, entry, err := s.appdata.Config.Datastore.ResolveLocation(in.GetLocation())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "The requested location is invalid: %v.", err)
	}
	// Counted ceiling, checked before placement so a refused create writes nothing
	// and consumes no capacity. Report-only today (see internal/entitlements), so
	// this records the overage rather than refusing until the limit is flipped.
	if err := checkCeiling(ctx, entitlements.LimitDatasets,
		func(e entitlements.Entitlements) int64 { return e.MaxDatasets },
		func(ctx context.Context) (int64, error) {
			return s.appdata.DatasetStore.CountDatasets(ctx, id.EnterpriseID)
		}, "datasets"); err != nil {
		return nil, err
	}
	database, err := s.appdata.DatasetPlacer.Place(ctx, cfgID, entry.Databases)
	if err != nil {
		if errors.Is(err, dsstore.ErrNoPlacement) {
			// FailedPrecondition, not ResourceExhausted: the tenant is within its
			// entitlements and has done nothing wrong — the platform has no capacity
			// on that configuration. Reporting it as an exhausted quota would send
			// the caller to an upgrade page that cannot help them.
			return nil, status.Errorf(codes.FailedPrecondition,
				"No capacity is available for location %q yet. Contact support or choose another location.", cfgID)
		}
		glog.Errorf("CreateDataset: placement: ent=%s dataset=%s: %v", id.EnterpriseID, dsID, err)
		return nil, status.Error(codes.Internal, "Failed to place the dataset.")
	}
	d := &dsstore.Dataset{
		EnterpriseID: id.EnterpriseID,
		DatasetID:    dsID,
		DisplayName:  strings.TrimSpace(in.GetDisplayName()),
		Location:     cfgID,
		Database:     database,
		// ACTIVE immediately: placement chose an ALREADY-provisioned database, so
		// there is nothing in flight. The PROVISIONING state exists for the lazy
		// database-creation path, which routes through the platform's provisioning
		// state machine rather than through here.
		Status: dsstore.StatusActive,
	}
	if d.DisplayName == "" {
		d.DisplayName = dsID
	}
	if err := s.appdata.DatasetStore.InsertDataset(ctx, d); err != nil {
		if errors.Is(err, dsstore.ErrDatasetExists) {
			// This can now only mean a LIVE dataset. The store reclaims a tombstoned id
			// rather than reporting it taken, so the message is no longer capable of the
			// contradiction it used to produce — telling a caller an id already exists
			// while every read of that same id answered NOT_FOUND.
			return nil, status.Errorf(codes.AlreadyExists, "A dataset with ID %q already exists.", dsID)
		}
		glog.Errorf("CreateDataset: insert: ent=%s dataset=%s: %v", id.EnterpriseID, dsID, err)
		return nil, status.Error(codes.Internal, "Failed to create the dataset.")
	}
	glog.Infof("CreateDataset: ent=%s dataset=%s location=%s db=%s", id.EnterpriseID, dsID, cfgID, database)
	resp := &datastorepb.CreateDatasetResponse{Dataset: toProtoDataset(d)}
	if !in.GetCreateApiKey() {
		return resp, nil
	}

	// The convenience key. It is an ORDINARY key: minted by the same mintAPIKey the
	// api-keys surface uses, so it inherits every check that path applies rather
	// than a shortcut version of them — scope validation, per-namespace
	// anti-escalation, the blanket gate, the counted ceiling, one-time secret.
	//
	// Its dataset selector is EXACTLY this dataset, set here rather than taken from
	// the request: the flag's whole meaning is "a key for the dataset I just
	// created", so letting a caller name a different one would make the field a
	// second, quieter way to grant dataset reach.
	//
	// Anti-escalation still applies to that selector even though the platform chose
	// it — CreateDataset already required a selector covering this id, so the
	// containment check passes for the same reason the create did. Being redundant
	// here is the point: the key path does not trust its caller to have checked.
	raw, key, err := mintAPIKey(ctx, s.appdata, id, keyRequest{
		Label:            "ds:" + dsID,
		Scopes:           in.GetApiKeyScopes(),
		DatasetSelectors: []string{dsID},
	})
	if err != nil {
		// The dataset EXISTS at this point and is left in place. Rolling it back on a
		// key failure would be worse: the caller would lose a successfully created
		// dataset because of a separate, retryable problem (a key ceiling, a scope
		// they cannot grant), and the create is idempotent on dataset_id anyway. The
		// error names the key so the caller knows which half to retry.
		glog.Errorf("CreateDataset: ent=%s dataset=%s: dataset created but key minting failed: %v", id.EnterpriseID, dsID, err)
		return nil, fmt.Errorf("the dataset %q was created, but its API key could not be minted: %w", dsID, err)
	}
	resp.ApiKeySecret = raw
	resp.ApiKeyId = key.KeyID
	return resp, nil
}

// GetDataset reads one dataset scoped to the caller's enterprise.
func (s *datasetService) GetDataset(ctx context.Context, in *datastorepb.GetDatasetRequest) (*datastorepb.GetDatasetResponse, error) {
	id, err := s.ready(ctx)
	if err != nil {
		return nil, err
	}
	if in.GetDatasetId() == "" {
		return nil, status.Error(codes.InvalidArgument, "The dataset_id field is missing.")
	}
	// The selector check already ran in the interceptor (the request names a
	// dataset), so reaching here means the caller may touch this id.
	d, err := s.appdata.DatasetStore.GetDataset(ctx, id.EnterpriseID, in.GetDatasetId())
	if err != nil {
		return nil, datasetErr("GetDataset", id.EnterpriseID, err)
	}
	return &datastorepb.GetDatasetResponse{Dataset: toProtoDataset(d)}, nil
}

// ListDatasets returns the caller enterprise's datasets, filtered to its dataset
// selectors and keyset-paginated.
func (s *datasetService) ListDatasets(ctx context.Context, in *datastorepb.ListDatasetsRequest) (*datastorepb.ListDatasetsResponse, error) {
	id, err := s.ready(ctx)
	if err != nil {
		return nil, err
	}
	// Filtered, not gated: a caller with no dataset selectors gets an empty page
	// rather than PermissionDenied, because a listing that names no single resource
	// has no yes/no answer to give. The filter is applied INSIDE the query, so an
	// unreachable dataset is never read and then discarded.
	list, next, err := s.appdata.DatasetStore.ListDatasets(ctx, id.EnterpriseID, in.GetPageSize(), in.GetPageToken(), visibleDatasets(ctx))
	if err != nil {
		return nil, datasetErr("ListDatasets", id.EnterpriseID, err)
	}
	out := make([]*datastorepb.Dataset, 0, len(list))
	for _, d := range list {
		out = append(out, toProtoDataset(d))
	}
	return &datastorepb.ListDatasetsResponse{Datasets: out, NextPageToken: next}, nil
}

// toProtoDataset maps a directory record to its proto form.
func toProtoDataset(d *dsstore.Dataset) *datastorepb.Dataset {
	p := &datastorepb.Dataset{
		EnterpriseId: d.EnterpriseID,
		DatasetId:    d.DatasetID,
		DisplayName:  d.DisplayName,
		Location:     d.Location,
		Status:       datasetStatusProto(d.Status),
		StatusDetail: d.StatusDetail,
	}
	if !d.CreatedAt.IsZero() {
		p.CreatedAt = timestamppb.New(d.CreatedAt)
	}
	// Database is deliberately NOT surfaced. Which physical database a dataset was
	// packed onto is fleet topology, not tenant state: exposing it would leak the
	// platform's capacity layout and invite clients to depend on a placement the
	// control plane must stay free to change.
	return p
}

// datasetStatusProto maps the stored status string to the proto enum. An
// unrecognized value maps to UNSPECIFIED rather than guessing ACTIVE — a status
// the server does not understand must not read as "ready for use".
func datasetStatusProto(s string) datastorepb.DatasetStatus {
	switch s {
	case dsstore.StatusActive:
		return datastorepb.DatasetStatus_DATASET_STATUS_ACTIVE
	case dsstore.StatusProvisioning:
		return datastorepb.DatasetStatus_DATASET_STATUS_PROVISIONING
	case dsstore.StatusFailed:
		return datastorepb.DatasetStatus_DATASET_STATUS_FAILED
	case dsstore.StatusDeleting:
		return datastorepb.DatasetStatus_DATASET_STATUS_DELETING
	default:
		return datastorepb.DatasetStatus_DATASET_STATUS_UNSPECIFIED
	}
}

// datasetErr maps a dataset-store error to a gRPC status.
func datasetErr(op, enterpriseID string, err error) error {
	switch {
	case errors.Is(err, dsstore.ErrDatasetNotFound):
		return status.Error(codes.NotFound, authz.NotFoundMessage(authz.FamilyDataset))
	case errors.Is(err, dsstore.ErrDatasetExists):
		return status.Error(codes.AlreadyExists, "A dataset with that ID already exists.")
	case status.Code(err) == codes.InvalidArgument:
		// An untrusted page token the store refused; surface it as given rather than
		// collapsing it to Internal.
		return err
	default:
		glog.Errorf("%s: enterprise=%s: %v", op, enterpriseID, err)
		return status.Error(codes.Internal, "The request could not be completed.")
	}
}

// DeleteDataset tears a dataset down and returns a deletion receipt: the instant the
// teardown committed, with no enumeration of what was dropped.
//
// The order is deliberate: mark DELETING, drop the physical tables, then tombstone the
// directory row. Spanner DDL cannot join a transaction, so the two planes can never be
// one atomic write; ordering it this way means a failure anywhere leaves a row in
// DELETING — discoverable, and distinguishable from a live dataset — rather than a
// tombstoned directory entry with orphaned tables still holding tenant data on a shared
// database.
//
// WHAT THE INTENT ADDS. Ordering made the unfinished state discoverable; it did not
// make it FINISHED, and for a while nothing did. A teardown that failed left the
// dataset in DELETING permanently: every retry re-failed the same way, and ds-reclaim
// scanned `WHERE DeletedAt IS NOT NULL`, which is exactly the state a failed teardown
// never reaches. So the failure produced precisely the state the repair tool could not
// see.
//
// The destroy intent recorded below closes that. It commits in the SAME transaction as
// the move to DELETING, so there is no window where the teardown has begun and nothing
// records it, and it is resolved in the same transaction as the tombstone, so
// "teardown finished" and "intent resolved" are one fact. A teardown that stops for any
// reason leaves an intent whose deadline passes, and the reconciliation sweep drives it
// to completion through the same FinishTeardown this handler calls.
//
// THAT INCLUDES CLEAN FAILURES, WHICH ARE THE COMMON CASE. The error returns below are
// not crashes: they hand the caller an error and leave DELETING on purpose, because
// rolling back to ACTIVE would present possibly-half-dropped tables as healthy. At rest
// that is indistinguishable from a process that died, which is why the sweep keys on
// the dataset's persisted state and its deadline — never on liveness, a lease, or
// whether anyone retried.
func (s *datasetService) DeleteDataset(ctx context.Context, in *datastorepb.DeleteDatasetRequest) (*datastorepb.DeleteDatasetResponse, error) {
	id, err := s.ready(ctx)
	if err != nil {
		return nil, err
	}
	if in.GetDatasetId() == "" {
		return nil, status.Error(codes.InvalidArgument, "The dataset_id field is missing.")
	}
	d, err := s.appdata.DatasetStore.GetDataset(ctx, id.EnterpriseID, in.GetDatasetId())
	if err != nil {
		return nil, datasetErr("DeleteDataset", id.EnterpriseID, err)
	}
	// A declaration against this dataset may be IN FLIGHT, and a teardown cannot
	// simply race it. The teardown enumerates the catalog and drops what it finds; a
	// CREATE that Spanner has accepted but not yet applied is not in that enumeration
	// and lands afterwards, leaving a physical object that outlives the dataset and
	// that no catalog row names.
	//
	// Refusing is the honest answer and is bounded twice over: only declarations still
	// WITHIN their deadline block (past it, reconciliation owns them and a teardown
	// may proceed), and the deadline is minutes. Waiting here instead would put an
	// unbounded wait inside a delete.
	//
	// An index still being added to an existing table blocks too: Spanner refuses to
	// drop an index while it is being built, so the teardown would fail part-way (see
	// InFlightDeclarations).
	inflight, err := s.appdata.DatasetStore.InFlightDeclarations(ctx,
		id.EnterpriseID, in.GetDatasetId(), time.Now().Add(-lifecycle.DefaultBudget))
	if err != nil {
		glog.Errorf("DeleteDataset: in-flight check: ent=%s dataset=%s: %v", id.EnterpriseID, in.GetDatasetId(), err)
		return nil, status.Error(codes.Internal, "Failed to begin the dataset teardown.")
	}
	if len(inflight) > 0 {
		glog.Infof("DeleteDataset: REFUSED ent=%s dataset=%s: %d declaration(s) still applying: %v",
			id.EnterpriseID, in.GetDatasetId(), len(inflight), inflight)
		return nil, status.Errorf(codes.FailedPrecondition,
			"The dataset has %d schema change(s) still being applied (%s). "+
				"Wait for them to finish (the tables READY and the indexes listed) and retry the delete.",
			len(inflight), strings.Join(inflight, ", "))
	}
	// The intent rides along with the status change rather than being written first:
	// one commit, so the teardown cannot have begun without a record of it. Scope is
	// the data-plane database, because that is what a sweep reconciles — it asks "what
	// is stuck in this database", not "what is stuck for this tenant".
	intent := &lifecycle.IntentRecord{
		EnterpriseID: d.EnterpriseID,
		Kind:         lifecycle.SubjectDataset,
		Key:          d.DatasetID,
		Operation:    lifecycle.OpDelete,
		Scope:        d.Database,
		Deadline:     lifecycle.Deadline(time.Now()),
	}
	if err := s.appdata.DatasetStore.SetDatasetStatusWithIntent(ctx, d.EnterpriseID, d.DatasetID,
		dsstore.StatusDeleting, "teardown in progress", intent); err != nil {
		glog.Errorf("DeleteDataset: mark deleting: ent=%s dataset=%s: %v", d.EnterpriseID, d.DatasetID, err)
		return nil, status.Error(codes.Internal, "Failed to begin the dataset teardown.")
	}
	// One code path to completion, shared with the sweep. The intent resolution is
	// committed with the tombstone inside it.
	resolve := &lifecycle.IntentResolve{
		EnterpriseID: d.EnterpriseID,
		Kind:         lifecycle.SubjectDataset,
		Key:          d.DatasetID,
	}
	dropped, _, err := s.appdata.DatasetStore.FinishTeardownWithResolve(ctx, d, resolve)
	if err != nil {
		// Leave the row in DELETING, and leave the intent standing. Rolling the status
		// back to ACTIVE would present a dataset whose tables may be partially dropped
		// as healthy, which is worse than presenting it as a teardown that needs
		// finishing — and the standing intent is what guarantees something finishes it,
		// whether or not this caller ever retries.
		glog.Errorf("DeleteDataset: finish teardown: ent=%s dataset=%s: %v", d.EnterpriseID, d.DatasetID, err)
		return nil, status.Error(codes.Internal, "Failed to tear the dataset down; the dataset is left in DELETING and will be completed by reconciliation.")
	}
	glog.Infof("DeleteDataset: ent=%s dataset=%s tables=%d", d.EnterpriseID, d.DatasetID, dropped)
	return &datastorepb.DeleteDatasetResponse{
		DeletedAt: timestamppb.Now(),
	}, nil
}
