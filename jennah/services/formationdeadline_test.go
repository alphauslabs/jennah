package services

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fix-formation-model-timeout task 3.1: a model that ran out of time is reported
// as a DEADLINE, with the bound that was exceeded.
//
// The unit under test is the mapping alone, which is where the defect was: a
// deadline fell through to `Internal, "Memory formation failed."`, the same
// answer a crash produces, so a caller could not tell a platform fault they
// should report from a slow model they should simply resend.
func TestFormationErrorReportsADeadline(t *testing.T) {
	// Wrapped, as it arrives: the error a caller's deadline produces has passed
	// through the HTTP client and two layers of fmt.Errorf by the time it is
	// classified, so matching anything but errors.Is would miss it.
	err := formationError(fmt.Errorf("cognition: extract: %w",
		fmt.Errorf("cognition: generative call: %w", context.DeadlineExceeded)), "k1", 90*time.Second, cognition.DefaultMaxOutputTokens)

	st, _ := status.FromError(err)
	if st.Code() != codes.DeadlineExceeded {
		t.Fatalf("code = %s, want DeadlineExceeded; a slow model reported as Internal is indistinguishable from a crash", st.Code())
	}
	// The REGION's bound, not the platform default: a caller in a 90s region sizing
	// their own client timeout must be told 90.
	if !strings.Contains(st.Message(), "within 90s") {
		t.Errorf("message does not name the bound in seconds: %q", st.Message())
	}
	for _, want := range []string{"Nothing was written", "formation_key", "generativeTimeout"} {
		if !strings.Contains(st.Message(), want) {
			t.Errorf("message %q does not mention %q", st.Message(), want)
		}
	}

	// The platform default is what an unbounded region reports, rounded to whole
	// seconds so the message reads as a bound rather than as an instrument reading.
	def := formationError(context.DeadlineExceeded, "", cognition.DefaultModelTimeout, cognition.DefaultMaxOutputTokens)
	if msg := status.Convert(def).Message(); !strings.Contains(msg, "within 120s") {
		t.Errorf("default-bound message = %q, want it to name 120s", msg)
	}

	// And everything else still falls through to Internal: the new case must not
	// widen into one that swallows genuine faults.
	other := formationError(fmt.Errorf("spanner: session pool exhausted"), "k1", 90*time.Second, cognition.DefaultMaxOutputTokens)
	if got := status.Code(other); got != codes.Internal {
		t.Errorf("an unrelated failure = %s, want Internal", got)
	}
	// Nor may a CANCELLED caller be relabelled as a model that was too slow.
	if got := status.Code(formationError(context.Canceled, "k1", 90*time.Second, cognition.DefaultMaxOutputTokens)); got == codes.DeadlineExceeded {
		t.Error("a cancelled request was reported as a model deadline")
	}
}

// add-formation-output-bound task 3.2: the output bound has its own status and
// never borrows one of the three it must stay distinguishable from.
func TestFormationErrorKeepsTheOutputBoundDistinct(t *testing.T) {
	err := formationError(fmt.Errorf("cognition: reconcile: %w", cognition.ErrOutputBound), "k1", 90*time.Second, 4096)
	st := status.Convert(err)
	switch st.Code() {
	case codes.DeadlineExceeded, codes.ResourceExhausted, codes.Internal:
		t.Fatalf("output bound = %s; it must not read as a deadline, the monthly ceiling or a platform fault", st.Code())
	}
	if st.Code() != codes.Aborted {
		t.Errorf("output bound = %s, want Aborted", st.Code())
	}
	// The region's bound, in tokens, and nothing about generativeTimeout, which is
	// not the setting that stopped it.
	if !strings.Contains(st.Message(), "4096 tokens") || strings.Contains(st.Message(), "generativeTimeout") {
		t.Errorf("message = %q, want the 4096-token bound and no generativeTimeout advice", st.Message())
	}
	// And a deadline is still a deadline.
	if got := status.Code(formationError(context.DeadlineExceeded, "k1", 90*time.Second, 4096)); got != codes.DeadlineExceeded {
		t.Errorf("a deadline = %s after the output-bound case was added, want DeadlineExceeded", got)
	}
}

// deadlineModel is a Model whose call always runs out of time, wrapped the way a
// real one is.
type deadlineModel struct{ calls atomic.Int32 }

func (m *deadlineModel) Generate(context.Context, cognition.Endpoint, cognition.GenerateRequest) (cognition.GenerateResponse, error) {
	m.calls.Add(1)
	return cognition.GenerateResponse{}, fmt.Errorf("cognition: generative call: %w", context.DeadlineExceeded)
}

