package fleet

import (
	"encoding/json"
	"fmt"

	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/cpcache"
	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/golang/glog"
)

var (
	CtrlBroadcastLeaderLiveness = "CTRL_BROADCAST_LEADER_LIVENESS"

	// CtrlBroadcastCacheDelta carries a batch of control-plane-cache row deltas
	// from the leader to followers (add-controlplane-cache). Its cloudevent data
	// is a JSON-encoded []cpcache.Delta.
	CtrlBroadcastCacheDelta = "CTRL_BROADCAST_CPCACHE_DELTA"

	// CtrlBroadcastCatalogInvalidate names one dataset whose schema catalog changed,
	// so every node drops its cached view of it (add-catalog-cache). Its cloudevent
	// data is a JSON-encoded catalogInvalidation — a KEY, never a schema.
	//
	// A SEPARATE TYPE FROM CtrlBroadcastCacheDelta, not a reuse of it. The payload is
	// not a cpcache.Delta and the target is not the control-plane cache: the schema
	// catalog is deliberately NOT one of that cache's replicated tables (see
	// cpcache.TableDatasetDirectory), so routing it through the delta envelope would
	// mean inventing a table name the delta cache must then learn to ignore.
	//
	// The cost is a rolling-deploy window: a node on older code has no entry for this
	// type and BroadcastHandler answers "unsupported type", so the sender logs a
	// per-peer failure until the fleet is uniform. That is noise, not damage — a node
	// without this code has no catalog cache to invalidate — and the maximum entry age
	// is what bounds correctness either way (see dsstore's catalogCache).
	CtrlBroadcastCatalogInvalidate = "CTRL_BROADCAST_CATALOG_INVALIDATE"

	// CtrlBroadcastGatewayInvalidate names one enterprise's cached gateway config,
	// enterprise prices, or a single revoked gateway token so peer nodes drop it
	// immediately instead of waiting for TTL expiry.
	CtrlBroadcastGatewayInvalidate = "CTRL_BROADCAST_GATEWAY_INVALIDATE"

	fnBroadcast = map[string]func(*app.Data, *cloudevents.Event) ([]byte, error){
		CtrlBroadcastLeaderLiveness:    doBroadcastLeaderLiveness,
		CtrlBroadcastCacheDelta:        doBroadcastCacheDelta,
		CtrlBroadcastCatalogInvalidate: doBroadcastCatalogInvalidate,
		CtrlBroadcastGatewayInvalidate: doBroadcastGatewayInvalidate,
	}
)

const (
	// GatewayInvalidateConfig invalidates cached policies and budget definitions.
	GatewayInvalidateConfig = "config"
	// GatewayInvalidatePrices invalidates cached enterprise model prices.
	GatewayInvalidatePrices = "prices"
	// GatewayInvalidateToken invalidates one revoked gateway token.
	GatewayInvalidateToken = "token"
	// GatewayInvalidateUsage invalidates cached budget usage and forces a strong
	// reload on the receiving peer.
	GatewayInvalidateUsage = "usage"
)

type gatewayInvalidation struct {
	Kind         string `json:"kind"`
	EnterpriseID string `json:"enterpriseId"`
	TokenID      string `json:"tokenId,omitempty"`
}

// catalogInvalidation is the wire form of "this dataset's catalog changed".
//
// It carries the TENANCY KEY ONLY. Shipping the new catalog instead would turn a small
// fixed-size message into one proportional to a tenant's schema (hundreds of tables of
// hundreds of columns at the top tier), and would make the receiver trust a schema it
// did not read — where dropping the entry makes it re-read one, which is both smaller
// and honest.
//
// NO GENERATION. An earlier draft carried the dataset's CreatedAt, and it was removed
// rather than plumbed: the receiver's drop is generation-INDEPENDENT by necessity (a
// node that lagged through a teardown and reclaim holds the former occupant's view and
// has to lose that too), so the field could only ever be decorative — and no write path
// holds the dataset's CreatedAt without an extra read to fetch it. A field that is
// always zero and never consulted is worse than no field.
type catalogInvalidation struct {
	EnterpriseID string `json:"enterpriseId"`
	DatasetID    string `json:"datasetId"`
}

func BroadcastHandler(d any, msg []byte) ([]byte, error) {
	appdata := d.(*app.Data)
	var e cloudevents.Event
	err := json.Unmarshal(msg, &e)
	if err != nil {
		glog.Errorf("Unmarshal failed: (msg=%v): %v", string(msg), err)
		return nil, err
	}

	if _, ok := fnBroadcast[e.Type()]; !ok {
		return nil, fmt.Errorf("failed: unsupported type: %v", e.Type())
	}

	return fnBroadcast[e.Type()](appdata, &e)
}

func doBroadcastLeaderLiveness(appdata *app.Data, e *cloudevents.Event) ([]byte, error) {
	glog.Infof("[hb] leader liveness received: %v", string(e.Data()))
	appdata.LeaderActive.On()
	return nil, nil
}

