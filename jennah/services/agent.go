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

// agentService implements the jennah/agent/v1 AgentService gRPC service:
// agent-workspace lifecycle (create/get/list/delete). Every RPC is
// authenticated; the caller's EnterpriseId comes from the verified token
// (authctx), never from the request body or path.
type agentService struct {
	ctx     context.Context
	appdata *app.Data

	agentpb.UnimplementedAgentServiceServer
}

// NewAgent returns the AgentService implementation, for registration on the gRPC
// server.
func NewAgent(ctx context.Context, appdata *app.Data) agentpb.AgentServiceServer {
	return &agentService{ctx: ctx, appdata: appdata}
}

// visibleAgents returns the caller's agent reach for a FILTERING path (ListAgents),
// as resolved by the authorization interceptor.
//
// The resolved set is the whole answer — there is no permission that widens it.
// root and admin see everything because their built-in selector set is the blanket
// selector, not because of an exemption. When nothing was resolved — which in the
// wired chain means the authorization interceptor did not run — the reach is EMPTY,
// so a listing returns nothing rather than everything. Same fail-closed direction as
// the interceptor.
// This is the AGENT-NAMESPACE VIEW, and it is not what a listing spanning scope
// kinds should consult. A listing that returns both kinds must resolve the governing
// namespace per row from that row's kind, which means passing callerGrants below and
// letting the store decide; handing it this set is what made subject-scope visibility
// depend on agent selectors (fix-scope-listing-namespace). Reach for it only where
// the answer is about agent workspaces and nothing else.
func visibleAgents(ctx context.Context) authz.SelectorSet {
	grants, _ := authz.SelectorsFromContext(ctx)
	// The AGENT namespace only. Dataset reach is never consulted here: a principal
	// with blanket dataset reach and no agent selectors must still see no agents.
	return grants.For(authz.NamespaceAgent)
}

// callerGrants returns the caller's reach in EVERY namespace, for the paths that
// must resolve which namespace governs each row they return rather than assuming
// one. The store's listing is the only such path today.
//
// Nothing is widened by passing it: SelectorGrants keeps one set per namespace and
// never folds them together, so a consumer can only consult a namespace it names.
// The zero value (no authorization interceptor in the chain) is empty reach in every
// namespace, the same fail-closed direction as visibleAgents.
func callerGrants(ctx context.Context) authz.SelectorGrants {
	grants, _ := authz.SelectorsFromContext(ctx)
	return grants
}

// canReachAgent reports whether the caller may act on agentID, using the same rule
// as aclmw. It exists for the handler-enforced path (CreateAgent, where the
// agent does not exist yet and the interceptor deliberately defers) so the two
// paths cannot drift apart.
func canReachAgent(ctx context.Context, agentID string) bool {
	return visibleIn(ctx, authz.NamespaceAgent).Match(agentID)
}

// visibleIn returns the caller's resolved reach in one namespace. It is the
// per-namespace form of visibleAgents, for the create paths that must check the
// namespace their new resource belongs to rather than assuming the agent one.
func visibleIn(ctx context.Context, ns authz.Namespace) authz.SelectorSet {
	grants, _ := authz.SelectorsFromContext(ctx)
	return grants.For(ns)
}

// isAgentKind reports whether a resolved scope is an agent workspace, i.e. whether
// this surface may act on it at all.
//
// The agent surface is the AGENT-KIND VIEW of the scope surface: it resolves,
// lists and destroys only agent workspaces, so a subject scope reached through it
// is reported as not found, exactly as an id belonging to another enterprise is,
// and for the same reason. Anything else would let an existing caller's results
// change because subject scopes came into existence.
//
// A scope written before the kind existed reads as agent kind (agentstore.ScopeKindOf),
// so this admits every workspace that predates the column.
func isAgentKind(a *agentstore.Agent) bool {
	return agentstore.ScopeKindOf(a.Kind) == agentstore.ScopeKindAgent
}

