package services

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// add-free-cost-bounds: the tier's per-call output bound, the windowed output
// budget, and the per-node limit on formations in flight (design D1, D2).

// boundModel records the output bound each call is made under, optionally blocks
// every call until released, and answers like scriptedModel.
type boundModel struct {
	scriptedModel
	mu      sync.Mutex
	bounds  []int
	started chan struct{}
	gate    chan struct{}
}

func (m *boundModel) Generate(ctx context.Context, ep cognition.Endpoint, req cognition.GenerateRequest) (cognition.GenerateResponse, error) {
	m.mu.Lock()
	m.bounds = append(m.bounds, ep.MaxOutputTokens)
	m.mu.Unlock()
	if m.started != nil {
		m.started <- struct{}{}
	}
	if m.gate != nil {
		<-m.gate
	}
	return m.scriptedModel.Generate(ctx, ep, req)
}

func (m *boundModel) callBounds() []int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]int(nil), m.bounds...)
}

// newBoundFixture is a token fixture whose model is m and whose region's output
// bound is regionBound (0 for the platform default).
func newBoundFixture(t *testing.T, m *boundModel, regionBound int) *tokenFixture {
	t.Helper()
	fx := newTokenFixture(t, &m.scriptedModel)
	reg, err := cognition.NewRegistry(map[string]cognition.GenerativeSpec{"us-east-1": {
		Endpoint:        "//aiplatform.googleapis.com/projects/p/locations/global/publishers/google/models/gemini-3.8-flash",
		MaxOutputTokens: regionBound,
	}})
	if err != nil {
		t.Fatal(err)
	}
	fx.memory.appdata.FormationModels = reg
	fx.memory.appdata.FormationModel = m
	return fx
}

func newBoundModel(answers ...string) *boundModel {
	return &boundModel{scriptedModel: scriptedModel{answers: answers, tokens: [][2]int{{10, 2}, {10, 2}}}}
}

// recordOutput writes a token row today carrying out output tokens.
func (fx *tokenFixture) recordOutput(t *testing.T, id string, out int64) {
	t.Helper()
	if err := fx.memory.appdata.AgentStore.RecordFormationTokens(context.Background(), agentstore.FormationTokens{
		EnterpriseID: fx.entID, FormationID: id, ScopeID: fx.scopeID, Model: "m",
		CallerKind: agentstore.CallerKindUser, CallerID: "u", InputTokens: 100, OutputTokens: out,
	}); err != nil {
		t.Fatalf("record token row: %v", err)
	}
}

// A Free formation's calls carry 32,768 against a 65,536 region and the region's
// 16,384 when that is lower; a Pro formation carries the region's value (task 4.1).
func TestTierOutputBound(t *testing.T) {
	for _, c := range []struct {
		name   string
		tier   entitlements.Tier
		region int
		want   int
	}{
		{"free under the default region", entitlements.TierFree, 0, 32768},
		{"free under a lower region bound", entitlements.TierFree, 16384, 16384},
		{"pro keeps the region's", entitlements.TierPro, 0, cognition.DefaultMaxOutputTokens},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newBoundModel(noCandidates)
			fx := newBoundFixture(t, m, c.region)
			if _, err := fx.memory.FormMemory(withTier(fx.caller, c.tier, time.Time{}), fx.request()); err != nil {
				t.Fatalf("FormMemory: %v", err)
			}
			if got := m.callBounds(); len(got) != 1 || got[0] != c.want {
				t.Fatalf("call bounds = %v, want [%d]", got, c.want)
			}
		})
	}
}

