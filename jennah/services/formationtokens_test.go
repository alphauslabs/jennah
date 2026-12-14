package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// add-formation-token-metering: the handler writes one AgentFormationTokens row
// per formation that received a model response, whatever the formation's outcome,
// and none for a formation that never reached the model.
//
// The emulator cannot carry a formation through to a COMMIT (recall needs
// ML.PREDICT or the property graph, neither of which it has), so the committed
// case is covered through recordFormationTokens with a committed receipt, and end
// to end by dp-smoke's formation mode against prod.

// scriptedModel answers call n with answers[n], reporting tokens[n] as usage and
// returning errs[n] alongside it, which is the shape of a response the model layer
// rejected.
type scriptedModel struct {
	answers []string
	tokens  [][2]int
	errs    []error
	calls   atomic.Int32
}

func (m *scriptedModel) Generate(context.Context, cognition.Endpoint, cognition.GenerateRequest) (cognition.GenerateResponse, error) {
	n := int(m.calls.Add(1)) - 1
	var out cognition.GenerateResponse
	if n < len(m.tokens) {
		out.PromptTokens, out.OutputTokens = m.tokens[n][0], m.tokens[n][1]
	}
	if n < len(m.errs) && m.errs[n] != nil {
		return out, m.errs[n]
	}
	if n >= len(m.answers) {
		return cognition.GenerateResponse{}, errors.New("scriptedModel: unexpected extra call")
	}
	out.JSON = []byte(m.answers[n])
	return out, nil
}

// tokenFixture is one enterprise with one agent scope, a formation handler whose
// model is scripted, and a client for reading the token table back.
type tokenFixture struct {
	memory  *memoryService
	sc      *spanner.Client
	model   *scriptedModel
	entID   string
	scopeID string
	caller  context.Context
}

