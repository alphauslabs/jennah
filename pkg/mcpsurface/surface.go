// Package mcpsurface is Jennah's Model Context Protocol surface: the tools a
// host is offered over what Jennah records for an enterprise's agents (memory,
// application datasets, approvals and their decisions, and managed agents), their
// descriptions, and what each one does. It is the ONE implementation of that
// surface (rebuild-mcp-surface). The remote endpoint in jennah-proxy serves it
// over streamable HTTP, and `jnh mcp` relays a local host's stdio to that
// endpoint rather than implementing it a second time.
//
// It reaches the platform only through Backend, so it holds no credential, no
// transport and no privilege of its own: whatever the backend's caller may do, a
// tool may do, and nothing more.
//
// READ WIDE, WRITE NARROW. A read tool names its target and the platform checks
// it against the caller's credential, as for any API call. A write tool names
// nothing: remembering writes only to the memory scope in the configuration, and
// requesting an approval uses only the configured approvers. A prompt injected
// into the conversation can therefore make a model read what the credential could
// already read, and can never send a write anywhere else.
package mcpsurface

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ServerName is the implementation name the surface reports at initialization.
// Hosts display it, so it is the product rather than a binary.
const ServerName = "jennah"

// Backend is everything the surface asks of the platform. Every call is made on
// behalf of the caller the backend was built for; the surface adds no authority.
//
// Errors carry a gRPC status where the platform refused the call, so a refusal
// can be told from a failure (see toolError).
type Backend interface {
	WhoAmI(ctx context.Context) (*authpb.WhoAmIResponse, error)
	GetScope(ctx context.Context, id string) (*agentpb.MemoryScope, error)
	ListScopes(ctx context.Context, pageSize int32, pageToken string) (*agentpb.ListScopesResponse, error)
	QueryMemory(ctx context.Context, in *agentpb.QueryMemoryRequest) (*agentpb.QueryMemoryResponse, error)
	InspectMemory(ctx context.Context, in *agentpb.InspectMemoryRequest) (*agentpb.InspectMemoryResponse, error)
	SubmitFormation(ctx context.Context, in *agentpb.SubmitFormationRequest) (*agentpb.Formation, error)
	GetFormation(ctx context.Context, scopeID, formationID string) (*agentpb.Formation, error)
	ListDatasets(ctx context.Context, pageSize int32, pageToken string) (*datastorepb.ListDatasetsResponse, error)
	GetSchema(ctx context.Context, datasetID string) (*datastorepb.GetSchemaResponse, error)
	QueryData(ctx context.Context, in *datastorepb.QueryDataRequest) (*datastorepb.QueryDataResponse, error)
	CreateApproval(ctx context.Context, in *approvalpb.CreateApprovalRequest) (*approvalpb.Approval, error)
	GetApproval(ctx context.Context, approvalID string) (*approvalpb.GetApprovalResponse, error)
	ListApprovals(ctx context.Context, in *approvalpb.ListApprovalsRequest) (*approvalpb.ListApprovalsResponse, error)
	GetGatewayStatus(ctx context.Context) (*gatewaypb.GetGatewayStatusResponse, error)
	ListGatewayPolicies(ctx context.Context) (*gatewaypb.ListGatewayPoliciesResponse, error)
	ListGatewayTokens(ctx context.Context, in *gatewaypb.ListGatewayTokensRequest) (*gatewaypb.ListGatewayTokensResponse, error)
	ListGatewayBudgets(ctx context.Context) (*gatewaypb.ListGatewayBudgetsResponse, error)
	ListGatewayPrices(ctx context.Context, in *gatewaypb.ListGatewayPricesRequest) (*gatewaypb.ListGatewayPricesResponse, error)
	ResolveGatewayPrice(ctx context.Context, model string) (*gatewaypb.ResolveGatewayPriceResponse, error)
	GetGatewayUsage(ctx context.Context, in *gatewaypb.GetGatewayUsageRequest) (*gatewaypb.GetGatewayUsageResponse, error)
	ListGatewayEvents(ctx context.Context, in *gatewaypb.ListGatewayEventsRequest) (*gatewaypb.ListGatewayEventsResponse, error)
}

