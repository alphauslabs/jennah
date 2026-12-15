package subcmds

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net"
	"strings"
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/alphauslabs/jennah/internal/pgtest"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/gateway"
	"github.com/alphauslabs/jennah/pkg/mailer"
	"github.com/alphauslabs/jennah/pkg/querygate"
	jstorage "github.com/alphauslabs/jennah/pkg/storage"
	pgstorage "github.com/alphauslabs/jennah/pkg/storage/postgres"
	"github.com/alphauslabs/jennah/pkg/token"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func bearerCtx(ctx context.Context, tok string) context.Context {
	return metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+tok))
}

func TestPostgresServerEndToEnd(t *testing.T) {
	pool := pgtest.Open(t)
	ctx := context.Background()

	bundle, err := pgstorage.OpenWithPool(pool, pgstorage.Options{CommitKeyRetentionDays: 7})
	if err != nil {
		t.Fatalf("OpenWithPool: %v", err)
	}
	if err := bundle.Migrate(ctx, jstorage.MigrateOptions{EmbeddingDimensions: 4}); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalPKCS8PrivateKey: %v", err)
	}
	signer, err := token.NewSigner(
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}),
		"http://localhost:8080",
		accessTokenAudience,
		time.Hour,
	)
	if err != nil {
		t.Fatalf("token.NewSigner: %v", err)
	}

	capMail := mailer.NewCapture()
	appdata := &app.Data{
		Storage:       bundle,
		TokenSigner:   signer,
		AuthStore:     bundle.Auth,
		AgentStore:    bundle.Agent,
		DatasetStore:  bundle.Datasets,
		DatasetPlacer: dsstore.NewPlacer(bundle.Datasets),
		ApprovalStore: bundle.Approvals,
		QueryGate:     querygate.New(bundle.QueryGate, nil),
		WriteGate:     querygate.NewGate(querygate.WriteSpec, bundle.WriteGate, nil),
		Mailer:        capMail,
		AccessTTL:     time.Hour,
		RefreshTTL:    24 * time.Hour,
		Config: app.Config{
			Auth: &app.AuthConfig{
				PublicBaseURL:     "http://localhost:8080",
				AllowedAppOrigins: []string{"http://localhost:3000"},
			},
			Mail: &app.MailConfig{
				Sender:             app.MailSenderLog,
				ConsoleApprovalURL: "https://console.example/approvals",
			},
			DataPlane: &app.DataPlaneConfig{
				DefaultRegion: "us-east-1",
				Regions: map[string]*app.RegionConfig{
					"us-east-1": {
						Database:            "postgres",
						Location:            "US East (PostgreSQL)",
						EmbeddingDimensions: 4,
					},
				},
			},
			Datastore: &app.DatastoreConfig{
				DefaultLocation:        "us-east-1",
				CommitKeyRetentionDays: 7,
				Locations: map[string]*app.LocationEntry{
					"us-east-1": {
						Databases:   []string{"postgres"},
						Description: "US East (PostgreSQL)",
					},
				},
			},
		},
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() { _ = lis.Close() })

	gs := grpc.NewServer(
		grpc.ChainUnaryInterceptor(unaryInterceptors(appdata)...),
	)
	registerServices(gs, ctx, appdata)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.GracefulStop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// 1. Health check.
	healthClient := healthpb.NewHealthClient(conn)
	hresp, err := healthClient.Check(ctx, &healthpb.HealthCheckRequest{})
	if err != nil || hresp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("Health.Check = (%v, %v), want SERVING", hresp, err)
	}

	// 2. Seed an account, mint a JWT, verify WhoAmI, and mint an API key over gRPC.
	acc, err := bundle.Auth.UpsertAccount(ctx, authstore.UpsertInput{
		Provider:       "google",
		ProviderUID:    "pg-e2e-sub",
		Email:          "alice@example.com",
		EmailVerified:  true,
		DisplayName:    "Alice",
		EnterpriseName: "PG E2E Org",
	})
	if err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	jwtTok, err := signer.Mint(acc.UserID, acc.Email, "google", acc.ActiveEnterpriseID, "trial", time.Now().Add(24*time.Hour))
	if err != nil {
		t.Fatalf("signer.Mint: %v", err)
	}
	userCtx := bearerCtx(ctx, jwtTok)

	authClient := authpb.NewAuthServiceClient(conn)
	who, err := authClient.WhoAmI(userCtx, &authpb.WhoAmIRequest{})
	if err != nil || who.GetIdentity().GetEmail() != "alice@example.com" {
		t.Fatalf("WhoAmI(jwt) = (%v, %v)", who, err)
	}
	keyResp, err := authClient.CreateApiKey(userCtx, &authpb.CreateApiKeyRequest{
		Label:            "pg-e2e-key",
		AgentSelectors:   []string{"*"},
		DatasetSelectors: []string{"*"},
		SubjectSelectors: []string{"*"},
	})
	if err != nil || !strings.HasPrefix(keyResp.GetSecret(), "jennah_sk_") {
		t.Fatalf("CreateApiKey = (%v, %v)", keyResp, err)
	}
	keyCtx := bearerCtx(ctx, keyResp.GetSecret())
	whoKey, err := authClient.WhoAmI(keyCtx, &authpb.WhoAmIRequest{})
	if err != nil || whoKey.GetIdentity().GetActiveEnterpriseId() != acc.ActiveEnterpriseID {
		t.Fatalf("WhoAmI(apiKey) = (%v, %v)", whoKey, err)
	}

	// 3. PlatformService: ListLocations and GetCapabilities.
	platClient := platformpb.NewPlatformServiceClient(conn)
	locs, err := platClient.ListLocations(userCtx, &platformpb.ListLocationsRequest{})
	if err != nil || len(locs.GetLocations()) != 1 || locs.GetLocations()[0].GetId() != "us-east-1" {
		t.Fatalf("ListLocations = (%v, %v)", locs, err)
	}
	caps, err := platClient.GetCapabilities(ctx, &platformpb.GetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("GetCapabilities: %v", err)
	}
	if caps.GetStorageDriver() != "postgres" || caps.GetPhysicalTimeTravel() ||
		caps.GetMultiRegionRouting() || caps.GetNativeRowTtl() ||
		!caps.GetLexicalSearch() || !caps.GetVectorSearch() {
		t.Fatalf("GetCapabilities(postgres) = %+v, want postgres driver with lexical+vector only", caps)
	}

	// 4. AgentService + ScopeService + MemoryService (logs, vectors, graph, and as_of refusal).
	agentClient := agentpb.NewAgentServiceClient(conn)
	if _, err := agentClient.CreateAgent(keyCtx, &agentpb.CreateAgentRequest{
		AgentInstanceId: "pg-agent-1",
		AgentName:       "PG Agent One",
	}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	gotAgent, err := agentClient.GetAgent(keyCtx, &agentpb.GetAgentRequest{AgentInstanceId: "pg-agent-1"})
	if err != nil || gotAgent.GetAgent().GetAgentName() != "PG Agent One" {
		t.Fatalf("GetAgent = (%v, %v)", gotAgent, err)
	}

	scopeClient := agentpb.NewScopeServiceClient(conn)
	if _, err := scopeClient.CreateScope(keyCtx, &agentpb.CreateScopeRequest{
		ScopeId:   "pg-subj-1",
		Kind:      agentpb.ScopeKind_SCOPE_KIND_SUBJECT,
		ScopeName: "PG Subject One",
	}); err != nil {
		t.Fatalf("CreateScope: %v", err)
	}

	memClient := agentpb.NewMemoryServiceClient(conn)
	if _, err := memClient.CommitMemory(keyCtx, &agentpb.CommitMemoryRequest{
		ScopeId: "pg-agent-1",
		Log: &agentpb.ExecutionLogStep{
			StepId:         "step-1",
			ThoughtProcess: "checking postgres memory",
			ToolUsed:       "sql",
		},
		Vectors: []*agentpb.VectorChunk{
			{
				ChunkId:    "chunk-1",
				RawContent: "PostgreSQL handles vector similarity and lexical search reliably.",
				Embedding:  []float32{1, 0, 0, 0},
			},
		},
		Graph: &agentpb.GraphWrite{
			Nodes: []*agentpb.GraphNode{
				{NodeId: "n-alice", Label: "Person"},
				{NodeId: "n-pg", Label: "Database"},
			},
			Edges: []*agentpb.GraphEdge{
				{EdgeId: "e-1", SourceNodeId: "n-alice", TargetNodeId: "n-pg", RelationshipType: "USES"},
			},
		},
	}); err != nil {
		t.Fatalf("CommitMemory: %v", err)
	}

	qResp, err := memClient.QueryMemory(keyCtx, &agentpb.QueryMemoryRequest{
		ScopeId: "pg-agent-1",
		Log:     &agentpb.LogQuery{Limit: 5},
		Semantic: &agentpb.SemanticQuery{
			Embedding: []float32{1, 0, 0, 0},
			Limit:     5,
		},
		Graph: &agentpb.GraphQuery{
			Start: &agentpb.GraphNodeMatch{Label: "Person"},
			Steps: []*agentpb.GraphStep{
				{
					RelationshipType: "USES",
					Direction:        agentpb.GraphDirection_GRAPH_DIRECTION_OUTGOING,
					Node:             &agentpb.GraphNodeMatch{Label: "Database"},
				},
			},
			Limit: 5,
		},
	})
	if err != nil {
		t.Fatalf("QueryMemory: %v", err)
	}
	if len(qResp.GetLog().GetSteps()) != 1 || len(qResp.GetSemantic().GetMatches()) != 1 ||
		len(qResp.GetGraph().GetRows()) != 1 {
		t.Fatalf("QueryMemory counts: logs=%d sem=%d graph=%d, want 1/1/1",
			len(qResp.GetLog().GetSteps()), len(qResp.GetSemantic().GetMatches()),
			len(qResp.GetGraph().GetRows()))
	}

	// Text query without an embedder on PostgreSQL falls back to tsvector lexical search.
	lexResp, err := memClient.QueryMemory(keyCtx, &agentpb.QueryMemoryRequest{
		ScopeId: "pg-agent-1",
		Semantic: &agentpb.SemanticQuery{
			QueryText: "PostgreSQL lexical search",
			Limit:     5,
		},
	})
	if err != nil {
		t.Fatalf("QueryMemory(lexical fallback): %v", err)
	}
	if len(lexResp.GetSemantic().GetMatches()) != 1 || lexResp.GetSemantic().GetMatches()[0].GetChunkId() != "chunk-1" {
		t.Fatalf("QueryMemory(lexical fallback) matches = %+v, want [chunk-1]", lexResp.GetSemantic().GetMatches())
	}
	if m := lexResp.GetSemantic().GetMatches()[0]; len(m.GetChannels()) != 1 || m.GetChannels()[0] != agentpb.RetrievalChannel_RETRIEVAL_CHANNEL_LEXICAL {
		t.Fatalf("QueryMemory(lexical fallback) channels = %v, want [LEXICAL]", m.GetChannels())
	}

	// Explicit VECTOR_ONLY with query_text and no embedder is still refused.
	_, err = memClient.QueryMemory(keyCtx, &agentpb.QueryMemoryRequest{
		ScopeId: "pg-agent-1",
		Semantic: &agentpb.SemanticQuery{
			QueryText:     "PostgreSQL lexical search",
			RetrievalMode: agentpb.RetrievalMode_RETRIEVAL_MODE_VECTOR_ONLY,
			Limit:         5,
		},
	})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("QueryMemory(VECTOR_ONLY without embedder) code = %v (%v), want Unimplemented", status.Code(err), err)
	}

	// Physical as_of must be rejected with Unimplemented on PostgreSQL.
	_, err = memClient.QueryMemory(keyCtx, &agentpb.QueryMemoryRequest{
		ScopeId: "pg-agent-1",
		AsOf:    timestamppb.New(time.Now().Add(-time.Minute)),
		Log:     &agentpb.LogQuery{Limit: 1},
	})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("QueryMemory(as_of) code = %v (%v), want Unimplemented", status.Code(err), err)
	}

	delAgent, err := agentClient.DeleteAgent(keyCtx, &agentpb.DeleteAgentRequest{AgentInstanceId: "pg-agent-1"})
	if err != nil || delAgent.GetDeletedAt() == nil {
		t.Fatalf("DeleteAgent = (%v, %v)", delAgent, err)
	}

	// 5. DatasetService + SchemaService + DataService.
	dsClient := datastorepb.NewDatasetServiceClient(conn)
	if _, err := dsClient.CreateDataset(keyCtx, &datastorepb.CreateDatasetRequest{
		DatasetId:   "pg-ds-1",
		DisplayName: "PG Dataset One",
	}); err != nil {
		t.Fatalf("CreateDataset: %v", err)
	}

	schemaClient := datastorepb.NewSchemaServiceClient(conn)
	declResp, err := schemaClient.DeclareTables(userCtx, &datastorepb.DeclareTablesRequest{
		DatasetId: "pg-ds-1",
		Tables: []*datastorepb.TableDeclaration{
			{
				Name:       "items",
				PrimaryKey: []string{"item_id"},
				Columns: []*datastorepb.ColumnDeclaration{
					{Name: "item_id", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING},
					{Name: "qty", Type: datastorepb.ColumnType_COLUMN_TYPE_INT64},
					{Name: "emb", Type: datastorepb.ColumnType_COLUMN_TYPE_VECTOR, Vector: &datastorepb.VectorOptions{Dimensions: 4}, Nullable: true},
				},
				Indexes: []*datastorepb.IndexDeclaration{
					{Name: "by_qty", Columns: []string{"qty"}},
				},
			},
		},
	})
	if err != nil || len(declResp.GetTables()) != 1 || declResp.GetTables()[0].GetStatus() != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
		t.Fatalf("DeclareTables = (%v, %v)", declResp, err)
	}

	gotSchema, err := schemaClient.GetSchema(keyCtx, &datastorepb.GetSchemaRequest{DatasetId: "pg-ds-1"})
	if err != nil || len(gotSchema.GetTables()) != 1 {
		t.Fatalf("GetSchema = (%v, %v)", gotSchema, err)
	}

	dataClient := datastorepb.NewDataServiceClient(conn)
	commitReq := &datastorepb.CommitDataRequest{
		DatasetId:      "pg-ds-1",
		IdempotencyKey: "pg-commit-1",
		Operations: []*datastorepb.RowOperation{
			{
				Table: "items",
				Type:  datastorepb.OperationType_OPERATION_TYPE_INSERT,
				Row: &datastorepb.Row{
					Columns: map[string]*datastorepb.Value{
						"item_id": {Kind: &datastorepb.Value_StringValue{StringValue: "i-1"}},
						"qty":     {Kind: &datastorepb.Value_Int64Value{Int64Value: 42}},
						"emb":     {Kind: &datastorepb.Value_VectorValue{VectorValue: &datastorepb.VectorValue{Values: []float32{0, 1, 0, 0}}}},
					},
				},
			},
		},
	}
	if _, err := dataClient.CommitData(keyCtx, commitReq); err != nil {
		t.Fatalf("CommitData: %v", err)
	}
	if _, err := dataClient.CommitData(keyCtx, commitReq); err != nil {
		t.Fatalf("CommitData(idempotent replay): %v", err)
	}

	dataQ, err := dataClient.QueryData(keyCtx, &datastorepb.QueryDataRequest{
		DatasetId: "pg-ds-1",
		Relational: &datastorepb.RelationalQuery{
			Table:  "items",
			Select: []string{"item_id", "qty"},
			Where: []*datastorepb.Predicate{
				{
					Column:   "qty",
					Operator: datastorepb.Predicate_OPERATOR_GREATER_THAN_OR_EQUAL,
					Value:    &datastorepb.Value{Kind: &datastorepb.Value_Int64Value{Int64Value: 40}},
				},
			},
			Limit: 10,
		},
	})
	if err != nil || len(dataQ.GetRelational().GetRows()) != 1 || dataQ.GetRelational().GetRows()[0].GetColumns()["item_id"].GetStringValue() != "i-1" {
		t.Fatalf("QueryData = (%v, %v)", dataQ, err)
	}

	vecQ, err := dataClient.QueryData(keyCtx, &datastorepb.QueryDataRequest{
		DatasetId: "pg-ds-1",
		Vector: &datastorepb.VectorQuery{
			Table:     "items",
			Column:    "emb",
			Embedding: &datastorepb.VectorValue{Values: []float32{0, 1, 0, 0}},
			Select:    []string{"item_id"},
			Limit:     1,
		},
	})
	if err != nil || len(vecQ.GetVector().GetMatches()) != 1 || vecQ.GetVector().GetMatches()[0].GetRow().GetColumns()["item_id"].GetStringValue() != "i-1" {
		t.Fatalf("QueryData(vector) = (%v, %v)", vecQ, err)
	}

	// Physical staleness must be rejected with Unimplemented on PostgreSQL.
	_, err = dataClient.QueryData(keyCtx, &datastorepb.QueryDataRequest{
		DatasetId: "pg-ds-1",
		Staleness: &datastorepb.ReadStaleness{
			Mode: &datastorepb.ReadStaleness_MaxStaleness{
				MaxStaleness: durationpb.New(5 * time.Second),
			},
		},
		Relational: &datastorepb.RelationalQuery{Table: "items", Select: []string{"item_id"}, Limit: 1},
	})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("QueryData(staleness) code = %v (%v), want Unimplemented", status.Code(err), err)
	}

	if _, err := dsClient.DeleteDataset(userCtx, &datastorepb.DeleteDatasetRequest{DatasetId: "pg-ds-1"}); err != nil {
		t.Fatalf("DeleteDataset: %v", err)
	}

	// 6. ApprovalService: CreateApproval (as an approval-scoped API key) and SubmitApprovalDecision (as human via token).
	apprKeyResp, err := authClient.CreateApiKey(userCtx, &authpb.CreateApiKeyRequest{
		Label:          "pg-appr-key",
		Scopes:         []string{"approval.requests:create", "approval.requests:read"},
		AgentSelectors: []string{"*"},
	})
	if err != nil {
		t.Fatalf("CreateApiKey(approval): %v", err)
	}
	apprKeyCtx := bearerCtx(ctx, apprKeyResp.GetSecret())

	apprClient := approvalpb.NewApprovalServiceClient(conn)
	createdAppr, err := apprClient.CreateApproval(apprKeyCtx, &approvalpb.CreateApprovalRequest{
		RequestKey: "pg-appr-1",
		Title:      "Deploy PostgreSQL backend",
		Summary:    "Confirm cutover to PostgreSQL 16.",
		Approvers:  []*approvalpb.ApproverSpec{{Email: acc.Email}},
		Quorum:     approvalpb.Quorum_QUORUM_ANY_ONE,
		TtlSeconds: 3600,
	})
	if err != nil || createdAppr.GetApproval().GetApprovalId() == "" {
		t.Fatalf("CreateApproval = (%v, %v)", createdAppr, err)
	}
	msg, ok := capMail.Last()
	if !ok {
		t.Fatal("expected approval email to be sent")
	}
	const marker = "#t="
	idx := strings.Index(msg.Text, marker)
	if idx < 0 {
		t.Fatalf("approval email missing token link:\n%s", msg.Text)
	}
	tok := msg.Text[idx+len(marker):]
	if end := strings.IndexAny(tok, "\n \t"); end >= 0 {
		tok = tok[:end]
	}

	decResp, err := apprClient.SubmitApprovalDecision(userCtx, &approvalpb.SubmitApprovalDecisionRequest{
		Token:    tok,
		Decision: approvalpb.DecisionValue_DECISION_VALUE_APPROVE,
	})
	if err != nil || decResp.GetStatus() != approvalpb.ApprovalStatus_APPROVAL_STATUS_APPROVED {
		t.Fatalf("SubmitApprovalDecision = (%v, %v)", decResp, err)
	}

	// 7. Tier 1 agentgateway ext_authz gRPC check over PostgreSQL authstore + approvals.
	gwSrv, err := gateway.NewServer(gateway.Config{
		StripAuthHeaders:      true,
		StripAuthExcludePaths: []string{"/mcp"},
		Policy: gateway.PolicySet{
			DefaultEffect: gateway.EffectAllow,
			Rules: []gateway.Rule{
				{
					ID:              "approve-opus",
					Effect:          gateway.EffectAllow,
					Models:          []string{"*claude-opus*"},
					RequireApproval: true,
				},
			},
		},
		Signer:    signer,
		Keys:      bundle.Auth,
		Roles:     bundle.Auth,
		Approvals: bundle.Approvals,
	})
	if err != nil {
		t.Fatalf("gateway.NewServer: %v", err)
	}
	gwLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ext_authz listen: %v", err)
	}
	gwGS := grpc.NewServer()
	authv3.RegisterAuthorizationServer(gwGS, gwSrv)
	go func() { _ = gwGS.Serve(gwLis) }()
	t.Cleanup(gwGS.Stop)

	gwConn, err := grpc.NewClient(gwLis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("ext_authz dial: %v", err)
	}
	t.Cleanup(func() { _ = gwConn.Close() })
	gwClient := authv3.NewAuthorizationClient(gwConn)

	// Allowed model with the real PostgreSQL API key.
	gwOK, err := gwClient.Check(ctx, &authv3.CheckRequest{
		Attributes: &authv3.AttributeContext{
			Request: &authv3.AttributeContext_Request{
				Http: &authv3.AttributeContext_HttpRequest{
					Method:  "POST",
					Path:    "/v1/chat/completions",
					Headers: map[string]string{"authorization": "Bearer " + keyResp.GetSecret()},
					RawBody: []byte(`{"model":"anthropic.claude-sonnet-4"}`),
				},
			},
		},
	})
	if err != nil || gwOK.GetStatus().GetCode() != int32(codes.OK) {
		t.Fatalf("ext_authz Check(sonnet) = (%+v, %v), want OK", gwOK, err)
	}
	if gotOrg := gwOK.GetDynamicMetadata().GetFields()["org_id"].GetStringValue(); gotOrg != acc.ActiveEnterpriseID {
		t.Fatalf("ext_authz org_id = %q, want %q", gotOrg, acc.ActiveEnterpriseID)
	}

	// Approval-gated model denied without approval header, then allowed with the real approved PostgreSQL approval.
	gwDeny, err := gwClient.Check(ctx, &authv3.CheckRequest{
		Attributes: &authv3.AttributeContext{
			Request: &authv3.AttributeContext_Request{
				Http: &authv3.AttributeContext_HttpRequest{
					Method:  "POST",
					Path:    "/v1/chat/completions",
					Headers: map[string]string{"authorization": "Bearer " + keyResp.GetSecret()},
					RawBody: []byte(`{"model":"anthropic.claude-opus-4"}`),
				},
			},
		},
	})
	if err != nil || gwDeny.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Forbidden {
		t.Fatalf("ext_authz Check(opus without approval) = (%+v, %v), want 403", gwDeny, err)
	}
	gwApproved, err := gwClient.Check(ctx, &authv3.CheckRequest{
		Attributes: &authv3.AttributeContext{
			Request: &authv3.AttributeContext_Request{
				Http: &authv3.AttributeContext_HttpRequest{
					Method: "POST",
					Path:   "/v1/chat/completions",
					Headers: map[string]string{
						"authorization":          "Bearer " + keyResp.GetSecret(),
						gateway.HeaderApprovalID: createdAppr.GetApproval().GetApprovalId(),
					},
					RawBody: []byte(`{"model":"anthropic.claude-opus-4"}`),
				},
			},
		},
	})
	if err != nil || gwApproved.GetStatus().GetCode() != int32(codes.OK) {
		t.Fatalf("ext_authz Check(opus with approval) = (%+v, %v), want OK", gwApproved, err)
	}

	// 8. Background TTL sweeper executes (on leader) and shuts down cleanly.
	appdata.IsLeader.Store(1)
	sweepCtx, cancelSweep := context.WithCancel(ctx)
	doneSweep := make(chan error, 1)
	go runTTLSweeper(sweepCtx, appdata, 10*time.Millisecond, doneSweep)
	time.Sleep(35 * time.Millisecond)
	cancelSweep()
	select {
	case err := <-doneSweep:
		if err != nil {
			t.Fatalf("runTTLSweeper: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runTTLSweeper did not exit after context cancellation")
	}
}
