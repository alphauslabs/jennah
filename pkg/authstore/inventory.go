package authstore

import "github.com/alphauslabs/jennah/pkg/schemachk"

// ControlPlaneInventory declares every object DDL creates in MainDB.
// The server compares it with the live database at startup (see pkg/schemachk), and
// a test in jennah/subcmds keeps it in agreement with the statements.
var ControlPlaneInventory = schemachk.Inventory{
	Tables: []schemachk.Table{
		{Name: "ApiKeys", Columns: []string{
			"AgentSelectors", "CreatedAt", "CreatedByUserId", "DatasetSelectors", "DeletedAt",
			"EnterpriseId", "ExpiresAt", "KeyHash", "KeyId", "Label",
			"Last4", "LastUsedAt", "RevokedAt", "Scopes", "SubjectSelectors",
			"UpdatedAt",
		}},
		{Name: "BillingEvents", Columns: []string{
			"CustomerRef", "EventId", "EventType", "Outcome", "Payload",
			"ProcessedAt", "ReceivedAt", "Source", "SubscriptionId",
		}},
		{Name: "BillingRegistrations", Columns: []string{
			"ConsumedAt", "ConsumedByEnterpriseId", "ConsumedByUserId", "CreatedAt", "ExpiresAt",
			"HandleHash", "Source", "SubscriptionId",
		}},
		{Name: "BillingSubscriptions", Columns: []string{
			"AccountRef", "ActiveFrom", "BoundAt", "BoundByUserId", "CreatedAt",
			"EndedAt", "EnterpriseId", "ExpiresAt", "LastComputedHour", "LastReadAt",
			"LegacyCustomerId", "OrderingToken", "ProductRef", "Quantity", "ResolvedTier",
			"Source", "State", "SubscriptionId", "UpdatedAt",
		}},
		{Name: "BillingUsageReports", Columns: []string{
			"AccountRef", "AllowanceUnits", "Attempts", "CreatedAt", "Dimension",
			"EndUnits", "EnterpriseId", "HourStart", "LastError", "MeteringRecordId",
			"ProductRef", "Quantity", "RecordTime", "SentAt", "Source",
			"State", "SubscriptionId",
		}},
		{Name: "BundleGrants", Columns: []string{
			"AlertedSteps", "ContractRef", "CreatedAt", "EndsAt", "EnterpriseId",
			"GrantId", "GrantName", "GrantedBy", "Reason", "RevokeReason",
			"RevokedAt", "RevokedBy", "Source", "StartsAt", "TierSet",
		}},
		{Name: "DeviceGrants", Columns: []string{
			"CreatedAt", "DeviceCode", "ExpiresAt", "Provider", "Status",
			"Tokens", "UserCode",
		}},
		{Name: "EnterpriseDomains", Columns: []string{
			"CreatedAt", "CreatedByUserId", "Domain", "DomainId", "EnterpriseId",
			"Status", "UpdatedAt", "VerificationToken", "VerifiedAt",
		}},
		{Name: "Enterprises", Columns: []string{
			"AccessTokensInvalidBefore", "CreatedAt", "DeletedAt", "EnterpriseId", "GatewayPlanEndedAt",
			"LastActiveAt", "LexicalEnabledAt", "LexicalReadyAt", "Name", "OverageMultipleHalves",
			"RootUserId", "Tier", "TierOrderingToken", "TierSource", "TrialEndsAt", "UpdatedAt",
		}},
		{Name: "FormationModelChanges", Columns: []string{
			"Action", "AnthropicKeyHint", "AwsRegion", "ChangedAt", "EnterpriseId",
			"InferenceGeo", "MaxOutputTokens", "Model", "OpenAIBaseUrl", "OpenAIKeyHint",
			"Provider", "RoleArn", "ThinkingLevel", "UserId", "Version",
			"VertexLocation", "VertexProject",
		}},
		{Name: "FormationModelSetup", Columns: []string{
			"CreatedAt", "EnterpriseId", "ExternalId", "Provider", "ServiceAccountEmail",
		}},
		{Name: "FormationModels", Columns: []string{
			"AnthropicKeyHint", "AnthropicSecretVersion", "AwsRegion", "EnterpriseId", "ExternalId",
			"InferenceGeo", "MaxOutputTokens", "Model", "OpenAIBaseUrl", "OpenAIKeyHint",
			"OpenAISealedKey", "Provider", "RoleArn", "ServiceAccountEmail", "ThinkingLevel",
			"UpdatedAt", "UpdatedBy", "Version", "VertexLocation", "VertexProject",
		}},
		{Name: "Invitations", Columns: []string{
			"AcceptedAt", "AcceptedByUserId", "CreatedAt", "Email", "EnterpriseId",
			"ExpiresAt", "InvitationId", "InvitedByUserId", "Role", "Status",
			"TokenHash",
		}},
		{Name: "Memberships", Columns: []string{
			"CreatedAt", "DeletedAt", "EnterpriseId", "IsRoot", "Role",
			"UpdatedAt", "UserId",
		}},
		{Name: "MemoryVocabularies", Columns: []string{
			"CreatedAt", "EnterpriseId", "ScopeId", "UpdatedAt", "Vocabulary",
		}},
		{Name: "OAuthAuthRequests", Columns: []string{
			"ClientId", "CodeChallenge", "CodeChallengeMethod", "CodeHash", "ConsumedAt",
			"CreatedAt", "ExpiresAt", "GrantId", "RedirectUri", "RequestId",
			"Resource", "Scope", "State",
		}},
		{Name: "OAuthClients", Columns: []string{
			"ClientId", "ClientName", "ClientSecretHash", "ClientUri", "CreatedAt",
			"IsCIMD", "LastUsedAt", "RedirectUris", "TokenAuthMethod",
		}},
		{Name: "OAuthGrants", Columns: []string{
			"AgentSelectors", "ApprovalTTLSeconds", "Approvers", "ClientId", "ClientName",
			"CreatedAt", "DatasetSelectors", "EnterpriseId", "GrantId", "LastUsedAt",
			"MemoryScope", "Quorum", "Resource", "RevokedAt", "Scopes",
			"SubjectSelectors", "UserId",
		}},
		{Name: "OAuthState", Columns: []string{
			"CreatedAt", "ExpiresAt", "Payload", "StateId",
		}},
		{Name: "OAuthTokens", Columns: []string{
			"CreatedAt", "ExpiresAt", "FamilyId", "GrantId", "Kind",
			"RevokedAt", "RotatedAt", "TokenHash",
		}},
		{Name: "OverageCapChanges", Columns: []string{
			"ChangedAt", "EnterpriseId", "NewHalves", "OldHalves", "UserId",
		}},
		{Name: "RippleLoginAttempts", Columns: []string{
			"Failures", "Key", "WindowStart",
		}},
		{Name: "RippleOrgs", Columns: []string{
			"CreatedAt", "EnterpriseId", "RippleOrgId",
		}},
		{Name: "Roles", Columns: []string{
			"AgentSelectors", "CreatedAt", "DatasetSelectors", "DeletedAt", "EnterpriseId",
			"Name", "Permissions", "RoleId", "SubjectSelectors", "UpdatedAt",
		}},
		{Name: "Sessions", Columns: []string{
			"CreatedAt", "EnterpriseId", "ExpiresAt", "RevokedAt", "RotatedAt",
			"TokenHash", "UserId",
		}},
		{Name: "UserIdentities", Columns: []string{
			"CreatedAt", "Email", "EmailVerified", "Provider", "ProviderUid",
			"UserId", "VerifiedDomain",
		}},
		{Name: "Users", Columns: []string{
			"CreatedAt", "DisplayName", "EmailVerified", "PrimaryEmail", "UserId",
		}},
	},
	Indexes: []string{
		"ApiKeysByEnterprise",
		"ApiKeysByHash",
		"BillingEventsByCustomer",
		"BillingEventsBySubscription",
		"BillingSubscriptionsByEnterprise",
		"BillingSubscriptionsByStateAndExpiry",
		"BillingUsageReportsByEnterprise",
		"BillingUsageReportsByStateAndHour",
		"DeviceGrantsByUserCode",
		"EnterpriseDomainsByDomain",
		"EnterpriseDomainsByEnterpriseDomain",
		"InvitationsByEnterprise",
		"InvitationsByTokenHash",
		"MembershipsByEnterprise",
		"MembershipsSingleRoot",
		"OAuthAuthRequestsByCodeHash",
		"OAuthGrantsByClient",
		"OAuthGrantsByEnterprise",
		"OAuthGrantsByUserEnterprise",
		"OAuthTokensByFamily",
		"OAuthTokensByGrant",
		"RolesByName",
		"SessionsByUser",
		"UserIdentitiesByUser",
	},
}