// fix-formation-model-timeout task 3.2: a formation that ran out of time WRITES
// NOTHING AND IS NOT METERED, through the handler rather than by inspection.
//
// Both halves are today's behaviour and neither is guarded. Metering runs only
// behind a receipt carrying a commit timestamp, which is one refactor away from
// being a count of formations ATTEMPTED; and the caller is charged for a
// formation that stored nothing while being told, until this change, only that
// something failed. The assertions are on the physical rows and the meter, not on
// the returned receipt, because a receipt is what would still look right if the
// ordering broke.
func TestFormationDeadlineWritesAndMetersNothing(t *testing.T) {
	ctx := context.Background()
	agentSvc, db := newAgentServiceForKind(t, ctx)
	appdata := agentSvc.appdata

	reg, err := cognition.NewRegistry(map[string]cognition.GenerativeSpec{
		"us-east-1": {
			Endpoint: "//aiplatform.googleapis.com/projects/p/locations/global/publishers/google/models/gemini-3.7-flash",
			Timeout:  90 * time.Second,
		},
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	appdata.FormationModels = reg
	model := &deadlineModel{}
	appdata.FormationModel = model
	memory := &memoryService{ctx: ctx, appdata: appdata}

	entID := uuid.NewString()
	caller := callerCtx(t, entID)
	const scopeID = "bot-deadline"
	if _, err := agentSvc.CreateAgent(caller, &agentpb.CreateAgentRequest{AgentInstanceId: scopeID}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	_, err = memory.FormMemory(caller, &agentpb.FormMemoryRequest{
		ScopeId: scopeID,
		Turns: []*agentpb.ConversationTurn{
			{Role: agentpb.TurnRole_TURN_ROLE_USER, Content: "I moved to Osaka last spring."},
			{Role: agentpb.TurnRole_TURN_ROLE_ASSISTANT, Content: "Noted."},
		},
	})
	if err == nil {
		t.Fatal("a formation whose model never answered reported success")
	}
	if got := status.Code(err); got != codes.DeadlineExceeded {
		t.Fatalf("FormMemory = %s (%v), want DeadlineExceeded", got, err)
	}
	if !strings.Contains(status.Convert(err).Message(), "90s") {
		t.Errorf("the refusal does not name the region's bound: %q", status.Convert(err).Message())
	}
	// The model was actually reached, so the assertions below are about a
	// formation that failed at the model and not about one refused before it.
	if n := model.calls.Load(); n == 0 {
		t.Fatal("the model was never called; this test would pass for the wrong reason")
	}

	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	defer sc.Close()

	if n := countLogSteps(t, sc, entID, scopeID); n != 0 {
		t.Errorf("the workspace holds %d execution-log row(s) from a formation that never completed, want 0", n)
	}
	if n := countRows(t, sc, "AgentVectorContext", entID, scopeID); n != 0 {
		t.Errorf("the workspace holds %d chunk(s) from a formation that never completed, want 0", n)
	}
	if n := countRows(t, sc, "GraphNodes", entID, scopeID); n != 0 {
		t.Errorf("the workspace holds %d node(s) from a formation that never completed, want 0", n)
	}

	// And the formation is metered once (add-free-tier): the call reached the model,
	// even though it was abandoned at its bound with nothing reported. This is the
	// assertion that fails if the meter ever keys on reported usage instead of on
	// attempts.
	// A call that reported nothing contributes no tokens, so the formation consumes
	// the 1-unit floor (add-formation-units).
	w, err := appdata.AgentStore.FormationWindowUsage(ctx, entID, entitlements.WindowMonth.Since(time.Now()), false, nil)
	if err != nil {
		t.Fatalf("FormationWindowUsage: %v", err)
	}
	used := w.Units
	if used != 1 {
		t.Errorf("the enterprise was metered %d unit(s) for one formation that timed out, want 1", used)
	}
}

// countRows counts a scope's rows in one data-plane table, for the negative
// assertions above. Reading the physical row is the point: a receipt could say
// anything, the row is either there or it is not.
func countRows(t *testing.T, sc *spanner.Client, table, entID, scopeID string) int64 {
	t.Helper()
	iter := sc.Single().Query(context.Background(), spanner.Statement{
		SQL:    fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE EnterpriseId = @ent AND AgentInstanceId = @scope", table),
		Params: map[string]any{"ent": entID, "scope": scopeID},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	var n int64
	if err := row.Column(0, &n); err != nil {
		t.Fatalf("scan %s count: %v", table, err)
	}
	return n
}

// TestFormationErrorReportsADegenerateExtraction: the caller is told the formation
// failed and that a resend under the key can finish, not shown a formation that
// stored nothing.
func TestFormationErrorReportsADegenerateExtraction(t *testing.T) {
	err := formationError(fmt.Errorf("cognition: extract: %w", cognition.ErrDegenerateExtraction), "k1", time.Minute, cognition.DefaultMaxOutputTokens)
	if status.Code(err) != codes.Aborted {
		t.Fatalf("code = %v, want Aborted", status.Code(err))
	}
	if msg := status.Convert(err).Message(); !strings.Contains(msg, "no content") || !strings.Contains(msg, "formation_key") {
		t.Errorf("message %q does not say what failed and how to retry", msg)
	}
}
