package dsstore

import (
	"context"
	"fmt"

	"github.com/alphauslabs/jennah/pkg/schemachk"
)

// DataPlaneCurrency reports whether one database a dataset can be placed on holds
// every system-defined datastore object this binary requires (DataPlaneInventory).
//
// It is the datastore's own evaluation, deliberately SEPARATE from the agent
// platform's even when both surfaces share a database: the two blocks are
// provisioned independently, so a database behind for one must not be reported as
// behind for the other. A location behind for datasets and a region behind for
// agents are different facts with different consequences, and one report cannot
// carry both.
//
// READ-ONLY, and the statement lives in internal/schemachk for the same two reasons
// it does on the agent side: repair stays an operator action, and this package's
// tenancy guard requires every statement in it to clamp EnterpriseId and DatasetId,
// which a schema read does not because it reads no tenant's rows.
func (s *Store) DataPlaneCurrency(ctx context.Context, dbPath string) schemachk.Report {
	inv := DataPlaneInventory
	if s == nil {
		return schemachk.Report{
			Capability: inv.Capability,
			Status:     schemachk.StatusUndetermined,
			Err:        fmt.Errorf("dsstore: no store"),
		}
	}
	dp, err := s.dataPlane(ctx, dbPath)
	if err != nil {
		// UNDETERMINED, not BEHIND: nothing was learned about the database's objects.
		return schemachk.Report{
			Capability: inv.Capability,
			Status:     schemachk.StatusUndetermined,
			Err:        fmt.Errorf("data-plane client for %s: %w", dbPath, err),
		}
	}
	return schemachk.Check(ctx, schemachk.SpannerReader(dp, inv), inv)
}
