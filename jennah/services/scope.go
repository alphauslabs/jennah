package services

import (
	"context"
	"errors"
	"strings"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/pagetoken"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// scopeService implements the jennah/agent/v1 ScopeService: the GENERAL lifecycle
// surface for memory scopes, of which an agent workspace is one kind and a subject
// scope the other.
//
// It shares agentService's store paths outright rather than reimplementing them,
// which is the whole point of the phasing: subject scopes are rows in the same
// root table, so create/get/list/destroy are the same operations differing only in
// which kinds they admit. AgentService remains the agent-kind view of this surface.
type scopeService struct {
	ctx     context.Context
	appdata *app.Data

	agentpb.UnimplementedScopeServiceServer
}

// NewScope returns the ScopeService implementation, for registration on the gRPC
// server.
func NewScope(ctx context.Context, appdata *app.Data) agentpb.ScopeServiceServer {
	return &scopeService{ctx: ctx, appdata: appdata}
}

// storeKind maps a proto scope kind to its stored value. The unspecified case has
// no stored form on purpose: it is a filter value and a rejected input, never a
// kind a scope can be.
func storeKind(k agentpb.ScopeKind) string {
	switch k {
	case agentpb.ScopeKind_SCOPE_KIND_AGENT:
		return agentstore.ScopeKindAgent
	case agentpb.ScopeKind_SCOPE_KIND_SUBJECT:
		return agentstore.ScopeKindSubject
	default:
		return ""
	}
}

// protoKind maps a stored scope kind to the proto enum. An empty stored value is a
// row written before the kind existed and resolves as agent, per
// agentstore.ScopeKindOf, so this never returns UNSPECIFIED for a stored scope.
func protoKind(k string) agentpb.ScopeKind {
	if agentstore.ScopeKindOf(k) == agentstore.ScopeKindSubject {
		return agentpb.ScopeKind_SCOPE_KIND_SUBJECT
	}
	return agentpb.ScopeKind_SCOPE_KIND_AGENT
}

// toProtoScope maps a store record to the proto MemoryScope.
func toProtoScope(a *agentstore.Agent) *agentpb.MemoryScope {
	ps := &agentpb.MemoryScope{
		EnterpriseId: a.EnterpriseID,
		ScopeId:      a.AgentInstanceID,
		ScopeName:    a.AgentName,
		Kind:         protoKind(a.Kind),
		Region:       a.Region,
		Status:       statusToProto(a.Status),
	}
	if !a.CreatedAt.IsZero() {
		ps.CreatedAt = timestamppb.New(a.CreatedAt)
	}
	return ps
}

// CreateScope writes a scope of an explicit kind. It is the same spawn path
// CreateAgent takes, with the kind supplied rather than fixed, so region
// resolution, the identifier charset, the counted ceiling and the two-plane write
// are one implementation for both kinds.
func (s *scopeService) CreateScope(ctx context.Context, in *agentpb.CreateScopeRequest) (*agentpb.CreateScopeResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	sid := strings.TrimSpace(in.GetScopeId())
	if sid == "" {
		return nil, status.Error(codes.InvalidArgument, "The scope_id field is required.")
	}
	// The same charset an agent id must satisfy, and load-bearing for the same
	// reason: '.' is the selector hierarchy separator, so an id able to carry a
	// selector metacharacter could be crafted to collide with a pattern and widen
	// access. One validator for both kinds, so the two can never drift.
	if !authz.IsValidResourceID(sid) {
		return nil, status.Errorf(codes.InvalidArgument,
			"The scope_id must be at most %d characters of lowercase letters, digits, '.', '_' or '-', "+
				"starting and ending with a letter or digit.", authz.MaxAgentIDLen)
	}
	// REJECTED rather than defaulted. Creating a scope always says which
	// authorization regime it is entering, because kind is fixed at creation and
	// selects the selector namespace that governs the scope for its whole life.
	kind := storeKind(in.GetKind())
	if kind == "" {
		return nil, status.Error(codes.InvalidArgument,
			"The kind field is required and must be SCOPE_KIND_AGENT or SCOPE_KIND_SUBJECT.")
	}
	// Handler-enforced reach, exactly as CreateAgent is and for the same structural
	// reason: the scope does not exist yet, so the question is not "may you reach
	// this scope" but "does a selector you already hold cover the id you are asking
	// for", and that has to sit with the rest of the create validation.
	//
	// The namespace comes from the REQUESTED kind, which is the one case where the
	// request may decide it: there is no stored kind to resolve yet, and the caller
	// has just declared which authorization regime the scope is entering. Everywhere
	// else the kind is resolved from the scope itself (aclmw), never inferred.
	ns := authz.NamespaceAgent
	if kind == agentstore.ScopeKindSubject {
		ns = authz.NamespaceSubject
	}
	if !visibleIn(ctx, ns).Match(sid) {
		glog.Infof("CreateScope: DENY ent=%s scope=%s ns=%s: no selector covers the id", id.EnterpriseID, sid, ns)
		return nil, status.Errorf(codes.PermissionDenied, "You do not have access to %s scopes with that ID.", ns)
	}
	if s.appdata.AgentStore == nil || s.appdata.Config.DataPlane == nil {
		return nil, status.Error(codes.FailedPrecondition, "The agent platform is not configured.")
	}
	regionName, rc, err := s.appdata.Config.DataPlane.ResolveRegion(in.GetRegion())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "The requested region is invalid: %v.", err)
	}
	// Same terms as CreateAgent: a region behind this binary is not an accepted
	// placement for a new scope of either kind, because the memory it exists to hold
	// could not be read back from there.
	if err := refuseIfRegionBehind(s.appdata, "CreateScope", regionName); err != nil {
		return nil, err
	}
	// The counted ceiling is the one for THIS KIND, counted over scopes of that kind
	// only, so a customer's growing user base can never exhaust the ceiling on the
	// workers they run (or the reverse). Both enforce: agents since 2026-07-28,
	// subject scopes since add-free-tier (2026-09-29).
	lim, maxOf, noun := entitlements.LimitAgents,
		func(e entitlements.Entitlements) int64 { return e.MaxAgents },
		"agent workspaces"
	if kind == agentstore.ScopeKindSubject {
		lim, maxOf, noun = entitlements.LimitSubjectScopes,
			func(e entitlements.Entitlements) int64 { return e.MaxSubjectScopes },
			"subject scopes"
	}
	if err := checkCeiling(ctx, lim, maxOf,
		func(ctx context.Context) (int64, error) {
			return s.appdata.AgentStore.CountScopes(ctx, id.EnterpriseID, kind)
		}, noun); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.GetScopeName())
	if name == "" {
		name = sid
	}
	a := &agentstore.Agent{
		EnterpriseID:    id.EnterpriseID,
		AgentInstanceID: sid,
		AgentName:       name,
		Region:          regionName,
		Status:          agentstore.StatusActive,
		Kind:            kind,
	}
	if err := s.appdata.AgentStore.InsertAgent(ctx, rc.Database, a); err != nil {
		// One identifier space across both kinds: the conflict is decided by the
		// data-plane primary key, so it fires whichever kind holds the id.
		if errors.Is(err, agentstore.ErrAgentExists) {
			return nil, status.Errorf(codes.AlreadyExists, "A scope with ID %q already exists.", sid)
		}
		glog.Errorf("CreateScope: insert: ent=%s scope=%s: %v", id.EnterpriseID, sid, err)
		return nil, status.Error(codes.Internal, "Failed to create the scope.")
	}
	glog.Infof("CreateScope: ent=%s scope=%s kind=%s region=%s", id.EnterpriseID, sid, kind, regionName)
	return &agentpb.CreateScopeResponse{Scope: toProtoScope(a)}, nil
}

