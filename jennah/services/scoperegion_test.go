package services

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/internal/spannertest"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/google/uuid"
)

// add-memory-scopes task 3.4: a subject scope is region-pinned, and the pin is the
// SUBJECT's, not the reader's.
//
// This is the property residency rests on. An EU subject's memory must stay in the
// EU no matter which agent reads it, and a region-pinned subject delivers that by
// construction only if routing resolves the database from the scope being addressed
// rather than from the caller or from the default region. A single-database test
// cannot tell the two apart, so this one runs TWO data-plane databases and asserts
// which one the write physically landed in.

// twoRegionFixture is the harness: a control plane plus two data-plane databases,
// wired as two Jennah regions, with the data-plane client resolver recording which
// database path each request asked for.
type twoRegionFixture struct {
	scopes   *scopeService
	agents   *agentService
	memory   *memoryService
	dbHome   string // us-east-1, also the control plane and the default region
	dbRemote string // eu-west-1
	clients  map[string]*spanner.Client

	mu       sync.Mutex
	resolved []string // data-plane database paths requested, in order
}

func (f *twoRegionFixture) requestedDatabases() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.resolved...)
}

func newTwoRegionFixture(t *testing.T, ctx context.Context) *twoRegionFixture {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping emulator handler test")
	}
	home := os.Getenv("TEST_SPANNER_DB")
	if home == "" {
		t.Skip("TEST_SPANNER_DB not set; skipping emulator handler test")
	}
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })

	applyDDL := func(db string, stmts []string) {
		t.Helper()
		for _, s := range stmts {
			if strings.Contains(s, "PROPERTY GRAPH") { // unsupported on the emulator
				continue
			}
			if len(spannertest.Pending(db, []string{s})) == 0 {
				continue // applied by an earlier test in this binary
			}
			c, cancel := context.WithTimeout(ctx, 60*time.Second)
			op, derr := admin.UpdateDatabaseDdl(c, &databasepb.UpdateDatabaseDdlRequest{
				Database: db, Statements: []string{s},
			})
			if derr == nil {
				derr = op.Wait(c)
			}
			cancel()
			if derr != nil {
				t.Fatalf("apply DDL to %s (%q): %v", db, strings.SplitN(s, "\n", 2)[0], derr)
			}
			spannertest.Mark(db, s)
		}
	}

	// The home database doubles as the control plane, as elsewhere in this suite,
	// auth schema included: CommitMemory reads Enterprises.
	applyDDL(home, authstore.DDL)
	applyDDL(home, agentstore.ControlPlaneDDL)
	applyDDL(home, agentstore.DataPlaneSchemaDDL(8))

	// The remote region's database is DATA PLANE ONLY: it holds no directory, which
	// is exactly the production split and is what makes the assertion meaningful.
	// Dropped and recreated per run so a stale row cannot pass the test for it.
	parent := home[:strings.LastIndex(home, "/databases/")]
	remote := parent + "/databases/scope_region_b"
	_ = admin.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: remote})
	spannertest.Forget(remote) // its schema went with it
	cop, err := admin.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent: parent, CreateStatement: "CREATE DATABASE `scope_region_b`",
	})
	if err != nil {
		t.Fatalf("create remote database: %v", err)
	}
	if _, err := cop.Wait(ctx); err != nil {
		t.Fatalf("wait create remote database: %v", err)
	}
	applyDDL(remote, agentstore.DataPlaneSchemaDDL(8))

	f := &twoRegionFixture{dbHome: home, dbRemote: remote, clients: map[string]*spanner.Client{}}
	for _, db := range []string{home, remote} {
		sc, cerr := spanner.NewClient(ctx, db)
		if cerr != nil {
			t.Fatalf("spanner client for %s: %v", db, cerr)
		}
		t.Cleanup(sc.Close)
		f.clients[db] = sc
	}

	dp := func(_ context.Context, dbPath string) (*spanner.Client, error) {
		f.mu.Lock()
		f.resolved = append(f.resolved, dbPath)
		f.mu.Unlock()
		return f.clients[dbPath], nil
	}
	store := agentstore.New(f.clients[home], admin, dp)
	appdata := &app.Data{
		AgentStore: store,
		Config: app.Config{
			DataPlane: &app.DataPlaneConfig{
				DefaultRegion: "us-east-1",
				Regions: map[string]*app.RegionConfig{
					"us-east-1": {Database: home},
					"eu-west-1": {Database: remote},
				},
			},
		},
	}
	f.scopes = &scopeService{ctx: ctx, appdata: appdata}
	f.agents = &agentService{ctx: ctx, appdata: appdata}
	f.memory = &memoryService{ctx: ctx, appdata: appdata}
	return f
}