// Config is what a human wrote into the host's configuration. Nothing here is
// expressible in a tool call.
type Config struct {
	// Memory is the memory scope (an agent workspace or a subject scope) that
	// remembering writes to, and that memory reads default to. Empty: no
	// remembering, and memory reads must name a scope.
	Memory string
	// Approvers are the addresses an approval is put to. request_approval is
	// published only when there is at least one.
	Approvers []string
	// Quorum is the rule an approval is decided by. Unspecified means any one
	// approver decides.
	Quorum approvalpb.Quorum
	// ApprovalTTL is how long an approval stays answerable. Zero means the
	// platform's default.
	ApprovalTTL time.Duration
	// IncludeManagedAgents publishes the Enterprise managed-agents tools
	// (list_managed_agents and describe_managed_agent) and managed-agent reach
	// metadata. Off by default on OSS deployments.
	IncludeManagedAgents bool
}

// Validate refuses a configuration the surface cannot serve.
func (c Config) Validate() error {
	if strings.ContainsAny(c.Memory, "/ \t") {
		return fmt.Errorf("memory %q is not a scope id", c.Memory)
	}
	switch c.Quorum {
	case approvalpb.Quorum_QUORUM_UNSPECIFIED, approvalpb.Quorum_QUORUM_ANY_ONE, approvalpb.Quorum_QUORUM_ALL:
	default:
		return fmt.Errorf("quorum %v is not supported here; use any-one or all", c.Quorum)
	}
	if c.ApprovalTTL < 0 {
		return fmt.Errorf("approval lifetime %v is negative", c.ApprovalTTL)
	}
	return nil
}

// Options shape a server beyond its configuration.
type Options struct {
	// Version is the implementation version reported at initialization.
	Version string
	// Report receives the one diagnostic the surface originates on its own: a
	// protocol version mismatch it was required to answer rather than refuse.
	// Where it goes is the transport's business (the proxy's operator log).
	Report func(string)
	// CheckReach verifies at the connection handshake, and on every tool listing,
	// that the credential is valid and, when a memory scope is configured, that it
	// is reachable, and fails the request naming the problem, so a bad key or a
	// misspelled scope is one error at connection rather than a denial on every
	// tool call. The remote endpoint sets it.
	CheckReach bool
}

// surface is one configured server's tools over one backend.
type surface struct {
	cfg Config
	b   Backend
}

// NewServer returns an MCP server publishing the surface for cfg over b. The
// caller must have validated cfg.
func NewServer(cfg Config, b Backend, opts Options) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: ServerName, Version: opts.Version},
		&mcp.ServerOptions{Instructions: Instructions(cfg)})
	// SupportedProtocolVersions is deliberately left unset, which declares every
	// version the vendored SDK implements. Narrowing it would manufacture
	// mismatches with hosts this server can already talk to.
	srv.AddReceivingMiddleware(reportVersionMismatch(opts.Report))
	if opts.CheckReach {
		srv.AddReceivingMiddleware(checkReach(cfg.Memory, b))
	}
	s := &surface{cfg: cfg, b: b}
	s.addTools(srv)
	return srv
}

// Published reports which tools a configuration publishes, in listing order. It
// is what describe_reach says, and what addTools registers.
func Published(cfg Config) []string {
	tools := []string{ToolDescribeReach, ToolRecall, ToolInspect}
	if cfg.Memory != "" {
		tools = append(tools, ToolWrite, ToolOutcome)
	}
	tools = append(tools, ToolListDatasets, ToolDescribeDataset, ToolQueryRows, ToolListApprovals, ToolGetApproval)
	if len(cfg.Approvers) > 0 {
		tools = append(tools, ToolRequestApproval)
	}
	tools = append(tools,
		ToolGetGatewayStatus, ToolListGatewayPolicies, ToolListGatewayTokens,
		ToolListGatewayBudgets, ToolListGatewayPrices, ToolResolveGatewayPrice,
		ToolGetGatewayUsage, ToolListGatewayEvents,
	)
	if cfg.IncludeManagedAgents {
		tools = append(tools, ToolListManagedAgents, ToolDescribeManagedAgent)
	}
	return tools
}

