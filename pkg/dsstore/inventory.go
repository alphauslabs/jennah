package dsstore

import "github.com/alphauslabs/jennah/pkg/schemachk"

// ControlPlaneInventory declares every object ControlPlaneDDL and CatalogDDL create in MainDB.
// The server compares it with the live database at startup (see pkg/schemachk), and
// a test in jennah/subcmds keeps it in agreement with the statements.
var ControlPlaneInventory = schemachk.Inventory{
	Tables: []schemachk.Table{
		{Name: "DatasetColumns", Columns: []string{
			"ColumnName", "ColumnType", "CreatedAt", "DatasetId", "DeletedAt",
			"EmbeddingGen", "EnterpriseId", "LogicalName", "Managed", "Nullable",
			"PhysicalName", "SourceColumn", "VectorDims",
		}},
		{Name: "DatasetDirectory", Columns: []string{
			"CreatedAt", "Database", "DatasetId", "DeletedAt", "DisplayName",
			"EnterpriseId", "Location", "Status", "StatusDetail", "UpdatedAt",
		}},
		{Name: "DatasetIndexes", Columns: []string{
			"Columns", "CreatedAt", "DatasetId", "DeletedAt", "EnterpriseId",
			"IndexName", "LogicalName", "PhysicalName", "Status", "Unique",
		}},
		{Name: "DatasetTables", Columns: []string{
			"CreatedAt", "DatasetId", "DeletedAt", "EnterpriseId", "LogicalName",
			"PhysicalName", "PrimaryKey", "Status", "StatusDetail", "UpdatedAt",
		}},
	},
}
