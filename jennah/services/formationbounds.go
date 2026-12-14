package services

import (
	"context"
	"sync"
	"time"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/golang/glog"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

// The formation cost bounds that are not a counted formation (add-free-cost-bounds,
// design D1 and D2): the windowed output budget, and the per-node limit on
// formations in flight that keeps concurrent requests from all reading the same
// count.

// ReasonFormationInProgress is the ErrorInfo.Reason for a formation refused because
// the enterprise already has as many formations in flight on this node as its tier
// allows.
const ReasonFormationInProgress = "FORMATION_IN_PROGRESS"

// The ErrorInfo.Reason of each formation aborted because another write committed
// first (fix-reform-step-conflict, design D6). All three are Aborted, which the
// gateway sends as HTTP 409 like AlreadyExists, so the reason is the only thing a
// REST or SDK caller can branch on without reading the message. The first means the
// caller's formation HAPPENED (fetch its receipt); the other two mean nothing of
// theirs was written (form again).
const (
	// ReasonFormationKeyClaimed: another formation under the same formation key
	// committed first. Resending under the key returns that formation's receipt.
	ReasonFormationKeyClaimed = "FORMATION_KEY_CLAIMED"
	// ReasonFormationSupersededFirst: another formation retired the same memory
	// first. A resend reconciles against the current state.
	ReasonFormationSupersededFirst = "FORMATION_SUPERSEDED_FIRST"
	// ReasonFormationWriteConflict: any other conflict reaching formationError's
	// backstop. A resend forms again.
	ReasonFormationWriteConflict = "FORMATION_WRITE_CONFLICT"
)

// formationRetryDelay is the retry delay a concurrency refusal suggests. A formation
// at the default thinking level takes seconds; the caller learns nothing more
// precise from a longer one.
const formationRetryDelay = 5 * time.Second

// formationInflight tracks this node's formations in flight per enterprise: how
// many, and how much output allowance they hold. The zero value is ready to use.
// Per node and uncoordinated by design (D2): the overshoot it leaves is one
// formation per serving node.
type formationInflight struct {
	mu    sync.Mutex
	byEnt map[string]*inflightEnt
}

type inflightEnt struct {
	n        int64 // formations in flight
	reserved int64 // output allowance they hold
}

// counts reports the enterprise's formations in flight on this node and the output
// allowance they hold.
func (f *formationInflight) counts(ent string) (n, reserved int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if e := f.byEnt[ent]; e != nil {
		return e.n, e.reserved
	}
	return 0, 0
}

// acquire registers one formation in flight, under one lock so the check and the
// registration cannot interleave with another formation's:
//
//   - It refuses (ok=false) when the enterprise already has max in flight here and
//     enforce reports that the limit refuses.
//   - When the budget is finite (remaining is what the recorded usage leaves), the
//     formation's allowance is remaining less what this node's other formations in
//     flight hold, and it is refused when nothing is left. The allowance is held
//     until release.
//
// allowance is zero when the budget is not finite.
func (f *formationInflight) acquire(ent string, max int64, enforce func() bool, remaining int64, finite bool) (release func(), allowance int64, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.byEnt == nil {
		f.byEnt = make(map[string]*inflightEnt)
	}
	e := f.byEnt[ent]
	if e == nil {
		e = &inflightEnt{}
		f.byEnt[ent] = e
	}
	if max != entitlements.Unlimited && max > 0 && e.n >= max && enforce() {
		f.dropIfIdle(ent, e)
		return nil, 0, false
	}
	if finite {
		allowance = remaining - e.reserved
		if allowance <= 0 {
			f.dropIfIdle(ent, e)
			return nil, 0, false
		}
	}
	e.n++
	e.reserved += allowance
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		e.n--
		e.reserved -= allowance
		f.dropIfIdle(ent, e)
	}, allowance, true
}

func (f *formationInflight) dropIfIdle(ent string, e *inflightEnt) {
	if e.n == 0 && f.byEnt[ent] == e {
		delete(f.byEnt, ent)
	}
}

