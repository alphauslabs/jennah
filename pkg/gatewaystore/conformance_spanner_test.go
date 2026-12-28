package gatewaystore_test

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/gatewaystore/conformance"
)

// spannerDB creates an empty database on the emulator, or skips the test.
func spannerDB(t *testing.T, name string) (dbPath string, apply func(stmts []string)) {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping Spanner test")
	}
	ctx := context.Background()
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatalf("database admin client: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	parent := "projects/test-project/instances/test-instance"
	dbPath = parent + "/databases/" + name
	_ = admin.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: dbPath})
	op, err := admin.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          parent,
		CreateStatement: "CREATE DATABASE " + name,
	})
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatalf("create database wait: %v", err)
	}
	return dbPath, func(stmts []string) {
		t.Helper()
		op, err := admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: dbPath, Statements: stmts})
		if err != nil {
			t.Fatalf("apply DDL: %v", err)
		}
		if err := op.Wait(ctx); err != nil {
			t.Fatalf("apply DDL wait: %v", err)
		}
	}
}

func TestSpannerConformance(t *testing.T) {
	dbPath, apply := spannerDB(t, "gatewaystore_conf_db")
	apply(gatewaystore.ControlPlaneDDL)

	sc, err := spanner.NewClient(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(sc.Close)

	conformance.Run(t, func(t *testing.T) conformance.Env {
		return conformance.Env{Store: gatewaystore.New(sc)}
	})
}

// TestSpannerUpgradeAddsApprovalTerms migrates a database that already holds a
// policy saved before approvers existed.
func TestSpannerUpgradeAddsApprovalTerms(t *testing.T) {
	dbPath, apply := spannerDB(t, "gatewaystore_upgrade_db")
	var before []string
	for _, stmt := range gatewaystore.ControlPlaneDDL {
		if !strings.HasPrefix(stmt, "ALTER TABLE GatewayPolicies") {
			before = append(before, stmt)
		}
	}
	if n := len(gatewaystore.ControlPlaneDDL) - len(before); n != 3 {
		t.Fatalf("found %d added policy columns, want 3", n)
	}
	apply(before)

	ctx := context.Background()
	sc, err := spanner.NewClient(ctx, dbPath)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(sc.Close)
	now := time.Now().UTC()
	if _, err := sc.Apply(ctx, []*spanner.Mutation{spanner.InsertMap("GatewayPolicies", map[string]any{
		"EnterpriseId": "ent-old", "PolicyId": "refunds", "Priority": int64(1), "Enabled": true, "Effect": "allow",
		"McpTools": []string{"refund:*"}, "RequireApproval": true, "CaptureBodies": false, "CreatedAt": now, "UpdatedAt": now,
	})}); err != nil {
		t.Fatalf("insert old policy: %v", err)
	}
	apply(gatewaystore.ControlPlaneDDL)

	list, err := gatewaystore.New(sc).ListPolicies(ctx, "ent-old")
	if err != nil || len(list) != 1 {
		t.Fatalf("ListPolicies = %v, %v", list, err)
	}
	if p := list[0]; !p.RequireApproval || !reflect.DeepEqual(p.Approval, gatewaystore.ApprovalTerms{}) {
		t.Fatalf("old policy read as %+v", p)
	}
}

func TestSpannerHotReadsAndConfirmOnMiss(t *testing.T) {
	dbPath, apply := spannerDB(t, "gatewaystore_hot_db")
	apply(gatewaystore.ControlPlaneDDL)

	ctx := context.Background()
	sc, err := spanner.NewClient(ctx, dbPath)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(sc.Close)

	st := gatewaystore.New(sc)
	st.SetReadMaxStaleness(15 * time.Second)

	if _, err := st.UpsertPolicy(ctx, gatewaystore.Policy{
		EnterpriseID: "ent-hot",
		PolicyID:     "p1",
		Priority:     1,
		Enabled:      true,
		Effect:       gatewaystore.EffectAllow,
		Models:       []string{"*"},
	}); err != nil {
		t.Fatalf("UpsertPolicy: %v", err)
	}
	if _, err := st.UpsertBudget(ctx, gatewaystore.Budget{
		EnterpriseID: "ent-hot",
		BudgetID:     "b1",
		ScopeKind:    gatewaystore.ScopeEnterprise,
		Period:       gatewaystore.PeriodDaily,
		MaxTokens:    1000,
		Enabled:      true,
	}); err != nil {
		t.Fatalf("UpsertBudget: %v", err)
	}
	if _, err := st.SetPrice(ctx, gatewaystore.Price{
		EnterpriseID: "ent-hot",
		Pattern:      "hot-model",
		Terms:        gatewaystore.PriceTerms{InputMicrosPer1M: 100, OutputMicrosPer1M: 200},
	}); err != nil {
		t.Fatalf("SetPrice: %v", err)
	}
	tok, err := st.CreateToken(ctx, gatewaystore.GatewayToken{
		EnterpriseID: "ent-hot",
		TokenID:      "tok-hot",
		Name:         "hot-gw",
		TokenHash:    "hash-hot",
		Last4:        "1234",
	})
	if err != nil {
		t.Fatalf("CreateToken: %v", err)
	}

	// Strong management reads must immediately observe writes.
	if pols, err := st.ListPolicies(ctx, "ent-hot"); err != nil || len(pols) != 1 {
		t.Fatalf("ListPolicies = (%v, %v), want 1", pols, err)
	}
	if defs, err := st.ListBudgetDefs(ctx, "ent-hot"); err != nil || len(defs) != 1 {
		t.Fatalf("ListBudgetDefs = (%v, %v), want 1", defs, err)
	}
	if prices, err := st.ListPrices(ctx, "ent-hot"); err != nil || len(prices) != 1 {
		t.Fatalf("ListPrices = (%v, %v), want 1", prices, err)
	}

	// Hot read methods must succeed when readMaxStaleness is enabled.
	if _, err := st.ListPoliciesHot(ctx, "ent-hot"); err != nil {
		t.Fatalf("ListPoliciesHot: %v", err)
	}
	if _, err := st.ListBudgetDefsHot(ctx, "ent-hot"); err != nil {
		t.Fatalf("ListBudgetDefsHot: %v", err)
	}
	if _, err := st.ListBudgetUsageHot(ctx, "ent-hot", time.Now().UTC()); err != nil {
		t.Fatalf("ListBudgetUsageHot: %v", err)
	}
	if _, err := st.ListPricesHot(ctx, "ent-hot"); err != nil {
		t.Fatalf("ListPricesHot: %v", err)
	}
	if _, err := st.ListEventsHot(ctx, "ent-hot", gatewaystore.EventFilter{PageSize: 10}); err != nil {
		t.Fatalf("ListEventsHot: %v", err)
	}
	if _, err := st.GetUsageHot(ctx, "ent-hot", time.Now().UTC().Add(-24*time.Hour), time.Now().UTC()); err != nil {
		t.Fatalf("GetUsageHot: %v", err)
	}
	if _, err := st.GetUsageAllTimeHot(ctx, "ent-hot"); err != nil {
		t.Fatalf("GetUsageAllTimeHot: %v", err)
	}
	if _, err := st.GetUsageSeriesHot(ctx, "ent-hot", gatewaystore.UsageSeriesQuery{Granularity: gatewaystore.GranularityDaily}); err != nil {
		t.Fatalf("GetUsageSeriesHot: %v", err)
	}
	if cnt, err := st.ListActiveTokenCountHot(ctx, "ent-hot"); err != nil || cnt != 1 {
		t.Fatalf("ListActiveTokenCountHot = (%d, %v), want (1, nil)", cnt, err)
	}
	if gwCnt, otlpCnt, err := st.ListActiveTokenCountsHot(ctx, "ent-hot"); err != nil || gwCnt != 1 || otlpCnt != 0 {
		t.Fatalf("ListActiveTokenCountsHot = (%d, %d, %v), want (1, 0, nil)", gwCnt, otlpCnt, err)
	}

	// Confirm-on-miss guarantees a newly created token is found immediately.
	gotTok, err := st.GetTokenByHash(ctx, tok.TokenHash)
	if err != nil || gotTok.TokenID != tok.TokenID {
		t.Fatalf("GetTokenByHash = (%+v, %v), want %s", gotTok, err, tok.TokenID)
	}
}

func TestSetReadMaxStalenessClampsNegative(t *testing.T) {
	st := gatewaystore.New(nil)
	st.SetReadMaxStaleness(-time.Second)
	st.SetReadMaxStaleness(5 * time.Second)
	st.SetReadMaxStaleness(0)
}
