package services

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/internal/spannertest"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-memory-scopes phase 2: the /v1/agents surface is the AGENT-KIND VIEW of the
// scope surface.
//
// The property under test is a negative one and it is the whole point of the phase:
// an existing caller's results must not change because subject scopes came into
// existence. A subject scope reached through the agent routes is reported as not
// found, exactly as an id belonging to another enterprise is.
//
// Subject scopes are seeded through the STORE rather than an RPC because the
// /v1/scopes lifecycle surface does not exist yet; it needs the proto. That is the
// realistic shape of the risk anyway: the rows exist before the surface that admits
// them does.

// newAgentServiceForKind builds an agentService over the emulator, with the
// control-plane directory and the data-plane schema collapsed into TEST_SPANNER_DB
// (the same simplification the agentstore emulator suite makes).
func newAgentServiceForKind(t *testing.T, ctx context.Context) (*agentService, string) {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping emulator handler test")
	}
	db := os.Getenv("TEST_SPANNER_DB")
	if db == "" {
		t.Skip("TEST_SPANNER_DB not set; skipping emulator handler test")
	}
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })

	applyDDL := func(stmts []string) {
		t.Helper()
		for _, s := range stmts {
			// The emulator has no property graph; every other object is real.
			if strings.Contains(s, "PROPERTY GRAPH") {
				continue
			}
			if len(spannertest.Pending(db, []string{s})) == 0 {
				continue // applied by an earlier test in this binary
			}
			c, cancel := context.WithTimeout(ctx, 60*time.Second)
			op, err := admin.UpdateDatabaseDdl(c, &databasepb.UpdateDatabaseDdlRequest{
				Database: db, Statements: []string{s},
			})
			if err == nil {
				err = op.Wait(c)
			}
			cancel()
			if err != nil {
				t.Fatalf("apply DDL %q: %v", strings.SplitN(s, "\n", 2)[0], err)
			}
			spannertest.Mark(db, s)
		}
	}
	// The auth schema shares the control-plane database with the agentstore one,
	// exactly as migrate applies them: the formation window read joins the meter
	// against Enterprises and BillingSubscriptions in one statement.
	applyDDL(authstore.DDL)
	applyDDL(agentstore.ControlPlaneDDL)
	applyDDL(agentstore.DataPlaneSchemaDDL(8))

	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sc.Close)

	store := agentstore.New(sc, admin, func(context.Context, string) (*spanner.Client, error) { return sc, nil })
	svc := &agentService{
		ctx: ctx,
		appdata: &app.Data{
			AgentStore: store,
			Config: app.Config{
				DataPlane: &app.DataPlaneConfig{
					DefaultRegion: "us-east-1",
					Regions:       map[string]*app.RegionConfig{"us-east-1": {Database: db}},
				},
			},
		},
	}
	return svc, db
}

// newScopeServiceForKind builds a scopeService over the same emulator-backed
// appdata as newAgentServiceForKind, so the two surfaces in a test share one store
// exactly as they do in production.
func newScopeServiceForKind(t *testing.T, ctx context.Context) (*scopeService, *agentService, string) {
	t.Helper()
	agentSvc, db := newAgentServiceForKind(t, ctx)
	return &scopeService{ctx: ctx, appdata: agentSvc.appdata}, agentSvc, db
}

// callerCtx is a root-equivalent caller in entID: blanket reach in BOTH scope
// namespaces, which is what root and admin resolve to. Blanket AGENT reach alone
// deliberately does not create a subject scope, so a test needing one has to say so
// (see TestSubjectCreationNeedsSubjectReach).
func callerCtx(t *testing.T, entID string) context.Context {
	t.Helper()
	agents, err := authz.ParseSelectorSet(authz.NamespaceAgent, []string{string(authz.BlanketSelector)})
	if err != nil {
		t.Fatal(err)
	}
	subjects, err := authz.ParseSelectorSet(authz.NamespaceSubject, []string{string(authz.BlanketSelector)})
	if err != nil {
		t.Fatal(err)
	}
	ctx := authz.WithPermissions(context.Background(), authz.NewSet(
		authz.AgentAgentsCreate, authz.AgentAgentsRead, authz.AgentAgentsDelete,
		authz.AgentMemoryRead, authz.AgentMemoryWrite,
	))
	ctx = authz.WithSelectors(ctx, authz.NewSelectorGrants(map[authz.Namespace]authz.SelectorSet{
		authz.NamespaceAgent:   agents,
		authz.NamespaceSubject: subjects,
	}))
	return authctx.With(ctx, &authctx.Identity{
		UserID: uuid.NewString(), EnterpriseID: entID, Email: "kind@example.test", Provider: "google", Tier: "trial",
	})
}

