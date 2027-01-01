package subcmds

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
)

// GatewayCmd manages enterprise LLM and MCP gateway policies, budgets, and
// audit/usage telemetry.
func GatewayCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gateway",
		Short: "Manage LLM and MCP gateway policies, budgets, model prices, remote gateway tokens, and traffic telemetry",
	}
	cmd.AddCommand(
		gatewayStatusCmd(),
		gatewayPoliciesCmd(),
		gatewayBudgetsCmd(),
		gatewayPricesCmd(),
		gatewayTokensCmd(),
		gatewayEventsCmd(),
		gatewayUsageCmd(),
	)
	return cmd
}

func (c *apiClient) getGatewayStatus(ctx context.Context, accessToken string, q url.Values, out *gatewaypb.GetGatewayStatusResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, withQuery("/v1/gateway/status", q), accessToken, nil, out)
}

func (c *apiClient) listGatewayPolicies(ctx context.Context, accessToken string, out *gatewaypb.ListGatewayPoliciesResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, "/v1/gateway/policies", accessToken, nil, out)
}

func (c *apiClient) upsertGatewayPolicy(ctx context.Context, accessToken, id string, in *gatewaypb.UpsertGatewayPolicyRequest, out *gatewaypb.UpsertGatewayPolicyResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPut, "/v1/gateway/policies/"+url.PathEscape(id), accessToken, in, out)
}

func (c *apiClient) deleteGatewayPolicy(ctx context.Context, accessToken, id string, out *gatewaypb.DeleteGatewayPolicyResponse) (int, error) {
	return c.authedProto(ctx, http.MethodDelete, "/v1/gateway/policies/"+url.PathEscape(id), accessToken, nil, out)
}

func (c *apiClient) listGatewayBudgets(ctx context.Context, accessToken string, out *gatewaypb.ListGatewayBudgetsResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, "/v1/gateway/budgets", accessToken, nil, out)
}

func (c *apiClient) upsertGatewayBudget(ctx context.Context, accessToken, id string, in *gatewaypb.UpsertGatewayBudgetRequest, out *gatewaypb.UpsertGatewayBudgetResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPut, "/v1/gateway/budgets/"+url.PathEscape(id), accessToken, in, out)
}

func (c *apiClient) deleteGatewayBudget(ctx context.Context, accessToken, id string, out *gatewaypb.DeleteGatewayBudgetResponse) (int, error) {
	return c.authedProto(ctx, http.MethodDelete, "/v1/gateway/budgets/"+url.PathEscape(id), accessToken, nil, out)
}

func (c *apiClient) listGatewayEvents(ctx context.Context, accessToken string, q url.Values, out *gatewaypb.ListGatewayEventsResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, withQuery("/v1/gateway/events", q), accessToken, nil, out)
}

func (c *apiClient) getGatewayUsage(ctx context.Context, accessToken string, q url.Values, out *gatewaypb.GetGatewayUsageResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, withQuery("/v1/gateway/usage", q), accessToken, nil, out)
}

func (c *apiClient) getGatewayUsageSeries(ctx context.Context, accessToken string, q url.Values, out *gatewaypb.GetGatewayUsageSeriesResponse) (int, error) {
	return c.authedProto(ctx, http.MethodGet, withQuery("/v1/gateway/usage/series", q), accessToken, nil, out)
}

func (c *apiClient) listGatewayTokens(ctx context.Context, accessToken string, includeRevoked bool, out *gatewaypb.ListGatewayTokensResponse) (int, error) {
	q := url.Values{}
	if includeRevoked {
		q.Set("includeRevoked", "true")
	}
	return c.authedProto(ctx, http.MethodGet, withQuery("/v1/gateway/tokens", q), accessToken, nil, out)
}

func (c *apiClient) createGatewayToken(ctx context.Context, accessToken string, in *gatewaypb.CreateGatewayTokenRequest, out *gatewaypb.CreateGatewayTokenResponse) (int, error) {
	return c.authedProto(ctx, http.MethodPost, "/v1/gateway/tokens", accessToken, in, out)
}

func (c *apiClient) revokeGatewayToken(ctx context.Context, accessToken, id string, out *gatewaypb.RevokeGatewayTokenResponse) (int, error) {
	return c.authedProto(ctx, http.MethodDelete, "/v1/gateway/tokens/"+url.PathEscape(id), accessToken, nil, out)
}

func gatewayStatusCmd() *cobra.Command {
	var fresh bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show deployment gateway governance status and defaults",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			q := url.Values{}
			if fresh {
				q.Set("bypassCache", "true")
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out gatewaypb.GetGatewayStatusResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.getGatewayStatus(ctx, tok, q, &out)
			}); err != nil {
				return err
			}
			return printRecord(gatewayStatusView, &out, &out)
		},
	}
	cmd.Flags().BoolVar(&fresh, "fresh", false, "bypass server read cache and read directly from the database")
	return cmd
}

func gatewayPoliciesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "policies",
		Short: "Manage enterprise gateway allow/deny policies",
	}
	cmd.AddCommand(
		gatewayPoliciesListCmd(),
		gatewayPoliciesSetCmd(),
		gatewayPoliciesDeleteCmd(),
	)
	return cmd
}

func gatewayPoliciesListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List ordered enterprise and operator-enforced gateway policies",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out gatewaypb.ListGatewayPoliciesResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.listGatewayPolicies(ctx, tok, &out)
			}); err != nil {
				return err
			}
			all := make([]*gatewaypb.GatewayPolicy, 0, len(out.GetOperatorPolicies())+len(out.GetPolicies()))
			all = append(all, out.GetOperatorPolicies()...)
			all = append(all, out.GetPolicies()...)
			return printListing(gatewayPolicyView, all, &out, listNotes{empty: "No gateway policies configured."})
		},
	}
}

func gatewayPoliciesSetCmd() *cobra.Command {
	var (
		effect          string
		priority        int32
		enabled         bool
		description     string
		roles           []string
		keyIDs          []string
		models          []string
		mcpTools        []string
		paths           []string
		requireApproval bool
		approvers       []string
		approvalQuorum  string
		approvalTTL     time.Duration
		captureDataset  string
		captureBodies   bool
	)
	cmd := &cobra.Command{
		Use:   "set <policy-id>",
		Short: "Create or replace an enterprise gateway policy",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			eff, err := parseGatewayEffectFlag(effect)
			if err != nil {
				return err
			}
			quorum, err := parseGatewayQuorumFlag(approvalQuorum)
			if err != nil {
				return err
			}
			if approvalTTL < 0 || approvalTTL%time.Second != 0 {
				return fmt.Errorf("--approval-ttl must be a positive number of whole seconds, got %v", approvalTTL)
			}
			pid := strings.TrimSpace(args[0])
			req := &gatewaypb.UpsertGatewayPolicyRequest{
				PolicyId:        pid,
				Priority:        priority,
				Enabled:         enabled,
				Effect:          eff,
				Description:     description,
				Roles:           roles,
				KeyIds:          keyIDs,
				Models:          models,
				McpTools:        mcpTools,
				Paths:           paths,
				RequireApproval: requireApproval,
				CaptureDataset:  captureDataset,
				CaptureBodies:   captureBodies,

				Approvers:          approvers,
				ApprovalQuorum:     quorum,
				ApprovalTtlSeconds: int32(min(approvalTTL/time.Second, math.MaxInt32)),
			}
			if params.DryRun {
				return printDryRun(http.MethodPut, "/v1/gateway/policies/"+url.PathEscape(pid), req)
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out gatewaypb.UpsertGatewayPolicyResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.upsertGatewayPolicy(ctx, tok, pid, req, &out)
			}); err != nil {
				return err
			}
			return printRecord(gatewayPolicyView, out.GetPolicy(), &out)
		},
	}
	f := cmd.Flags()
	f.StringVar(&effect, "effect", "allow", "policy effect: allow or deny")
	f.Int32Var(&priority, "priority", 100, "evaluation priority (lower runs first)")
	f.BoolVar(&enabled, "enabled", true, "whether the policy is active")
	f.StringVar(&description, "description", "", "human-readable description")
	f.StringSliceVar(&roles, "roles", nil, "caller roles to match (comma-separated or repeatable)")
	f.StringSliceVar(&keyIDs, "key-ids", nil, "API key IDs to match (comma-separated or repeatable)")
	f.StringSliceVar(&models, "models", nil, "model glob patterns to match (for example, *opus*)")
	f.StringSliceVar(&mcpTools, "mcp-tools", nil, "MCP tool glob patterns to match")
	f.StringSliceVar(&paths, "paths", nil, "request path glob patterns to match")
	f.BoolVar(&requireApproval, "require-approval", false, "hold matching requests for human approval. Jennah asks --approvers about each MCP tool call; other requests need x-jennah-approval-id")
	f.StringSliceVar(&approvers, "approvers", nil, "emails of the people to ask (comma-separated or repeatable); required with --require-approval and --mcp-tools")
	f.StringVar(&approvalQuorum, "approval-quorum", "", "who must approve: any (the default, one approver decides) or all")
	f.DurationVar(&approvalTTL, "approval-ttl", 0, "how long approvers have to answer, and an approval stays usable (server default when unset, at most 720h)")
	f.StringVar(&captureDataset, "capture-dataset", "", "optional enterprise dataset ID for trace capture")
	f.BoolVar(&captureBodies, "capture-bodies", false, "also capture prompt and response text (requires --capture-dataset)")
	return cmd
}

