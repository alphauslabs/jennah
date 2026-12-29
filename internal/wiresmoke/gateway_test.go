package wiresmoke

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/pkg/otlphttp"
	"github.com/alphauslabs/jennah/pkg/token"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestParseGatewayGRPCTarget(t *testing.T) {
	tests := []struct {
		raw     string
		want    string
		wantTLS bool
		wantErr bool
	}{
		{raw: "https://jennah-gw.alphaus.cloud", want: "jennah-gw.alphaus.cloud:443", wantTLS: true},
		{raw: "https://jennah-gw.alphaus.cloud:8443", want: "jennah-gw.alphaus.cloud:8443", wantTLS: true},
		{raw: "http://127.0.0.1:8085", want: "127.0.0.1:8085", wantTLS: false},
		{raw: "http://gateway.local", want: "gateway.local:80", wantTLS: false},
		{raw: "127.0.0.1:8085", want: "127.0.0.1:8085", wantTLS: false},
		{raw: "", wantErr: true},
		{raw: "ftp://example.com", wantErr: true},
		{raw: "https://", wantErr: true},
		{raw: "not-a-host-port", wantErr: true},
	}
	for _, tc := range tests {
		got, gotTLS, err := parseGatewayGRPCTarget(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseGatewayGRPCTarget(%q) = (%q, %v, nil), want error", tc.raw, got, gotTLS)
			}
			continue
		}
		if err != nil {
			t.Errorf("parseGatewayGRPCTarget(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if got != tc.want || gotTLS != tc.wantTLS {
			t.Errorf("parseGatewayGRPCTarget(%q) = (%q, %v), want (%q, %v)", tc.raw, got, gotTLS, tc.want, tc.wantTLS)
		}
	}
}

type fakeGatewayTokenRecord struct {
	tok *gatewaypb.GatewayToken
	raw string
}

type fakeGatewayEnv struct {
	mu           sync.Mutex
	enabled      bool
	otlpEnabled  bool
	controlPlane string
	otlpHTTP     string

	policies map[string]*gatewaypb.GatewayPolicy
	budgets  map[string]*gatewaypb.GatewayBudget
	prices   map[string]*gatewaypb.GatewayPrice
	history  []*gatewaypb.GatewayPriceChange
	tokens   map[string]*fakeGatewayTokenRecord
	byRaw    map[string]*fakeGatewayTokenRecord
	apiKeys  map[string]string // secret -> keyID
	nextID   int
	authv3.UnimplementedAuthorizationServer
	coltracepb.UnimplementedTraceServiceServer
}

func newFakeGatewayEnv() *fakeGatewayEnv {
	return &fakeGatewayEnv{
		enabled:     true,
		otlpEnabled: true,
		policies:    map[string]*gatewaypb.GatewayPolicy{},
		budgets:     map[string]*gatewaypb.GatewayBudget{},
		prices:      map[string]*gatewaypb.GatewayPrice{},
		tokens:      map[string]*fakeGatewayTokenRecord{},
		byRaw:       map[string]*fakeGatewayTokenRecord{},
		apiKeys:     map[string]string{},
	}
}

func (f *fakeGatewayEnv) lookupGatewaySecret(ctx context.Context) (*fakeGatewayTokenRecord, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	vals := md.Get(otlphttp.HeaderGatewaySecret)
	if len(vals) == 0 || vals[0] == "" {
		return nil, status.Error(codes.Unauthenticated, "missing gateway secret")
	}
	f.mu.Lock()
	rec := f.byRaw[vals[0]]
	f.mu.Unlock()
	if rec == nil || rec.tok.GetRevokedAt() != nil {
		return nil, status.Error(codes.Unauthenticated, "invalid gateway token")
	}
	return rec, nil
}

func (f *fakeGatewayEnv) Check(ctx context.Context, req *authv3.CheckRequest) (*authv3.CheckResponse, error) {
	rec, err := f.lookupGatewaySecret(ctx)
	if err != nil {
		return nil, err
	}
	if rec.tok.GetKind() == gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_OTLP {
		return nil, status.Error(codes.PermissionDenied, "OTLP-only tokens cannot authorize inline gateway requests")
	}
	headers := req.GetAttributes().GetRequest().GetHttp().GetHeaders()
	if headers["authorization"] == "" && headers["x-api-key"] == "" {
		return &authv3.CheckResponse{
			Status: &rpcstatus.Status{Code: int32(codes.Unauthenticated), Message: "Missing bearer token or API key."},
			HttpResponse: &authv3.CheckResponse_DeniedResponse{
				DeniedResponse: &authv3.DeniedHttpResponse{
					Status: &typev3.HttpStatus{Code: typev3.StatusCode_Unauthorized},
				},
			},
		}, nil
	}
	return &authv3.CheckResponse{Status: &rpcstatus.Status{Code: int32(codes.OK)}}, nil
}

