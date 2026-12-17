package agentstore

import "github.com/alphauslabs/jennah/pkg/schemachk"

// ControlPlaneInventory declares every object ControlPlaneDDL creates in MainDB.
// The server compares it with the live database at startup (see pkg/schemachk), and
// a test in jennah/subcmds keeps it in agreement with the statements.
var ControlPlaneInventory = schemachk.Inventory{
	Tables: []schemachk.Table{
		{Name: "AgentDirectory", Columns: []string{
			"AgentInstanceId", "AgentName", "CreatedAt", "DeletedAt", "EnterpriseId",
			"Region", "ScopeKind", "Status", "UpdatedAt",
		}},
		{Name: "AgentFormationTokens", Columns: []string{
			"Byo", "CallerId", "CallerKind", "CommittedAt", "CreatedAt",
			"EnterpriseId", "FormationId", "InputTokens", "Model", "OutputTokens",
			"Region", "ScopeId", "Units",
		}},
		{Name: "AgentFormationUsage", Columns: []string{
			"Byo", "CreatedAt", "EnterpriseId", "FormationId", "Region",
			"ScopeId", "Units",
		}},
	},
}