func parseGatewayQuorumFlag(v string) (gatewaypb.GatewayApprovalQuorum, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "":
		return gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_UNSPECIFIED, nil
	case "any":
		return gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_ANY_ONE, nil
	case "all":
		return gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_ALL, nil
	}
	return 0, fmt.Errorf("unknown --approval-quorum %q (want any or all)", v)
}

// gatewayPolicyApproval is who a policy asks, such as "any of a@x.com,b@x.com
// within 72h0m0s".
func gatewayPolicyApproval(p *gatewaypb.GatewayPolicy) string {
	switch {
	case !p.GetRequireApproval():
		return "-"
	case len(p.GetApprovers()) == 0:
		return "required, no approvers"
	}
	who := "any of "
	if p.GetApprovalQuorum() == gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_ALL {
		who = "all of "
	}
	return who + strings.Join(p.GetApprovers(), ",") + " within " + (time.Duration(p.GetApprovalTtlSeconds()) * time.Second).String()
}

func gatewayPoliciesDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "delete <policy-id>",
		Short: "Delete an enterprise gateway policy",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			pid := strings.TrimSpace(args[0])
			if params.DryRun {
				return printDryRun(http.MethodDelete, "/v1/gateway/policies/"+url.PathEscape(pid), nil)
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out gatewaypb.DeleteGatewayPolicyResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.deleteGatewayPolicy(ctx, tok, pid, &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				if out.GetDeleted() {
					fmt.Fprintf(stdout, "Deleted gateway policy %s.\n", pid)
				} else {
					fmt.Fprintf(stdout, "Gateway policy %s was not found.\n", pid)
				}
			})
		},
	}
}

func gatewayBudgetsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "budgets",
		Short: "Manage enterprise and API-key token and USD budgets",
	}
	cmd.AddCommand(
		gatewayBudgetsListCmd(),
		gatewayBudgetsSetCmd(),
		gatewayBudgetsDeleteCmd(),
	)
	return cmd
}

func gatewayBudgetsListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List gateway budgets and current UTC window usage",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out gatewaypb.ListGatewayBudgetsResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.listGatewayBudgets(ctx, tok, &out)
			}); err != nil {
				return err
			}
			return printListing(gatewayBudgetView, out.GetBudgets(), &out, listNotes{empty: "No gateway budgets configured."})
		},
	}
}

func gatewayBudgetsSetCmd() *cobra.Command {
	var (
		scope     string
		keyID     string
		period    string
		maxTokens int64
		maxUSD    float64
		enabled   bool
	)
	cmd := &cobra.Command{
		Use:   "set <budget-id>",
		Short: "Create or replace a gateway token or USD budget",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sk, err := parseGatewayScopeFlag(scope)
			if err != nil {
				return err
			}
			per, err := parseGatewayPeriodFlag(period)
			if err != nil {
				return err
			}
			if maxUSD < 0 {
				return fmt.Errorf("--max-usd must be non-negative")
			}
			bid := strings.TrimSpace(args[0])
			req := &gatewaypb.UpsertGatewayBudgetRequest{
				BudgetId:     bid,
				ScopeKind:    sk,
				ScopeId:      strings.TrimSpace(keyID),
				Period:       per,
				MaxTokens:    maxTokens,
				MaxUsdMicros: int64(math.Round(maxUSD * 1_000_000)),
				Enabled:      enabled,
			}
			if params.DryRun {
				return printDryRun(http.MethodPut, "/v1/gateway/budgets/"+url.PathEscape(bid), req)
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out gatewaypb.UpsertGatewayBudgetResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.upsertGatewayBudget(ctx, tok, bid, req, &out)
			}); err != nil {
				return err
			}
			return printRecord(gatewayBudgetView, out.GetBudget(), &out)
		},
	}
	f := cmd.Flags()
	f.StringVar(&scope, "scope", "enterprise", "budget scope: enterprise or api_key")
	f.StringVar(&keyID, "key-id", "", "API key ID (required when --scope=api_key)")
	f.StringVar(&period, "period", "daily", "UTC window period: daily or monthly")
	f.Int64Var(&maxTokens, "max-tokens", 0, "maximum total tokens in the UTC window (0 for no token cap)")
	f.Float64Var(&maxUSD, "max-usd", 0, "maximum USD spend in the UTC window (0 for no USD cap)")
	f.BoolVar(&enabled, "enabled", true, "whether the budget is active")
	return cmd
}

func gatewayBudgetsDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "delete <budget-id>",
		Short: "Delete a gateway budget",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			bid := strings.TrimSpace(args[0])
			if params.DryRun {
				return printDryRun(http.MethodDelete, "/v1/gateway/budgets/"+url.PathEscape(bid), nil)
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out gatewaypb.DeleteGatewayBudgetResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.deleteGatewayBudget(ctx, tok, bid, &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				if out.GetDeleted() {
					fmt.Fprintf(stdout, "Deleted gateway budget %s.\n", bid)
				} else {
					fmt.Fprintf(stdout, "Gateway budget %s was not found.\n", bid)
				}
			})
		},
	}
}

func gatewayTokensCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "tokens",
		Short: "Manage tokens for agentgateway instances running in your own network",
		Long: `Create, list, and revoke gateway tokens for your active enterprise.

A gateway token lets one agentgateway running in your own network sign in to
Jennah. It works for this enterprise only, and does not expire. Create one per
gateway, so that you can tell their traffic apart and revoke one on its own.

Creating and revoking need an interactive login (` + "`jnh login`" + `): no API key can
create or revoke a gateway token.`,
	}
	cmd.AddCommand(
		gatewayTokensCreateCmd(),
		gatewayTokensListCmd(),
		gatewayTokensRevokeCmd(),
	)
	return cmd
}