func newTokenFixture(t *testing.T, model *scriptedModel) *tokenFixture {
	t.Helper()
	ctx := context.Background()
	agentSvc, db := newAgentServiceForKind(t, ctx)
	appdata := agentSvc.appdata
	reg, err := cognition.NewRegistry(map[string]cognition.GenerativeSpec{
		"us-east-1": {
			Endpoint: "//aiplatform.googleapis.com/projects/p/locations/global/publishers/google/models/gemini-3.8-flash",
		},
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	appdata.FormationModels = reg
	appdata.FormationModel = model

	fx := &tokenFixture{
		memory:  &memoryService{ctx: ctx, appdata: appdata},
		model:   model,
		entID:   uuid.NewString(),
		scopeID: "bot-tokens",
	}
	fx.caller = callerCtx(t, fx.entID)
	if _, err := agentSvc.CreateAgent(fx.caller, &agentpb.CreateAgentRequest{AgentInstanceId: fx.scopeID}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	fx.sc, err = spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(fx.sc.Close)
	return fx
}

func (fx *tokenFixture) request() *agentpb.FormMemoryRequest {
	return &agentpb.FormMemoryRequest{
		ScopeId: fx.scopeID,
		Turns: []*agentpb.ConversationTurn{
			{Role: agentpb.TurnRole_TURN_ROLE_USER, Content: "I moved to Osaka last spring."},
			{Role: agentpb.TurnRole_TURN_ROLE_ASSISTANT, Content: "Noted."},
		},
	}
}

type tokenRow struct {
	scope, region, model, kind, caller string
	in, out                            int64
	committedAt                        spanner.NullTime
}

// tokenRows reads the enterprise's token rows back from the physical table.
func (fx *tokenFixture) tokenRows(t *testing.T) []tokenRow {
	t.Helper()
	iter := fx.sc.Single().Query(context.Background(), spanner.Statement{
		SQL: `SELECT ScopeId, Region, Model, CallerKind, CallerId, InputTokens, OutputTokens, CommittedAt
		      FROM AgentFormationTokens WHERE EnterpriseId = @ent`,
		Params: map[string]any{"ent": fx.entID},
	})
	defer iter.Stop()
	var out []tokenRow
	err := iter.Do(func(r *spanner.Row) error {
		var tr tokenRow
		var region spanner.NullString
		if err := r.Columns(&tr.scope, &region, &tr.model, &tr.kind, &tr.caller, &tr.in, &tr.out, &tr.committedAt); err != nil {
			return err
		}
		tr.region = region.StringVal
		out = append(out, tr)
		return nil
	})
	if err != nil {
		t.Fatalf("read token rows: %v", err)
	}
	return out
}

// oneTokenRow asserts exactly one row exists and returns it.
func (fx *tokenFixture) oneTokenRow(t *testing.T) tokenRow {
	t.Helper()
	rows := fx.tokenRows(t)
	if len(rows) != 1 {
		t.Fatalf("enterprise has %d token rows, want exactly 1: %+v", len(rows), rows)
	}
	return rows[0]
}

const (
	noCandidates = `{"facts":[],"relationships":[]}`
	oneFactJSON  = `{"facts":[{"text":"the user lives in Osaka"}],"relationships":[]}`
)

// A formation that stored nothing still spent a model call, so it leaves a token
// row with no CommittedAt, attributed to the user token that asked, and it is
// metered as a formation (add-free-tier: every formation that reaches the model).
func TestFormationTokensStoredNothing(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{400, 60}}})

	receipt, err := fx.memory.FormMemory(fx.caller, fx.request())
	if err != nil {
		t.Fatalf("FormMemory: %v", err)
	}
	if receipt.GetCommitTimestamp() != nil {
		t.Fatal("precondition: a formation with no candidates must not commit")
	}
	row := fx.oneTokenRow(t)
	id, _ := authctx.From(fx.caller)
	want := tokenRow{scope: fx.scopeID, region: "us-east-1", model: "gemini-3.8-flash",
		kind: "user", caller: id.UserID, in: 400, out: 60}
	if row.scope != want.scope || row.region != want.region || row.model != want.model ||
		row.kind != want.kind || row.caller != want.caller || row.in != want.in || row.out != want.out {
		t.Errorf("row = %+v, want %+v", row, want)
	}
	if row.committedAt.Valid {
		t.Errorf("CommittedAt = %v for a formation that stored nothing, want NULL", row.committedAt.Time)
	}
	if n := fx.meterCount(t); n != 1 {
		t.Errorf("formation meter = %d rows for a formation that stored nothing, want 1", n)
	}
	if u := fx.meterUnits(t); u != 1 {
		t.Errorf("formation units = %d for 400 input and 60 output tokens, want 1", u)
	}
}

// A formation that fails AFTER its extraction call returned records that call.
// The later failure here is recall, which the emulator cannot serve; a
// reconciliation answer is scripted with zero usage, so the row is extraction's
// counts whichever later step is the one that fails.
func TestFormationTokensFailedAfterExtraction(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{answers: []string{oneFactJSON, `not json`}, tokens: [][2]int{{500, 70}}})

	if _, err := fx.memory.FormMemory(fx.caller, fx.request()); err == nil {
		t.Fatal("precondition: this formation must fail after extraction")
	}
	if n := fx.model.calls.Load(); n == 0 {
		t.Fatal("the model was never called; this test would pass for the wrong reason")
	}
	row := fx.oneTokenRow(t)
	if row.in != 500 || row.out != 70 || row.committedAt.Valid {
		t.Errorf("row = %+v, want extraction's in 500 out 70 and no CommittedAt", row)
	}
}

// A response the model layer rejected WITH usage (MAX_TOKENS on a thinking model)
// fails the formation exactly as before, and its counts are recorded.
func TestFormationTokensRejectedExtraction(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{
		tokens: [][2]int{{300, 8000}},
		errs:   []error{errors.New("cognition: generative call finished with MAX_TOKENS rather than STOP")},
	})

	_, err := fx.memory.FormMemory(fx.caller, fx.request())
	if got := status.Code(err); got != codes.Internal {
		t.Fatalf("FormMemory = %s (%v), want the unchanged Internal failure", got, err)
	}
	row := fx.oneTokenRow(t)
	if row.in != 300 || row.out != 8000 {
		t.Errorf("row = in %d out %d, want the rejected response's in 300 out 8000", row.in, row.out)
	}
}

