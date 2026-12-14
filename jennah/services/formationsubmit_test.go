package services

import (
	"context"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/aclmw"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authorizemw"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/reauth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Submitted formations (add-remote-mcp), through the handlers. As with the token
// tests, the emulator cannot carry a formation to a COMMIT (recall needs
// ML.PREDICT), so the run is driven to the outcomes that need none: a formation
// that stores nothing, and the refusals. The commit that finishes a formation is
// covered in agentstore (TestEmulatorFormationFinishesWithItsMemory) and end to
// end by the wire suite's submit round trip.

// submitPrincipals re-resolves principals for the runner: keys present here are
// live, any other key id is revoked.
type submitPrincipals struct {
	keys map[string]*authstore.ResolvedAPIKey
}

func (p submitPrincipals) ResolveAPIKeyByID(_ context.Context, keyID string, _ time.Time) (*authstore.ResolvedAPIKey, error) {
	if rk, ok := p.keys[keyID]; ok {
		return rk, nil
	}
	return nil, authstore.ErrAPIKeyInvalid
}

func (submitPrincipals) EntitlementFor(context.Context, string) (authstore.EnterpriseEntitlement, error) {
	return authstore.EnterpriseEntitlement{Tier: entitlements.TierTrial}, nil
}

// everyUser grants every user the memory permissions over every scope.
type everyUser struct{}

func (everyUser) ResolveForUser(context.Context, string, string) (authz.Grant, error) {
	agents, _ := authz.ParseSelectorSet(authz.NamespaceAgent, []string{string(authz.BlanketSelector)})
	return authz.Grant{
		Permissions: authz.NewSet(authz.AgentAgentsRead, authz.AgentMemoryRead, authz.AgentMemoryWrite),
		Selectors:   authz.AgentGrants(agents),
	}, nil
}

func newSubmitFixture(t *testing.T, model *scriptedModel, keys map[string]*authstore.ResolvedAPIKey) *tokenFixture {
	t.Helper()
	fx := newTokenFixture(t, model)
	fx.memory.appdata.Authority = reauth.New(submitPrincipals{keys: keys},
		authorizemw.UnaryInterceptor(everyUser{}), aclmw.UnaryInterceptor(nil))
	return fx
}

func (fx *tokenFixture) submission(key string) *agentpb.SubmitFormationRequest {
	r := fx.request()
	return &agentpb.SubmitFormationRequest{ScopeId: r.GetScopeId(), Turns: r.GetTurns(), FormationKey: key}
}

// await polls a formation until it is terminal.
func (fx *tokenFixture) await(t *testing.T, id string) *agentpb.Formation {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		got, err := fx.memory.GetFormation(fx.caller, &agentpb.GetFormationRequest{ScopeId: fx.scopeID, FormationId: id})
		if err != nil {
			t.Fatalf("GetFormation: %v", err)
		}
		switch got.GetFormation().GetState() {
		case agentpb.FormationState_FORMATION_STATE_FINISHED, agentpb.FormationState_FORMATION_STATE_FAILED:
			return got.GetFormation()
		}
		if time.Now().After(deadline) {
			t.Fatalf("formation %s still %s", id, got.GetFormation().GetState())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// formationRows counts the enterprise's submitted-formation records.
func (fx *tokenFixture) formationRows(t *testing.T) int64 {
	t.Helper()
	iter := fx.sc.Single().Query(context.Background(), spanner.Statement{
		SQL:    `SELECT COUNT(*) FROM AgentFormations WHERE EnterpriseId = @ent`,
		Params: map[string]any{"ent": fx.entID},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		t.Fatalf("count formations: %v", err)
	}
	var n int64
	if err := row.Columns(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Everything a formation is refused for on the request alone is refused at
// submission, and a refused submission records nothing.
func TestSubmitFormationRefusesBeforeAccepting(t *testing.T) {
	fx := newSubmitFixture(t, &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{10, 2}}}, nil)

	if _, err := fx.memory.SubmitFormation(fx.caller, &agentpb.SubmitFormationRequest{ScopeId: fx.scopeID}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("no turns: %v, want InvalidArgument", err)
	}

	prev := ceilingExceeded
	ceilingExceeded = func(lim entitlements.Limit, _ entitlements.Tier, _, _ int64) bool {
		return lim == entitlements.LimitFormations
	}
	st, _ := entitlements.NewState(entitlements.TierTrial, time.Time{})
	if _, err := fx.memory.SubmitFormation(entitlements.With(fx.caller, &st), fx.submission("")); status.Code(err) != codes.ResourceExhausted {
		t.Errorf("over the ceiling: %v, want ResourceExhausted", err)
	}
	ceilingExceeded = prev

	if n := fx.formationRows(t); n != 0 {
		t.Fatalf("refused submissions recorded %d formations", n)
	}

	// A key, then the same key over a different conversation.
	first, err := fx.memory.SubmitFormation(fx.caller, fx.submission("k-reuse"))
	if err != nil {
		t.Fatalf("first submission: %v", err)
	}
	fx.await(t, first.GetFormation().GetFormationId())
	other := fx.submission("k-reuse")
	other.Turns[0].Content = "Something else entirely."
	if _, err := fx.memory.SubmitFormation(fx.caller, other); status.Code(err) != codes.InvalidArgument {
		t.Errorf("reused key: %v, want InvalidArgument", err)
	}
	if n := fx.formationRows(t); n != 1 {
		t.Errorf("enterprise holds %d formations, want only the first", n)
	}
}

// A submission returns before forming, the formation runs without its caller, and
// it finishes with the receipt FormMemory would have returned. A resend under the
// key is the same formation.
func TestSubmittedFormationRunsWithoutItsCaller(t *testing.T) {
	fx := newSubmitFixture(t, &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{400, 60}}}, nil)

	caller, hangUp := context.WithCancel(fx.caller)
	sub, err := fx.memory.SubmitFormation(caller, fx.submission("k-run"))
	hangUp() // the caller disconnects as soon as it is told the formation was accepted
	if err != nil {
		t.Fatalf("SubmitFormation: %v", err)
	}
	f := sub.GetFormation()
	if f.GetFormationId() == "" || f.GetScopeId() != fx.scopeID || f.GetReceipt() != nil {
		t.Fatalf("submission = %+v; want an id in the scope and no receipt yet", f)
	}

	done := fx.await(t, f.GetFormationId())
	if done.GetState() != agentpb.FormationState_FORMATION_STATE_FINISHED {
		t.Fatalf("formation ended %s: %s %s", done.GetState(), done.GetFailureReason(), done.GetFailureMessage())
	}
	r := done.GetReceipt()
	if r == nil || r.GetCommitTimestamp() != nil || r.GetFormationUnits() != 1 || done.GetFinishedAt() == nil {
		t.Fatalf("receipt = %+v; want a stored-nothing receipt reporting 1 unit", r)
	}

	// Metered and recorded exactly as an awaited formation is, against the user who
	// submitted it.
	row := fx.oneTokenRow(t)
	id, _ := authctx.From(fx.caller)
	if row.kind != "user" || row.caller != id.UserID || row.in != 400 || row.out != 60 {
		t.Errorf("token row = %+v", row)
	}
	if n := fx.meterCount(t); n != 1 {
		t.Errorf("meter = %d rows, want 1", n)
	}

	again, err := fx.memory.SubmitFormation(fx.caller, fx.submission("k-run"))
	if err != nil {
		t.Fatalf("resend: %v", err)
	}
	if again.GetFormation().GetFormationId() != f.GetFormationId() ||
		again.GetFormation().GetState() != agentpb.FormationState_FORMATION_STATE_FINISHED {
		t.Errorf("resend = %+v; want the finished formation %s", again.GetFormation(), f.GetFormationId())
	}
	if n := fx.model.calls.Load(); n != 1 {
		t.Errorf("model called %d times for one formation and one resend", n)
	}
}

// A formation submitted under a key that is revoked before it runs writes nothing
// and fails naming the credential.
func TestSubmittedFormationOfARevokedKeyFails(t *testing.T) {
	fx := newSubmitFixture(t, &scriptedModel{answers: []string{noCandidates}}, nil) // no live keys
	id, _ := authctx.From(fx.caller)
	keyCaller := authctx.With(fx.caller, &authctx.Identity{
		UserID: id.UserID, EnterpriseID: fx.entID, ViaAPIKey: true, APIKeyID: "key-revoked", Tier: "trial",
	})

	sub, err := fx.memory.SubmitFormation(keyCaller, fx.submission(""))
	if err != nil {
		t.Fatalf("SubmitFormation: %v", err)
	}
	done := fx.await(t, sub.GetFormation().GetFormationId())
	if done.GetState() != agentpb.FormationState_FORMATION_STATE_FAILED || done.GetFailureReason() != ReasonFormationAuthority {
		t.Fatalf("formation = %s %q; want FAILED %s", done.GetState(), done.GetFailureReason(), ReasonFormationAuthority)
	}
	if n := fx.model.calls.Load(); n != 0 {
		t.Errorf("a formation whose credential was revoked called the model %d times", n)
	}
	if done.GetReceipt() != nil {
		t.Error("a failed formation carries a receipt")
	}
}

// A formation is readable only in the scope it was submitted to, and an id the
// scope never issued is not found.
func TestGetFormationIsScoped(t *testing.T) {
	fx := newSubmitFixture(t, &scriptedModel{answers: []string{noCandidates}}, nil)
	sub, err := fx.memory.SubmitFormation(fx.caller, fx.submission(""))
	if err != nil {
		t.Fatal(err)
	}
	fx.await(t, sub.GetFormation().GetFormationId())

	agentSvc := &agentService{ctx: context.Background(), appdata: fx.memory.appdata}
	if _, err := agentSvc.CreateAgent(fx.caller, &agentpb.CreateAgentRequest{AgentInstanceId: "bot-other"}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	for name, req := range map[string]*agentpb.GetFormationRequest{
		"another scope": {ScopeId: "bot-other", FormationId: sub.GetFormation().GetFormationId()},
		"unknown id":    {ScopeId: fx.scopeID, FormationId: "no-such-formation"},
	} {
		if _, err := fx.memory.GetFormation(fx.caller, req); status.Code(err) != codes.NotFound {
			t.Errorf("%s: %v, want NotFound", name, err)
		}
	}

	// A caller whose reach does not cover the scope learns nothing about it.
	narrow, _ := authz.ParseSelectorSet(authz.NamespaceAgent, []string{"bot-other"})
	outside := authz.WithSelectors(fx.caller, authz.AgentGrants(narrow))
	if _, err := fx.memory.GetFormation(outside, &agentpb.GetFormationRequest{
		ScopeId: fx.scopeID, FormationId: sub.GetFormation().GetFormationId(),
	}); status.Code(err) != codes.NotFound {
		t.Errorf("out of reach: %v, want NotFound", err)
	}
}

// A formation that fails transiently is requeued for another attempt, and failed
// with its last reason once it has been attempted formationMaxAttempts times.
func TestSubmittedFormationStopsAfterItsAttempts(t *testing.T) {
	slow := []error{context.DeadlineExceeded, context.DeadlineExceeded, context.DeadlineExceeded}
	fx := newSubmitFixture(t, &scriptedModel{errs: slow, tokens: [][2]int{{1, 1}, {1, 1}, {1, 1}}}, nil)
	prev := formationRequeueDelay
	formationRequeueDelay = 0
	t.Cleanup(func() { formationRequeueDelay = prev })

	sub, err := fx.memory.SubmitFormation(fx.caller, fx.submission(""))
	if err != nil {
		t.Fatal(err)
	}
	id := sub.GetFormation().GetFormationId()
	rs, err := fx.memory.resolveTarget(fx.caller, fx.scopeID)
	if err != nil {
		t.Fatal(err)
	}
	scopes, err := fx.memory.admitScopes(fx.caller, rs.ns, fx.scopeID)
	if err != nil {
		t.Fatal(err)
	}
	// stored waits until the formation has been attempted n times and handed back.
	stored := func(n int64) *agentstore.Formation {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for {
			f, err := fx.memory.appdata.AgentStore.GetFormation(context.Background(), rs.dbPath, fx.entID, scopes, id)
			if err != nil {
				t.Fatal(err)
			}
			if f.Attempts == n && f.State != agentstore.FormationRunning {
				return f
			}
			if time.Now().After(deadline) {
				t.Fatalf("formation at attempt %d %s, waiting for attempt %d to settle", f.Attempts, f.State, n)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	if f := stored(1); f.State != agentstore.FormationAccepted {
		t.Fatalf("after a timed-out first attempt the formation is %s, want requeued", f.State)
	}
	fx.memory.ResumeFormation(rs.dbPath, stored(1).Ref)
	if f := stored(2); f.State != agentstore.FormationAccepted {
		t.Fatalf("after a timed-out second attempt the formation is %s, want requeued", f.State)
	}
	fx.memory.ResumeFormation(rs.dbPath, stored(2).Ref)
	f := stored(3)
	if f.State != agentstore.FormationFailed || f.FailureReason != codes.DeadlineExceeded.String() {
		t.Fatalf("after %d timed-out attempts the formation is %s %q; want FAILED with the timeout", formationMaxAttempts, f.State, f.FailureReason)
	}
	if n := fx.model.calls.Load(); n != formationMaxAttempts {
		t.Errorf("model called %d times, want one per attempt (%d)", n, formationMaxAttempts)
	}
}

// blockingModel holds every call until its context is cancelled, standing in for a
// model call in flight when the server shuts down.
type blockingModel struct {
	started chan struct{}
	once    sync.Once
}

func (m *blockingModel) Generate(ctx context.Context, _ cognition.Endpoint, _ cognition.GenerateRequest) (cognition.GenerateResponse, error) {
	m.once.Do(func() { close(m.started) })
	<-ctx.Done()
	return cognition.GenerateResponse{}, ctx.Err()
}

// A shutdown that interrupts a formation records nothing for it: the row stays
// RUNNING on that attempt for recovery, and resuming it once the lease lapses
// finishes it. Found in the 9.3 restart check, where the cancelled formation was
// mapped to Internal and nearly marked FAILED.
func TestSubmittedFormationInterruptedByShutdownIsLeftForRecovery(t *testing.T) {
	fx := newSubmitFixture(t, &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{10, 2}}}, nil)
	blocking := &blockingModel{started: make(chan struct{})}
	scripted := fx.memory.appdata.FormationModel
	fx.memory.appdata.FormationModel = blocking
	serverCtx, shutdown := context.WithCancel(context.Background())
	fx.memory.ctx = serverCtx

	sub, err := fx.memory.SubmitFormation(fx.caller, fx.submission("k-shutdown"))
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-blocking.started:
	case <-time.After(15 * time.Second):
		t.Fatal("the formation never reached the model")
	}
	shutdown()

	rs, err := fx.memory.resolveTarget(fx.caller, fx.scopeID)
	if err != nil {
		t.Fatal(err)
	}
	scopes, err := fx.memory.admitScopes(fx.caller, rs.ns, fx.scopeID)
	if err != nil {
		t.Fatal(err)
	}
	read := func() *agentstore.Formation {
		t.Helper()
		f, err := fx.memory.appdata.AgentStore.GetFormation(context.Background(), rs.dbPath, fx.entID, scopes, sub.GetFormation().GetFormationId())
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	// Give the interrupted runner time to record anything it was going to.
	time.Sleep(time.Second)
	if f := read(); f.State != agentstore.FormationRunning || f.Attempts != 1 || f.LeaseUntil.IsZero() {
		t.Fatalf("after a shutdown mid-formation the row is %s on attempt %d (lease %v); want RUNNING on attempt 1, owed to recovery",
			f.State, f.Attempts, f.LeaseUntil)
	}

	// The lease lapses (12 minutes in a 5-minute region; moved here directly),
	// and a restarted server resumes it.
	if _, err := fx.sc.Apply(context.Background(), []*spanner.Mutation{spanner.UpdateMap("AgentFormations", map[string]any{
		"EnterpriseId": fx.entID, "AgentInstanceId": fx.scopeID, "FormationId": sub.GetFormation().GetFormationId(),
		"LeaseUntil": time.Now().Add(-time.Second),
	})}); err != nil {
		t.Fatal(err)
	}
	fx.memory.appdata.FormationModel = scripted
	fx.memory.ctx = context.Background()
	fx.memory.ResumeFormation(rs.dbPath, read().Ref)
	if f := read(); f.State != agentstore.FormationFinished || f.Attempts != 2 {
		t.Fatalf("after resuming, the row is %s on attempt %d; want FINISHED on attempt 2", f.State, f.Attempts)
	}
}