// addTools publishes the surface. Every description comes from descriptions.go,
// which is where the text is specified and tested.
//
// NO WRITE TOOL TAKES A TARGET, and none may ever. surface_test.go checks that
// mechanically over the published schemas rather than trusting this comment.
func (s *surface) addTools(srv *mcp.Server) {
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true}
	no := false
	write := &mcp.ToolAnnotations{IdempotentHint: true, DestructiveHint: &no}

	mcp.AddTool(srv, &mcp.Tool{Name: ToolDescribeReach, Title: "Describe what I can reach", Description: DescribeReachDescription, Annotations: ro}, s.describeReach)

	mcp.AddTool(srv, &mcp.Tool{Name: ToolRecall, Title: "Recall memory", Description: RecallDescription, Annotations: ro}, s.recall)
	mcp.AddTool(srv, &mcp.Tool{Name: ToolInspect, Title: "Inspect memory", Description: InspectDescription, Annotations: ro}, s.inspect)
	if s.cfg.Memory != "" {
		mcp.AddTool(srv, &mcp.Tool{Name: ToolWrite, Title: "Remember this conversation", Description: WriteDescription, Annotations: write}, s.remember)
		mcp.AddTool(srv, &mcp.Tool{Name: ToolOutcome, Title: "Formation outcome", Description: OutcomeDescription, Annotations: ro}, s.outcome)
	}

	mcp.AddTool(srv, &mcp.Tool{Name: ToolListDatasets, Title: "List datasets", Description: ListDatasetsDescription, Annotations: ro}, s.listDatasets)
	mcp.AddTool(srv, &mcp.Tool{Name: ToolDescribeDataset, Title: "Describe a dataset", Description: DescribeDatasetDescription, Annotations: ro}, s.describeDataset)
	mcp.AddTool(srv, &mcp.Tool{Name: ToolQueryRows, Title: "Query rows", Description: QueryRowsDescription, Annotations: ro}, s.queryRows)

	mcp.AddTool(srv, &mcp.Tool{Name: ToolListApprovals, Title: "List approvals", Description: ListApprovalsDescription, Annotations: ro}, s.listApprovals)
	mcp.AddTool(srv, &mcp.Tool{Name: ToolGetApproval, Title: "Get an approval", Description: GetApprovalDescription, Annotations: ro}, s.getApproval)
	if len(s.cfg.Approvers) > 0 {
		mcp.AddTool(srv, &mcp.Tool{Name: ToolRequestApproval, Title: "Request approval", Description: RequestApprovalDescription, Annotations: write}, s.requestApproval)
	}

	mcp.AddTool(srv, &mcp.Tool{Name: ToolGetGatewayStatus, Title: "Get Agent Gateway status", Description: GetGatewayStatusDescription, Annotations: ro}, s.getGatewayStatus)
	mcp.AddTool(srv, &mcp.Tool{Name: ToolListGatewayPolicies, Title: "List Agent Gateway policies", Description: ListGatewayPoliciesDescription, Annotations: ro}, s.listGatewayPolicies)
	mcp.AddTool(srv, &mcp.Tool{Name: ToolListGatewayTokens, Title: "List remote gateway tokens", Description: ListGatewayTokensDescription, Annotations: ro}, s.listGatewayTokens)
	mcp.AddTool(srv, &mcp.Tool{Name: ToolListGatewayBudgets, Title: "List Agent Gateway budgets", Description: ListGatewayBudgetsDescription, Annotations: ro}, s.listGatewayBudgets)
	mcp.AddTool(srv, &mcp.Tool{Name: ToolListGatewayPrices, Title: "List Agent Gateway model prices", Description: ListGatewayPricesDescription, Annotations: ro}, s.listGatewayPrices)
	mcp.AddTool(srv, &mcp.Tool{Name: ToolResolveGatewayPrice, Title: "Resolve Agent Gateway model price", Description: ResolveGatewayPriceDescription, Annotations: ro}, s.resolveGatewayPrice)
	mcp.AddTool(srv, &mcp.Tool{Name: ToolGetGatewayUsage, Title: "Get Agent Gateway usage", Description: GetGatewayUsageDescription, Annotations: ro}, s.getGatewayUsage)
	mcp.AddTool(srv, &mcp.Tool{Name: ToolListGatewayEvents, Title: "List Agent Gateway audit events", Description: ListGatewayEventsDescription, Annotations: ro}, s.listGatewayEvents)

	if s.cfg.IncludeManagedAgents {
		mcp.AddTool(srv, &mcp.Tool{Name: ToolListManagedAgents, Title: "List managed agents", Description: ListManagedAgentsDescription, Annotations: ro}, s.listManagedAgents)
		mcp.AddTool(srv, &mcp.Tool{Name: ToolDescribeManagedAgent, Title: "Describe a managed agent", Description: DescribeManagedAgentDescription, Annotations: ro}, s.describeManagedAgent)
	}
}

