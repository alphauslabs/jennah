package services

import (
	"context"

	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// This file holds the counted-ceiling entitlement checks: the create-time guard on
// how many discrete objects (agents, API keys, seats) an enterprise may hold.
// Counted ceilings are checked here in the control plane rather than in the
// entitlements interceptor, because the interceptor sees only the method name and
// a ceiling needs a count.
//
// Discrete objects can be hard-limited this way; continuous accumulation (stored
// bytes, embedding tokens) cannot be stopped mid-commit without unacceptable UX,
// which is why that group is metered and billed instead of gated.

// ceilingExceeded is the report-only-aware decision: whether creating one more
// object should actually be refused. It is a var so a test can drive both modes at
// this seam, rather than reaching into the entitlements package to flip its global
// switch — which would need an exported setter that production code could call too.
var ceilingExceeded = entitlements.CeilingExceeded

// windowedLimits are the ceilings that count EVENTS in a window (formations,
// approval notifications) rather than objects an enterprise holds. Their refusal
// says the allowance resets, because there is nothing to remove: a formation that
// happened cannot be undone to make room.
var windowedLimits = map[entitlements.Limit]bool{
	entitlements.LimitFormations:            true,
	entitlements.LimitApprovalNotifications: true,
	entitlements.LimitFormationOutputTokens: true,
}

// ceilingRefusal is the ResourceExhausted status for a reached ceiling. noun names
// what is counted; for a windowed limit it also carries the window and when it
// resets ("memory formation units today (resets at the next UTC midnight)"). reaching is
// the count the request would bring the enterprise to, for a batch; zero means a
// single object, whose refusal reports the current count.
func ceilingRefusal(lim entitlements.Limit, max int64, noun string, current, reaching int64) error {
	switch {
	case windowedLimits[lim] && reaching > 0:
		return status.Errorf(codes.ResourceExhausted,
			"Your plan allows %d %s and this request would bring you to %d. Upgrade your plan, or wait until the allowance resets.", max, noun, reaching)
	case windowedLimits[lim]:
		return status.Errorf(codes.ResourceExhausted,
			"Your plan allows %d %s and you have used %d. Upgrade your plan, or wait until the allowance resets.", max, noun, current)
	case reaching > 0:
		return status.Errorf(codes.ResourceExhausted,
			"Your plan allows %d %s and this request would bring you to %d. Upgrade your plan or remove some first.", max, noun, reaching)
	default:
		return status.Errorf(codes.ResourceExhausted,
			"Your plan allows %d %s and you have %d. Upgrade your plan or remove one first.", max, noun, current)
	}
}

// checkCeiling evaluates one counted ceiling for the caller on ctx and returns a
// ResourceExhausted error when the ceiling is reached AND the limit is enforcing.
// While the limit is report-only, CeilingExceeded records the would-be refusal and
// returns false, so the create proceeds — that is how a ceiling that never
// constrained anyone gets rolled out without breaking existing enterprises.
//
// maxOf selects the ceiling from the caller's resolved entitlements; count is only
// invoked when a ceiling is actually declared, so an unlimited tier costs no read.
// noun names the object for the error message ("agents", "API keys", "members").
//
// Two deliberate fail-open paths: a context with no entitlement state (auth
// disabled in dev, or an internal caller) has no caller to limit, and a failed
// count is logged and admitted — refusing a legitimate create because a count read
// failed is worse than admitting one object over a soft ceiling.
func checkCeiling(
	ctx context.Context,
	lim entitlements.Limit,
	maxOf func(entitlements.Entitlements) int64,
	count func(context.Context) (int64, error),
	noun string,
) error {
	st, ok := entitlements.From(ctx)
	if !ok {
		return nil
	}
	max := maxOf(st.Ent())
	if max == entitlements.Unlimited || max <= 0 {
		return nil
	}
	n, err := count(ctx)
	if err != nil {
		glog.Warningf("checkCeiling: limit=%s tier=%s: count failed, admitting: %v", lim, st.Tier, err)
		return nil
	}
	if ceilingExceeded(lim, st.Tier, n, max) {
		return ceilingRefusal(lim, max, noun, n, 0)
	}
	return nil
}

// checkCeilingN is checkCeiling for a request that would create MORE THAN ONE
// countable object at once — a schema declaration adding several tables, say.
//
// It exists because checkCeiling asks "is there room for one more", which is the
// wrong question for a batch: five separate declarations each passing a
// one-at-a-time check can still take a dataset five tables over its ceiling. The
// check is against current + adding, so a batch is admitted only if the WHOLE
// batch fits.
//
// adding <= 0 is a no-op: a declaration that creates nothing cannot breach a
// ceiling, and asking for the count anyway would cost a read for no decision.
func checkCeilingN(
	ctx context.Context,
	lim entitlements.Limit,
	maxOf func(entitlements.Entitlements) int64,
	count func(context.Context) (int64, error),
	adding int64,
	noun string,
) error {
	if adding <= 0 {
		return nil
	}
	st, ok := entitlements.From(ctx)
	if !ok {
		return nil
	}
	max := maxOf(st.Ent())
	if max == entitlements.Unlimited || max <= 0 {
		return nil
	}
	n, err := count(ctx)
	if err != nil {
		glog.Warningf("checkCeilingN: limit=%s tier=%s: count failed, admitting: %v", lim, st.Tier, err)
		return nil
	}
	// current + adding - 1 is what CeilingExceeded compares against max, since it
	// asks whether creating ONE more at that count would exceed. Passing the
	// batch's last object's position expresses "does the whole batch fit".
	if ceilingExceeded(lim, st.Tier, n+adding-1, max) {
		return ceilingRefusal(lim, max, noun, n, n+adding)
	}
	return nil
}