func (f *fakeGatewayEnv) Export(ctx context.Context, _ *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	if _, err := f.lookupGatewaySecret(ctx); err != nil {
		return nil, err
	}
	return &coltracepb.ExportTraceServiceResponse{}, nil
}

func (f *fakeGatewayEnv) activeTokenCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, rec := range f.tokens {
		if rec.tok.GetRevokedAt() == nil {
			n++
		}
	}
	return n
}

func (f *fakeGatewayEnv) activeAPIKeyCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.apiKeys)
}

func (f *fakeGatewayEnv) start(t *testing.T) (httpURL, grpcAddr string) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen gRPC: %v", err)
	}
	gs := grpc.NewServer()
	authv3.RegisterAuthorizationServer(gs, f)
	coltracepb.RegisterTraceServiceServer(gs, f)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	grpcAddr = lis.Addr().String()
	f.controlPlane = "http://" + grpcAddr

	srv := httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	t.Cleanup(srv.Close)
	f.otlpHTTP = srv.URL
	return srv.URL, grpcAddr
}

func writeProtoJSON(w http.ResponseWriter, code int, msg proto.Message) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	b, _ := protojson.Marshal(msg)
	_, _ = w.Write(b)
}

func readProtoJSON(r *http.Request, msg proto.Message) error {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	return (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, msg)
}