func gatewayTokensCreateCmd() *cobra.Command {
	var kind string
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a gateway or OTLP sink token and print it once",
		Long: `Create a token for one inline agentgateway or passive OTLP telemetry sink,
named so that you can recognize it later (for example, aws-prod or anthropic-otlp).

The token is shown exactly once. If it is lost, revoke it and create another.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Refused before the token exists: a projection would drop the one copy
			// of it.
			if pres.projecting() {
				return refuse(ReasonConflictingFlags,
					"%s cannot be used when creating a gateway token: it is shown exactly once and would be dropped",
					projectionFlag()).withHint("use -o json to capture the whole response, token included")
			}
			name := strings.TrimSpace(args[0])
			if name == "" {
				return errors.New("the token name must not be empty")
			}
			pbKind, err := parseGatewayTokenKindFlag(kind)
			if err != nil {
				return err
			}
			req := &gatewaypb.CreateGatewayTokenRequest{Name: name, Kind: pbKind}
			if params.DryRun {
				return printDryRun(http.MethodPost, "/v1/gateway/tokens", req)
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "create a gateway token"); err != nil {
				return err
			}
			var out gatewaypb.CreateGatewayTokenResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.createGatewayToken(ctx, tok, req, &out)
			}); err != nil {
				return err
			}
			if pres.format.structured() {
				return printProto(&out)
			}
			fmt.Fprintf(stdout, "\nToken id: %s\n", out.GetToken().GetTokenId())
			fmt.Fprintf(stdout, "Kind:     %s\n", shortGatewayTokenKind(out.GetToken().GetKind()))
			fmt.Fprintf(stdout, "Token:    %s\n\n", out.GetRawToken())
			fmt.Fprintln(stdout, "This token is shown exactly once and cannot be retrieved again. Store it now.")
			if pbKind == gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_OTLP {
				fmt.Fprintln(stdout, "This token is ingest-only (rejected on ext_authz).")
				fmt.Fprintln(stdout, "Send it with Authorization: Bearer <token> to your OTLP/HTTP endpoint:")
				fmt.Fprintln(stdout, "  export OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf")
				fmt.Fprintln(stdout, "  export OTEL_EXPORTER_OTLP_ENDPOINT=\"https://jennah.alphaus.cloud\"")
				fmt.Fprintf(stdout, "  export OTEL_EXPORTER_OTLP_HEADERS=\"Authorization=Bearer %s\"\n", out.GetRawToken())
			} else {
				fmt.Fprintln(stdout, "Configure agentgateway to send it as x-jennah-gateway-secret on its extAuthz and tracing connections.")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&kind, "kind", "gateway", "token kind: gateway (inline agentgateway) or otlp (ingest-only OTLP sink)")
	return cmd
}

func gatewayTokensListCmd() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List active gateway tokens (never the tokens themselves)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out gatewaypb.ListGatewayTokensResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.listGatewayTokens(ctx, tok, all, &out)
			}); err != nil {
				return err
			}
			empty := "No active gateway tokens. Use --all to include revoked ones."
			if all {
				empty = "No gateway tokens."
			}
			// The plan's limit, best effort: the listing does not fail over it.
			var footer string
			var st gatewaypb.GetGatewayStatusResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.getGatewayStatus(ctx, tok, nil, &st)
			}); err == nil && (st.GetMaxGatewayTokens() > 0 || st.GetMaxOtlpTokens() > 0) {
				var parts []string
				if st.GetMaxGatewayTokens() > 0 {
					parts = append(parts, fmt.Sprintf("gateway tokens: %s", gatewayTokenCount(&st)))
				}
				if st.GetMaxOtlpTokens() > 0 {
					parts = append(parts, fmt.Sprintf("OTLP sink tokens: %s", otlpTokenCount(&st)))
				}
				footer = fmt.Sprintf("Active %s that your plan allows. Revoking one frees its place.", strings.Join(parts, ", "))
			}
			return printListing(gatewayTokenView, out.GetTokens(), &out, listNotes{empty: empty, footer: footer})
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "include revoked tokens")
	return cmd
}

func gatewayTokensRevokeCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "revoke <token-id>",
		Short: "Revoke a gateway token (takes effect within seconds)",
		Long: `Revoke a gateway token. The agentgateway using it is refused within seconds, and
the token cannot be restored.

A gateway set to failureMode: allow lets requests through, unchecked, once its
token is revoked. Stop that gateway as well.

This looks the token up first, shows you its name, and asks you to confirm.
--yes skips both, for scripts.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(completeGatewayTokenIDs),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := strings.TrimSpace(args[0])
			if id == "" {
				return errors.New("the token id must not be empty")
			}
			if params.DryRun {
				return printDryRun(http.MethodDelete, "/v1/gateway/tokens/"+url.PathEscape(id), nil)
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "revoke a gateway token"); err != nil {
				return err
			}
			if !yes {
				if err := confirmGatewayTokenRevoke(ctx, cl, creds, id); err != nil {
					return err
				}
			}
			var out gatewaypb.RevokeGatewayTokenResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.revokeGatewayToken(ctx, tok, id, &out)
			}); err != nil {
				return err
			}
			// An error, so that a script with a mistyped id does not take it as done.
			if !out.GetRevoked() {
				return fmt.Errorf("nothing was revoked: no active gateway token with id %q in this enterprise (run: jnh gateway tokens list --all)", id)
			}
			return printReceipt(&out, func() {
				fmt.Fprintf(stdout, "Revoked gateway token %s.\n", id)
			})
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip the lookup and the confirmation prompt (required when stdin is not a terminal)")
	return cmd
}

// confirmGatewayTokenRevoke shows which token id names and asks the caller to
// confirm. A failed lookup stops the command instead of revoking unchecked.
func confirmGatewayTokenRevoke(ctx context.Context, cl *apiClient, creds *Credentials, id string) error {
	var out gatewaypb.ListGatewayTokensResponse
	if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
		return cl.listGatewayTokens(ctx, tok, false, &out)
	}); err != nil {
		return fmt.Errorf("could not list gateway tokens to confirm which one %q is: %w (pass --yes to revoke without the check)", id, err)
	}
	for _, t := range out.GetTokens() {
		if t.GetTokenId() != id {
			continue
		}
		fmt.Fprintln(stderr, "About to revoke:")
		w := tabwriter.NewWriter(stderr, 0, 2, 2, ' ', 0)
		fmt.Fprintf(w, "  TOKEN ID\t%s\n", t.GetTokenId())
		fmt.Fprintf(w, "  NAME\t%s\n", cell(dashIfEmpty(t.GetName())))
		fmt.Fprintf(w, "  LAST4\t%s\n", dashIfEmpty(t.GetLast4()))
		fmt.Fprintf(w, "  CREATED\t%s\n", dashIfEmpty(formatTimestamp(t.GetCreatedAt())))
		fmt.Fprintf(w, "  LAST USED\t%s\n", dashIfEmpty(formatTimestamp(t.GetLastUsedAt())))
		w.Flush()
		fmt.Fprintln(stderr, "The gateway using this token stops being accepted. This cannot be undone.")
		return confirmRevoke(fmt.Sprintf("revoke gateway token %q", id))
	}
	return fmt.Errorf("no active gateway token with id %q in this enterprise (run: jnh gateway tokens list --all)", id)
}

func completeGatewayTokenIDs(cmd *cobra.Command) ([]string, error) {
	cl, creds, err := session()
	if err != nil {
		return nil, err
	}
	var out gatewaypb.ListGatewayTokensResponse
	if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
		return cl.listGatewayTokens(cmd.Context(), tok, false, &out)
	}); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out.GetTokens()))
	for _, t := range out.GetTokens() {
		ids = append(ids, t.GetTokenId()+"\t"+t.GetName())
	}
	return ids, nil
}