func TestAgentSurfaceIsTheAgentKindViewOfScopes(t *testing.T) {
	ctx := context.Background()
	svc, db := newAgentServiceForKind(t, ctx)
	// A fresh enterprise per run: the emulator database is shared across the
	// package's tests and the assertions below count rows.
	entID := uuid.NewString()
	caller := callerCtx(t, entID)

	// One workspace through the real RPC, one subject scope through the store: the
	// only way to make one until /v1/scopes exists.
	if _, err := svc.CreateAgent(caller, &agentpb.CreateAgentRequest{
		AgentInstanceId: "bot-one", AgentName: "bot one",
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	if err := svc.appdata.AgentStore.InsertAgent(ctx, db, &agentstore.Agent{
		EnterpriseID: entID, AgentInstanceID: "subj-one", AgentName: "subject one",
		Region: "us-east-1", Status: agentstore.StatusActive, Kind: agentstore.ScopeKindSubject,
	}); err != nil {
		t.Fatalf("seed subject scope: %v", err)
	}

	// The workspace this surface created is agent-kind, stated rather than assumed:
	// an endpoint named `agents` creates agent scopes and nothing else.
	created, err := svc.appdata.AgentStore.GetAgent(ctx, entID, "bot-one")
	if err != nil {
		t.Fatalf("GetAgent(store): %v", err)
	}
	if created.Kind != agentstore.ScopeKindAgent {
		t.Errorf("CreateAgent wrote kind %q, want %q", created.Kind, agentstore.ScopeKindAgent)
	}

	t.Run("get reports a subject scope as not found", func(t *testing.T) {
		_, err := svc.GetAgent(caller, &agentpb.GetAgentRequest{AgentInstanceId: "subj-one"})
		if status.Code(err) != codes.NotFound {
			t.Fatalf("GetAgent(subject) = %v, want NotFound; a subject scope is not addressable as an agent", err)
		}
	})

	t.Run("delete reports a subject scope as not found", func(t *testing.T) {
		_, err := svc.DeleteAgent(caller, &agentpb.DeleteAgentRequest{AgentInstanceId: "subj-one"})
		if status.Code(err) != codes.NotFound {
			t.Fatalf("DeleteAgent(subject) = %v, want NotFound", err)
		}
		// And it is still there: a refusal must not have destroyed it on the way out.
		if _, err := svc.appdata.AgentStore.GetAgent(ctx, entID, "subj-one"); err != nil {
			t.Fatalf("the refused delete removed the subject scope: %v", err)
		}
	})

	t.Run("listing an enterprise holding both kinds is unchanged", func(t *testing.T) {
		resp, err := svc.ListAgents(caller, &agentpb.ListAgentsRequest{PageSize: 50})
		if err != nil {
			t.Fatalf("ListAgents: %v", err)
		}
		got := make([]string, 0, len(resp.GetAgents()))
		for _, a := range resp.GetAgents() {
			got = append(got, a.GetAgentInstanceId())
		}
		if len(got) != 1 || got[0] != "bot-one" {
			t.Fatalf("agent listing = %v, want exactly [bot-one]; subject scopes must not appear", got)
		}
	})

	t.Run("the agent workspace itself still resolves", func(t *testing.T) {
		resp, err := svc.GetAgent(caller, &agentpb.GetAgentRequest{AgentInstanceId: "bot-one"})
		if err != nil {
			t.Fatalf("GetAgent(agent) = %v, want the workspace", err)
		}
		if resp.GetAgent().GetAgentInstanceId() != "bot-one" {
			t.Fatalf("resolved %q, want bot-one", resp.GetAgent().GetAgentInstanceId())
		}
	})
}