// add-formation-output-bound task 3.1: a call stopped at its output bound fails
// the formation as Aborted, naming the bound, writes nothing, is metered once
// (add-free-tier), and leaves the token row the stopped call reported.
func TestFormationOutputBoundIsAborted(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{
		tokens: [][2]int{{300, cognition.DefaultMaxOutputTokens}},
		errs:   []error{fmt.Errorf("cognition: extract: %w", fmt.Errorf("%w (finishReason MAX_TOKENS)", cognition.ErrOutputBound))},
	})

	_, err := fx.memory.FormMemory(fx.caller, fx.request())
	st := status.Convert(err)
	if st.Code() != codes.Aborted {
		t.Fatalf("FormMemory = %s (%v), want Aborted", st.Code(), err)
	}
	for _, want := range []string{fmt.Sprintf("output bound of %d tokens", cognition.DefaultMaxOutputTokens), "Nothing was written", "formation_key"} {
		if !strings.Contains(st.Message(), want) {
			t.Errorf("message %q does not mention %q", st.Message(), want)
		}
	}
	if n := fx.model.calls.Load(); n != 1 {
		t.Errorf("model calls = %d, want 1 (the stopped call is not retried and nothing follows it)", n)
	}
	row := fx.oneTokenRow(t)
	if row.in != 300 || row.out != int64(cognition.DefaultMaxOutputTokens) || row.committedAt.Valid {
		t.Errorf("row = %+v, want the stopped call's in 300 out %d and no CommittedAt", row, cognition.DefaultMaxOutputTokens)
	}
	if n := fx.meterCount(t); n != 1 {
		t.Errorf("formation meter = %d rows for a formation stopped at its output bound, want 1", n)
	}
	// Metered once, but with the units its output spent: a formation that ran to
	// the output backstop is the runaway the two-sided unit exists to charge.
	if want := cognition.Units(cognition.Usage{InputTokens: 300, OutputTokens: int64(cognition.DefaultMaxOutputTokens)}); fx.meterUnits(t) != want {
		t.Errorf("formation units = %d for a formation stopped at its output bound, want %d", fx.meterUnits(t), want)
	}
}

// An API key is recorded as ITSELF, never as the user who created it.
func TestFormationTokensAPIKeyCaller(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{10, 2}}})
	user, _ := authctx.From(fx.caller)
	keyID := "key-" + uuid.NewString()[:8]
	keyCaller := authctx.With(fx.caller, &authctx.Identity{
		UserID: user.UserID, EnterpriseID: fx.entID, Tier: "trial",
		ViaAPIKey: true, APIKeyID: keyID,
	})

	if _, err := fx.memory.FormMemory(keyCaller, fx.request()); err != nil {
		t.Fatalf("FormMemory: %v", err)
	}
	row := fx.oneTokenRow(t)
	if row.kind != "api_key" || row.caller != keyID {
		t.Errorf("caller = %s/%s, want api_key/%s", row.kind, row.caller, keyID)
	}
	if row.caller == user.UserID {
		t.Error("the key's CREATOR was recorded as the caller")
	}
}

// A token write that fails does not fail the formation: the caller gets the same
// receipt. The failure is forced by a caller id longer than CallerId's column, so
// the real Insert is what fails.
func TestFormationTokensFailedWriteKeepsTheReceipt(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{10, 2}}})
	longCaller := authctx.With(fx.caller, &authctx.Identity{
		UserID: strings.Repeat("u", 80), EnterpriseID: fx.entID, Email: "kind@example.test", Provider: "google", Tier: "trial",
	})

	receipt, err := fx.memory.FormMemory(longCaller, fx.request())
	if err != nil {
		t.Fatalf("FormMemory = %v, want the receipt despite the failed token write", err)
	}
	if receipt == nil {
		t.Fatal("no receipt")
	}
	if rows := fx.tokenRows(t); len(rows) != 0 {
		t.Fatalf("precondition: the token write was meant to fail, but %d row(s) landed", len(rows))
	}
}

