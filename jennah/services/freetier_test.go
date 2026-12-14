package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/querygate"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// add-free-tier: the tier-dependent formation parameters, the per-tier formation
// window, metering every formation that reaches the model, the query gate's hooks,
// and a trial's scopes surviving its transition to Free. Emulator-backed like the
// other formation handler tests.

// withTier puts the entitlement state the interceptor would inject for tier and
// deadline on ctx.
func withTier(ctx context.Context, tier entitlements.Tier, deadline time.Time) context.Context {
	st, _ := entitlements.NewState(tier, deadline)
	return entitlements.With(ctx, &st)
}

var lapsed = func() time.Time { return time.Now().Add(-time.Hour) }

// meterCount counts every meter row the enterprise has: formations metered, not
// the units they consumed (meterUnits).
func (fx *tokenFixture) meterCount(t *testing.T) int64 {
	t.Helper()
	iter := fx.sc.Single().Query(context.Background(), spanner.Statement{
		SQL:    `SELECT COUNT(*) FROM AgentFormationUsage WHERE EnterpriseId = @ent`,
		Params: map[string]any{"ent": fx.entID},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		t.Fatalf("count meter rows: %v", err)
	}
	var n int64
	if err := row.Columns(&n); err != nil {
		t.Fatalf("count meter rows: %v", err)
	}
	return n
}

// meterUnits is the enterprise's formation units over every retained row, as the
// ceiling sums them.
func (fx *tokenFixture) meterUnits(t *testing.T) int64 {
	t.Helper()
	w, err := fx.memory.appdata.AgentStore.FormationWindowUsage(context.Background(), fx.entID, time.Time{}, false, nil)
	if err != nil {
		t.Fatalf("FormationWindowUsage: %v", err)
	}
	units := w.Units
	return units
}

// insertMeterRows backdates n meter rows to at, standing in for formations made
// earlier (CreatedAt accepts an explicit past timestamp).
func (fx *tokenFixture) insertMeterRows(t *testing.T, n int, at time.Time) {
	t.Helper()
	muts := make([]*spanner.Mutation, 0, n)
	for i := 0; i < n; i++ {
		muts = append(muts, spanner.Insert("AgentFormationUsage",
			[]string{"EnterpriseId", "CreatedAt", "FormationId", "ScopeId", "Region"},
			[]any{fx.entID, at.Add(time.Duration(i) * time.Microsecond), uuid.NewString(), fx.scopeID, "us-east-1"}))
	}
	if _, err := fx.sc.Apply(context.Background(), muts); err != nil {
		t.Fatalf("insert meter rows: %v", err)
	}
}

// A formation that makes no model call is never metered: a replayed key, a
// ceiling refusal, and an oversized submission (add-free-tier, design D4).
func TestFormationWithNoModelCallIsNotMetered(t *testing.T) {
	t.Run("replay", func(t *testing.T) {
		fx := newTokenFixture(t, &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{10, 2}}})
		req := fx.request()
		req.FormationKey = "fk-replay-meter"
		blob, err := proto.Marshal(&agentpb.FormMemoryResponse{CandidateCap: 1})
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
		if _, err := fx.memory.FormMemory(fx.caller, req); err != nil {
			t.Fatalf("replay: %v", err)
		}
		if n := fx.meterCount(t); n != 0 {
			t.Fatalf("a replay was metered %d time(s), want 0", n)
		}
	})
	t.Run("ceiling refusal", func(t *testing.T) {
		fx := newTokenFixture(t, &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{10, 2}}})
		fx.insertMeterRows(t, 10, time.Now().Add(-time.Minute))
		_, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierFree, time.Time{}), fx.request())
		if got := status.Code(err); got != codes.ResourceExhausted {
			t.Fatalf("FormMemory = %s (%v), want ResourceExhausted", got, err)
		}
		if n := fx.meterCount(t); n != 10 {
			t.Fatalf("a refused formation changed the meter to %d, want 10", n)
		}
	})
}

