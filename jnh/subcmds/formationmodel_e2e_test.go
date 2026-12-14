package subcmds

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/jennah/services"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/byomodel"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/google/uuid"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// add-byo-formation-model task 9.2: `jnh formation-model` end to end against a
// local server. The real MemoryService handlers serve the real HTTP gateway over
// gRPC, on a Spanner emulator, with fakes standing in only for the two things a
// laptop cannot reach: the platform's AWS broker and the customer's model.
//
// Skipped without SPANNER_EMULATOR_HOST.

// e2eModels is the deployment's model source with Bedrock configured. Its model
// refuses the role named "denied", as STS would refuse a role that does not trust
// the platform, and otherwise answers the probe.
type e2eModels struct{}

func (e2eModels) Configured(cognition.Provider) bool { return true }
func (e2eModels) BedrockPrincipal() string           { return "arn:aws:iam::999999999999:role/jennah-byo-broker" }
func (e2eModels) BedrockAmbientEnabled() bool        { return false }
func (e2eModels) EnsureServiceAccount(_ context.Context, ent string) (string, error) {
	return byomodel.ServiceAccountEmail("jennah-byo", byomodel.ServiceAccountID(ent)), nil
}
func (e2eModels) AddAnthropicKey(context.Context, string, string) (string, error) {
	return "", errors.New("e2eModels: no key custody")
}
func (e2eModels) ReleaseAnthropicKeys(context.Context, string, string) error { return nil }
func (e2eModels) SealOpenAIKey(_ string, key string) ([]byte, error) {
	return []byte("sealed:" + key), nil
}
func (m e2eModels) For(ctx context.Context, t byomodel.Target) (cognition.Model, error) {
	return m.Build(ctx, t)
}
func (e2eModels) Build(_ context.Context, t byomodel.Target) (cognition.Model, error) {
	return e2eModel{deny: strings.HasSuffix(t.RoleARN, "/denied")}, nil
}

type e2eModel struct{ deny bool }

func (m e2eModel) Generate(context.Context, cognition.Endpoint, cognition.GenerateRequest) (cognition.GenerateResponse, error) {
	if m.deny {
		return cognition.GenerateResponse{}, fmt.Errorf("%w: could not assume role: AccessDenied: User is not authorized to perform: sts:AssumeRole",
			cognition.ErrModelAccessDenied)
	}
	return cognition.GenerateResponse{JSON: []byte(`{"facts":[{"text":"The user moved to Lisbon."}],"relationships":[]}`)}, nil
}

func e2eDatabase(t *testing.T) *spanner.Client {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping the formation-model end-to-end test")
	}
	ctx := context.Background()
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	const parent = "projects/test-project/instances/test-instance"
	db := parent + "/databases/fm_e2e"
	_ = admin.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: db})
	op, err := admin.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{Parent: parent, CreateStatement: "CREATE DATABASE `fm_e2e`"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	ddl, err := admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: db, Statements: authstore.DDL})
	if err != nil {
		t.Fatal(err)
	}
	if err := ddl.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sc.Close)
	return sc
}

func TestFormationModelEndToEnd(t *testing.T) {
	sc := e2eDatabase(t)
	ctx := context.Background()
	ent := uuid.NewString()
	if _, err := sc.Apply(ctx, []*spanner.Mutation{spanner.InsertMap("Memberships", map[string]any{
		"UserId": "u-admin", "EnterpriseId": ent, "Role": authstore.RoleAdmin, "CreatedAt": spanner.CommitTimestamp,
	})}); err != nil {
		t.Fatal(err)
	}

	// The gRPC server, with the identity the authentication interceptor would have
	// injected for the signed-in administrator.
	appdata := &app.Data{AuthStore: authstore.New(sc), BYOFormationModels: e2eModels{}}
	srv := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		return h(authctx.With(ctx, &authctx.Identity{UserID: "u-admin", EnterpriseID: ent}), req)
	}))
	agentpb.RegisterMemoryServiceServer(srv, services.NewMemory(ctx, appdata))
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	// The HTTP gateway the CLI talks to, as the proxy registers it.
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	gw := runtime.NewServeMux()
	if err := agentpb.RegisterMemoryServiceHandler(ctx, gw, conn); err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(gw)
	t.Cleanup(httpSrv.Close)

	// prepare prints the external ID.
	out, _, err := runFormationModel(t, httpSrv.URL, "prepare", "--provider", "bedrock")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	setup, _, _ := authstore.New(sc).FormationModelSetup(ctx, ent, authstore.FormationProviderBedrock)
	if setup.ExternalID == "" || !strings.Contains(out, setup.ExternalID) {
		t.Fatalf("prepare printed %q, want the issued external ID %q", out, setup.ExternalID)
	}

	// set with a role that does not trust the platform prints the access-step
	// failure, and stores nothing.
	_, _, err = runFormationModel(t, httpSrv.URL, "set", "--provider", "bedrock",
		"--role-arn", "arn:aws:iam::123456789012:role/denied", "--region", "ap-northeast-1", "--model", "global.anthropic.claude-sonnet-5-5")
	body := classify(err)
	if body.Origin != originServer || body.Reason != services.ReasonFormationModelProbeFailed || !strings.Contains(body.Message, "access step") {
		t.Fatalf("set with a bad role = %+v", body)
	}
	if _, ok, _ := authstore.New(sc).FormationModel(ctx, ent); ok {
		t.Fatal("a failed probe stored a model")
	}

	// A good role is saved, and get shows it with identifiers only.
	if _, _, err := runFormationModel(t, httpSrv.URL, "set", "--provider", "bedrock",
		"--role-arn", "arn:aws:iam::123456789012:role/jennah", "--region", "ap-northeast-1", "--model", "global.anthropic.claude-sonnet-5-5"); err != nil {
		t.Fatalf("set: %v", err)
	}
	out, _, err = runFormationModel(t, httpSrv.URL, "get")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !strings.Contains(out, "bedrock:ap-northeast-1/global.anthropic.claude-sonnet-5-5") || !strings.Contains(out, setup.ExternalID) {
		t.Errorf("get = %q", out)
	}
	jsonOut, _, err := runFormationModelAs(t, httpSrv.URL, FormatJSON, "get")
	if err != nil {
		t.Fatalf("get -o json: %v", err)
	}
	for _, never := range []string{"secret", "Secret", "AKIA", "privateKey", "accessKey", "sessionToken"} {
		if strings.Contains(jsonOut, never) {
			t.Errorf("get -o json contains %q:\n%s", never, jsonOut)
		}
	}
	if _, _, err := runFormationModel(t, httpSrv.URL, "remove", "--yes"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, ok, _ := authstore.New(sc).FormationModel(ctx, ent); ok {
		t.Error("remove left the model in place")
	}
}