func gatewayEventsCmd() *cobra.Command {
	var (
		limit     int32
		pageToken string
		outcome   string
		model     string
		mcpTool   string
		keyID     string
		actorID   string
		gatewayID string
		since     string
		until     string
		fresh     bool
	)
	cmd := &cobra.Command{
		Use:   "events",
		Short: "List governed gateway audit events newest first",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			q := url.Values{}
			if limit > 0 {
				q.Set("pageSize", strconv.Itoa(int(limit)))
			}
			if pageToken != "" {
				q.Set("pageToken", pageToken)
			}
			if outcome != "" {
				o, err := parseGatewayOutcomeFlag(outcome)
				if err != nil {
					return err
				}
				q.Set("outcome", o.String())
			}
			if model != "" {
				q.Set("model", model)
			}
			if mcpTool != "" {
				q.Set("mcpTool", mcpTool)
			}
			if keyID != "" {
				q.Set("keyId", keyID)
			}
			if v := strings.TrimSpace(actorID); v != "" {
				q.Set("actorId", v)
			}
			if gatewayID != "" {
				q.Set("gatewayTokenId", gatewayID)
			}
			now := time.Now().UTC()
			if since != "" {
				t, err := parseGatewayTimeFlag("--since", since, now)
				if err != nil {
					return err
				}
				q.Set("since", t.Format(time.RFC3339Nano))
			}
			if until != "" {
				t, err := parseGatewayTimeFlag("--until", until, now)
				if err != nil {
					return err
				}
				q.Set("until", t.Format(time.RFC3339Nano))
			}
			if fresh {
				q.Set("bypassCache", "true")
			}

			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out gatewaypb.ListGatewayEventsResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.listGatewayEvents(ctx, tok, q, &out)
			}); err != nil {
				return err
			}
			var notes listNotes
			notes.empty = "No gateway events found."
			if out.GetNextPageToken() != "" {
				notes.footer = fmt.Sprintf("Next page: --page-token %s", out.GetNextPageToken())
			}
			return printListing(gatewayEventView, out.GetEvents(), &out, notes)
		},
	}
	f := cmd.Flags()
	f.Int32Var(&limit, "limit", 50, "maximum events to return per page (1-200)")
	f.StringVar(&pageToken, "page-token", "", "cursor returned by a previous page")
	f.StringVar(&outcome, "outcome", "", "filter by outcome: allow, deny, or error")
	f.StringVar(&model, "model", "", "filter by exact model name")
	f.StringVar(&mcpTool, "mcp-tool", "", "filter by exact MCP tool name")
	f.StringVar(&keyID, "key-id", "", "filter by API key ID")
	f.StringVar(&actorID, "actor-id", "", "filter by caller actor ID (for example, OTLP email or JWT subject)")
	f.StringVar(&gatewayID, "gateway", "", "filter by gateway token ID (see: jnh gateway tokens list)")
	f.StringVar(&since, "since", "", "inclusive start time (duration like 24h, 7d, or RFC3339)")
	f.StringVar(&until, "until", "", "exclusive end time (duration or RFC3339)")
	f.BoolVar(&fresh, "fresh", false, "bypass server read cache and read directly from the database")
	return cmd
}

func gatewayUsageCmd() *cobra.Command {
	var since, until, model, keyID, actorID, userID, month, rangePreset string
	var allTime, daily, monthly, byUser, fresh bool
	var top int
	cmd := &cobra.Command{
		Use:   "usage",
		Short: "Show aggregated gateway request, token, and USD spend totals or time series",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			sinceChanged := cmd.Flags().Changed("since")
			untilChanged := cmd.Flags().Changed("until")
			month = strings.TrimSpace(month)
			rangePreset = strings.TrimSpace(rangePreset)
			actorID = strings.TrimSpace(actorID)
			userID = strings.TrimSpace(userID)
			model = strings.TrimSpace(model)
			keyID = strings.TrimSpace(keyID)

			if top < 0 {
				return fmt.Errorf("--top must be 0 or greater, got %d", top)
			}

			if daily && monthly {
				return refuse(ReasonConflictingFlags, "--daily and --monthly are mutually exclusive")
			}
			if (daily || monthly) && allTime {
				return refuse(ReasonConflictingFlags, "--all cannot be combined with --daily or --monthly")
			}
			if (daily || monthly) && byUser {
				return refuse(ReasonConflictingFlags, "--by-user cannot be combined with --daily or --monthly")
			}
			if month != "" && (allTime || rangePreset != "" || sinceChanged || untilChanged || daily || monthly) {
				return refuse(ReasonConflictingFlags, "--month cannot be combined with --all, --range, --since, --until, --daily, or --monthly")
			}
			if rangePreset != "" && (allTime || month != "" || sinceChanged || untilChanged || daily || monthly) {
				return refuse(ReasonConflictingFlags, "--range cannot be combined with --all, --month, --since, --until, --daily, or --monthly")
			}
			if !daily && !monthly && (model != "" || keyID != "" || actorID != "" || userID != "") {
				return refuse(ReasonConflictingFlags, "--model, --key-id, --actor-id, and --user apply only with --daily or --monthly")
			}
			if userID != "" && (keyID != "" || actorID != "") {
				return refuse(ReasonConflictingFlags, "--user cannot be combined with --key-id or --actor-id")
			}
			if model != "" && (actorID != "" || userID != "") {
				return refuse(ReasonConflictingFlags, "--model cannot be combined with --actor-id or --user")
			}
			if daily || monthly {
				q := url.Values{}
				gran := gatewaypb.GatewayUsageGranularity_GATEWAY_USAGE_GRANULARITY_DAILY
				if monthly {
					gran = gatewaypb.GatewayUsageGranularity_GATEWAY_USAGE_GRANULARITY_MONTHLY
				}
				q.Set("granularity", gran.String())
				now := time.Now().UTC()
				if sinceChanged && strings.TrimSpace(since) != "" {
					t, err := parseGatewayTimeFlag("--since", since, now)
					if err != nil {
						return err
					}
					q.Set("since", t.Format(time.RFC3339Nano))
				}
				if untilChanged && strings.TrimSpace(until) != "" {
					t, err := parseGatewayTimeFlag("--until", until, now)
					if err != nil {
						return err
					}
					q.Set("until", t.Format(time.RFC3339Nano))
				}
				if model != "" {
					q.Set("model", model)
				}
				if keyID != "" {
					q.Set("keyId", keyID)
				}
				if actorID != "" {
					q.Set("actorId", actorID)
				}
				if userID != "" {
					q.Set("userId", userID)
				}
				if fresh {
					q.Set("bypassCache", "true")
				}
				ctx := cmd.Context()
				cl, creds, err := session()
				if err != nil {
					return err
				}
				var out gatewaypb.GetGatewayUsageSeriesResponse
				if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
					return cl.getGatewayUsageSeries(ctx, tok, q, &out)
				}); err != nil {
					return err
				}
				return printListing(gatewayUsageBucketView(gran), out.GetBuckets(), &out, listNotes{})
			}
			q := url.Values{}
			now := time.Now().UTC()
			switch {
			case month != "":
				q.Set("month", month)
			case rangePreset != "":
				rs, ru, rAll, err := resolveGatewayRangePreset(rangePreset, now)
				if err != nil {
					return err
				}
				if rAll {
					q.Set("allTime", "true")
				} else {
					if !rs.IsZero() {
						q.Set("since", rs.Format(time.RFC3339Nano))
					}
					if !ru.IsZero() {
						q.Set("until", ru.Format(time.RFC3339Nano))
					}
				}
			case allTime:
				if sinceChanged || untilChanged {
					return refuse(ReasonConflictingFlags, "--all cannot be combined with --since or --until")
				}
				q.Set("allTime", "true")
			default:
				if since != "" {
					t, err := parseGatewayTimeFlag("--since", since, now)
					if err != nil {
						return err
					}
					q.Set("since", t.Format(time.RFC3339Nano))
				}
				if until != "" {
					t, err := parseGatewayTimeFlag("--until", until, now)
					if err != nil {
						return err
					}
					q.Set("until", t.Format(time.RFC3339Nano))
				}
			}
			if fresh {
				q.Set("bypassCache", "true")
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out gatewaypb.GetGatewayUsageResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.getGatewayUsage(ctx, tok, q, &out)
			}); err != nil {
				return err
			}
			if byUser {
				return printListing(gatewayUserUsageView, out.GetByUser(), &out, listNotes{})
			}
			var keyLabels map[string]string
			if !pres.projecting() && pres.format == FormatTable && len(out.GetByKey()) > 0 {
				keyLabels = resolveGatewayKeyLabels(ctx, cl, creds)
			}
			return printGatewayUsage(&out, keyLabels, top)
		},
	}
	f := cmd.Flags()
	f.BoolVar(&allTime, "all", false, "show lifetime totals across all recorded UTC days (mutually exclusive with --since, --until, --month, --range, --daily, and --monthly)")
	f.StringVar(&month, "month", "", "show totals for one UTC calendar month (YYYY-MM); mutually exclusive with --all, --range, --since, --until, --daily, and --monthly")
	f.StringVar(&rangePreset, "range", "", "preset UTC range: 24h, mtd, last-month, last-3m, or all (mutually exclusive with --all, --month, --since, --until, --daily, and --monthly)")
	f.BoolVar(&byUser, "by-user", false, "show per-user usage roll-ups (mutually exclusive with --daily and --monthly)")
	f.BoolVar(&daily, "daily", false, "show daily UTC usage series (default last 30 UTC days)")
	f.BoolVar(&monthly, "monthly", false, "show monthly UTC usage series (default last 12 UTC months)")
	f.StringVar(&model, "model", "", "filter --daily or --monthly series by exact model name")
	f.StringVar(&keyID, "key-id", "", "filter --daily or --monthly series by exact API key ID")
	f.StringVar(&actorID, "actor-id", "", "filter --daily or --monthly series by caller actor ID (case-insensitive)")
	f.StringVar(&userID, "user", "", "filter --daily or --monthly series by enterprise member user ID")
	f.StringVar(&since, "since", "24h", "inclusive start time (duration like 24h, 7d, 30d, bare UTC date YYYY-MM-DD, or RFC3339)")
	f.StringVar(&until, "until", "", "exclusive end time (bare UTC date YYYY-MM-DD, RFC3339, duration, or default now)")
	f.IntVar(&top, "top", 10, "maximum rows to show in TOP CALLERS and TOP MODELS breakdown tables (0 for all; table mode only)")
	f.BoolVar(&fresh, "fresh", false, "bypass server read cache and read directly from the database")
	return cmd
}