// Each attempt that reaches the model is one formation: a failed attempt and its
// successful resend count two, and a replay of the stored receipt counts none.
func TestFormationResendIsMeteredPerAttempt(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{
		answers: []string{"", noCandidates},
		tokens:  [][2]int{{300, 8000}, {10, 2}},
		errs:    []error{errors.New("cognition: generative call finished with MAX_TOKENS rather than STOP")},
	})
	req := fx.request()
	req.FormationKey = "fk-resend"
	if _, err := fx.memory.FormMemory(fx.caller, req); err == nil {
		t.Fatal("precondition: the first attempt must fail after its model call")
	}
	if _, err := fx.memory.FormMemory(fx.caller, req); err != nil {
		t.Fatalf("resend: %v", err)
	}
	if n := fx.meterCount(t); n != 2 {
		t.Fatalf("meter after a failed attempt and its resend = %d, want 2", n)
	}
	// The emulator cannot commit a formation (recall needs ML.PREDICT), so the stored
	// receipt a later replay answers from is written directly, as a commit would.
	req.FormationKey = "fk-resend-replay"
	blob, _ := proto.Marshal(&agentpb.FormMemoryResponse{CandidateCap: 1})
	if _, err := fx.sc.Apply(context.Background(), []*spanner.Mutation{
		spanner.Insert("AgentFormationKeys",
			[]string{"EnterpriseId", "AgentInstanceId", "FormationKey", "Fingerprint", "Receipt", "CreatedAt"},
			[]any{fx.entID, fx.scopeID, req.FormationKey, cognition.Fingerprint(req), blob, spanner.CommitTimestamp}),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.memory.FormMemory(fx.caller, req); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if n := fx.meterCount(t); n != 2 {
		t.Fatalf("meter after a replay = %d, want 2 (a replay reaches no model)", n)
	}
}

// bigRequest is a one-turn submission of about tokens estimated tokens.
func (fx *tokenFixture) bigRequest(tokens int) *agentpb.FormMemoryRequest {
	return &agentpb.FormMemoryRequest{
		ScopeId: fx.scopeID,
		Turns: []*agentpb.ConversationTurn{
			{Role: agentpb.TurnRole_TURN_ROLE_USER, Content: strings.Repeat("abcd", tokens)},
		},
	}
}

// The submission cap is the caller's tier's (add-free-tier, design D6): refused on
// Free at 9k tokens with no model call and no meter row, admitted on Pro, and the
// prior 100k still admitted on Enterprise.
func TestFormationSubmissionCapIsPerTier(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{answers: []string{noCandidates, noCandidates}, tokens: [][2]int{{10, 2}, {10, 2}}})

	_, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierFree, time.Time{}), fx.bigRequest(9000))
	st := status.Convert(err)
	if st.Code() != codes.InvalidArgument || !strings.Contains(st.Message(), "free") || !strings.Contains(st.Message(), "8192") {
		t.Fatalf("free 9k submission = %s %q, want InvalidArgument naming the free plan's 8192-token cap", st.Code(), st.Message())
	}
	if n := fx.model.calls.Load(); n != 0 {
		t.Fatalf("an oversized submission called the model %d time(s)", n)
	}
	if n := fx.meterCount(t); n != 0 {
		t.Fatalf("an oversized submission was metered %d time(s)", n)
	}

	if _, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierPro, time.Time{}), fx.bigRequest(9000)); err != nil {
		t.Fatalf("pro 9k submission: %v", err)
	}
	if _, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierEnterprise, time.Time{}), fx.bigRequest(90000)); err != nil {
		t.Fatalf("enterprise 90k submission: %v", err)
	}
}

// levelModel records the thinking level of the endpoint each call was made with.
type levelModel struct {
	mu     sync.Mutex
	levels []string
}

func (m *levelModel) Generate(_ context.Context, ep cognition.Endpoint, _ cognition.GenerateRequest) (cognition.GenerateResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.levels = append(m.levels, ep.ThinkingLevel)
	return cognition.GenerateResponse{JSON: []byte(noCandidates), PromptTokens: 10, OutputTokens: 2}, nil
}