// Free at 50,000 output tokens today is refused before any model call and is not
// metered; under the budget its call is clamped to what remains; Pro has no budget
// (task 4.3, and the handler half of 4.4).
func TestFormationOutputBudget(t *testing.T) {
	t.Run("spent", func(t *testing.T) {
		m := newBoundModel(noCandidates)
		fx := newBoundFixture(t, m, 0)
		fx.recordOutput(t, "earlier-1", 30000)
		fx.recordOutput(t, "earlier-2", 20000)
		_, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierFree, time.Time{}), fx.request())
		st := status.Convert(err)
		if st.Code() != codes.ResourceExhausted || !strings.Contains(st.Message(), "formation output tokens today") ||
			!strings.Contains(st.Message(), "50000") {
			t.Fatalf("FormMemory at the budget = %s %q, want the output budget refusal", st.Code(), st.Message())
		}
		if strings.Contains(st.Message(), "memory formation units") {
			t.Fatalf("the budget refusal %q reads as the formation-count refusal", st.Message())
		}
		if n := m.calls.Load(); n != 0 {
			t.Fatalf("model calls = %d, want 0", n)
		}
		if n := fx.meterCount(t); n != 0 {
			t.Fatalf("a refused formation was metered %d time(s)", n)
		}
	})
	t.Run("clamped to what remains", func(t *testing.T) {
		m := newBoundModel(noCandidates)
		fx := newBoundFixture(t, m, 0)
		fx.recordOutput(t, "earlier", 46000)
		if _, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierFree, time.Time{}), fx.request()); err != nil {
			t.Fatalf("FormMemory: %v", err)
		}
		if got := m.callBounds(); len(got) != 1 || got[0] != 4000 {
			t.Fatalf("call bounds = %v, want [4000]: the lower of 32768 and the 4000 left", got)
		}
	})
	t.Run("pro has no budget", func(t *testing.T) {
		m := newBoundModel(noCandidates)
		fx := newBoundFixture(t, m, 0)
		fx.recordOutput(t, "earlier", 2000000)
		if _, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierPro, time.Time{}), fx.request()); err != nil {
			t.Fatalf("Pro FormMemory: %v", err)
		}
		if got := m.callBounds(); len(got) != 1 || got[0] != cognition.DefaultMaxOutputTokens {
			t.Fatalf("Pro call bounds = %v, want the region's", got)
		}
	})
}

// Two concurrent Free formations on one node: one runs, the other is refused with
// FORMATION_IN_PROGRESS and a retry delay before any model call, and only the one
// that ran is metered (task 5.1).
func TestConcurrentFreeFormations(t *testing.T) {
	m := newBoundModel(noCandidates)
	m.started, m.gate = make(chan struct{}, 1), make(chan struct{})
	fx := newBoundFixture(t, m, 0)
	free := withTier(fx.caller, entitlements.TierFree, time.Time{})

	done := make(chan error, 1)
	go func() {
		_, err := fx.memory.FormMemory(free, fx.request())
		done <- err
	}()
	<-m.started // the first is in its model call

	_, err := fx.memory.FormMemory(free, fx.request())
	st := status.Convert(err)
	if st.Code() != codes.ResourceExhausted {
		t.Fatalf("second concurrent formation = %v, want ResourceExhausted", err)
	}
	var reason string
	var retry bool
	for _, d := range st.Details() {
		switch v := d.(type) {
		case *errdetails.ErrorInfo:
			reason = v.Reason
		case *errdetails.RetryInfo:
			retry = v.GetRetryDelay().AsDuration() > 0
		}
	}
	if reason != ReasonFormationInProgress || !retry {
		t.Fatalf("refusal reason=%q retry=%v, want %s with a retry delay", reason, retry, ReasonFormationInProgress)
	}

	close(m.gate)
	if err := <-done; err != nil {
		t.Fatalf("first formation: %v", err)
	}
	if n := m.calls.Load(); n != 1 {
		t.Fatalf("model calls = %d, want 1 (the refused formation made none)", n)
	}
	if n := fx.meterCount(t); n != 1 {
		t.Fatalf("meter rows = %d, want 1", n)
	}
	// Released: the next formation runs.
	m.started, m.gate = nil, nil
	m.answers = append(m.answers, noCandidates)
	m.tokens = append(m.tokens, [2]int{10, 2})
	if _, err := fx.memory.FormMemory(free, fx.request()); err != nil {
		t.Fatalf("a formation after the first finished: %v", err)
	}
}

