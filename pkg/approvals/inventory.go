package approvals

import "github.com/alphauslabs/jennah/pkg/schemachk"

// ControlPlaneInventory declares every object ControlPlaneDDL creates in MainDB.
// The server compares it with the live database at startup (see pkg/schemachk), and
// a test in jennah/subcmds keeps it in agreement with the statements.
var ControlPlaneInventory = schemachk.Inventory{
	Tables: []schemachk.Table{
		{Name: "ApprovalApprovers", Columns: []string{
			"ApprovalId", "ApproverId", "Channel", "CreatedAt", "DeliverAfter",
			"DeliveryAttempts", "DeliveryState", "Email", "EnterpriseId", "IsExternal",
			"LastAttemptAt", "LastDeliveryError", "TokenSpentAt", "UserId",
		}},
		{Name: "ApprovalDecisions", Columns: []string{
			"ActorUserId", "AnswerJson", "ApprovalId", "ApproverId", "Comment",
			"DecidedAt", "Decision", "DecisionId", "EnterpriseId", "SeenDigest",
			"SourceIp", "UserAgent", "ViaToken",
		}},
		{Name: "ApprovalSends", Columns: []string{
			"ApprovalId", "ApproverId", "Attempt", "EnterpriseId", "SentAt",
		}},
		{Name: "ApprovalTokens", Columns: []string{
			"ApprovalId", "ApproverId", "CreatedAt", "EnterpriseId", "ExpiresAt",
			"TokenHash",
		}},
		{Name: "Approvals", Columns: []string{
			"AgentId", "ApprovalId", "ApprovalsRecorded", "ContentDigest", "CreatedAt",
			"CreatedByKeyId", "CreatedByUserId", "DecidedAt", "EnterpriseId", "ExpiresAt",
			"ExpirySweepAt", "GatewayActionDigest", "GatewayUsedAt", "Kind", "NotifyRunId",
			"NotifySignalName", "OnExpire", "PayloadJson", "QuestionJson", "Quorum",
			"RecordToMemory", "RequestKey", "RequireAuthenticatedDecider", "RequireDistinctApprover", "RequiredApprovals",
			"Status", "Summary", "Title",
		}},
		{Name: "ApproverAllowlist", Columns: []string{
			"AddedByUserId", "CreatedAt", "EnterpriseId", "EntryId", "Kind",
			"Value",
		}},
	},
	Indexes: []string{
		"ApprovalTokensByEnterprise",
		"ApprovalsByEnterpriseDecided",
		"ApprovalsByEnterpriseStatus",
		"ApprovalsByGatewayAction",
		"ApprovalsByRequestKey",
		"ApprovalsPendingExpiry",
		"ApproverAllowlistByValue",
		"ApproversByUser",
		"ApproversPendingDelivery",
	},
}