// A Free formation runs at the model's default level, whatever the region
// configures; a paid one at the region's (add-free-tier, design D6a). An empty
// level is what makes the request carry no thinkingConfig (pinned in cognition by
// TestThinkingLevelReachesTheRequest).
func TestFreeFormsAtTheModelDefaultThinkingLevel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		region string
		tier   entitlements.Tier
		dl     time.Time
		want   string
	}{
		{"free in a high region", cognition.ThinkingHigh, entitlements.TierFree, time.Time{}, ""},
		{"expired trial in a high region", cognition.ThinkingHigh, entitlements.TierTrial, lapsed(), ""},
		{"pro in a high region", cognition.ThinkingHigh, entitlements.TierPro, time.Time{}, cognition.ThinkingHigh},
		{"pro in an unset region", "", entitlements.TierPro, time.Time{}, ""},
		{"free in an unset region", "", entitlements.TierFree, time.Time{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &levelModel{}
			fx := newTokenFixture(t, &scriptedModel{})
			reg, err := cognition.NewRegistry(map[string]cognition.GenerativeSpec{"us-east-1": {
				Endpoint:      "//aiplatform.googleapis.com/projects/p/locations/global/publishers/google/models/gemini-3.8-flash",
				ThinkingLevel: tc.region,
			}})
			if err != nil {
				t.Fatal(err)
			}
			fx.memory.appdata.FormationModels = reg
			fx.memory.appdata.FormationModel = model
			if _, err := fx.memory.FormMemory(withTier(fx.caller, tc.tier, tc.dl), fx.request()); err != nil {
				t.Fatalf("FormMemory: %v", err)
			}
			if len(model.levels) == 0 {
				t.Fatal("the model was never called")
			}
			for i, got := range model.levels {
				if got != tc.want {
					t.Errorf("call %d thinking level = %q, want %q", i, got, tc.want)
				}
			}
			// The region's own endpoint is untouched: clearing the level on one
			// formation's copy must not change it for the next caller.
			ep, _ := reg.For("us-east-1")
			if ep.ThinkingLevel != tc.region {
				t.Fatalf("the region's endpoint level changed to %q", ep.ThinkingLevel)
			}
		})
	}
}

// The formation ceiling is counted over the caller's tier's window (add-free-tier,
// design D3): Free by UTC day, the trial over the whole trial.
func TestFormationCeilingWindowIsPerTier(t *testing.T) {
	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	form := func(fx *tokenFixture, ctx context.Context) error {
		_, err := fx.memory.FormMemory(ctx, fx.request())
		return err
	}
	answers := func() *scriptedModel {
		return &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{10, 2}}}
	}

	t.Run("free at 10 today is refused, naming today", func(t *testing.T) {
		fx := newTokenFixture(t, answers())
		fx.insertMeterRows(t, 10, today.Add(time.Second))
		err := form(fx, withTier(fx.caller, entitlements.TierFree, time.Time{}))
		if st := status.Convert(err); st.Code() != codes.ResourceExhausted || !strings.Contains(st.Message(), "today") {
			t.Fatalf("FormMemory = %s %q, want ResourceExhausted naming today", st.Code(), st.Message())
		}
	})
	t.Run("free at 10 yesterday is admitted", func(t *testing.T) {
		fx := newTokenFixture(t, answers())
		fx.insertMeterRows(t, 10, today.Add(-time.Hour))
		if err := form(fx, withTier(fx.caller, entitlements.TierFree, time.Time{})); err != nil {
			t.Fatalf("a new UTC day must admit: %v", err)
		}
	})
	t.Run("trial counts across a month boundary", func(t *testing.T) {
		fx := newTokenFixture(t, answers())
		lastMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Add(-time.Hour)
		fx.insertMeterRows(t, 1000, lastMonth)
		err := form(fx, withTier(fx.caller, entitlements.TierTrial, time.Now().Add(time.Hour)))
		if st := status.Convert(err); st.Code() != codes.ResourceExhausted || !strings.Contains(st.Message(), "during the trial") {
			t.Fatalf("FormMemory = %s %q, want ResourceExhausted during the trial", st.Code(), st.Message())
		}
	})
	t.Run("a lapsed trial's trial formations do not count on free", func(t *testing.T) {
		fx := newTokenFixture(t, answers())
		fx.insertMeterRows(t, 500, today.Add(-2*time.Hour))
		if err := form(fx, withTier(fx.caller, entitlements.TierTrial, lapsed())); err != nil {
			t.Fatalf("a lapsed trial must be admitted on Free: %v", err)
		}
	})
}

// fakeCounts is a querygate.Store over memory.
type fakeCounts struct {
	mu     sync.Mutex
	totals map[string]int64
}

func (f *fakeCounts) Add(_ context.Context, ent string, _ time.Time, delta int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.totals[ent] += delta
	return f.totals[ent], nil
}

