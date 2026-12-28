package gatewaystore

import "github.com/alphauslabs/jennah/pkg/schemachk"

// ControlPlaneInventory declares every object ControlPlaneDDL creates in MainDB.
// The server compares it with the live database at startup (see pkg/schemachk), and
// a test in jennah/subcmds keeps it in agreement with the statements.
var ControlPlaneInventory = schemachk.Inventory{
	Tables: []schemachk.Table{
		{Name: "GatewayActorUsageDaily", Columns: []string{
			"ActorId", "AllowedRequests", "AuthType", "CacheWriteTokens", "CachedTokens", "Day",
			"DeniedRequests", "EnterpriseId", "ErrorRequests", "InputTokens", "OutputTokens",
			"TotalRequests", "TotalTokens", "UnpricedRequests", "UpdatedAt", "UsdMicros",
		}},
		{Name: "GatewayBudgetUsage", Columns: []string{
			"CacheWriteTokens", "CachedTokens", "EnterpriseId", "InputTokens", "OutputTokens", "Period",
			"RequestCount", "ScopeId", "ScopeKind", "TotalTokens", "UpdatedAt",
			"UsdMicros", "WindowStart",
		}},
		{Name: "GatewayBudgets", Columns: []string{
			"BudgetId", "CreatedAt", "Enabled", "EnterpriseId", "MaxTokens",
			"MaxUsdMicros", "Period", "ScopeId", "ScopeKind", "UpdatedAt",
		}},
		{Name: "GatewayEvents", Columns: []string{
			"ActorId", "AuthType", "CacheWriteTokens", "CachedTokens", "CaptureDataset", "EnterpriseId",
			"EventId", "ExpiresAt", "GatewayTokenId", "HttpStatus", "InputTokens",
			"KeyId", "LatencyMs", "McpMethod", "McpTool", "Method",
			"Model", "OccurredAt", "Outcome", "OutputTokens", "Path",
			"PolicyId", "PricingStatus", "Reason", "Role", "SpanId",
			"TraceId", "UsdMicros",
		}},
		{Name: "GatewayPolicies", Columns: []string{
			"ApprovalQuorum", "ApprovalTtlSeconds", "Approvers", "CaptureBodies", "CaptureDataset",
			"CreatedAt", "CreatedBy", "Description", "Effect", "Enabled",
			"EnterpriseId", "KeyIds", "McpTools", "Models", "Paths",
			"PolicyId", "Priority", "RequireApproval", "Roles", "UpdatedAt",
		}},
		{Name: "GatewayPriceChanges", Columns: []string{
			"AfterTerms", "BeforeTerms", "ChangeId", "ChangedAt", "ChangedBy",
			"EnterpriseId", "Pattern",
		}},
		{Name: "GatewayPrices", Columns: []string{
			"CacheWriteInputMicros", "CachedInputMicros", "CreatedAt", "EnterpriseId", "InputMicros",
			"LongAboveInputTokens", "LongCacheWriteInputMicros", "LongCachedInputMicros", "LongInputMicros", "LongOutputMicros",
			"OutputMicros", "Pattern", "UpdatedAt", "UpdatedBy",
		}},
		{Name: "GatewayTokens", Columns: []string{
			"CreatedAt", "CreatedBy", "EnterpriseId", "Kind", "Last4", "LastSeenVersion",
			"LastUsedAt", "Name", "RevokedAt", "TokenHash", "TokenId",
		}},
		{Name: "GatewayUsageDaily", Columns: []string{
			"AllowedRequests", "CacheWriteTokens", "CachedTokens", "Day", "DeniedRequests", "EnterpriseId",
			"ErrorRequests", "InputTokens", "KeyId", "Model", "OutputTokens",
			"TotalRequests", "TotalTokens", "UnpricedRequests", "UpdatedAt", "UsdMicros",
		}},
	},
	Indexes: []string{
		"GatewayBudgetsByTarget",
		"GatewayEventsByTraceSpan",
		"GatewayTokensByHash",
	},
}