func resolveGatewayRangePreset(raw string, now time.Time) (since, until time.Time, allTime bool, err error) {
	u := now.UTC()
	curMonth := time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "24h":
		return u.Add(-24 * time.Hour), time.Time{}, false, nil
	case "mtd":
		return curMonth, time.Time{}, false, nil
	case "last-month":
		return curMonth.AddDate(0, -1, 0), curMonth, false, nil
	case "last-3m":
		return curMonth.AddDate(0, -2, 0), time.Time{}, false, nil
	case "all":
		return time.Time{}, time.Time{}, true, nil
	default:
		return time.Time{}, time.Time{}, false, fmt.Errorf("--range %q must be one of: 24h, mtd, last-month, last-3m, all", raw)
	}
}

func parseGatewayEffectFlag(raw string) (gatewaypb.GatewayEffect, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "allow":
		return gatewaypb.GatewayEffect_GATEWAY_EFFECT_ALLOW, nil
	case "deny":
		return gatewaypb.GatewayEffect_GATEWAY_EFFECT_DENY, nil
	default:
		return 0, fmt.Errorf("--effect must be allow or deny, got %q", raw)
	}
}

func parseGatewayScopeFlag(raw string) (gatewaypb.GatewayBudgetScope, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "enterprise":
		return gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_ENTERPRISE, nil
	case "api_key", "apikey", "key":
		return gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_API_KEY, nil
	default:
		return 0, fmt.Errorf("--scope must be enterprise or api_key, got %q", raw)
	}
}

func parseGatewayPeriodFlag(raw string) (gatewaypb.GatewayBudgetPeriod, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "daily":
		return gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_DAILY, nil
	case "monthly":
		return gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_MONTHLY, nil
	default:
		return 0, fmt.Errorf("--period must be daily or monthly, got %q", raw)
	}
}

func parseGatewayOutcomeFlag(raw string) (gatewaypb.GatewayOutcome, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "allow":
		return gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_ALLOW, nil
	case "deny":
		return gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_DENY, nil
	case "error":
		return gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_ERROR, nil
	default:
		return 0, fmt.Errorf("--outcome must be allow, deny, or error, got %q", raw)
	}
}

func parseGatewayTimeFlag(flag, raw string, now time.Time) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if len(s) == 10 && s[4] == '-' && s[7] == '-' {
		if t, err := time.Parse("2006-01-02", s); err == nil {
			return t.UTC(), nil
		}
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	if strings.HasSuffix(s, "d") {
		if days, err := strconv.Atoi(strings.TrimSuffix(s, "d")); err == nil && days > 0 {
			return now.Add(-time.Duration(days) * 24 * time.Hour), nil
		}
	}
	if d, err := time.ParseDuration(s); err == nil && d > 0 {
		return now.Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("%s %q must be a positive duration (e.g. 24h, 7d), bare UTC date (YYYY-MM-DD), or RFC3339 timestamp", flag, raw)
}

func formatUSDMicros(micros int64) string {
	return fmt.Sprintf("$%.4f", float64(micros)/1_000_000)
}

func shortGatewayEffect(e gatewaypb.GatewayEffect) string {
	switch e {
	case gatewaypb.GatewayEffect_GATEWAY_EFFECT_ALLOW:
		return "allow"
	case gatewaypb.GatewayEffect_GATEWAY_EFFECT_DENY:
		return "deny"
	default:
		return "-"
	}
}

func parseGatewayTokenKindFlag(raw string) (gatewaypb.GatewayTokenKind, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "gateway":
		return gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_GATEWAY, nil
	case "otlp":
		return gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_OTLP, nil
	default:
		return 0, fmt.Errorf("--kind must be gateway or otlp, got %q", raw)
	}
}

func shortGatewayTokenKind(k gatewaypb.GatewayTokenKind) string {
	if k == gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_OTLP {
		return "otlp"
	}
	return "gateway"
}

func gatewayEventTotalTokens(e *gatewaypb.GatewayEvent) int64 {
	in := max(e.GetInputTokens(), 0)
	out := max(e.GetOutputTokens(), 0)
	cr := max(e.GetCachedTokens(), 0)
	cw := max(e.GetCacheWriteTokens(), 0)
	if cr+cw > in {
		return in + out + cr + cw
	}
	return in + out
}

func shortGatewayOutcome(o gatewaypb.GatewayOutcome) string {
	switch o {
	case gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_ALLOW:
		return "allow"
	case gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_DENY:
		return "deny"
	case gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_ERROR:
		return "error"
	default:
		return "-"
	}
}