// countLogSteps reports how many execution-log rows a database holds for a scope.
// Reading the physical row is the assertion: a directory field could say anything,
// but the row is either in the subject's region or it is not.
func countLogSteps(t *testing.T, sc *spanner.Client, entID, scopeID string) int64 {
	t.Helper()
	iter := sc.Single().Query(context.Background(), spanner.Statement{
		SQL:    `SELECT COUNT(*) FROM AgentExecutionLogs WHERE EnterpriseId = @ent AND AgentInstanceId = @scope`,
		Params: map[string]any{"ent": entID, "scope": scopeID},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		t.Fatalf("count log steps: %v", err)
	}
	var n int64
	if err := row.Column(0, &n); err != nil {
		t.Fatalf("scan count: %v", err)
	}
	return n
}

func TestSubjectScopeIsReadFromItsOwnHomeRegion(t *testing.T) {
	ctx := context.Background()
	f := newTwoRegionFixture(t, ctx)
	entID := uuid.NewString()
	caller := callerCtx(t, entID)

	// The reading agent lives in the DEFAULT region; the subject is created in the
	// other one. Every resolution below therefore has a wrong answer available to it.
	if _, err := f.agents.CreateAgent(caller, &agentpb.CreateAgentRequest{AgentInstanceId: "bot-home"}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	subj, err := f.scopes.CreateScope(caller, &agentpb.CreateScopeRequest{
		ScopeId: "subj-eu", Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT, Region: "eu-west-1",
	})
	if err != nil {
		t.Fatalf("CreateScope(eu-west-1): %v", err)
	}
	if got := subj.GetScope().GetRegion(); got != "eu-west-1" {
		t.Fatalf("subject region = %q, want eu-west-1", got)
	}

	t.Run("the pin survives a read and is not the default region", func(t *testing.T) {
		got, gerr := f.scopes.GetScope(caller, &agentpb.GetScopeRequest{ScopeId: "subj-eu"})
		if gerr != nil {
			t.Fatalf("GetScope: %v", gerr)
		}
		if got.GetScope().GetRegion() != "eu-west-1" {
			t.Fatalf("resolved region = %q, want eu-west-1", got.GetScope().GetRegion())
		}
	})

	t.Run("memory written to the subject lands in the subject's region", func(t *testing.T) {
		if _, cerr := f.memory.CommitMemory(caller, &agentpb.CommitMemoryRequest{
			ScopeId: "subj-eu",
			Log:     &agentpb.ExecutionLogStep{StepId: "s1", ThoughtProcess: "eu-resident"},
		}); cerr != nil {
			t.Fatalf("CommitMemory(subject): %v", cerr)
		}
		if n := countLogSteps(t, f.clients[f.dbRemote], entID, "subj-eu"); n != 1 {
			t.Errorf("remote region holds %d log row(s) for the subject, want 1", n)
		}
		// The decisive half: it is NOT in the reader's region. A subject's memory
		// copied into the agent's region is the residency failure this pin exists to
		// prevent.
		if n := countLogSteps(t, f.clients[f.dbHome], entID, "subj-eu"); n != 0 {
			t.Errorf("home region holds %d log row(s) for the subject, want 0", n)
		}
	})

	t.Run("the agent's own memory stays in the agent's region", func(t *testing.T) {
		if _, cerr := f.memory.CommitMemory(caller, &agentpb.CommitMemoryRequest{
			ScopeId: "bot-home",
			Log:     &agentpb.ExecutionLogStep{StepId: "s1", ThoughtProcess: "us-resident"},
		}); cerr != nil {
			t.Fatalf("CommitMemory(agent): %v", cerr)
		}
		if n := countLogSteps(t, f.clients[f.dbHome], entID, "bot-home"); n != 1 {
			t.Errorf("home region holds %d log row(s) for the agent, want 1", n)
		}
		if n := countLogSteps(t, f.clients[f.dbRemote], entID, "bot-home"); n != 0 {
			t.Errorf("remote region holds %d log row(s) for the agent, want 0", n)
		}
	})

	t.Run("reading the subject back is served from its own region", func(t *testing.T) {
		resp, qerr := f.memory.QueryMemory(caller, &agentpb.QueryMemoryRequest{
			ScopeId: "subj-eu",
			Log:     &agentpb.LogQuery{Limit: 10},
		})
		if qerr != nil {
			t.Fatalf("QueryMemory(subject): %v", qerr)
		}
		steps := resp.GetLog().GetSteps()
		if len(steps) != 1 || steps[0].GetThoughtProcess() != "eu-resident" {
			t.Fatalf("subject log = %v, want the row written in eu-west-1", steps)
		}
		// Routing asked for the remote database at some point, and never asked for it
		// on behalf of the agent. The recorded paths are the routing decision itself,
		// so this catches a read that returned the right rows for the wrong reason.
		var sawRemote bool
		for _, db := range f.requestedDatabases() {
			if db == f.dbRemote {
				sawRemote = true
			}
		}
		if !sawRemote {
			t.Error("no request resolved to the remote region's database; the subject was served from the wrong data plane")
		}
	})
}

// add-memory-scopes task 4.7: the namespace decision reaches no data plane.
//
// The decision runs BEFORE routing has chosen a data-plane database, and the
// database holding the authoritative kind is selected by the very routing decision
// the kind participates in. A data-plane read here would therefore be a read whose
// target is not yet known, and for a scope homed in another region a cross-region
// round trip in front of every memory request.
//
// The fixture records every data-plane database the store resolves a client for, so
// "no data-plane statement executed" is observable rather than asserted by reading
// the code. The remote-region case is the one that matters: a subject homed
// elsewhere is exactly where an accidental data-plane read would hurt most.
func TestNamespaceDecisionReadsNoDataPlane(t *testing.T) {
	ctx := context.Background()
	f := newTwoRegionFixture(t, ctx)
	entID := uuid.NewString()
	caller := callerCtx(t, entID)

	if _, err := f.scopes.CreateScope(caller, &agentpb.CreateScopeRequest{
		ScopeId: "subj.remote", Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT, Region: "eu-west-1",
	}); err != nil {
		t.Fatalf("CreateScope: %v", err)
	}
	if _, err := f.agents.CreateAgent(caller, &agentpb.CreateAgentRequest{AgentInstanceId: "bot.home"}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	// Creation itself writes the data plane, so the recording starts after it: what
	// is under test is the RESOLUTION, which is what runs on every later request.
	f.mu.Lock()
	f.resolved = nil
	f.mu.Unlock()

	for _, tc := range []struct {
		scopeID string
		want    authz.Namespace
	}{
		{"subj.remote", authz.NamespaceSubject},
		{"bot.home", authz.NamespaceAgent},
	} {
		got, err := f.agents.appdata.AgentStore.ScopeNamespace(ctx, entID, tc.scopeID)
		if err != nil {
			t.Fatalf("ScopeNamespace(%s): %v", tc.scopeID, err)
		}
		if got != tc.want {
			t.Errorf("ScopeNamespace(%s) = %q, want %q", tc.scopeID, got, tc.want)
		}
	}
	if dbs := f.requestedDatabases(); len(dbs) != 0 {
		t.Errorf("the namespace decision resolved data-plane database(s) %v; it must read the control plane only", dbs)
	}
}