// CreateAgent resolves the home region (against the config allowlist, or the
// default) and writes the workspace. The data-plane schema is provisioned once per
// database by `jennah migrate` (tenancy is row-level, not per-enterprise), so no
// schema-change work happens on the spawn path; the returned agent is ACTIVE.
func (s *agentService) CreateAgent(ctx context.Context, in *agentpb.CreateAgentRequest) (*agentpb.CreateAgentResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	aid := strings.TrimSpace(in.GetAgentInstanceId())
	if aid == "" {
		return nil, status.Error(codes.InvalidArgument, "The agent_instance_id field is required.")
	}
	// Charset validation is load-bearing for authorization, not cosmetic: '.' is the
	// agent-selector hierarchy separator, so an id allowed to carry a selector
	// metacharacter (an agent literally named "support.*") could be crafted to
	// collide with a pattern and widen access. It also bars '/', which would make the
	// agent unreachable through the HTTP gateway, where agent_instance_id occupies a
	// single path segment.
	if !authz.IsValidAgentID(aid) {
		return nil, status.Errorf(codes.InvalidArgument,
			"The agent_instance_id must be at most %d characters of lowercase letters, digits, '.', '_' or '-', "+
				"starting and ending with a letter or digit.", authz.MaxAgentIDLen)
	}
	// Creating an agent requires a selector that ALREADY covers the requested id.
	// Spawning deliberately grants nothing: with selectors attached to roles, an
	// auto-grant would mean mutating a role shared by other members on the spawn
	// path. So a caller whose role holds "support.*" may create support.tier1.bot-09
	// and use it immediately, while a plain built-in member (no selectors) creates
	// nothing. This is the handler half of the enforcement aclmw defers via
	// HandlerEnforced.
	if !canReachAgent(ctx, aid) {
		glog.Infof("CreateAgent: DENY ent=%s agent=%s: no selector covers the id", id.EnterpriseID, aid)
		return nil, status.Error(codes.PermissionDenied, "You do not have access to agents with that ID.")
	}
	if s.appdata.AgentStore == nil || s.appdata.Config.DataPlane == nil {
		return nil, status.Error(codes.FailedPrecondition, "The agent platform is not configured.")
	}
	regionName, rc, err := s.appdata.Config.DataPlane.ResolveRegion(in.GetRegion())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "The requested region is invalid: %v.", err)
	}
	// A region behind this binary is not an accepted spawn target
	// (fix-region-schema-drift): it is no longer advertised for agents, so reaching
	// here means the caller named it explicitly or it is still the configured default.
	// Refusing the spawn is what keeps the region's promise honest — placing a
	// workspace there would succeed and then fail on its first memory read, which is a
	// worse outcome than not creating it.
	if err := refuseIfRegionBehind(s.appdata, "CreateAgent", regionName); err != nil {
		return nil, err
	}
	// Counted ceiling: how many agents the caller's plan allows. Checked before the
	// insert so a refused spawn writes nothing. Counted over AGENT-kind scopes only,
	// as CreateScope counts: subject scopes have their own ceiling and must not use
	// up this one (found by add-free-tier, where 5 agents + 5 subjects was 5 total).
	if err := checkCeiling(ctx, entitlements.LimitAgents,
		func(e entitlements.Entitlements) int64 { return e.MaxAgents },
		func(ctx context.Context) (int64, error) {
			return s.appdata.AgentStore.CountScopes(ctx, id.EnterpriseID, agentstore.ScopeKindAgent)
		}, "agents"); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.GetAgentName())
	if name == "" {
		name = aid
	}
	a := &agentstore.Agent{
		EnterpriseID:    id.EnterpriseID,
		AgentInstanceID: aid,
		AgentName:       name,
		Region:          regionName,
		Status:          agentstore.StatusActive,
		// This surface creates AGENT-kind scopes and nothing else. A kind field on
		// an endpoint named `agents` would be a lie in the API surface, and it would
		// make the agent listing's contents depend on a request field; creating a
		// subject is the scope surface's job. Stated explicitly rather than left to
		// the store's default so the surface's contract is readable here.
		Kind: agentstore.ScopeKindAgent,
	}
	if err := s.appdata.AgentStore.InsertAgent(ctx, rc.Database, a); err != nil {
		if errors.Is(err, agentstore.ErrAgentExists) {
			return nil, status.Errorf(codes.AlreadyExists, "An agent with ID %q already exists.", aid)
		}
		glog.Errorf("CreateAgent: insert: ent=%s agent=%s: %v", id.EnterpriseID, aid, err)
		return nil, status.Error(codes.Internal, "Failed to create the agent.")
	}
	glog.Infof("CreateAgent: ent=%s agent=%s region=%s", id.EnterpriseID, aid, regionName)
	return &agentpb.CreateAgentResponse{Agent: toProtoAgent(a)}, nil
}

