package fleet

import (
	"context"
	"encoding/json"

	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/cluster"
	"github.com/golang/glog"
)

// PublishGatewayInvalidation tells peer nodes in the group to drop one cached
// gateway config, enterprise price table, or revoked gateway token.
//
// Local invalidation happens inline at the write site before this call, so this
// node observes its own mutation regardless of whether the broadcast succeeds.
// Broadcasts are best-effort: per-peer errors are logged at Warning because
// N-1 nodes during a rolling deploy return "unsupported type" and converge via
// their existing local cache TTLs.
func PublishGatewayInvalidation(ctx context.Context, appdata *app.Data, kind, enterpriseID, tokenID string) {
	if appdata == nil || appdata.Cluster == nil {
		return
	}
	ev := newEvent(gatewayInvalidation{
		Kind:         kind,
		EnterpriseID: enterpriseID,
		TokenID:      tokenID,
	}, "jennah", CtrlBroadcastGatewayInvalidate)
	b, err := json.Marshal(ev)
	if err != nil {
		glog.Errorf("gatewaycache: marshal invalidation failed (kind=%s ent=%s token=%s): %v", kind, enterpriseID, tokenID, err)
		return
	}
	outs := appdata.Cluster.Broadcast(ctx, b, cluster.BroadcastArgs{SkipSelf: true})
	var failed int
	for _, o := range outs {
		if o.Error != nil {
			failed++
			glog.Warningf("gatewaycache: invalidation to peer %s failed (kind=%s ent=%s token=%s): %v",
				o.ID, kind, enterpriseID, tokenID, o.Error)
		}
	}
	glog.Infof("gatewaycache: published invalidation kind=%s ent=%s token=%s peers=%d failed=%d",
		kind, enterpriseID, tokenID, len(outs), failed)
}