// A query past Free's daily ceiling is refused before anything is read, and says
// when the allowance resets; inspection is not counted against it; and a
// formation's own recall passes the gate (add-free-tier, design D6b).
func TestQueryGateHooks(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{})
	store := &fakeCounts{totals: map[string]int64{fx.entID: 1000}}
	gate := querygate.New(store, nil)
	fx.memory.appdata.QueryGate = gate
	free := withTier(fx.caller, entitlements.TierFree, time.Time{})

	// First query on a cold node: admitted, and it schedules the load that makes
	// the node see the fleet total.
	_, _ = fx.memory.QueryMemory(free, &agentpb.QueryMemoryRequest{ScopeId: fx.scopeID})
	gate.Flush(context.Background())

	_, err := fx.memory.QueryMemory(free, &agentpb.QueryMemoryRequest{ScopeId: "no-such-scope"})
	st := status.Convert(err)
	if st.Code() != codes.ResourceExhausted || !strings.Contains(st.Message(), "resets at the next UTC midnight") {
		t.Fatalf("QueryMemory at the daily ceiling = %s %q, want the daily refusal", st.Code(), st.Message())
	}
	// Refused before resolving the scope: a missing scope would otherwise be NotFound.

	// Formation recall is marked internal and is not limited.
	_, err = fx.memory.formationRecall(free, &agentpb.QueryMemoryRequest{ScopeId: "no-such-scope"})
	if isGateRefusal(err) {
		t.Fatalf("formation recall was refused by the query gate: %v", err)
	}
	// Inspection counts against the rate only, so it is admitted at the daily ceiling.
	_, err = fx.memory.InspectMemory(free, &agentpb.InspectMemoryRequest{ScopeId: fx.scopeID})
	if isGateRefusal(err) {
		t.Fatalf("inspection was refused by the daily ceiling: %v", err)
	}
	gate.Flush(context.Background())
	if got := store.totals[fx.entID]; got != 1001 {
		t.Fatalf("fleet total = %d, want 1001 (only the one admitted counted query)", got)
	}

	// No request field or header produces the internal mark: a query built by a
	// caller is limited like any other.
	if querygate.IsInternal(free) {
		t.Fatal("a caller context must never be internal")
	}
}

func isGateRefusal(err error) bool {
	st := status.Convert(err)
	return st.Code() == codes.ResourceExhausted &&
		(strings.Contains(st.Message(), "queries per UTC day") || strings.Contains(st.Message(), "queries per second"))
}

// The trial's subject-scope ceiling is 25 and enforcing (add-free-tier, design
// D6c): the 26th is refused.
func TestTrialSubjectScopeCeilingEnforces(t *testing.T) {
	ctx := withTier(context.Background(), entitlements.TierTrial, time.Now().Add(time.Hour))
	err := checkCeiling(ctx, entitlements.LimitSubjectScopes,
		func(e entitlements.Entitlements) int64 { return e.MaxSubjectScopes }, countStub(25), "subject scopes")
	if got := status.Code(err); got != codes.ResourceExhausted {
		t.Fatalf("26th subject scope on the trial = %v, want ResourceExhausted", err)
	}
	if err := checkCeiling(ctx, entitlements.LimitSubjectScopes,
		func(e entitlements.Entitlements) int64 { return e.MaxSubjectScopes }, countStub(24), "subject scopes"); err != nil {
		t.Fatalf("25th subject scope on the trial: %v", err)
	}
}