// GetAgent reads a workspace scoped to the caller's enterprise. An id not owned
// by the enterprise is not found.
func (s *agentService) GetAgent(ctx context.Context, in *agentpb.GetAgentRequest) (*agentpb.GetAgentResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if s.appdata.AgentStore == nil {
		return nil, status.Error(codes.FailedPrecondition, "The agent platform is not configured.")
	}
	a, err := s.appdata.AgentStore.GetAgent(ctx, id.EnterpriseID, strings.TrimSpace(in.GetAgentInstanceId()))
	if errors.Is(err, agentstore.ErrAgentNotFound) {
		return nil, status.Error(codes.NotFound, authz.NotFoundMessage(authz.FamilyAgent))
	}
	if err != nil {
		glog.Errorf("GetAgent: ent=%s agent=%s: %v", id.EnterpriseID, in.GetAgentInstanceId(), err)
		return nil, status.Error(codes.Internal, "Failed to get the agent.")
	}
	if !isAgentKind(a) {
		glog.Infof("GetAgent: ent=%s scope=%s is kind=%s, not addressable as an agent", id.EnterpriseID, a.AgentInstanceID, a.Kind)
		return nil, status.Error(codes.NotFound, authz.NotFoundMessage(authz.FamilyAgent))
	}
	pa := toProtoAgent(a)
	pa.Volume = scopeVolumes(ctx, s.appdata, id.EnterpriseID, []*agentstore.Agent{a})[a.AgentInstanceID]
	return &agentpb.GetAgentResponse{Agent: pa}, nil
}

