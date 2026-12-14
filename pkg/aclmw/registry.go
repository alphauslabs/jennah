package aclmw

import (
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/alphauslabs/jennah/pkg/authz"
)

// The classification registry, keyed by selector namespace.
//
// The interceptor triggers on the SHAPE of the request, so a method that NAMES a
// resource needs no entry here — it is enforced the day it is added. What the
// shape trigger cannot see is a method that returns a namespace's data WITHOUT
// naming one resource (a listing), which must filter inside its query instead.
// Everything below exists so the coverage guard can tell "reviewed and safe" from
// "nobody classified this yet", per namespace.
//
// Every map is keyed by namespace rather than duplicated per resource family, so
// the guard covers a new namespace the moment it is declared in authz.Namespaces()
// — an unclassified dataset listing fails the build exactly as an agent one does.

// ResourceIDFields names the request fields whose presence makes a method scoped
// in each namespace. A namespace absent here has no shape trigger and therefore
// cannot be enforced, which the guard treats as an error rather than a pass.
//
// The agent namespace lists TWO because one id has two field names: `scope_id`,
// which every HTTP route binds today, and `agent_instance_id`, the deprecated
// alias kept so gRPC and SDK callers written against the older name keep working.
// A method carrying EITHER is scoped. Listing only one would let a method whose
// request uses the other read as "names no resource", which is the shape that
// falls through the interceptor's loop unchecked.
var ResourceIDFields = map[authz.Namespace][]string{
	authz.NamespaceAgent:   {"scope_id", "agent_instance_id"},
	authz.NamespaceDataset: {"dataset_id"},
	// The SUBJECT namespace shares the agent namespace's fields, because it shares
	// the identifier space: an agent workspace and a subject scope arrive in the
	// same request field and are told apart by the scope's KIND, resolved at request
	// time, not by the shape of the request. So the shape trigger identifies that a
	// SCOPE was named; the kind decides which of the two namespaces governs it.
	authz.NamespaceSubject: {"scope_id", "agent_instance_id"},
}

// ScopedAPIServices names, per namespace, the gRPC services whose methods can
// return that namespace's data. A method on one of these services that names no
// resource must be classified. Services outside every entry (auth, billing) are
// outside the selector layer entirely.
var ScopedAPIServices = map[authz.Namespace]map[string]bool{
	authz.NamespaceAgent: {
		agentpb.AgentService_ServiceDesc.ServiceName:  true,
		agentpb.ScopeService_ServiceDesc.ServiceName:  true,
		agentpb.MemoryService_ServiceDesc.ServiceName: true,
	},
	authz.NamespaceDataset: {
		datastorepb.DatasetService_ServiceDesc.ServiceName: true,
		datastorepb.SchemaService_ServiceDesc.ServiceName:  true,
		datastorepb.DataService_ServiceDesc.ServiceName:    true,
	},
	// The SUBJECT namespace shares the agent namespace's identifier space, its root
	// table, and therefore its services: a subject scope is created, read, listed and
	// destroyed by ScopeService and holds memory served by MemoryService.
	//
	// AgentService is declared too, even though its every method asserts the agent
	// kind and returns no subject scope today. It reads the SAME directory rows that
	// hold subject scopes, which is precisely the shape that produced the defect this
	// change fixes: one table, two kinds, one namespace's selectors. Declaring the
	// service is what makes the guard ASK about a future unscoped method on it;
	// leaving it out would mean the next AgentService listing ships unquestioned in
	// this namespace. The one unscoped method it has today is classified in
	// NoScopedData below, as a reviewed assertion rather than as an omission.
	authz.NamespaceSubject: {
		agentpb.AgentService_ServiceDesc.ServiceName:  true,
		agentpb.ScopeService_ServiceDesc.ServiceName:  true,
		agentpb.MemoryService_ServiceDesc.ServiceName: true,
	},
}

// FilteredListings names, per namespace, the served methods that return that
// namespace's data WITHOUT naming a single resource, so the interceptor cannot
// gate them — they must instead filter their results to the caller's visible
// resources inside the query (see agentstore.ListAgents).
//
// This is the one hole the request-shape trigger cannot close by itself, so it is
// an explicit, security-reviewed list rather than an inference. The coverage guard
// fails if a method returns scoped data, carries no resource id, and is absent
// here — which is what stops a new listing RPC from shipping unfiltered.
var FilteredListings = map[authz.Namespace]map[string]bool{
	authz.NamespaceAgent: {
		agentpb.AgentService_ListAgents_FullMethodName: true,
		// ListScopes names no single scope, so it cannot be gated. Its store query
		// filters agent-kind rows by the caller's AGENT selectors, which is this
		// namespace's half of the answer; the subject half is the entry below. The two
		// are not one filter with a kind filter in front of it: a row's kind selects
		// which namespace's selectors decide its visibility, per row.
		agentpb.ScopeService_ListScopes_FullMethodName: true,
	},
	// ListScopes returns BOTH kinds, so it is a filtered listing in the subject
	// namespace as well, and classified in both rather than exempted in one because
	// it was classified in the other.
	authz.NamespaceSubject: {
		agentpb.ScopeService_ListScopes_FullMethodName: true,
	},
	authz.NamespaceDataset: {
		// ListDatasets names no single dataset, so it cannot be gated. Its store
		// query filters by the caller's dataset selectors, exactly as ListAgents
		// does — a caller with no selectors gets an empty page, not an error.
		datastorepb.DatasetService_ListDatasets_FullMethodName: true,
	},
}

