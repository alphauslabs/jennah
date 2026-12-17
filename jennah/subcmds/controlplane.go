package subcmds

import (
	"github.com/alphauslabs/jennah/jennah/fleet"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/cpcache"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
	"github.com/alphauslabs/jennah/pkg/querygate"
	"github.com/alphauslabs/jennah/pkg/schemachk"
)

// controlPlaneDDL returns every statement `jennah migrate` applies to MainDB,
// including those of registered plugins.
func controlPlaneDDL() []string {
	// Control-plane schema: auth, the agent routing directory, the dataset
	// directory and schema catalog, the lifecycle-intent journal, the approval
	// tables, the control-plane-cache watermark table, and the hedge lock
	// table. They all live in MainDB and are applied together, so a migrated
	// deployment can never have one surface's directory without another's,
	// and in particular never a directory without the journal that records its
	// unfinished transitions.
	ddl := append(append([]string{}, authstore.DDL...), agentstore.ControlPlaneDDL...)
	ddl = append(ddl, dsstore.ControlPlaneDDL...)
	ddl = append(ddl, dsstore.CatalogDDL...)
	ddl = append(ddl, lifecycle.ControlPlaneDDL...)
	// Approvals ride the same application as the auth schema deliberately:
	// addressing an approver resolves against Memberships, and the approver
	// allowlist is meaningless without the enterprise it hangs off. A database
	// carrying one and not the other is not a shape worth being able to reach.
	ddl = append(ddl, approvals.ControlPlaneDDL...)
	ddl = append(ddl, gatewaystore.ControlPlaneDDL...)
	ddl = append(ddl, querygate.ControlPlaneDDL...)
	for _, p := range registeredPlugins() {
		if p.ControlPlaneDDL != nil {
			ddl = append(ddl, p.ControlPlaneDDL()...)
		}
	}
	ddl = append(ddl, cpcache.WatermarkDDL...)
	ddl = append(ddl, fleet.LockDDL...)
	return ddl
}

// ControlPlaneInventory declares every MainDB object this binary's statements name,
// including those of registered plugins. It is the checkable counterpart of
// controlPlaneDDL, and TestControlPlaneInventoryMatchesDDL keeps the two in
// agreement.
func ControlPlaneInventory() schemachk.Inventory {
	invs := []schemachk.Inventory{
		authstore.ControlPlaneInventory,
		agentstore.ControlPlaneInventory,
		dsstore.ControlPlaneInventory,
		lifecycle.ControlPlaneInventory,
		approvals.ControlPlaneInventory,
		gatewaystore.ControlPlaneInventory,
		querygate.ControlPlaneInventory,
		cpcache.ControlPlaneInventory,
		fleet.ControlPlaneInventory,
	}
	for _, p := range registeredPlugins() {
		if p.ControlPlaneInventory != nil {
			invs = append(invs, p.ControlPlaneInventory())
		}
	}
	return schemachk.Merge("control-plane", invs...)
}