// A formation in flight on this node counts toward the formation ceiling: 9
// recorded plus 1 in flight refuses the next on Free (task 5.2), and the same holds
// for a paid tier, whose concurrency is unlimited.
func TestInflightCountsTowardTheCeiling(t *testing.T) {
	fx := newBoundFixture(t, newBoundModel(noCandidates), 0)
	fx.insertMeterRows(t, 9, time.Now().Add(-time.Minute))
	free := withTier(fx.caller, entitlements.TierFree, time.Time{})
	if err := fx.memory.checkFormationCeiling(free, fx.entID, fx.memory.newFormationWindowRead(fx.entID)); err != nil {
		t.Fatalf("9 recorded: %v", err)
	}
	release, _, ok := fx.memory.inflight.acquire(fx.entID, entitlements.Unlimited, func() bool { return true }, 0, false)
	if !ok {
		t.Fatal("acquire")
	}
	defer release()
	if err := fx.memory.checkFormationCeiling(free, fx.entID, fx.memory.newFormationWindowRead(fx.entID)); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("9 recorded + 1 in flight = %v, want the ceiling refusal", err)
	}
}

// An in-flight formation's allowance is held against the budget, so a second one
// on the node sees only what the first does not hold, and is refused as in
// progress when the first holds all of it.
func TestInflightHoldsItsOutputAllowance(t *testing.T) {
	fx := newBoundFixture(t, newBoundModel(noCandidates), 0)
	fx.recordOutput(t, "earlier", 10000)
	free := withTier(fx.caller, entitlements.TierFree, time.Time{})
	budget, err := fx.memory.checkFormationOutputBudget(free, fx.memory.newFormationWindowRead(fx.entID))
	if err != nil || !budget.finite || budget.remaining != 40000 {
		t.Fatalf("budget = %+v, %v; want 40000 left of 50000 after 10000 recorded", budget, err)
	}
	release, held, ok := fx.memory.inflight.acquire(fx.entID, entitlements.Unlimited, func() bool { return true }, budget.remaining, true)
	if !ok || held != 40000 {
		t.Fatalf("first allowance = %d, %v; want 40000", held, ok)
	}
	defer release()
	// A second on the node (possible only where concurrency allows it) finds the
	// first holding everything left, and is refused as in progress, not as spent.
	if _, _, err := fx.memory.admitFormationInflight(withTier(fx.caller, entitlements.TierPro, time.Time{}), fx.entID, budget); status.Code(err) != codes.ResourceExhausted ||
		!strings.Contains(status.Convert(err).Message(), "in progress") {
		t.Fatalf("second admission = %v, want the in-progress refusal", err)
	}
}

// A resend of a completed formation's key is answered from the stored receipt while
// another of the enterprise's formations is in flight on the node (task 5.3).
func TestReplayIsNotLimitedByInflight(t *testing.T) {
	m := newBoundModel()
	fx := newBoundFixture(t, m, 0)
	free := withTier(fx.caller, entitlements.TierFree, time.Time{})
	req := fx.request()
	req.FormationKey = "fk-replay-inflight"
	blob, err := proto.Marshal(&agentpb.FormMemoryResponse{CandidateCap: 7})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.sc.Apply(context.Background(), []*spanner.Mutation{
		spanner.Insert("AgentFormationKeys",
			[]string{"EnterpriseId", "AgentInstanceId", "FormationKey", "Fingerprint", "Receipt", "CreatedAt"},
			[]any{fx.entID, fx.scopeID, req.FormationKey, cognition.Fingerprint(req), blob, spanner.CommitTimestamp}),
	}); err != nil {
		t.Fatal(err)
	}
	release, _, _ := fx.memory.inflight.acquire(fx.entID, entitlements.Unlimited, func() bool { return true }, 0, false)
	defer release()

	resp, err := fx.memory.FormMemory(free, req)
	if err != nil {
		t.Fatalf("replay while another formation is in flight: %v", err)
	}
	if resp.GetCandidateCap() != 7 {
		t.Fatalf("replay returned %+v, want the stored receipt", resp)
	}
	if n := m.calls.Load(); n != 0 {
		t.Fatalf("a replay made %d model call(s)", n)
	}
}