var gatewayStatusView = view[*gatewaypb.GetGatewayStatusResponse]{
	cols: []column[*gatewaypb.GetGatewayStatusResponse]{
		{name: "enabled", header: "ENABLED", value: func(r *gatewaypb.GetGatewayStatusResponse) string { return strconv.FormatBool(r.GetEnabled()) }},
		{name: "otlpEnabled", header: "OTLP", value: func(r *gatewaypb.GetGatewayStatusResponse) string { return strconv.FormatBool(r.GetOtlpEnabled()) }},
		{name: "defaultEffect", header: "DEFAULT EFFECT", value: func(r *gatewaypb.GetGatewayStatusResponse) string { return shortGatewayEffect(r.GetDefaultEffect()) }},
		{name: "maxRequestsPerMinute", header: "MAX RPM", value: func(r *gatewaypb.GetGatewayStatusResponse) string {
			if r.GetMaxRequestsPerMinute() <= 0 {
				return "unlimited"
			}
			return strconv.FormatInt(int64(r.GetMaxRequestsPerMinute()), 10)
		}},
		{name: "operatorPolicyCount", header: "OPERATOR RULES", value: func(r *gatewaypb.GetGatewayStatusResponse) string {
			return strconv.FormatInt(int64(r.GetOperatorPolicyCount()), 10)
		}},
		{name: "eventRetentionDays", header: "RETENTION DAYS", value: func(r *gatewaypb.GetGatewayStatusResponse) string {
			return strconv.FormatInt(int64(r.GetEventRetentionDays()), 10)
		}},
		{name: "controlPlaneEndpoint", header: "REMOTE ENDPOINT", value: func(r *gatewaypb.GetGatewayStatusResponse) string { return dashIfEmpty(r.GetControlPlaneEndpoint()) }},
		{name: "otlpHttpEndpoint", header: "OTLP HTTP ENDPOINT", value: func(r *gatewaypb.GetGatewayStatusResponse) string { return dashIfEmpty(r.GetOtlpHttpEndpoint()) }},
		{name: "gatewayTokens", header: "GATEWAY TOKENS", value: gatewayTokenCount},
		{name: "otlpSinkTokens", header: "OTLP SINK TOKENS", value: otlpTokenCount},
		{name: "monthlyGatewayEvents", header: "MONTHLY EVENTS", omitEmpty: true, value: gatewayMonthlyEvents},
		{name: "auditStoragePaused", header: "AUDIT STORAGE PAUSED", omitEmpty: true, value: func(r *gatewaypb.GetGatewayStatusResponse) string {
			if r.GetAuditStoragePaused() {
				return "yes"
			}
			return ""
		}},
		{name: "bodyRedactionActive", header: "BODY REDACTION", value: func(r *gatewaypb.GetGatewayStatusResponse) string {
			return yesNo(r.GetBodyRedactionActive())
		}},
	},
}

func gatewayMonthlyEvents(r *gatewaypb.GetGatewayStatusResponse) string {
	used := r.GetMonthlyGatewayEventsUsed()
	limit := r.GetMonthlyGatewayEventsLimit()
	if limit > 0 {
		return fmt.Sprintf("%d / %d", used, limit)
	}
	if used > 0 {
		return strconv.FormatInt(used, 10)
	}
	return ""
}

// gatewayTokenCount is the enterprise's active gateway tokens against its
// plan's limit, such as "1 of 2", or the count alone when no limit applies.
func gatewayTokenCount(r *gatewaypb.GetGatewayStatusResponse) string {
	n := strconv.FormatInt(int64(r.GetActiveGatewayTokens()), 10)
	if r.GetMaxGatewayTokens() <= 0 {
		return n
	}
	return n + " of " + strconv.FormatInt(int64(r.GetMaxGatewayTokens()), 10)
}

func otlpTokenCount(r *gatewaypb.GetGatewayStatusResponse) string {
	n := strconv.FormatInt(int64(r.GetActiveOtlpTokens()), 10)
	if r.GetMaxOtlpTokens() <= 0 {
		return n
	}
	return n + " of " + strconv.FormatInt(int64(r.GetMaxOtlpTokens()), 10)
}

var gatewayPolicyView = view[*gatewaypb.GatewayPolicy]{
	id: "policyId",
	cols: []column[*gatewaypb.GatewayPolicy]{
		{name: "policyId", header: "POLICY ID", value: func(p *gatewaypb.GatewayPolicy) string { return p.GetPolicyId() }},
		{name: "priority", header: "PRIORITY", value: func(p *gatewaypb.GatewayPolicy) string { return strconv.FormatInt(int64(p.GetPriority()), 10) }},
		{name: "effect", header: "EFFECT", value: func(p *gatewaypb.GatewayPolicy) string { return shortGatewayEffect(p.GetEffect()) }},
		{name: "enabled", header: "ENABLED", value: func(p *gatewaypb.GatewayPolicy) string { return strconv.FormatBool(p.GetEnabled()) }},
		{name: "source", header: "SOURCE", value: func(p *gatewaypb.GatewayPolicy) string {
			if p.GetOperatorEnforced() {
				return "operator"
			}
			return "enterprise"
		}},
		{name: "models", header: "MODELS", value: func(p *gatewaypb.GatewayPolicy) string { return dashIfEmpty(strings.Join(p.GetModels(), ",")) }},
		{name: "paths", header: "PATHS", value: func(p *gatewaypb.GatewayPolicy) string { return dashIfEmpty(strings.Join(p.GetPaths(), ",")) }},
		{name: "approval", header: "APPROVAL", value: gatewayPolicyApproval},
	},
}

var gatewayBudgetView = view[*gatewaypb.GatewayBudget]{
	id: "budgetId",
	cols: []column[*gatewaypb.GatewayBudget]{
		{name: "budgetId", header: "BUDGET ID", value: func(b *gatewaypb.GatewayBudget) string { return b.GetBudgetId() }},
		{name: "scope", header: "SCOPE", value: func(b *gatewaypb.GatewayBudget) string {
			if b.GetScopeKind() == gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_API_KEY {
				return "api_key:" + b.GetScopeId()
			}
			return "enterprise"
		}},
		{name: "period", header: "PERIOD", value: func(b *gatewaypb.GatewayBudget) string {
			if b.GetPeriod() == gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_MONTHLY {
				return "monthly"
			}
			return "daily"
		}},
		{name: "tokens", header: "TOKENS", value: func(b *gatewaypb.GatewayBudget) string {
			used := b.GetCurrentUsage().GetTotalTokens()
			if b.GetMaxTokens() <= 0 {
				return strconv.FormatInt(used, 10)
			}
			return fmt.Sprintf("%d / %d", used, b.GetMaxTokens())
		}},
		{name: "usd", header: "USD", value: func(b *gatewaypb.GatewayBudget) string {
			used := formatUSDMicros(b.GetCurrentUsage().GetUsdMicros())
			if b.GetMaxUsdMicros() <= 0 {
				return used
			}
			return fmt.Sprintf("%s / %s", used, formatUSDMicros(b.GetMaxUsdMicros()))
		}},
		{name: "enabled", header: "ENABLED", value: func(b *gatewaypb.GatewayBudget) string { return strconv.FormatBool(b.GetEnabled()) }},
	},
}