// toolError turns a platform failure into something a model can act on, and keeps
// a REFUSAL distinguishable from an absence.
//
// A call the credential may not make must never come back as an empty result. An
// empty result says "there is nothing", which is a fact about the data; a denial
// says "you may not look", which is a fact about the credential. Reporting the
// second as the first would have the model tell the user they have no records
// when what they have is a narrowly scoped key.
func toolError(what string, err error) error {
	if Denied(err) {
		return fmt.Errorf("%s was denied: %s (this is a permission or reach failure, not an absence of data; describe_reach shows what this credential can read)",
			what, status.Convert(err).Message())
	}
	if st, ok := status.FromError(err); ok {
		return fmt.Errorf("%s failed: %s", what, st.Message())
	}
	return fmt.Errorf("%s failed: %w", what, err)
}

// Denied reports whether err is the platform refusing the call rather than
// failing it.
func Denied(err error) bool {
	switch status.Code(err) {
	case codes.PermissionDenied, codes.Unauthenticated, codes.NotFound:
		return true
	}
	return false
}

// errNoScope is a memory read with no scope named and none configured.
var errNoScope = errors.New("no memory scope: name one with `scope` (describe_reach lists the scopes this credential reaches)")

// scopeOf is the scope a memory read addresses: the one named, else the
// configured one.
func (s *surface) scopeOf(named string) (string, error) {
	if v := strings.TrimSpace(named); v != "" {
		return v, nil
	}
	if s.cfg.Memory != "" {
		return s.cfg.Memory, nil
	}
	return "", errNoScope
}

// reachCheckedMethods are the methods that offer the surface without touching the
// platform: the connection handshake (`initialize` on the older protocol versions,
// `server/discover` on the sessionless one) and `tools/list`. A stateless request
// can list tools without any handshake, so checking the handshake alone let a
// revoked or invalid credential list the tools and fail only on its first call.
// Checking all three means no tool is offered to a credential that cannot use it.
var reachCheckedMethods = map[string]bool{"initialize": true, "server/discover": true, "tools/list": true}

// checkReach refuses the handshake, and a tool listing, when the credential is
// not valid, or when the configured memory scope is not reachable with it.
func checkReach(memory string, b Backend) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if reachCheckedMethods[method] {
				if _, err := b.WhoAmI(ctx); err != nil {
					if Denied(err) {
						return nil, fmt.Errorf("this credential was refused: %s", status.Convert(err).Message())
					}
					return nil, fmt.Errorf("could not verify the credential: %s", status.Convert(err).Message())
				}
				if memory != "" {
					if _, err := b.GetScope(ctx, memory); err != nil {
						if Denied(err) {
							return nil, fmt.Errorf("memory scope %q is not reachable with this credential: %s", memory, status.Convert(err).Message())
						}
						return nil, fmt.Errorf("could not verify memory scope %q: %s", memory, status.Convert(err).Message())
					}
				}
			}
			return next(ctx, method, req)
		}
	}
}