// The count ceiling and the output budget share one window read per request: rows
// recorded after the first check are not seen by the second, because the second
// reuses the first's read instead of making its own.
func TestFormationChecksShareOneRead(t *testing.T) {
	fx := newBoundFixture(t, newBoundModel(noCandidates), 0)
	fx.recordOutput(t, "earlier", 10000)
	free := withTier(fx.caller, entitlements.TierFree, time.Time{})
	usage := fx.memory.newFormationWindowRead(fx.entID)
	if err := fx.memory.checkFormationCeiling(free, fx.entID, usage); err != nil {
		t.Fatalf("ceiling: %v", err)
	}
	fx.recordOutput(t, "after-the-read", 30000)
	budget, err := fx.memory.checkFormationOutputBudget(free, usage)
	if err != nil || budget.remaining != 40000 {
		t.Fatalf("budget = %+v, %v; want 40000 left, from the single read taken before the second row", budget, err)
	}
}

// burstModel blocks every model call on gate after announcing it on started, so a
// test can hold n formations in flight at once.
func burstModel(n int) *boundModel {
	answers := make([]string, n)
	for i := range answers {
		answers[i] = noCandidates
	}
	m := newBoundModel(answers...)
	m.started, m.gate = make(chan struct{}, n), make(chan struct{})
	return m
}

// startFormations launches n formations and waits until all of them are in their
// model call. It returns a channel delivering each one's result.
func startFormations(t *testing.T, fx *tokenFixture, m *boundModel, ctx context.Context, n int) chan error {
	t.Helper()
	done := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			_, err := fx.memory.FormMemory(ctx, fx.request())
			done <- err
		}()
	}
	for i := 0; i < n; i++ {
		select {
		case <-m.started:
		case <-time.After(30 * time.Second):
			t.Fatalf("only %d of %d formations reached the model", i, n)
		}
	}
	return done
}

// A Pro burst on one node: 8 run, the rest are refused with
// FORMATION_IN_PROGRESS and a retry delay before any model call, and only the 8
// are metered (add-formation-units, "A paid burst is limited per node").
func TestPaidBurstIsLimitedPerNode(t *testing.T) {
	m := burstModel(8)
	fx := newBoundFixture(t, m, 0)
	pro := withTier(fx.caller, entitlements.TierPro, time.Time{})

	done := startFormations(t, fx, m, pro, 8)
	for i := 0; i < 12; i++ {
		_, err := fx.memory.FormMemory(pro, fx.request())
		st := status.Convert(err)
		var reason string
		var retry bool
		for _, d := range st.Details() {
			switch v := d.(type) {
			case *errdetails.ErrorInfo:
				reason = v.Reason
			case *errdetails.RetryInfo:
				retry = v.GetRetryDelay().AsDuration() > 0
			}
		}
		if st.Code() != codes.ResourceExhausted || reason != ReasonFormationInProgress || !retry {
			t.Fatalf("formation %d past the limit = %s reason=%q retry=%v, want ResourceExhausted %s with a retry delay",
				9+i, st.Code(), reason, retry, ReasonFormationInProgress)
		}
		if strings.Contains(st.Message(), "one at a time") {
			t.Fatalf("the refusal %q still says the plan runs one at a time", st.Message())
		}
	}
	close(m.gate)
	for i := 0; i < 8; i++ {
		if err := <-done; err != nil {
			t.Fatalf("an admitted formation failed: %v", err)
		}
	}
	if n := m.calls.Load(); n != 8 {
		t.Fatalf("model calls = %d, want 8 (the refused formations made none)", n)
	}
	if n := fx.meterCount(t); n != 8 {
		t.Fatalf("meter rows = %d, want 8", n)
	}
}

// The enterprise tier has no in-flight limit ("The enterprise tier is not
// limited").
func TestEnterpriseTierIsNotLimitedInFlight(t *testing.T) {
	m := burstModel(20)
	fx := newBoundFixture(t, m, 0)
	ent := withTier(fx.caller, entitlements.TierEnterprise, time.Time{})

	done := startFormations(t, fx, m, ent, 20)
	close(m.gate)
	for i := 0; i < 20; i++ {
		if err := <-done; err != nil {
			t.Fatalf("formation %d of 20 = %v, want every one admitted", i+1, err)
		}
	}
}