// doBroadcastCacheDelta is the follower side of the control-plane-cache fan-out:
// it unmarshals a batch of row deltas and applies each to the local cache
// (idempotent last-writer-wins). A nil cache (feature disabled on this node)
// makes it a no-op. Apply errors are impossible (Apply cannot fail), so the
// batch is applied wholesale.
func doBroadcastCacheDelta(appdata *app.Data, e *cloudevents.Event) ([]byte, error) {
	if appdata.CPCache == nil {
		return nil, nil
	}
	var deltas []cpcache.Delta
	if err := json.Unmarshal(e.Data(), &deltas); err != nil {
		glog.Errorf("cpcache: unmarshal delta batch failed: %v", err)
		return nil, err
	}
	for _, d := range deltas {
		appdata.CPCache.Apply(d)
	}
	// Origin-neutral on purpose: this handler receives BOTH the leader's polled
	// batches and single-row publishes from a write path (PublishRow). The wire
	// format is identical for both — deliberately, so a rolling deploy cannot have
	// an older node reject an unknown event type and drop the delta — so this side
	// genuinely cannot tell them apart. Saying "from leader broadcast" was wrong
	// once write-path publishes existed. To attribute one, correlate with the
	// sender: the leader logs "leader broadcast N delta(s) (watermarks=...)" and a
	// write path logs "published 1 delta from a write path (table=...)".
	tables := make(map[string]int, len(deltas))
	for _, d := range deltas {
		tables[d.Table]++
	}
	counts := appdata.CPCache.Counts()
	glog.Infof("cpcache: applied %d delta(s) from a broadcast (tables=%v, sizes=keys:%d ents:%d dirs:%d mbrs:%d rols:%d dsets:%d)",
		len(deltas), tables, counts.Keys, counts.Enterprises, counts.Agents, counts.Memberships, counts.Roles, counts.Datasets)
	if glog.V(2) {
		appdata.CPCache.Dump()
	}
	return nil, nil
}

// doBroadcastCatalogInvalidate is the follower side of a catalog invalidation: it
// drops this node's cached view of the named dataset.
//
// IDEMPOTENT AND UNCONDITIONAL. Dropping an entry this node never held, or already
// dropped, is a no-op rather than an error — the sender broadcasts to every peer
// without knowing which of them cached anything, so "I had nothing" is the common case
// and must not look like a failure.
//
// A node with the catalog cache disabled is likewise a no-op, which is what makes the
// feature flag safe to roll per node.
func doBroadcastCatalogInvalidate(appdata *app.Data, e *cloudevents.Event) ([]byte, error) {
	if appdata.DatasetStore == nil {
		return nil, nil
	}
	var inv catalogInvalidation
	if err := json.Unmarshal(e.Data(), &inv); err != nil {
		glog.Errorf("catalogcache: unmarshal invalidation failed: %v", err)
		return nil, err
	}
	if inv.EnterpriseID == "" || inv.DatasetID == "" {
		// Refused rather than applied: an invalidation missing a tenancy key names no
		// dataset, and dropping "" would be a silent no-op that looks like success.
		glog.Errorf("catalogcache: invalidation missing a tenancy key: %+v", inv)
		return nil, fmt.Errorf("catalog invalidation missing a tenancy key")
	}
	appdata.DatasetStore.InvalidateCatalog(inv.EnterpriseID, inv.DatasetID)
	glog.Infof("catalogcache: invalidated ent=%s ds=%s from a broadcast", inv.EnterpriseID, inv.DatasetID)
	return nil, nil
}

// doBroadcastGatewayInvalidate drops this node's cached gateway config,
// enterprise model prices, or revoked gateway token. Unknown kinds log a
// warning and return nil for additive forward compatibility.
func doBroadcastGatewayInvalidate(appdata *app.Data, e *cloudevents.Event) ([]byte, error) {
	var inv gatewayInvalidation
	if err := json.Unmarshal(e.Data(), &inv); err != nil {
		glog.Errorf("gatewaycache: unmarshal invalidation failed: %v", err)
		return nil, err
	}
	switch inv.Kind {
	case GatewayInvalidateConfig:
		if inv.EnterpriseID == "" {
			glog.Errorf("gatewaycache: config invalidation missing enterpriseId: %+v", inv)
			return nil, fmt.Errorf("gateway invalidation missing enterpriseId")
		}
		if appdata.GatewayServer != nil {
			appdata.GatewayServer.InvalidateEnterpriseConfig(inv.EnterpriseID)
		}
	case GatewayInvalidatePrices:
		if inv.EnterpriseID == "" {
			glog.Errorf("gatewaycache: prices invalidation missing enterpriseId: %+v", inv)
			return nil, fmt.Errorf("gateway invalidation missing enterpriseId")
		}
		if appdata.GatewayServer != nil {
			appdata.GatewayServer.Prices().Invalidate(inv.EnterpriseID)
		}
	case GatewayInvalidateToken:
		if inv.EnterpriseID == "" || inv.TokenID == "" {
			glog.Errorf("gatewaycache: token invalidation missing key: %+v", inv)
			return nil, fmt.Errorf("gateway token invalidation missing enterpriseId or tokenId")
		}
		if appdata.GatewayAuth != nil {
			appdata.GatewayAuth.InvalidateToken(inv.EnterpriseID, inv.TokenID)
		}
		if appdata.GatewayTokenCountInvalidator != nil {
			appdata.GatewayTokenCountInvalidator(inv.EnterpriseID)
		}
	case GatewayInvalidateUsage:
		if inv.EnterpriseID == "" {
			glog.Errorf("gatewaycache: usage invalidation missing enterpriseId: %+v", inv)
			return nil, fmt.Errorf("gateway invalidation missing enterpriseId")
		}
		if appdata.GatewayServer != nil {
			appdata.GatewayServer.InvalidateEnterpriseUsageStrong(inv.EnterpriseID)
		}
	default:
		glog.Warningf("gatewaycache: ignoring unknown invalidation kind=%q ent=%s", inv.Kind, inv.EnterpriseID)
		return nil, nil
	}
	glog.Infof("gatewaycache: invalidated kind=%s ent=%s token=%s from a broadcast", inv.Kind, inv.EnterpriseID, inv.TokenID)
	return nil, nil
}