// A trial holding 25 agents and 25 subject scopes keeps all 50 when it transitions
// to Free: each stays readable and formable, and creating another of either kind is
// refused until it is below Free's ceilings.
func TestTransitionedTrialKeepsItsScopes(t *testing.T) {
	ctx := context.Background()
	scopes, agents, _ := newScopeServiceForKind(t, ctx)
	entID := uuid.NewString()
	base := callerCtx(t, entID)
	trial := withTier(base, entitlements.TierTrial, time.Now().Add(time.Hour))

	var agentIDs, subjectIDs []string
	for i := 0; i < 25; i++ {
		a := fmt.Sprintf("bot-%02d", i)
		if _, err := agents.CreateAgent(trial, &agentpb.CreateAgentRequest{AgentInstanceId: a}); err != nil {
			t.Fatalf("CreateAgent(%s): %v", a, err)
		}
		s := fmt.Sprintf("subj.p%02d", i)
		if _, err := scopes.CreateScope(trial, &agentpb.CreateScopeRequest{ScopeId: s, Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT}); err != nil {
			t.Fatalf("CreateScope(%s): %v", s, err)
		}
		agentIDs, subjectIDs = append(agentIDs, a), append(subjectIDs, s)
	}
	if _, err := scopes.CreateScope(trial, &agentpb.CreateScopeRequest{ScopeId: "subj.p25", Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("a 26th subject scope on the trial = %v, want ResourceExhausted", err)
	}

	// The deadline passes: the same credential is now Free.
	free := withTier(base, entitlements.TierTrial, lapsed())
	for _, a := range agentIDs {
		if _, err := agents.GetAgent(free, &agentpb.GetAgentRequest{AgentInstanceId: a}); err != nil {
			t.Fatalf("GetAgent(%s) on Free: %v", a, err)
		}
	}
	for _, s := range subjectIDs {
		if _, err := scopes.GetScope(free, &agentpb.GetScopeRequest{ScopeId: s}); err != nil {
			t.Fatalf("GetScope(%s) on Free: %v", s, err)
		}
	}
	if _, err := agents.CreateAgent(free, &agentpb.CreateAgentRequest{AgentInstanceId: "bot-new"}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("CreateAgent past Free's ceiling = %v, want ResourceExhausted", err)
	}
	if _, err := scopes.CreateScope(free, &agentpb.CreateScopeRequest{ScopeId: "subj.new", Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("CreateScope past Free's ceiling = %v, want ResourceExhausted", err)
	}

	// Formable: a formation on a trial-era scope runs on Free.
	reg, err := cognition.NewRegistry(map[string]cognition.GenerativeSpec{"us-east-1": {
		Endpoint: "//aiplatform.googleapis.com/projects/p/locations/global/publishers/google/models/gemini-3.8-flash",
	}})
	if err != nil {
		t.Fatal(err)
	}
	agents.appdata.FormationModels = reg
	agents.appdata.FormationModel = &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{10, 2}}}
	mem := &memoryService{ctx: ctx, appdata: agents.appdata}
	if _, err := mem.FormMemory(free, &agentpb.FormMemoryRequest{
		ScopeId: agentIDs[24],
		Turns:   []*agentpb.ConversationTurn{{Role: agentpb.TurnRole_TURN_ROLE_USER, Content: "hello"}},
	}); err != nil {
		t.Fatalf("FormMemory on a trial-era scope on Free: %v", err)
	}
}

// A Free enterprise at its 50 notifications this month is refused an approval
// that requires an authenticated decider, exactly as it would be any other: the
// decider requirement no longer hides mail from the count (add-free-tier, design
// D6e), and Free enforces the ceiling from introduction.
func TestFreeNotificationCeilingCountsAuthenticatedDecider(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)
	sc := f.svc.appdata.SpannerClient
	muts := make([]*spanner.Mutation, 0, 50)
	for i := 0; i < 50; i++ {
		muts = append(muts, spanner.Insert("ApprovalSends",
			[]string{"EnterpriseId", "SentAt", "ApprovalId", "ApproverId", "Attempt"},
			[]any{f.entID, time.Now().Add(-time.Duration(i+1) * time.Minute), "earlier-" + uuid.NewString(), "ap", int64(0)}))
	}
	if _, err := sc.Apply(ctx, muts); err != nil {
		t.Fatalf("seed sends: %v", err)
	}
	_, err := f.svc.CreateApproval(withTier(f.keyCtx(), entitlements.TierFree, time.Time{}), &approvalpb.CreateApprovalRequest{
		RequestKey:                  "k-free-auth",
		Title:                       "Refund order 1234",
		Summary:                     "Customer asked for a full refund.",
		Approvers:                   []*approvalpb.ApproverSpec{{Email: f.email}},
		Quorum:                      approvalpb.Quorum_QUORUM_ANY_ONE,
		TtlSeconds:                  3600,
		RequireAuthenticatedDecider: true,
	})
	if st := status.Convert(err); st.Code() != codes.ResourceExhausted || !strings.Contains(st.Message(), "notifications") {
		t.Fatalf("CreateApproval at Free's ceiling = %s %q, want the notification-ceiling refusal", st.Code(), st.Message())
	}
	row, err := sc.Single().Query(ctx, spanner.Statement{
		SQL:    `SELECT COUNT(*) FROM Approvals WHERE EnterpriseId = @ent`,
		Params: map[string]any{"ent": f.entID},
	}).Next()
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := row.Columns(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("a refused creation left %d approval row(s)", n)
	}
}