var gatewayTokenView = view[*gatewaypb.GatewayToken]{
	id: "tokenId",
	cols: []column[*gatewaypb.GatewayToken]{
		{name: "tokenId", header: "TOKEN ID", value: func(t *gatewaypb.GatewayToken) string { return t.GetTokenId() }},
		{name: "name", header: "NAME", value: func(t *gatewaypb.GatewayToken) string { return dashIfEmpty(t.GetName()) }},
		{name: "kind", header: "KIND", value: func(t *gatewaypb.GatewayToken) string { return shortGatewayTokenKind(t.GetKind()) }},
		{name: "last4", header: "LAST4", value: func(t *gatewaypb.GatewayToken) string { return dashIfEmpty(t.GetLast4()) }},
		{name: "status", header: "STATUS", value: func(t *gatewaypb.GatewayToken) string {
			if t.GetRevokedAt() != nil {
				return "revoked"
			}
			return "active"
		}},
		{name: "version", header: "VERSION", value: func(t *gatewaypb.GatewayToken) string {
			if t.GetKind() == gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_OTLP {
				return "-"
			}
			return dashIfEmpty(t.GetLastSeenVersion())
		}},
		{name: "createdAt", header: "CREATED", value: func(t *gatewaypb.GatewayToken) string { return dashIfEmpty(formatTimestamp(t.GetCreatedAt())) }},
		{name: "lastUsedAt", header: "LAST USED", value: func(t *gatewaypb.GatewayToken) string { return dashIfEmpty(formatTimestamp(t.GetLastUsedAt())) }},
	},
}

var gatewayEventView = view[*gatewaypb.GatewayEvent]{
	id: "eventId",
	cols: []column[*gatewaypb.GatewayEvent]{
		{name: "occurredAt", header: "TIME", value: func(e *gatewaypb.GatewayEvent) string {
			if e.GetOccurredAt() == nil {
				return "-"
			}
			return e.GetOccurredAt().AsTime().UTC().Format(time.RFC3339)
		}},
		{name: "outcome", header: "OUTCOME", value: func(e *gatewaypb.GatewayEvent) string { return shortGatewayOutcome(e.GetOutcome()) }},
		{name: "model", header: "MODEL / TOOL", value: func(e *gatewaypb.GatewayEvent) string {
			if e.GetModel() != "" {
				return e.GetModel()
			}
			return dashIfEmpty(e.GetMcpTool())
		}},
		{name: "httpStatus", header: "HTTP", value: func(e *gatewaypb.GatewayEvent) string { return strconv.FormatInt(int64(e.GetHttpStatus()), 10) }},
		{name: "tokens", header: "TOKENS", value: func(e *gatewaypb.GatewayEvent) string {
			return strconv.FormatInt(gatewayEventTotalTokens(e), 10)
		}},
		{name: "usd", header: "USD", value: func(e *gatewaypb.GatewayEvent) string { return formatUSDMicros(e.GetUsdMicros()) }},
		{name: "policyId", header: "POLICY", value: func(e *gatewaypb.GatewayEvent) string { return dashIfEmpty(e.GetPolicyId()) }},
		{name: "gatewayTokenId", header: "SOURCE", value: func(e *gatewaypb.GatewayEvent) string { return dashIfEmpty(e.GetGatewayTokenId()) }},
	},
}

var gatewayUsageView = view[*gatewaypb.GetGatewayUsageResponse]{
	cols: []column[*gatewaypb.GetGatewayUsageResponse]{
		{name: "totalRequests", header: "REQUESTS", value: func(r *gatewaypb.GetGatewayUsageResponse) string { return strconv.FormatInt(r.GetTotalRequests(), 10) }},
		{name: "allowedRequests", header: "ALLOWED", value: func(r *gatewaypb.GetGatewayUsageResponse) string {
			return strconv.FormatInt(r.GetAllowedRequests(), 10)
		}},
		{name: "deniedRequests", header: "DENIED", value: func(r *gatewaypb.GetGatewayUsageResponse) string { return strconv.FormatInt(r.GetDeniedRequests(), 10) }},
		{name: "errorRequests", header: "ERRORS", value: func(r *gatewaypb.GetGatewayUsageResponse) string { return strconv.FormatInt(r.GetErrorRequests(), 10) }},
		{name: "totalTokens", header: "TOKENS", value: func(r *gatewaypb.GetGatewayUsageResponse) string { return strconv.FormatInt(r.GetTotalTokens(), 10) }},
		{name: "inputTokens", header: "INPUT TOKENS", value: func(r *gatewaypb.GetGatewayUsageResponse) string { return strconv.FormatInt(r.GetInputTokens(), 10) }},
		{name: "outputTokens", header: "OUTPUT TOKENS", value: func(r *gatewaypb.GetGatewayUsageResponse) string { return strconv.FormatInt(r.GetOutputTokens(), 10) }},
		{name: "cachedTokens", header: "CACHED TOKENS", value: func(r *gatewaypb.GetGatewayUsageResponse) string { return strconv.FormatInt(r.GetCachedTokens(), 10) }},
		{name: "usd", header: "ESTIMATED USD", value: func(r *gatewaypb.GetGatewayUsageResponse) string { return formatUSDMicros(r.GetUsdMicros()) }},
		{name: "unpricedRequests", header: "UNPRICED", value: func(r *gatewaypb.GetGatewayUsageResponse) string {
			return strconv.FormatInt(r.GetUnpricedRequests(), 10)
		}},
	},
}

func gatewayKeyUsageView(keyLabels map[string]string) view[*gatewaypb.GatewayKeyUsage] {
	return view[*gatewaypb.GatewayKeyUsage]{
		id: "keyId",
		cols: []column[*gatewaypb.GatewayKeyUsage]{
			{name: "keyId", header: "CALLER", value: func(k *gatewaypb.GatewayKeyUsage) string {
				id := k.GetKeyId()
				if label := keyLabels[id]; label != "" {
					return label
				}
				return dashIfEmpty(id)
			}},
			{name: "requestCount", header: "REQUESTS", value: func(k *gatewaypb.GatewayKeyUsage) string { return strconv.FormatInt(k.GetRequestCount(), 10) }},
			{name: "inputTokens", header: "INPUT TOKENS", value: func(k *gatewaypb.GatewayKeyUsage) string { return strconv.FormatInt(k.GetInputTokens(), 10) }},
			{name: "outputTokens", header: "OUTPUT TOKENS", value: func(k *gatewaypb.GatewayKeyUsage) string { return strconv.FormatInt(k.GetOutputTokens(), 10) }},
			{name: "usd", header: "ESTIMATED USD", value: func(k *gatewaypb.GatewayKeyUsage) string { return formatUSDMicros(k.GetUsdMicros()) }},
			{name: "hasUnpriced", header: "UNPRICED", value: func(k *gatewaypb.GatewayKeyUsage) string { return yesNo(k.GetHasUnpriced()) }},
		},
	}
}

var gatewayModelUsageView = view[*gatewaypb.GatewayModelUsage]{
	id: "model",
	cols: []column[*gatewaypb.GatewayModelUsage]{
		{name: "model", header: "MODEL", value: func(m *gatewaypb.GatewayModelUsage) string { return dashIfEmpty(m.GetModel()) }},
		{name: "requestCount", header: "REQUESTS", value: func(m *gatewaypb.GatewayModelUsage) string { return strconv.FormatInt(m.GetRequestCount(), 10) }},
		{name: "inputTokens", header: "INPUT TOKENS", value: func(m *gatewaypb.GatewayModelUsage) string { return strconv.FormatInt(m.GetInputTokens(), 10) }},
		{name: "outputTokens", header: "OUTPUT TOKENS", value: func(m *gatewaypb.GatewayModelUsage) string { return strconv.FormatInt(m.GetOutputTokens(), 10) }},
		{name: "usd", header: "ESTIMATED USD", value: func(m *gatewaypb.GatewayModelUsage) string { return formatUSDMicros(m.GetUsdMicros()) }},
		{name: "hasUnpriced", header: "UNPRICED", value: func(m *gatewaypb.GatewayModelUsage) string { return yesNo(m.GetHasUnpriced()) }},
	},
}

