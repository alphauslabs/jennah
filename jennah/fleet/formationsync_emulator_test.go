package fleet

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/internal/spannertest"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/google/uuid"
)

// The recovery pass against a real schema (add-remote-mcp). The resumer here does
// what the memory service's runner does at the store: claim, then finish in the
// commit that writes the memory. The runner's own decisions (authority, retries,
// the attempt bound) are covered in jennah/services; this covers that a formation
// whose node stopped is found, resumed, and commits exactly once.

type commitResumer struct {
	t     *testing.T
	store *agentstore.Store
	sc    agentstore.ScopeSet
	runs  atomic.Int32
}

func (r *commitResumer) ResumeFormation(dbPath string, ref agentstore.FormationRef) {
	r.runs.Add(1)
	ctx := context.Background()
	f, err := r.store.ClaimFormation(ctx, dbPath, ref, time.Minute)
	if err != nil {
		if r.t != nil {
			r.t.Errorf("ClaimFormation: %v", err)
		}
		return
	}
	if _, err := r.store.CommitMemory(ctx, dbPath, ref.EnterpriseID(), r.sc, &agentstore.MemoryCommit{
		Log: &agentstore.LogStep{StepID: "recovered-" + ref.FormationID()},
		FormationFinish: &agentstore.FormationFinishWrite{Ref: ref, Attempt: f.Attempts,
			Render: func(*agentstore.CommitReceipt) ([]byte, error) { return []byte("receipt"), nil }},
	}); err != nil && r.t != nil {
		r.t.Errorf("CommitMemory: %v", err)
	}
}

func newFormationSyncStore(t *testing.T) (*agentstore.Store, string) {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping emulator test")
	}
	db := os.Getenv("TEST_SPANNER_DB")
	if db == "" {
		t.Skip("TEST_SPANNER_DB not set; skipping emulator test")
	}
	ctx := context.Background()
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	ddl := append(append(append([]string{}, authstore.DDL...), agentstore.ControlPlaneDDL...), agentstore.DataPlaneSchemaDDL(8)...)
	for _, s := range ddl {
		if strings.Contains(s, "PROPERTY GRAPH") {
			continue
		}
		if len(spannertest.Pending(db, []string{s})) == 0 {
			continue // applied by an earlier test in this binary
		}
		op, err := admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: db, Statements: []string{s}})
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("apply DDL %q: %v", strings.SplitN(s, "\n", 2)[0], err)
		}
		spannertest.Mark(db, s)
	}
	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sc.Close)
	return agentstore.New(sc, nil, func(context.Context, string) (*spanner.Client, error) { return sc, nil }), db
}

func TestEmulatorFormationSyncResumesAStoppedFormation(t *testing.T) {
	store, db := newFormationSyncStore(t)
	ctx := context.Background()
	ent, scope := uuid.NewString(), "bot-recover"
	if err := store.InsertAgent(ctx, db, &agentstore.Agent{EnterpriseID: ent, AgentInstanceID: scope, AgentName: scope,
		Region: "us-east-1", Status: agentstore.StatusActive}); err != nil {
		t.Fatal(err)
	}
	blanket, _ := authz.ParseSelectorSet(authz.NamespaceAgent, []string{string(authz.BlanketSelector)})
	adm, err := authz.Admit(authz.WithSelectors(ctx, authz.AgentGrants(blanket)), authz.NamespaceAgent, scope)
	if err != nil {
		t.Fatal(err)
	}
	sc, err := agentstore.AdmittedScopes(adm)
	if err != nil {
		t.Fatal(err)
	}

	f, _, err := store.AcceptFormation(ctx, db, ent, sc, agentstore.FormationSubmission{
		Key: "k", Fingerprint: "fp", Request: []byte("r"),
		Principal: agentstore.FormationPrincipal{Kind: "user", ID: "u-1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The node that took it stops: its claim is never finished, and its lease lapses.
	if _, err := store.ClaimFormation(ctx, db, f.Ref, time.Second); err != nil {
		t.Fatal(err)
	}

	resumer := &commitResumer{t: t, store: store, sc: sc}
	if n := SweepFormations(ctx, store, resumer, []string{db}); n != 0 {
		t.Fatalf("a formation under a live lease was resumed (%d)", n)
	}

	time.Sleep(1500 * time.Millisecond)
	if n := SweepFormations(ctx, store, resumer, []string{db}); n != 1 {
		t.Fatalf("recovery resumed %d formations, want the 1 whose lease lapsed", n)
	}
	done, err := store.GetFormation(ctx, db, ent, sc, f.Ref.FormationID())
	if err != nil {
		t.Fatal(err)
	}
	if done.State != agentstore.FormationFinished || done.CommittedAt.IsZero() || done.Attempts != 2 {
		t.Fatalf("after recovery = %+v; want FINISHED by the second attempt with a commit", done)
	}

	// Finished: nothing is owed, and a later pass resumes nothing.
	if n := SweepFormations(ctx, store, resumer, []string{db}); n != 0 {
		t.Errorf("a finished formation was resumed again (%d)", n)
	}
	if got := resumer.runs.Load(); got != 1 {
		t.Errorf("resumer ran %d times, want 1", got)
	}
}

// A pass that cannot list one database still sweeps the others.
func TestSweepFormationsSurvivesAFailingDatabase(t *testing.T) {
	r := &countingResumer{}
	n := SweepFormations(context.Background(), failingLister{}, r, []string{"db-a", "db-b"})
	if n != 1 || r.n.Load() != 1 {
		t.Fatalf("resumed %d (ran %d); want the one formation from the database that answered", n, r.n.Load())
	}
}

type failingLister struct{}

func (failingLister) ListOwedFormations(_ context.Context, db string, _ int) ([]agentstore.FormationRef, error) {
	if db == "db-a" {
		return nil, errors.New("unavailable")
	}
	return []agentstore.FormationRef{{}}, nil
}

type countingResumer struct{ n atomic.Int32 }

func (c *countingResumer) ResumeFormation(string, agentstore.FormationRef) { c.n.Add(1) }