// A replayed formation key is answered from its stored receipt with no model call,
// so no token row is written.
func TestFormationTokensReplayWritesNoRow(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{10, 2}}})
	req := fx.request()
	req.FormationKey = "fk-replay"
	// Non-empty: a claimed key with a zero-length receipt is refused by the lookup.
	blob, err := proto.Marshal(&agentpb.FormMemoryResponse{CandidateCap: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.sc.Apply(context.Background(), []*spanner.Mutation{
		spanner.Insert("AgentFormationKeys",
			[]string{"EnterpriseId", "AgentInstanceId", "FormationKey", "Fingerprint", "Receipt", "CreatedAt"},
			[]any{fx.entID, fx.scopeID, req.FormationKey, cognition.Fingerprint(req), blob, spanner.CommitTimestamp}),
	}); err != nil {
		t.Fatalf("store formation key: %v", err)
	}

	if _, err := fx.memory.FormMemory(fx.caller, req); err != nil {
		t.Fatalf("FormMemory replay: %v", err)
	}
	if n := fx.model.calls.Load(); n != 0 {
		t.Fatalf("a replay called the model %d times; this test would pass for the wrong reason", n)
	}
	if rows := fx.tokenRows(t); len(rows) != 0 {
		t.Errorf("a replayed formation key wrote %d token row(s), want 0", len(rows))
	}
}

// A formation refused at the ceiling never reaches the model and writes no row.
// The refusal is forced through the same seam the ceiling tests use, so the test
// does not depend on how many formations the fixture enterprise has made.
func TestFormationTokensCeilingRefusalWritesNoRow(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{10, 2}}})
	prev := ceilingExceeded
	ceilingExceeded = func(lim entitlements.Limit, _ entitlements.Tier, _, _ int64) bool {
		return lim == entitlements.LimitFormations
	}
	t.Cleanup(func() { ceilingExceeded = prev })
	st, _ := entitlements.NewState(entitlements.TierTrial, time.Time{})
	caller := entitlements.With(fx.caller, &st)

	_, err := fx.memory.FormMemory(caller, fx.request())
	if got := status.Code(err); got != codes.ResourceExhausted {
		t.Fatalf("FormMemory = %s (%v), want ResourceExhausted", got, err)
	}
	if n := fx.model.calls.Load(); n != 0 {
		t.Fatalf("a refused formation called the model %d times", n)
	}
	if rows := fx.tokenRows(t); len(rows) != 0 {
		t.Errorf("a ceiling refusal wrote %d token row(s), want 0", len(rows))
	}
}

// A committed formation's row carries its commit timestamp, which is what joins it
// to the receipt and to the meter. Written under an ALREADY-CANCELLED request
// context, because the write must survive the request the way a deadline-failed
// formation's must.
func TestFormationTokensCommittedRowCarriesTheCommit(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{})
	committed := time.Date(2026, 9, 28, 3, 4, 5, 678000000, time.UTC)
	receipt := &agentpb.FormMemoryResponse{CommitTimestamp: timestamppb.New(committed)}
	rs := &scopeTarget{entID: fx.entID, region: "us-east-1"}

	cancelled, cancel := context.WithCancel(fx.caller)
	cancel()
	fx.memory.recordFormationTokens(cancelled, rs, fx.scopeID, "gemini-3.8-flash", uuid.NewString(),
		cognition.Usage{InputTokens: 1500, OutputTokens: 420, Calls: 2}, receipt, false)

	row := fx.oneTokenRow(t)
	if !row.committedAt.Valid || !row.committedAt.Time.Equal(committed) {
		t.Errorf("CommittedAt = %v, want %v", row.committedAt, committed)
	}
	if row.in != 1500 || row.out != 420 {
		t.Errorf("row = in %d out %d, want in 1500 out 420", row.in, row.out)
	}
}
