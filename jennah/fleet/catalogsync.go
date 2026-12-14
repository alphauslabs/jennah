package fleet

import (
	"context"
	"encoding/json"

	"github.com/alphauslabs/jennah/internal"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/cluster"
	"github.com/golang/glog"
)

// PublishCatalogInvalidation tells the rest of the group to drop its cached view of
// one dataset's schema catalog (add-catalog-cache).
//
// The LOCAL drop is NOT done here. The store performs it inline, inside the same call
// that committed the catalog write, so a declaration is visible to its own node whether
// or not this publish happens at all — and so the local drop cannot be skipped by a
// deployment that never injected this publisher. See dsstore's RecordTable.
//
// BEST-EFFORT, AND NARROWER THAN IT LOOKS. A dropped invalidation leaves other nodes
// serving a superseded view until their entry reaches its maximum age, which is the
// bound that actually makes the cache correct; this only shortens the window. It is
// never what makes a result right, and no caller may treat it as such.
//
// A dropped invalidation is not even a wrong answer. Under additive schema evolution a
// superseded view can only be MISSING a name, and a missing name is confirmed against
// an authoritative read before it is refused — so the worst case is one extra
// control-plane read on another node, not a refusal.
func PublishCatalogInvalidation(ctx context.Context, appdata *app.Data, enterpriseID, datasetID string) {
	if appdata == nil || appdata.Cluster == nil {
		return
	}
	ev := internal.NewEvent(catalogInvalidation{
		EnterpriseID: enterpriseID,
		DatasetID:    datasetID,
	}, "jennah", CtrlBroadcastCatalogInvalidate)
	b, err := json.Marshal(ev)
	if err != nil {
		glog.Errorf("catalogcache: marshal invalidation failed (ent=%s ds=%s): %v", enterpriseID, datasetID, err)
		return
	}
	// SkipSelf: this node already dropped its own entry inline at the write.
	outs := appdata.Cluster.Broadcast(ctx, b, cluster.BroadcastArgs{SkipSelf: true})

	// The per-peer result IS inspected, for PublishRow's reason: discarding it makes a
	// publish that reached NOBODY indistinguishable from one that worked, and the whole
	// point of publishing is to beat the maximum-age bound.
	//
	// WARNING RATHER THAN ERROR, unlike PublishRow. During a rolling deploy a node on
	// older code has no handler for this event type and answers "unsupported type", so
	// a failure here is the EXPECTED state for the length of a rollout rather than a
	// signal of breakage. Logging it at Error would train the reader to ignore the line
	// exactly when it is routine. A node that cannot apply the invalidation also has no
	// catalog cache to invalidate, so the fleet is not left inconsistent by it.
	var failed int
	for _, o := range outs {
		if o.Error != nil {
			failed++
			glog.Warningf("catalogcache: invalidation to peer %s failed (ent=%s ds=%s): %v",
				o.ID, enterpriseID, datasetID, o.Error)
		}
	}
	glog.Infof("catalogcache: published invalidation ent=%s ds=%s peers=%d failed=%d",
		enterpriseID, datasetID, len(outs), failed)
}
