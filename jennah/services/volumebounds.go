package services

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/golang/glog"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The two memory-volume refusals (add-scope-volume-bounds), rendered once so the
// commit path, the query path and formation say the same thing. Each names the
// scope responsible, its counted volume and the limit, because a caller who cannot
// tell WHICH scope caused a refusal cannot act on it.

// scopeVolumeStatus maps a commit refused by the per-scope volume ceiling.
// ResourceExhausted, as for every counted ceiling: the request is well-formed and
// the scope is full. Nothing was written, in any section.
func scopeVolumeStatus(err error) (error, bool) {
	var e *agentstore.ScopeVolumeError
	if !errors.As(err, &e) {
		return nil, false
	}
	msg := fmt.Sprintf("Scope %q holds %d memory chunks and this commit would add %d, past this plan's limit of %d chunks per scope; nothing was written. "+
		"The limit exists to stop runaway growth: if this scope is meant to hold that much, split its memory across more scopes.",
		e.ScopeID, e.Count, e.Adding, e.Max)
	return volumeStatus(codes.ResourceExhausted, msg, entitlements.ReasonScopeVolumeExceeded, e.ScopeID, e.Count, e.Max), true
}

// volumeStatus renders a volume refusal with the ErrorInfo a client keys on, and
// that formationError uses to recognize a refusal raised inside a formation's own
// commit or recall. Falls back to the bare status if the detail cannot attach.
func volumeStatus(code codes.Code, msg, reason, scopeID string, count, limit int64) error {
	base := status.New(code, msg)
	withDetail, err := base.WithDetails(&errdetails.ErrorInfo{
		Reason: reason,
		Domain: entitlements.Domain,
		Metadata: map[string]string{
			entitlements.MetadataScope: scopeID,
			entitlements.MetadataCount: strconv.FormatInt(count, 10),
			entitlements.MetadataLimit: strconv.FormatInt(limit, 10),
		},
	})
	if err != nil {
		return base.Err()
	}
	return withDetail.Err()
}

// volumeRefusal finds a volume refusal anywhere in err's chain and returns its
// INNER status, so its own message reaches the caller rather than a wrapped chain.
// A formation meets these as rendered statuses, since its commit and recall run
// through the public handlers, and cognition wraps what they return.
func volumeRefusal(err error) (error, bool) {
	var gs interface{ GRPCStatus() *status.Status }
	if !errors.As(err, &gs) {
		return nil, false
	}
	st := gs.GRPCStatus()
	for _, d := range st.Details() {
		info, ok := d.(*errdetails.ErrorInfo)
		if !ok || info.GetDomain() != entitlements.Domain {
			continue
		}
		switch info.GetReason() {
		case entitlements.ReasonScopeVolumeExceeded, entitlements.ReasonScanBudgetExceeded:
			return st.Err(), true
		}
	}
	return nil, false
}

// scanBudgetStatus maps a query refused by the scan budget. InvalidArgument, as
// for the scopes-per-query refusal it sits beside: both are parameter-group bounds
// that refuse rather than serve short.
//
// The remedy offered depends on the shape. Naming fewer scopes helps only when the
// sum is over and no single scope is; when the dominant scope alone exceeds the
// budget, no narrower query over it is admissible, and saying otherwise would send
// the caller round in a circle. Filters are never offered as a remedy, because the
// estimate deliberately ignores them.
func scanBudgetStatus(err error) (error, bool) {
	var e *agentstore.ScanBudgetError
	if !errors.As(err, &e) {
		return nil, false
	}
	d := e.Admission.Dominant()
	return volumeStatus(codes.InvalidArgument, scanBudgetMessage(e.Admission), entitlements.ReasonScanBudgetExceeded, d.ScopeID, d.Rows, e.Admission.Budget), true
}

func scanBudgetMessage(a agentstore.Admission) string {
	d := a.Dominant()
	head := fmt.Sprintf("This query would scan about %d memory chunks across %d scope(s), past this plan's budget of %d per query; scope %q holds %d of them.",
		a.Total, len(a.PerScope), a.Budget, d.ScopeID, d.Rows)
	if d.Rows > a.Budget {
		return head + fmt.Sprintf(" Scope %q alone exceeds the budget, so no query over it is admissible on this plan; the estimate counts every chunk the scope holds, and filters do not reduce it.", d.ScopeID)
	}
	return head + fmt.Sprintf(" The budget is measured over the sum of the scopes a query names: name fewer scopes, or query %q on its own.", d.ScopeID)
}

// scopeVolumes reads the stored volume of each record, for the four scope and
// agent read surfaces. Records are grouped by region, since each region's scopes
// live in that region's database, and the regions are read in parallel with one
// multi-key read each.
//
// BEST-EFFORT. A read that fails, or a record whose region is no longer
// configured, leaves that record out of the result, and the response then carries
// no volume for it, which the API defines as "not reported". Failing a listing
// because an informational field could not be read would trade a missing number
// for a missing page.
func scopeVolumes(ctx context.Context, appdata *app.Data, entID string, recs []*agentstore.Agent) map[string]*agentpb.ScopeVolume {
	out := map[string]*agentpb.ScopeVolume{}
	if appdata.AgentStore == nil || appdata.Config.DataPlane == nil || len(recs) == 0 {
		return out
	}
	byDB := map[string][]string{}
	for _, a := range recs {
		_, rc, err := appdata.Config.DataPlane.ResolveRegion(a.Region)
		if err != nil {
			glog.Warningf("scope volume: ent=%s scope=%s region %q not configured: %v", entID, a.AgentInstanceID, a.Region, err)
			continue
		}
		byDB[rc.Database] = append(byDB[rc.Database], a.AgentInstanceID)
	}
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for db, ids := range byDB {
		wg.Add(1)
		go func(db string, ids []string) {
			defer wg.Done()
			vols, err := appdata.AgentStore.ReadScopeVolumes(ctx, db, entID, ids)
			if err != nil {
				glog.Warningf("scope volume: ent=%s db=%s: %v (volumes not reported)", entID, db, err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for id, v := range vols {
				out[id] = &agentpb.ScopeVolume{Counted: v.Counted, ChunkCount: v.Count}
			}
		}(db, ids)
	}
	wg.Wait()
	return out
}

func isVolumeRefusal(err error) bool {
	_, ok := volumeRefusal(err)
	return ok
}