// resolveGatewayKeyLabels performs a best-effort API key listing so TOP CALLERS
// can show human labels (with " (revoked)" when revoked) instead of opaque key
// IDs. Any error (such as lacking auth.apikeys:read) is ignored silently.
func resolveGatewayKeyLabels(ctx context.Context, cl *apiClient, creds *Credentials) map[string]string {
	keys, err := walkAPIKeys(ctx, cl, creds, apiKeyListPageSize)
	if err != nil || len(keys) == 0 {
		return nil
	}
	labels := make(map[string]string, len(keys))
	for _, k := range keys {
		id := k.GetKeyId()
		if id == "" {
			continue
		}
		label := strings.TrimSpace(k.GetLabel())
		if label == "" {
			if k.GetRevokedAt() == nil {
				continue
			}
			label = id
		}
		if k.GetRevokedAt() != nil {
			label += " (revoked)"
		}
		labels[id] = label
	}
	return labels
}

func capTop[T any](rows []T, top int) []T {
	if top > 0 && len(rows) > top {
		return rows[:top]
	}
	return rows
}

func printGatewayUsage(out *gatewaypb.GetGatewayUsageResponse, keyLabels map[string]string, top int) error {
	if pres.projecting() {
		return printRecord(gatewayUsageView, out, out)
	}
	switch pres.format {
	case FormatJSON:
		return printProto(out)
	case FormatNDJSON:
		bare, ok := proto.Clone(out).(*gatewaypb.GetGatewayUsageResponse)
		if !ok {
			bare = out
		}
		bare.ByModel = nil
		bare.ByKey = nil
		bare.ByGateway = nil
		bare.ByActor = nil
		bare.ByUser = nil
		if err := streamTagged("usage", []*gatewaypb.GetGatewayUsageResponse{bare}); err != nil {
			return err
		}
		if err := streamTagged("keyUsage", out.GetByKey()); err != nil {
			return err
		}
		if err := streamTagged("modelUsage", out.GetByModel()); err != nil {
			return err
		}
		if err := streamTagged("gatewayUsage", out.GetByGateway()); err != nil {
			return err
		}
		if err := streamTagged("actorUsage", out.GetByActor()); err != nil {
			return err
		}
		return streamTagged("userUsage", out.GetByUser())
	}

	if err := printRecord(gatewayUsageView, out, out); err != nil {
		return err
	}
	if byKey := capTop(out.GetByKey(), top); len(byKey) > 0 {
		sectionBreak()
		fmt.Fprintln(stdout, "TOP CALLERS")
		if err := printListing(gatewayKeyUsageView(keyLabels), byKey, out, listNotes{}); err != nil {
			return err
		}
	}
	if byModel := capTop(out.GetByModel(), top); len(byModel) > 0 {
		sectionBreak()
		fmt.Fprintln(stdout, "TOP MODELS")
		if err := printListing(gatewayModelUsageView, byModel, out, listNotes{}); err != nil {
			return err
		}
	}
	return nil
}

var gatewayUserUsageView = view[*gatewaypb.GatewayUserUsage]{
	id: "userKey",
	cols: []column[*gatewaypb.GatewayUserUsage]{
		{name: "displayName", header: "USER", value: func(u *gatewaypb.GatewayUserUsage) string { return dashIfEmpty(u.GetDisplayName()) }},
		{name: "kind", header: "KIND", value: func(u *gatewaypb.GatewayUserUsage) string { return dashIfEmpty(u.GetKind()) }},
		{name: "sources", header: "SOURCES", value: func(u *gatewaypb.GatewayUserUsage) string { return strconv.Itoa(len(u.GetSources())) }},
		{name: "requestCount", header: "REQUESTS", value: func(u *gatewaypb.GatewayUserUsage) string { return strconv.FormatInt(u.GetRequestCount(), 10) }},
		{name: "totalTokens", header: "TOKENS", value: func(u *gatewaypb.GatewayUserUsage) string { return strconv.FormatInt(u.GetTotalTokens(), 10) }},
		{name: "usd", header: "USD", value: func(u *gatewaypb.GatewayUserUsage) string { return formatUSDMicros(u.GetUsdMicros()) }},
		{name: "inputTokens", header: "INPUT", value: func(u *gatewaypb.GatewayUserUsage) string { return strconv.FormatInt(u.GetInputTokens(), 10) }},
		{name: "outputTokens", header: "OUTPUT", value: func(u *gatewaypb.GatewayUserUsage) string { return strconv.FormatInt(u.GetOutputTokens(), 10) }},
		{name: "cachedTokens", header: "CACHED", value: func(u *gatewaypb.GatewayUserUsage) string { return strconv.FormatInt(u.GetCachedTokens(), 10) }},
		{name: "cacheWriteTokens", header: "CACHE_WRITE", value: func(u *gatewaypb.GatewayUserUsage) string { return strconv.FormatInt(u.GetCacheWriteTokens(), 10) }},
		{name: "unpricedRequests", header: "UNPRICED", value: func(u *gatewaypb.GatewayUserUsage) string { return strconv.FormatInt(u.GetUnpricedRequests(), 10) }},
	},
}

func gatewayUsageBucketView(gran gatewaypb.GatewayUsageGranularity) view[*gatewaypb.GatewayUsageBucket] {
	header := "DAY"
	layout := "2006-01-02"
	if gran == gatewaypb.GatewayUsageGranularity_GATEWAY_USAGE_GRANULARITY_MONTHLY {
		header = "MONTH"
		layout = "2006-01"
	}
	return view[*gatewaypb.GatewayUsageBucket]{
		cols: []column[*gatewaypb.GatewayUsageBucket]{
			{name: "bucketStart", header: header, value: func(b *gatewaypb.GatewayUsageBucket) string {
				if b.GetBucketStart() == nil {
					return "-"
				}
				return b.GetBucketStart().AsTime().UTC().Format(layout)
			}},
			{name: "totalRequests", header: "REQUESTS", value: func(b *gatewaypb.GatewayUsageBucket) string { return strconv.FormatInt(b.GetTotalRequests(), 10) }},
			{name: "allowedRequests", header: "ALLOWED", value: func(b *gatewaypb.GatewayUsageBucket) string { return strconv.FormatInt(b.GetAllowedRequests(), 10) }},
			{name: "deniedRequests", header: "DENIED", value: func(b *gatewaypb.GatewayUsageBucket) string { return strconv.FormatInt(b.GetDeniedRequests(), 10) }},
			{name: "errorRequests", header: "ERRORS", value: func(b *gatewaypb.GatewayUsageBucket) string { return strconv.FormatInt(b.GetErrorRequests(), 10) }},
			{name: "totalTokens", header: "TOKENS", value: func(b *gatewaypb.GatewayUsageBucket) string { return strconv.FormatInt(b.GetTotalTokens(), 10) }},
			{name: "usd", header: "USD", value: func(b *gatewaypb.GatewayUsageBucket) string { return formatUSDMicros(b.GetUsdMicros()) }},
			{name: "inputTokens", header: "INPUT", value: func(b *gatewaypb.GatewayUsageBucket) string { return strconv.FormatInt(b.GetInputTokens(), 10) }},
			{name: "outputTokens", header: "OUTPUT", value: func(b *gatewaypb.GatewayUsageBucket) string { return strconv.FormatInt(b.GetOutputTokens(), 10) }},
			{name: "cachedTokens", header: "CACHED", value: func(b *gatewaypb.GatewayUsageBucket) string { return strconv.FormatInt(b.GetCachedTokens(), 10) }},
			{name: "unpricedRequests", header: "UNPRICED", value: func(b *gatewaypb.GatewayUsageBucket) string { return strconv.FormatInt(b.GetUnpricedRequests(), 10) }},
		},
	}
}
