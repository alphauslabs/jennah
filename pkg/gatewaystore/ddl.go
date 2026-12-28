package gatewaystore

// ControlPlaneDDL defines the Cloud Spanner control-plane schema for gateway
// governance policies, budgets, UTC usage rollups, and audit events. Every
// statement is idempotent (IF NOT EXISTS) so migrations can be re-run safely.
var ControlPlaneDDL = []string{
	`CREATE TABLE IF NOT EXISTS GatewayPolicies (
		EnterpriseId    STRING(64)          NOT NULL,
		PolicyId        STRING(128)         NOT NULL,
		Priority        INT64               NOT NULL,
		Enabled         BOOL                NOT NULL,
		Effect          STRING(16)          NOT NULL,
		Description     STRING(MAX),
		Roles           ARRAY<STRING(MAX)>,
		KeyIds          ARRAY<STRING(MAX)>,
		Models          ARRAY<STRING(MAX)>,
		McpTools        ARRAY<STRING(MAX)>,
		Paths           ARRAY<STRING(MAX)>,
		RequireApproval BOOL                NOT NULL,
		CaptureDataset  STRING(128),
		CaptureBodies   BOOL                NOT NULL,
		CreatedBy       STRING(128),
		CreatedAt       TIMESTAMP           NOT NULL,
		UpdatedAt       TIMESTAMP           NOT NULL,
	) PRIMARY KEY (EnterpriseId, PolicyId)`,

	// Who a policy asks for approval. NULL on policies saved before these existed.
	`ALTER TABLE GatewayPolicies ADD COLUMN IF NOT EXISTS Approvers ARRAY<STRING(MAX)>`,
	`ALTER TABLE GatewayPolicies ADD COLUMN IF NOT EXISTS ApprovalQuorum STRING(16)`,
	`ALTER TABLE GatewayPolicies ADD COLUMN IF NOT EXISTS ApprovalTtlSeconds INT64`,

	`CREATE TABLE IF NOT EXISTS GatewayBudgets (
		EnterpriseId STRING(64)  NOT NULL,
		BudgetId     STRING(128) NOT NULL,
		ScopeKind    STRING(16)  NOT NULL,
		ScopeId      STRING(128) NOT NULL,
		Period       STRING(16)  NOT NULL,
		MaxTokens    INT64,
		MaxUsdMicros INT64,
		Enabled      BOOL        NOT NULL,
		CreatedAt    TIMESTAMP   NOT NULL,
		UpdatedAt    TIMESTAMP   NOT NULL,
	) PRIMARY KEY (EnterpriseId, BudgetId)`,

	`CREATE UNIQUE INDEX IF NOT EXISTS GatewayBudgetsByTarget
		ON GatewayBudgets (EnterpriseId, ScopeKind, ScopeId, Period)`,

	`CREATE TABLE IF NOT EXISTS GatewayBudgetUsage (
		EnterpriseId STRING(64)  NOT NULL,
		ScopeKind    STRING(16)  NOT NULL,
		ScopeId      STRING(128) NOT NULL,
		Period       STRING(16)  NOT NULL,
		WindowStart  TIMESTAMP   NOT NULL,
		InputTokens  INT64       NOT NULL,
		OutputTokens INT64       NOT NULL,
		CachedTokens INT64       NOT NULL,
		CacheWriteTokens INT64,
		TotalTokens  INT64       NOT NULL,
		UsdMicros    INT64       NOT NULL,
		RequestCount INT64       NOT NULL,
		UpdatedAt    TIMESTAMP   NOT NULL,
	) PRIMARY KEY (EnterpriseId, ScopeKind, ScopeId, Period, WindowStart)`,

	`ALTER TABLE GatewayBudgetUsage ADD COLUMN IF NOT EXISTS CacheWriteTokens INT64`,

	`CREATE TABLE IF NOT EXISTS GatewayEvents (
		EnterpriseId   STRING(64)  NOT NULL,
		OccurredAt     TIMESTAMP   NOT NULL,
		EventId        STRING(64)  NOT NULL,
		TraceId        STRING(64),
		SpanId         STRING(32),
		ActorId        STRING(128),
		AuthType       STRING(32),
		KeyId          STRING(128),
		Role           STRING(64),
		Method         STRING(16),
		Path           STRING(MAX),
		Model          STRING(256),
		McpMethod      STRING(128),
		McpTool        STRING(256),
		PolicyId       STRING(128),
		Outcome        STRING(16)  NOT NULL,
		Reason         STRING(128),
		HttpStatus     INT64       NOT NULL,
		LatencyMs      INT64       NOT NULL,
		InputTokens    INT64       NOT NULL,
		OutputTokens   INT64       NOT NULL,
		CachedTokens   INT64       NOT NULL,
		CacheWriteTokens INT64,
		UsdMicros      INT64       NOT NULL,
		PricingStatus  STRING(16)  NOT NULL,
		CaptureDataset STRING(128),
		GatewayTokenId STRING(128),
		ExpiresAt      TIMESTAMP   NOT NULL,
	) PRIMARY KEY (EnterpriseId, OccurredAt DESC, EventId DESC),
	  ROW DELETION POLICY (OLDER_THAN(ExpiresAt, INTERVAL 0 DAY))`,

	`ALTER TABLE GatewayEvents ADD COLUMN IF NOT EXISTS GatewayTokenId STRING(128)`,
	`ALTER TABLE GatewayEvents ADD COLUMN IF NOT EXISTS CacheWriteTokens INT64`,

	`CREATE UNIQUE NULL_FILTERED INDEX IF NOT EXISTS GatewayEventsByTraceSpan
		ON GatewayEvents (EnterpriseId, TraceId, SpanId)`,

	`CREATE TABLE IF NOT EXISTS GatewayPrices (
		EnterpriseId          STRING(64)  NOT NULL,
		Pattern               STRING(256) NOT NULL,
		InputMicros           INT64       NOT NULL,
		OutputMicros          INT64       NOT NULL,
		CachedInputMicros     INT64       NOT NULL,
		CacheWriteInputMicros INT64,
		LongAboveInputTokens  INT64       NOT NULL,
		LongInputMicros       INT64       NOT NULL,
		LongOutputMicros      INT64       NOT NULL,
		LongCachedInputMicros INT64       NOT NULL,
		LongCacheWriteInputMicros INT64,
		UpdatedBy             STRING(128),
		CreatedAt             TIMESTAMP   NOT NULL,
		UpdatedAt             TIMESTAMP   NOT NULL,
	) PRIMARY KEY (EnterpriseId, Pattern)`,

	`ALTER TABLE GatewayPrices ADD COLUMN IF NOT EXISTS CacheWriteInputMicros INT64`,
	`ALTER TABLE GatewayPrices ADD COLUMN IF NOT EXISTS LongCacheWriteInputMicros INT64`,

	`CREATE TABLE IF NOT EXISTS GatewayPriceChanges (
		EnterpriseId STRING(64)  NOT NULL,
		ChangedAt    TIMESTAMP   NOT NULL,
		ChangeId     STRING(64)  NOT NULL,
		Pattern      STRING(256) NOT NULL,
		BeforeTerms  STRING(MAX),
		AfterTerms   STRING(MAX),
		ChangedBy    STRING(128),
	) PRIMARY KEY (EnterpriseId, ChangedAt DESC, ChangeId DESC)`,

	`CREATE TABLE IF NOT EXISTS GatewayTokens (
		EnterpriseId    STRING(64)  NOT NULL,
		TokenId         STRING(128) NOT NULL,
		Name            STRING(128) NOT NULL,
		TokenHash       STRING(128) NOT NULL,
		Last4           STRING(16)  NOT NULL,
		CreatedBy       STRING(128),
		CreatedAt       TIMESTAMP   NOT NULL,
		LastUsedAt      TIMESTAMP,
		RevokedAt       TIMESTAMP,
		LastSeenVersion STRING(64),
		Kind            STRING(32),
	) PRIMARY KEY (EnterpriseId, TokenId)`,

	`ALTER TABLE GatewayTokens ADD COLUMN IF NOT EXISTS LastSeenVersion STRING(64)`,
	`ALTER TABLE GatewayTokens ADD COLUMN IF NOT EXISTS Kind STRING(32)`,

	`CREATE UNIQUE INDEX IF NOT EXISTS GatewayTokensByHash
		ON GatewayTokens (TokenHash)
		STORING (Name, Last4, CreatedBy, CreatedAt, LastUsedAt, RevokedAt)`,

	// Persistent daily-bucketed usage rollup with no row deletion policy or TTL,
	// providing lifetime totals past GatewayEvents retention.
	`CREATE TABLE IF NOT EXISTS GatewayUsageDaily (
		EnterpriseId     STRING(64)  NOT NULL,
		Day              TIMESTAMP   NOT NULL,
		Model            STRING(256) NOT NULL,
		KeyId            STRING(128) NOT NULL,
		TotalRequests    INT64       NOT NULL,
		AllowedRequests  INT64       NOT NULL,
		DeniedRequests   INT64       NOT NULL,
		ErrorRequests    INT64       NOT NULL,
		UnpricedRequests INT64       NOT NULL,
		InputTokens      INT64       NOT NULL,
		OutputTokens     INT64       NOT NULL,
		CachedTokens     INT64       NOT NULL,
		CacheWriteTokens INT64,
		TotalTokens      INT64       NOT NULL,
		UsdMicros        INT64       NOT NULL,
		UpdatedAt        TIMESTAMP   NOT NULL,
	) PRIMARY KEY (EnterpriseId, Day, Model, KeyId)`,

	`ALTER TABLE GatewayUsageDaily ADD COLUMN IF NOT EXISTS CacheWriteTokens INT64`,

	// Persistent daily-bucketed rollup for non-API-key callers (empty KeyId,
	// non-empty ActorId), with no row deletion policy or TTL.
	`CREATE TABLE IF NOT EXISTS GatewayActorUsageDaily (
		EnterpriseId     STRING(64)  NOT NULL,
		Day              TIMESTAMP   NOT NULL,
		ActorId          STRING(128) NOT NULL,
		AuthType         STRING(32)  NOT NULL,
		TotalRequests    INT64       NOT NULL,
		AllowedRequests  INT64       NOT NULL,
		DeniedRequests   INT64       NOT NULL,
		ErrorRequests    INT64       NOT NULL,
		UnpricedRequests INT64       NOT NULL,
		InputTokens      INT64       NOT NULL,
		OutputTokens     INT64       NOT NULL,
		CachedTokens     INT64       NOT NULL,
		CacheWriteTokens INT64       NOT NULL,
		TotalTokens      INT64       NOT NULL,
		UsdMicros        INT64       NOT NULL,
		UpdatedAt        TIMESTAMP   NOT NULL,
	) PRIMARY KEY (EnterpriseId, Day, ActorId, AuthType)`,
}