// GetScope reads a scope of EITHER kind. Unlike GetAgent it makes no kind
// assertion, which is the only difference between the two.
func (s *scopeService) GetScope(ctx context.Context, in *agentpb.GetScopeRequest) (*agentpb.GetScopeResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if s.appdata.AgentStore == nil {
		return nil, status.Error(codes.FailedPrecondition, "The agent platform is not configured.")
	}
	a, err := s.appdata.AgentStore.GetAgent(ctx, id.EnterpriseID, strings.TrimSpace(in.GetScopeId()))
	if errors.Is(err, agentstore.ErrAgentNotFound) {
		return nil, status.Error(codes.NotFound, authz.NotFoundMessage(authz.FamilyScope))
	}
	if err != nil {
		glog.Errorf("GetScope: ent=%s scope=%s: %v", id.EnterpriseID, in.GetScopeId(), err)
		return nil, status.Error(codes.Internal, "Failed to get the scope.")
	}
	ps := toProtoScope(a)
	ps.Volume = scopeVolumes(ctx, s.appdata, id.EnterpriseID, []*agentstore.Agent{a})[a.AgentInstanceID]
	return &agentpb.GetScopeResponse{Scope: ps}, nil
}

// ListScopes returns the enterprise's scopes, optionally filtered to one kind.
//
// Like ListAgents this is a FILTERING path rather than a gated one: the caller sees
// exactly the scopes their selectors match, and one they cannot reach is
// indistinguishable from one that does not exist. It is named in
// aclmw.FilteredListings and held to that by the coverage guard.
func (s *scopeService) ListScopes(ctx context.Context, in *agentpb.ListScopesRequest) (*agentpb.ListScopesResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if s.appdata.AgentStore == nil {
		return nil, status.Error(codes.FailedPrecondition, "The agent platform is not configured.")
	}
	// An unspecified kind is the "both kinds" filter, which the store expresses as
	// an empty string. It is not an error here, unlike on create.
	kind := storeKind(in.GetKind())
	// The caller's reach in EVERY namespace, because this listing returns both kinds
	// and each row is governed by the namespace its own kind selects. Passing the
	// agent set alone is the defect fix-scope-listing-namespace closed: it let blanket
	// agent reach enumerate subject scopes, and left a credential holding subject
	// reach alone listing nothing at all.
	scopes, next, err := s.appdata.AgentStore.ListAgents(ctx, id.EnterpriseID, in.GetPageSize(), in.GetPageToken(), callerGrants(ctx), kind)
	if errors.Is(err, agentstore.ErrInvalidPageToken) {
		return nil, status.Error(codes.InvalidArgument, pagetoken.Message)
	}
	if err != nil {
		glog.Errorf("ListScopes: ent=%s: %v", id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to list scopes.")
	}
	vols := scopeVolumes(ctx, s.appdata, id.EnterpriseID, scopes)
	out := make([]*agentpb.MemoryScope, 0, len(scopes))
	for _, a := range scopes {
		ps := toProtoScope(a)
		ps.Volume = vols[a.AgentInstanceID]
		out = append(out, ps)
	}
	return &agentpb.ListScopesResponse{Scopes: out, NextPageToken: next}, nil
}

// DeleteScope destroys a scope of either kind, cascading its memory, and returns
// the instant the erasure committed.
//
// For a subject scope this is subject erasure. What it erases is the memory held in
// THAT SCOPE: it does not reach memory an agent workspace independently recorded
// about the same person, and the receipt should not be read as claiming otherwise.
func (s *scopeService) DeleteScope(ctx context.Context, in *agentpb.DeleteScopeRequest) (*agentpb.DeleteScopeResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	sid := strings.TrimSpace(in.GetScopeId())
	if sid == "" {
		return nil, status.Error(codes.InvalidArgument, "The scope_id field is required.")
	}
	if s.appdata.AgentStore == nil || s.appdata.Config.DataPlane == nil {
		return nil, status.Error(codes.FailedPrecondition, "The agent platform is not configured.")
	}
	a, err := s.appdata.AgentStore.GetAgent(ctx, id.EnterpriseID, sid)
	if errors.Is(err, agentstore.ErrAgentNotFound) {
		return nil, status.Error(codes.NotFound, authz.NotFoundMessage(authz.FamilyScope))
	}
	if err != nil {
		glog.Errorf("DeleteScope: lookup: ent=%s scope=%s: %v", id.EnterpriseID, sid, err)
		return nil, status.Error(codes.Internal, "Failed to delete the scope.")
	}
	_, rc, err := s.appdata.Config.DataPlane.ResolveRegion(a.Region)
	if err != nil {
		glog.Errorf("DeleteScope: region %q no longer configured: ent=%s scope=%s: %v", a.Region, id.EnterpriseID, sid, err)
		return nil, status.Error(codes.Internal, "Failed to delete the scope.")
	}
	// As in DeleteAgent: existence is decided by DestroyAgent, not by the possibly
	// cached lookup above. An erased scope answers not found and never a second
	// receipt, since the first is the only evidence of when the erasure happened.
	receipt, err := s.appdata.AgentStore.DestroyAgent(ctx, rc.Database, id.EnterpriseID, sid)
	if errors.Is(err, agentstore.ErrAgentNotFound) {
		glog.Infof("DeleteScope: ent=%s scope=%s already destroyed", id.EnterpriseID, sid)
		return nil, status.Error(codes.NotFound, authz.NotFoundMessage(authz.FamilyScope))
	}
	if err != nil {
		glog.Errorf("DeleteScope: delete: ent=%s scope=%s: %v", id.EnterpriseID, sid, err)
		return nil, status.Error(codes.Internal, "Failed to delete the scope.")
	}
	glog.Infof("DeleteScope: ent=%s scope=%s kind=%s region=%s", id.EnterpriseID, sid, agentstore.ScopeKindOf(a.Kind), a.Region)
	return &agentpb.DeleteScopeResponse{DeletedAt: timestamppb.New(receipt.DeletedAt)}, nil
}
