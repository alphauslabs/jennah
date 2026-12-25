package main

import (
	"context"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/pkg/mcpsurface"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// mcpBackend is the MCP surface's view of the platform for ONE request: the
// backend's typed clients over the proxy's shared connection, with that request's
// bearer credential attached to every call and nothing else. It is built per
// request and discarded with it, so no credential outlives the request that
// presented it, and the platform authorizes each tool call exactly as it would the
// equivalent API call (add-remote-mcp).
type mcpBackend struct {
	bearer   string
	auth     authpb.AuthServiceClient
	scopes   agentpb.ScopeServiceClient
	memory   agentpb.MemoryServiceClient
	datasets datastorepb.DatasetServiceClient
	schema   datastorepb.SchemaServiceClient
	data     datastorepb.DataServiceClient
	approval approvalpb.ApprovalServiceClient
	gateway  gatewaypb.GatewayServiceClient
}

var _ mcpsurface.Backend = (*mcpBackend)(nil)

func newMCPBackend(conn grpc.ClientConnInterface, bearer string) *mcpBackend {
	return &mcpBackend{
		bearer:   bearer,
		auth:     authpb.NewAuthServiceClient(conn),
		scopes:   agentpb.NewScopeServiceClient(conn),
		memory:   agentpb.NewMemoryServiceClient(conn),
		datasets: datastorepb.NewDatasetServiceClient(conn),
		schema:   datastorepb.NewSchemaServiceClient(conn),
		data:     datastorepb.NewDataServiceClient(conn),
		approval: approvalpb.NewApprovalServiceClient(conn),
		gateway:  gatewaypb.NewGatewayServiceClient(conn),
	}
}

// out attaches this request's credential, replacing any outgoing authorization
// already on ctx, so a call can never carry another request's.
func (b *mcpBackend) out(ctx context.Context) context.Context {
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	md.Set("authorization", "Bearer "+b.bearer)
	return metadata.NewOutgoingContext(ctx, md)
}

func (b *mcpBackend) WhoAmI(ctx context.Context) (*authpb.WhoAmIResponse, error) {
	return b.auth.WhoAmI(b.out(ctx), &authpb.WhoAmIRequest{})
}

func (b *mcpBackend) GetScope(ctx context.Context, id string) (*agentpb.MemoryScope, error) {
	r, err := b.scopes.GetScope(b.out(ctx), &agentpb.GetScopeRequest{ScopeId: id})
	return r.GetScope(), err
}

func (b *mcpBackend) ListScopes(ctx context.Context, pageSize int32, pageToken string) (*agentpb.ListScopesResponse, error) {
	return b.scopes.ListScopes(b.out(ctx), &agentpb.ListScopesRequest{PageSize: pageSize, PageToken: pageToken})
}

func (b *mcpBackend) ListDatasets(ctx context.Context, pageSize int32, pageToken string) (*datastorepb.ListDatasetsResponse, error) {
	return b.datasets.ListDatasets(b.out(ctx), &datastorepb.ListDatasetsRequest{PageSize: pageSize, PageToken: pageToken})
}

func (b *mcpBackend) GetSchema(ctx context.Context, datasetID string) (*datastorepb.GetSchemaResponse, error) {
	return b.schema.GetSchema(b.out(ctx), &datastorepb.GetSchemaRequest{DatasetId: datasetID})
}

func (b *mcpBackend) QueryData(ctx context.Context, in *datastorepb.QueryDataRequest) (*datastorepb.QueryDataResponse, error) {
	return b.data.QueryData(b.out(ctx), in)
}

func (b *mcpBackend) ListApprovals(ctx context.Context, in *approvalpb.ListApprovalsRequest) (*approvalpb.ListApprovalsResponse, error) {
	return b.approval.ListApprovals(b.out(ctx), in)
}

func (b *mcpBackend) QueryMemory(ctx context.Context, in *agentpb.QueryMemoryRequest) (*agentpb.QueryMemoryResponse, error) {
	return b.memory.QueryMemory(b.out(ctx), in)
}

func (b *mcpBackend) InspectMemory(ctx context.Context, in *agentpb.InspectMemoryRequest) (*agentpb.InspectMemoryResponse, error) {
	return b.memory.InspectMemory(b.out(ctx), in)
}

func (b *mcpBackend) SubmitFormation(ctx context.Context, in *agentpb.SubmitFormationRequest) (*agentpb.Formation, error) {
	r, err := b.memory.SubmitFormation(b.out(ctx), in)
	return r.GetFormation(), err
}

func (b *mcpBackend) GetFormation(ctx context.Context, scopeID, formationID string) (*agentpb.Formation, error) {
	r, err := b.memory.GetFormation(b.out(ctx), &agentpb.GetFormationRequest{ScopeId: scopeID, FormationId: formationID})
	return r.GetFormation(), err
}

func (b *mcpBackend) CreateApproval(ctx context.Context, in *approvalpb.CreateApprovalRequest) (*approvalpb.Approval, error) {
	r, err := b.approval.CreateApproval(b.out(ctx), in)
	return r.GetApproval(), err
}

func (b *mcpBackend) GetApproval(ctx context.Context, approvalID string) (*approvalpb.GetApprovalResponse, error) {
	return b.approval.GetApproval(b.out(ctx), &approvalpb.GetApprovalRequest{ApprovalId: approvalID})
}

func (b *mcpBackend) GetGatewayStatus(ctx context.Context) (*gatewaypb.GetGatewayStatusResponse, error) {
	return b.gateway.GetGatewayStatus(b.out(ctx), &gatewaypb.GetGatewayStatusRequest{})
}

func (b *mcpBackend) ListGatewayPolicies(ctx context.Context) (*gatewaypb.ListGatewayPoliciesResponse, error) {
	return b.gateway.ListGatewayPolicies(b.out(ctx), &gatewaypb.ListGatewayPoliciesRequest{})
}

func (b *mcpBackend) ListGatewayTokens(ctx context.Context, in *gatewaypb.ListGatewayTokensRequest) (*gatewaypb.ListGatewayTokensResponse, error) {
	return b.gateway.ListGatewayTokens(b.out(ctx), in)
}

func (b *mcpBackend) ListGatewayBudgets(ctx context.Context) (*gatewaypb.ListGatewayBudgetsResponse, error) {
	return b.gateway.ListGatewayBudgets(b.out(ctx), &gatewaypb.ListGatewayBudgetsRequest{})
}

func (b *mcpBackend) ListGatewayPrices(ctx context.Context, in *gatewaypb.ListGatewayPricesRequest) (*gatewaypb.ListGatewayPricesResponse, error) {
	return b.gateway.ListGatewayPrices(b.out(ctx), in)
}

func (b *mcpBackend) ResolveGatewayPrice(ctx context.Context, model string) (*gatewaypb.ResolveGatewayPriceResponse, error) {
	return b.gateway.ResolveGatewayPrice(b.out(ctx), &gatewaypb.ResolveGatewayPriceRequest{Model: model})
}

func (b *mcpBackend) GetGatewayUsage(ctx context.Context, in *gatewaypb.GetGatewayUsageRequest) (*gatewaypb.GetGatewayUsageResponse, error) {
	return b.gateway.GetGatewayUsage(b.out(ctx), in)
}

func (b *mcpBackend) ListGatewayEvents(ctx context.Context, in *gatewaypb.ListGatewayEventsRequest) (*gatewaypb.ListGatewayEventsResponse, error) {
	return b.gateway.ListGatewayEvents(b.out(ctx), in)
}