// ListAgents returns the caller enterprise's agents with keyset pagination.
func (s *agentService) ListAgents(ctx context.Context, in *agentpb.ListAgentsRequest) (*agentpb.ListAgentsResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if s.appdata.AgentStore == nil {
		return nil, status.Error(codes.FailedPrecondition, "The agent platform is not configured.")
	}
	// A listing cannot be gated with a yes/no, so it FILTERS: the caller sees exactly
	// the agents their selectors match, and an agent they cannot reach is
	// indistinguishable from one that does not exist. This is the one enforcement
	// point outside aclmw, which is why the method is named in
	// aclmw.FilteredListings and held to that by the coverage guard.
	//
	// The store matches each row against the namespace its KIND selects, so the full
	// grants go in and the ScopeKindAgent filter is what keeps this surface
	// agent-only: with no subject-kind row in the result set, the subject namespace
	// cannot decide anything here. That is a stronger guarantee than passing a
	// narrowed set would be, because it does not depend on this call site staying
	// narrow.
	agents, next, err := s.appdata.AgentStore.ListAgents(ctx, id.EnterpriseID, in.GetPageSize(), in.GetPageToken(), callerGrants(ctx), agentstore.ScopeKindAgent)
	if errors.Is(err, agentstore.ErrInvalidPageToken) {
		return nil, status.Error(codes.InvalidArgument, pagetoken.Message)
	}
	if err != nil {
		glog.Errorf("ListAgents: ent=%s: %v", id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to list agents.")
	}
	vols := scopeVolumes(ctx, s.appdata, id.EnterpriseID, agents)
	out := make([]*agentpb.AgentInstance, 0, len(agents))
	for _, a := range agents {
		pa := toProtoAgent(a)
		pa.Volume = vols[a.AgentInstanceID]
		out = append(out, pa)
	}
	return &agentpb.ListAgentsResponse{Agents: out, NextPageToken: next}, nil
}

// DeleteAgent deletes a workspace the caller owns (cascade) and returns the
// deletion receipt: the instant the erasure committed, with no enumeration of
// what was removed. The home region is read from the directory to locate the
// agent's data plane.
func (s *agentService) DeleteAgent(ctx context.Context, in *agentpb.DeleteAgentRequest) (*agentpb.DeleteAgentResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	aid := strings.TrimSpace(in.GetAgentInstanceId())
	if aid == "" {
		return nil, status.Error(codes.InvalidArgument, "The agent_instance_id field is required.")
	}
	if s.appdata.AgentStore == nil || s.appdata.Config.DataPlane == nil {
		return nil, status.Error(codes.FailedPrecondition, "The agent platform is not configured.")
	}
	a, err := s.appdata.AgentStore.GetAgent(ctx, id.EnterpriseID, aid)
	if errors.Is(err, agentstore.ErrAgentNotFound) {
		return nil, status.Error(codes.NotFound, authz.NotFoundMessage(authz.FamilyAgent))
	}
	if err != nil {
		glog.Errorf("DeleteAgent: lookup: ent=%s agent=%s: %v", id.EnterpriseID, aid, err)
		return nil, status.Error(codes.Internal, "Failed to delete the agent.")
	}
	// A subject scope is not destroyable through the agent surface, for the same
	// reason it is not readable through it. Erasing one is the scope surface's
	// operation, and the receipt it returns is the same.
	if !isAgentKind(a) {
		glog.Infof("DeleteAgent: ent=%s scope=%s is kind=%s, not addressable as an agent", id.EnterpriseID, aid, a.Kind)
		return nil, status.Error(codes.NotFound, authz.NotFoundMessage(authz.FamilyAgent))
	}
	_, rc, err := s.appdata.Config.DataPlane.ResolveRegion(a.Region)
	if err != nil {
		glog.Errorf("DeleteAgent: region %q no longer configured: ent=%s agent=%s: %v", a.Region, id.EnterpriseID, aid, err)
		return nil, status.Error(codes.Internal, "Failed to delete the agent.")
	}
	// The lookup above may have answered from a cache entry another instance's
	// destroy has not reached. DestroyAgent decides existence authoritatively, so an
	// already-destroyed workspace is not found here too, worded as one that never
	// existed, and returns no second receipt.
	receipt, err := s.appdata.AgentStore.DestroyAgent(ctx, rc.Database, id.EnterpriseID, aid)
	if errors.Is(err, agentstore.ErrAgentNotFound) {
		glog.Infof("DeleteAgent: ent=%s agent=%s already destroyed", id.EnterpriseID, aid)
		return nil, status.Error(codes.NotFound, authz.NotFoundMessage(authz.FamilyAgent))
	}
	if err != nil {
		glog.Errorf("DeleteAgent: delete: ent=%s agent=%s: %v", id.EnterpriseID, aid, err)
		return nil, status.Error(codes.Internal, "Failed to delete the agent.")
	}
	glog.Infof("DeleteAgent: ent=%s agent=%s region=%s", id.EnterpriseID, aid, a.Region)
	return &agentpb.DeleteAgentResponse{
		DeletedAt: timestamppb.New(receipt.DeletedAt),
	}, nil
}

// toProtoAgent maps a store Agent to the proto AgentInstance.
func toProtoAgent(a *agentstore.Agent) *agentpb.AgentInstance {
	pa := &agentpb.AgentInstance{
		EnterpriseId:    a.EnterpriseID,
		AgentInstanceId: a.AgentInstanceID,
		AgentName:       a.AgentName,
		Region:          a.Region,
		Status:          statusToProto(a.Status),
	}
	if !a.CreatedAt.IsZero() {
		pa.CreatedAt = timestamppb.New(a.CreatedAt)
	}
	return pa
}

// statusToProto maps a stored status string to the proto AgentStatus enum.
func statusToProto(s string) agentpb.AgentStatus {
	switch s {
	case agentstore.StatusActive:
		return agentpb.AgentStatus_AGENT_STATUS_ACTIVE
	case agentstore.StatusPaused:
		return agentpb.AgentStatus_AGENT_STATUS_PAUSED
	case agentstore.StatusCompleted:
		return agentpb.AgentStatus_AGENT_STATUS_COMPLETED
	case agentstore.StatusProvisioning:
		return agentpb.AgentStatus_AGENT_STATUS_PROVISIONING
	case agentstore.StatusFailed:
		return agentpb.AgentStatus_AGENT_STATUS_FAILED
	default:
		return agentpb.AgentStatus_AGENT_STATUS_UNSPECIFIED
	}
}