// HandlerEnforced names the served methods that DO carry a resource id but whose
// selector check belongs in the handler rather than the interceptor.
//
// CreateAgent is the only member today and the reason is structural: the agent does
// not exist yet, so the question is not "may you reach this agent" but "does one of
// your selectors already cover the id you are asking for" — a check that has to sit
// with the rest of the spawn validation (charset, region, entitlement ceiling) to
// produce a coherent error. Listing it here is what makes that a decision the
// guard test can see, rather than a method that quietly skipped enforcement.
// CreateDataset will join it for the identical reason.
//
// This map is NOT keyed by namespace: it exempts a method from the interceptor
// outright, and a method exempted in one namespace but enforced in another would
// be a trap. A handler-enforced method owns every namespace check it needs.
var HandlerEnforced = map[string]bool{
	agentpb.AgentService_CreateAgent_FullMethodName: true,
	// CreateScope joins it for the identical structural reason: the scope does not
	// exist yet, so the question is whether a selector the caller already holds
	// covers the requested id, and that check belongs with the rest of the create
	// validation (charset, kind, region, ceiling).
	agentpb.ScopeService_CreateScope_FullMethodName:         true,
	datastorepb.DatasetService_CreateDataset_FullMethodName: true,
}

// ResourceFamilyByService says how a service's not-found is WORDED, so a refusal for
// reach can be identical to the handler's own not-found on the same route.
//
// It is a separate question from the selector NAMESPACE, and the memory service is why.
// A memory route governed by the subject namespace still reports "agent" here, because
// that is what its handler has always said for an unknown id, and matching the handler
// is the whole requirement. Wording that tracked the namespace instead would make a
// subject scope's refusal distinguishable from its own not-found, which is the leak
// this exists to close.
//
// Keyed by service, not by method: the wording follows the resource the service is
// about, so a new method inherits it. TestEveryScopedServiceHasAFamily requires an
// entry for every service declared in ScopedAPIServices.
var ResourceFamilyByService = map[string]authz.ResourceFamily{
	agentpb.AgentService_ServiceDesc.ServiceName:  authz.FamilyAgent,
	agentpb.ScopeService_ServiceDesc.ServiceName:  authz.FamilyScope,
	agentpb.MemoryService_ServiceDesc.ServiceName: authz.FamilyAgent,

	datastorepb.DatasetService_ServiceDesc.ServiceName: authz.FamilyDataset,
	datastorepb.SchemaService_ServiceDesc.ServiceName:  authz.FamilyDataset,
	datastorepb.DataService_ServiceDesc.ServiceName:    authz.FamilyDataset,
}

// NoScopedData names, per namespace, the served methods on a scoped service that
// carry no resource id AND return nothing scoped to that namespace, so they need
// neither gating nor filtering.
//
// It exists so the coverage guard can distinguish "this listing was reviewed and
// returns no scoped data" from "someone forgot to classify a new RPC". Adding a
// method here is a security-reviewed assertion that its response reveals nothing
// about which resources exist.
var NoScopedData = map[authz.Namespace]map[string]bool{
	authz.NamespaceAgent: {
		// Returns the platform's configured regions — fleet configuration, identical
		// for every caller in every enterprise, with no agent in it.
		platformpb.PlatformService_ListLocations_FullMethodName:   true,
		platformpb.PlatformService_GetCapabilities_FullMethodName: true,
		// The enterprise's own formation model (add-byo-formation-model): an
		// enterprise-level setting naming the enterprise's provider, role or project
		// and model, with no scope in its request or its response.
		agentpb.MemoryService_PrepareFormationModel_FullMethodName: true,
		agentpb.MemoryService_SetFormationModel_FullMethodName:     true,
		agentpb.MemoryService_GetFormationModel_FullMethodName:     true,
		agentpb.MemoryService_RemoveFormationModel_FullMethodName:  true,
		agentpb.MemoryService_CheckFormationModel_FullMethodName:   true,
	},
	authz.NamespaceSubject: {
		// The platform's regions, for the same reason as the agent namespace: fleet
		// configuration with no scope of any kind in it.
		platformpb.PlatformService_ListLocations_FullMethodName:   true,
		platformpb.PlatformService_GetCapabilities_FullMethodName: true,
		// ListAgents is the agent-kind view. It returns no subject scope, and the
		// reason is not the kind filter it passes: it asserts the agent kind against
		// the authoritative data-plane row, so a subject scope cannot appear in it even
		// if the directory projection disagreed. That is a security-reviewed assertion
		// about a listing over a table that DOES hold subject rows, which is why it is
		// written down here rather than left to the reader.
		agentpb.AgentService_ListAgents_FullMethodName: true,
		// The formation model, for the agent namespace's reason: no scope in it.
		agentpb.MemoryService_PrepareFormationModel_FullMethodName: true,
		agentpb.MemoryService_SetFormationModel_FullMethodName:     true,
		agentpb.MemoryService_GetFormationModel_FullMethodName:     true,
		agentpb.MemoryService_RemoveFormationModel_FullMethodName:  true,
		agentpb.MemoryService_CheckFormationModel_FullMethodName:   true,
	},
	// Every dataset-scoped RPC names its dataset on the route, and ListDatasets is
	// classified as a filtered listing above, so nothing here is free of dataset
	// data. The empty map is a positive statement, not an omission: adding an RPC
	// to a datastore service without a dataset_id fails the coverage guard until
	// it is deliberately classified one way or the other.
	authz.NamespaceDataset: {},
}
