package querygate

import "github.com/alphauslabs/jennah/pkg/schemachk"

// ControlPlaneInventory declares every object ControlPlaneDDL creates in MainDB.
// The server compares it with the live database at startup (see pkg/schemachk), and
// a test in jennah/subcmds keeps it in agreement with the statements.
var ControlPlaneInventory = schemachk.Inventory{
	Tables: []schemachk.Table{
		{Name: "EnterpriseQueryCounts", Columns: []string{
			"Count", "Day", "EnterpriseId", "UpdatedAt",
		}},
		{Name: "EnterpriseWriteCounts", Columns: []string{
			"Count", "Day", "EnterpriseId", "UpdatedAt",
		}},
	},
}