// admitFormationInflight registers the formation as in flight on this node and
// returns its output allowance (zero for none), or refuses it when the enterprise
// already runs as many here as its tier allows, or when its other formations in
// flight here hold all of what the output budget leaves. budget is what
// checkFormationOutputBudget returned.
func (s *memoryService) admitFormationInflight(ctx context.Context, entID string, budget outputBudget) (func(), int64, error) {
	max := entitlements.Unlimited
	tier := entitlements.Tier("")
	if st, ok := entitlements.From(ctx); ok {
		max, tier = st.Ent().MaxConcurrentFormations, st.Tier
	}
	enforce := func() bool {
		enforced := entitlements.EnforcedFor(entitlements.LimitConcurrentFormations, tier)
		action := "would-refuse"
		if enforced {
			action = "refused"
		}
		glog.Warningf("entitlements: limit=%s tier=%s ent=%s max=%d enforced=%v action=%s",
			entitlements.LimitConcurrentFormations, tier, entID, max, enforced, action)
		return enforced
	}
	release, allowance, ok := s.inflight.acquire(entID, max, enforce, budget.remaining, budget.finite)
	if ok {
		return release, allowance, nil
	}
	st := status.New(codes.ResourceExhausted,
		"Your organization has as many memory formations in progress as your plan allows. Retry once one finishes.")
	withDetails, err := st.WithDetails(
		&errdetails.ErrorInfo{
			Reason:   ReasonFormationInProgress,
			Domain:   entitlements.Domain,
			Metadata: map[string]string{entitlements.MetadataTier: string(tier)},
		},
		&errdetails.RetryInfo{RetryDelay: durationpb.New(formationRetryDelay)},
	)
	if err != nil {
		return nil, 0, st.Err()
	}
	return nil, 0, withDetails.Err()
}

// outputBudget is what the recorded usage leaves of the formation output budget.
// finite is false for an unlimited tier, a budget that is only reporting, or a count
// that failed and was admitted: then no formation-wide bound applies.
type outputBudget struct {
	remaining int64
	finite    bool
}

// formationWindowRead reads the caller's formation window usage (formation units
// and output tokens) at most once per request, in one statement, so the count ceiling
// and the output budget share a single strong control-plane read instead of two
// in sequence. The output sum is skipped for a tier with no output budget. The same
// read carries the enterprise's overage multiple and whether it is billable for
// overage (add-marketplace-overage-metering, design D1).
type formationWindowRead struct {
	s     *memoryService
	entID string

	once   sync.Once
	window agentstore.FormationWindow
	err    error
}

func (s *memoryService) newFormationWindowRead(entID string) *formationWindowRead {
	return &formationWindowRead{s: s, entID: entID}
}

// get returns the window's recorded formation units and output tokens, with the
// overage standing. Only called from inside a ceiling check, which has already
// found the caller's entitlements.
func (r *formationWindowRead) get(ctx context.Context) (agentstore.FormationWindow, error) {
	r.once.Do(func() {
		window := entitlements.WindowMonth
		withOutput := false
		if st, ok := entitlements.From(ctx); ok {
			e := st.Ent()
			window = e.FormationWindow
			withOutput = e.MaxFormationOutputTokens != entitlements.Unlimited && e.MaxFormationOutputTokens > 0
		}
		r.window, r.err = r.s.appdata.AgentStore.FormationWindowUsage(ctx, r.entID, window.Since(time.Now()), withOutput,
			r.s.appdata.MarketplaceParams.ConsumptionProductCodes())
	})
	return r.window, r.err
}

// checkFormationOutputBudget evaluates the formation output budget over the
// caller's formation window (design D1) against the output the window's
// formations have recorded, and refuses once it is spent. It returns what the
// recorded usage leaves; what this node's formations in flight hold is taken off
// that at admission (admitFormationInflight), so a refusal here always means the
// day's recorded spend, never another formation still running.
func (s *memoryService) checkFormationOutputBudget(ctx context.Context, usage *formationWindowRead) (outputBudget, error) {
	st, ok := entitlements.From(ctx)
	if !ok {
		return outputBudget{}, nil
	}
	e := st.Ent()
	max := e.MaxFormationOutputTokens
	if max == entitlements.Unlimited || max <= 0 {
		return outputBudget{}, nil
	}
	var used int64
	counted := false
	err := checkCeiling(ctx, entitlements.LimitFormationOutputTokens,
		func(e entitlements.Entitlements) int64 { return e.MaxFormationOutputTokens },
		func(ctx context.Context) (int64, error) {
			w, err := usage.get(ctx)
			if err != nil {
				return 0, err
			}
			used, counted = w.Output, true
			return w.Output, nil
		},
		"formation output tokens "+e.FormationWindow.Noun())
	if err != nil {
		return outputBudget{}, err
	}
	if !counted || !entitlements.EnforcedFor(entitlements.LimitFormationOutputTokens, st.Tier) {
		return outputBudget{}, nil
	}
	return outputBudget{remaining: max - used, finite: true}, nil
}
