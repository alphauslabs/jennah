package agentstore

import (
	"context"
	"fmt"

	"github.com/alphauslabs/jennah/pkg/schemachk"
)

// DataPlaneCurrency reports whether one data-plane database holds every
// agent-platform object this binary's statements require (DataPlaneInventory).
//
// READ-ONLY: it issues no DDL, and must not be given the ability to. Repair is an
// operator action (`jennah migrate`), for the reason the whole change turns on — the
// thing that REPORTS must not be the thing that REPAIRS, or it stops being able to
// report. `dp-smoke` provisioned the schema on its way in and was therefore
// structurally incapable of detecting the drift it ran straight through.
//
// The INFORMATION_SCHEMA statement itself lives in internal/schemachk rather than
// here, and that is required rather than stylistic: this package's row-level-tenancy
// guard (TestEveryStatementClampsEnterprise) demands that every spanner.Statement in
// it clamp EnterpriseId and a scope, and a schema read clamps neither because it
// reads no tenant's rows. Rather than exempt a file from the guard, the cross-tenant
// statement lives outside the guarded package — the same reasoning that keeps
// migrate.go's cross-tenant backfill out of here.
//
// An unresolvable client is UNDETERMINED, not BEHIND: nothing was learned about the
// database's objects, and a region taken out of service because a client could not be
// built would turn a dial failure into an outage.
func (s *Store) DataPlaneCurrency(ctx context.Context, dbPath string) schemachk.Report {
	return s.currency(ctx, dbPath, DataPlaneInventory)
}

// currency evaluates one inventory against one database through this store's
// data-plane client resolver.
func (s *Store) currency(ctx context.Context, dbPath string, inv schemachk.Inventory) schemachk.Report {
	if s == nil || s.dp == nil {
		return schemachk.Report{
			Capability: inv.Capability,
			Status:     schemachk.StatusUndetermined,
			Err:        fmt.Errorf("agentstore: no data-plane client resolver configured"),
		}
	}
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return schemachk.Report{
			Capability: inv.Capability,
			Status:     schemachk.StatusUndetermined,
			Err:        fmt.Errorf("data-plane client for %s: %w", dbPath, err),
		}
	}
	return schemachk.Check(ctx, schemachk.SpannerReader(dp, inv), inv)
}
