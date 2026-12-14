package dsstore

import (
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/pkg/schemachk"
)

// TestInventoryMatchesDDL keeps the datastore's declared required set in agreement
// with what `jennah migrate` actually provisions on a dataset-bearing database
// (fix-region-schema-drift D1), on exactly the terms agentstore's counterpart does:
// an object in the statements and not the inventory would let a database report
// itself CURRENT while a commit against it failed, and an object in the inventory
// and not the statements would mark every database BEHIND for something no
// migration creates.
//
// The retention window is a property of the row deletion policy rather than of any
// column, so the parse is width-independent: any positive retention yields the same
// table and columns.
func TestInventoryMatchesDDL(t *testing.T) {
	parsed, err := schemachk.ParseCreateStatements(DatastoreCapability, DataPlaneDDL(7))
	if err != nil {
		t.Fatalf("parse datastore data-plane DDL: %v", err)
	}
	dec, par := columnsByTable(DataPlaneInventory), columnsByTable(parsed)
	for table, cols := range par {
		dcols, ok := dec[table]
		if !ok {
			t.Errorf("DataPlaneDDL creates table %s, which is NOT in DataPlaneInventory", table)
			continue
		}
		for c := range cols {
			if !dcols[c] {
				t.Errorf("DataPlaneDDL creates %s.%s, which is NOT in DataPlaneInventory", table, c)
			}
		}
	}
	for table, cols := range dec {
		pcols, ok := par[table]
		if !ok {
			t.Errorf("DataPlaneInventory requires table %s, which DataPlaneDDL does NOT create", table)
			continue
		}
		for c := range cols {
			if !pcols[c] {
				t.Errorf("DataPlaneInventory requires %s.%s, which DataPlaneDDL does NOT create", table, c)
			}
		}
	}
}

// TestInventoryHoldsOnlyProvisionedObjects pins the boundary of this inventory: it
// covers what `jennah migrate` provisions and nothing else. A tenant's own dataset
// tables (t_*) are declared by callers at runtime and tracked per dataset in the
// schema catalog, so their absence is a fact about ONE dataset rather than about
// this binary's requirements, and putting one here would make a database BEHIND
// because a tenant had not created a table yet.
func TestInventoryHoldsOnlyProvisionedObjects(t *testing.T) {
	if len(DataPlaneInventory.Tables) != 1 {
		t.Fatalf("datastore inventory holds %d tables, want exactly the commit-key table",
			len(DataPlaneInventory.Tables))
	}
	if got := DataPlaneInventory.Tables[0].Name; got != CommitKeysTable {
		t.Errorf("datastore inventory table = %q, want %q", got, CommitKeysTable)
	}
	for _, tbl := range DataPlaneInventory.TableNames() {
		if strings.HasPrefix(tbl, physicalPrefix) {
			t.Errorf("%q is a tenant-declared dataset table and must not be in the required set", tbl)
		}
	}
}

// columnsByTable indexes an inventory for comparison.
func columnsByTable(inv schemachk.Inventory) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, t := range inv.Tables {
		cols := map[string]bool{}
		for _, c := range t.Columns {
			cols[c] = true
		}
		out[t.Name] = cols
	}
	return out
}