func (f *fakeGatewayEnv) serveHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch path {
	case OTLPTracesPath, OTLPLogsPath, OTLPMetricsPath:
		f.serveOTLP(w, r)
		return
	}

	authHdr := r.Header.Get("Authorization")
	if !strings.HasPrefix(authHdr, "Bearer ") {
		http.Error(w, `{"message":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	bearer := strings.TrimPrefix(authHdr, "Bearer ")
	isDelegated := strings.HasPrefix(bearer, APIKeyPrefix)

	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case path == GatewayStatusPath && r.Method == http.MethodGet:
		var gwCount, otlpCount int32
		for _, rec := range f.tokens {
			if rec.tok.GetRevokedAt() != nil {
				continue
			}
			if rec.tok.GetKind() == gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_OTLP {
				otlpCount++
			} else {
				gwCount++
			}
		}
		writeProtoJSON(w, http.StatusOK, &gatewaypb.GetGatewayStatusResponse{
			Enabled:              f.enabled,
			OtlpEnabled:          f.otlpEnabled,
			DefaultEffect:        gatewaypb.GatewayEffect_GATEWAY_EFFECT_ALLOW,
			ControlPlaneEndpoint: f.controlPlane,
			OtlpHttpEndpoint:     f.otlpHTTP,
			EventRetentionDays:   90,
			ActiveGatewayTokens:  gwCount,
			ActiveOtlpTokens:     otlpCount,
		})
	case path == GatewayPoliciesPath && r.Method == http.MethodGet:
		var out []*gatewaypb.GatewayPolicy
		for _, p := range f.policies {
			out = append(out, p)
		}
		writeProtoJSON(w, http.StatusOK, &gatewaypb.ListGatewayPoliciesResponse{Policies: out})
	case strings.HasPrefix(path, GatewayPoliciesPath+"/") && r.Method == http.MethodPut:
		if isDelegated {
			http.Error(w, `{"message":"Delegated credentials cannot modify gateway policies."}`, http.StatusForbidden)
			return
		}
		id := strings.TrimPrefix(path, GatewayPoliciesPath+"/")
		var req gatewaypb.UpsertGatewayPolicyRequest
		if err := readProtoJSON(r, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		pol := &gatewaypb.GatewayPolicy{
			PolicyId:    id,
			Priority:    req.GetPriority(),
			Enabled:     req.GetEnabled(),
			Effect:      req.GetEffect(),
			Description: req.GetDescription(),
			KeyIds:      req.GetKeyIds(),
		}
		f.policies[id] = pol
		writeProtoJSON(w, http.StatusOK, &gatewaypb.UpsertGatewayPolicyResponse{Policy: pol})
	case strings.HasPrefix(path, GatewayPoliciesPath+"/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(path, GatewayPoliciesPath+"/")
		_, ok := f.policies[id]
		delete(f.policies, id)
		writeProtoJSON(w, http.StatusOK, &gatewaypb.DeleteGatewayPolicyResponse{Deleted: ok})

	case path == GatewayBudgetsPath && r.Method == http.MethodGet:
		var out []*gatewaypb.GatewayBudget
		for _, b := range f.budgets {
			out = append(out, b)
		}
		writeProtoJSON(w, http.StatusOK, &gatewaypb.ListGatewayBudgetsResponse{Budgets: out})
	case strings.HasPrefix(path, GatewayBudgetsPath+"/") && r.Method == http.MethodPut:
		id := strings.TrimPrefix(path, GatewayBudgetsPath+"/")
		var req gatewaypb.UpsertGatewayBudgetRequest
		if err := readProtoJSON(r, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		b := &gatewaypb.GatewayBudget{
			BudgetId:     id,
			ScopeKind:    req.GetScopeKind(),
			ScopeId:      req.GetScopeId(),
			Period:       req.GetPeriod(),
			MaxTokens:    req.GetMaxTokens(),
			MaxUsdMicros: req.GetMaxUsdMicros(),
			Enabled:      req.GetEnabled(),
		}
		f.budgets[id] = b
		writeProtoJSON(w, http.StatusOK, &gatewaypb.UpsertGatewayBudgetResponse{Budget: b})
	case strings.HasPrefix(path, GatewayBudgetsPath+"/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(path, GatewayBudgetsPath+"/")
		_, ok := f.budgets[id]
		delete(f.budgets, id)
		writeProtoJSON(w, http.StatusOK, &gatewaypb.DeleteGatewayBudgetResponse{Deleted: ok})

	case path == GatewayPricesPath && r.Method == http.MethodGet:
		var out []*gatewaypb.GatewayPrice
		for _, p := range f.prices {
			out = append(out, p)
		}
		resp := &gatewaypb.ListGatewayPricesResponse{Prices: out}
		if r.URL.Query().Get("includeHistory") == "true" {
			resp.History = f.history
		}
		writeProtoJSON(w, http.StatusOK, resp)
	case path == GatewayPricesPath && r.Method == http.MethodPut:
		var req gatewaypb.SetGatewayPriceRequest
		if err := readProtoJSON(r, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		pat := strings.ToLower(req.GetPattern())
		p := &gatewaypb.GatewayPrice{Pattern: pat, Terms: req.GetTerms()}
		f.prices[pat] = p
		f.history = append(f.history, &gatewaypb.GatewayPriceChange{
			ChangeId: fmt.Sprintf("chg-%d", len(f.history)+1),
			Pattern:  pat,
			After:    req.GetTerms(),
		})
		writeProtoJSON(w, http.StatusOK, &gatewaypb.SetGatewayPriceResponse{Price: p})
	case path == GatewayPricesPath && r.Method == http.MethodDelete:
		pat := strings.ToLower(r.URL.Query().Get("pattern"))
		_, ok := f.prices[pat]
		delete(f.prices, pat)
		writeProtoJSON(w, http.StatusOK, &gatewaypb.DeleteGatewayPriceResponse{Deleted: ok})
	case path == GatewayPricesPath+":resolve" && r.Method == http.MethodGet:
		model := strings.ToLower(r.URL.Query().Get("model"))
		if p, ok := f.prices[model]; ok {
			writeProtoJSON(w, http.StatusOK, &gatewaypb.ResolveGatewayPriceResponse{
				Priced:  true,
				Source:  gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_ENTERPRISE,
				Pattern: p.GetPattern(),
				Terms:   p.GetTerms(),
			})
			return
		}
		if model == knownBuiltInModel {
			writeProtoJSON(w, http.StatusOK, &gatewaypb.ResolveGatewayPriceResponse{
				Priced:  true,
				Source:  gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_BUILT_IN,
				Pattern: model,
				Terms: &gatewaypb.GatewayPriceTerms{
					Rates: &gatewaypb.GatewayPriceRates{
						InputMicrosPerMillion:  int64Ptr(3_000_000),
						OutputMicrosPerMillion: int64Ptr(15_000_000),
					},
				},
			})
			return
		}
		writeProtoJSON(w, http.StatusOK, &gatewaypb.ResolveGatewayPriceResponse{})

	case path == GatewayTokensPath && r.Method == http.MethodPost:
		var req gatewaypb.CreateGatewayTokenRequest
		if err := readProtoJSON(r, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.nextID++
		id := fmt.Sprintf("tok-%d", f.nextID)
		raw := fmt.Sprintf("%sfake-%04d", token.GatewayTokenPrefix, f.nextID)
		kind := req.GetKind()
		if kind == gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_UNSPECIFIED {
			kind = gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_GATEWAY
		}
		tok := &gatewaypb.GatewayToken{
			TokenId:   id,
			Name:      req.GetName(),
			Last4:     raw[len(raw)-4:],
			Kind:      kind,
			CreatedAt: timestamppb.Now(),
		}
		rec := &fakeGatewayTokenRecord{tok: tok, raw: raw}
		f.tokens[id] = rec
		f.byRaw[raw] = rec
		writeProtoJSON(w, http.StatusOK, &gatewaypb.CreateGatewayTokenResponse{Token: tok, RawToken: raw})
	case path == GatewayTokensPath && r.Method == http.MethodGet:
		includeRevoked := r.URL.Query().Get("includeRevoked") == "true"
		var out []*gatewaypb.GatewayToken
		for _, rec := range f.tokens {
			if !includeRevoked && rec.tok.GetRevokedAt() != nil {
				continue
			}
			out = append(out, rec.tok)
		}
		writeProtoJSON(w, http.StatusOK, &gatewaypb.ListGatewayTokensResponse{Tokens: out})
	case strings.HasPrefix(path, GatewayTokensPath+"/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(path, GatewayTokensPath+"/")
		rec := f.tokens[id]
		if rec == nil || rec.tok.GetRevokedAt() != nil {
			writeProtoJSON(w, http.StatusOK, &gatewaypb.RevokeGatewayTokenResponse{Revoked: false})
			return
		}
		rec.tok.RevokedAt = timestamppb.Now()
		writeProtoJSON(w, http.StatusOK, &gatewaypb.RevokeGatewayTokenResponse{Revoked: true})

	case path == GatewayEventsPath && r.Method == http.MethodGet:
		writeProtoJSON(w, http.StatusOK, &gatewaypb.ListGatewayEventsResponse{})
	case path == GatewayUsagePath && r.Method == http.MethodGet:
		writeProtoJSON(w, http.StatusOK, &gatewaypb.GetGatewayUsageResponse{})
	case path == GatewayUsageSeriesPath && r.Method == http.MethodGet:
		gran := gatewaypb.GatewayUsageGranularity_GATEWAY_USAGE_GRANULARITY_DAILY
		if r.URL.Query().Get("granularity") == "GATEWAY_USAGE_GRANULARITY_MONTHLY" {
			gran = gatewaypb.GatewayUsageGranularity_GATEWAY_USAGE_GRANULARITY_MONTHLY
		}
		writeProtoJSON(w, http.StatusOK, &gatewaypb.GetGatewayUsageSeriesResponse{Granularity: gran})

	case path == ApiKeysPath && r.Method == http.MethodPost:
		f.nextID++
		id := fmt.Sprintf("key-%d", f.nextID)
		secret := fmt.Sprintf("%sfake-%d", APIKeyPrefix, f.nextID)
		f.apiKeys[secret] = id
		writeProtoJSON(w, http.StatusOK, &authpb.CreateApiKeyResponse{
			Key:    &authpb.ApiKey{KeyId: id},
			Secret: secret,
		})
	case strings.HasPrefix(path, ApiKeysPath+"/") && strings.HasSuffix(path, ":revoke") && r.Method == http.MethodPost:
		id := strings.TrimSuffix(strings.TrimPrefix(path, ApiKeysPath+"/"), ":revoke")
		for secret, kid := range f.apiKeys {
			if kid == id {
				delete(f.apiKeys, secret)
			}
		}
		writeProtoJSON(w, http.StatusOK, &authpb.RevokeApiKeyResponse{})
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeGatewayEnv) serveOTLP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	authHdr := r.Header.Get("Authorization")
	if !strings.HasPrefix(authHdr, "Bearer ") {
		http.Error(w, "missing bearer token", http.StatusUnauthorized)
		return
	}
	tok := strings.TrimPrefix(authHdr, "Bearer ")
	f.mu.Lock()
	rec := f.byRaw[tok]
	f.mu.Unlock()
	if rec == nil || rec.tok.GetRevokedAt() != nil {
		http.Error(w, "invalid gateway token", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if r.Header.Get("Content-Encoding") == "gzip" {
		gz, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer gz.Close()
		body, err = io.ReadAll(gz)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	if len(body) == 0 && r.Header.Get("Content-Type") == "application/json" {
		http.Error(w, "empty json body", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", r.Header.Get("Content-Type"))
	w.WriteHeader(http.StatusOK)
	if r.Header.Get("Content-Type") == "application/x-protobuf" {
		out, _ := proto.Marshal(&coltracepb.ExportTraceServiceResponse{})
		_, _ = w.Write(out)
		return
	}
	_, _ = w.Write([]byte("{}"))
}

func TestGatewayCategoryRunsEndToEnd(t *testing.T) {
	fake := newFakeGatewayEnv()
	httpURL, _ := fake.start(t)
	SetProgressWriter(io.Discard)
	defer SetProgressWriter(defaultProgressWriter())

	summary, err := Run(context.Background(), Config{
		Endpoint: httpURL,
		Token:    "jwt-test-token",
	}, []Category{CategoryGateway})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary.Passed != 8 || summary.Failed != 0 || summary.Skipped != 0 || len(summary.Leftovers) != 0 {
		t.Fatalf("unexpected summary: passed=%d failed=%d skipped=%d leftovers=%v results=%+v",
			summary.Passed, summary.Failed, summary.Skipped, summary.Leftovers, summary.Results)
	}
	if got := fake.activeTokenCount(); got != 0 {
		t.Fatalf("expected 0 active gateway tokens left behind, got %d", got)
	}
	if got := fake.activeAPIKeyCount(); got != 0 {
		t.Fatalf("expected 0 active API keys left behind, got %d", got)
	}
}

func TestGatewayCategorySkipsWhenDisabled(t *testing.T) {
	fake := newFakeGatewayEnv()
	fake.enabled = false
	fake.otlpEnabled = false
	httpURL, _ := fake.start(t)
	SetProgressWriter(io.Discard)
	defer SetProgressWriter(defaultProgressWriter())

	summary, err := Run(context.Background(), Config{
		Endpoint: httpURL,
		Token:    "jwt-test-token",
	}, []Category{CategoryGateway})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary.Passed != 1 || summary.Skipped != 7 || summary.Failed != 0 || summary.ExitCode() != 0 {
		t.Fatalf("unexpected summary when disabled: passed=%d skipped=%d failed=%d exit=%d results=%+v",
			summary.Passed, summary.Skipped, summary.Failed, summary.ExitCode(), summary.Results)
	}
}

func TestGatewayCategoryWithAPIKeySkipsWrites(t *testing.T) {
	fake := newFakeGatewayEnv()
	httpURL, _ := fake.start(t)
	SetProgressWriter(io.Discard)
	defer SetProgressWriter(defaultProgressWriter())

	summary, err := Run(context.Background(), Config{
		Endpoint: httpURL,
		Token:    APIKeyPrefix + "caller",
	}, []Category{CategoryGateway})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary.Passed != 2 || summary.Skipped != 6 || summary.Failed != 0 || summary.ExitCode() != 0 {
		t.Fatalf("unexpected summary with API key: passed=%d skipped=%d failed=%d exit=%d results=%+v",
			summary.Passed, summary.Skipped, summary.Failed, summary.ExitCode(), summary.Results)
	}
}

func TestGatewayTokenRevocationAlwaysRunsUnderKeep(t *testing.T) {
	fake := newFakeGatewayEnv()
	httpURL, _ := fake.start(t)
	SetProgressWriter(io.Discard)
	defer SetProgressWriter(defaultProgressWriter())

	env := NewEnv(Config{
		Endpoint: httpURL,
		Token:    "jwt-test-token",
		Keep:     true,
	})
	tok, err := mintGatewayToken(context.Background(), env, gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_GATEWAY, "keep-check")
	if err != nil {
		t.Fatalf("mintGatewayToken: %v", err)
	}
	if tok.tok.GetTokenId() == "" || fake.activeTokenCount() != 1 {
		t.Fatalf("expected 1 active token before drain, got %d", fake.activeTokenCount())
	}
	leftovers := drain(env, &env.caseCleanups)
	if len(leftovers) != 0 {
		t.Fatalf("unexpected leftovers: %v", leftovers)
	}
	if got := fake.activeTokenCount(); got != 0 {
		t.Fatalf("expected DeferAlways to revoke gateway token even with --keep, got %d active", got)
	}
}
