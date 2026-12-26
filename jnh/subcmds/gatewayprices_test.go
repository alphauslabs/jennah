package subcmds

import (
	"context"
	"net"
	"net/http/httptest"
	"strings"
	"testing"

	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/internal/pgtest"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/jennah/services"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/alphauslabs/jennah/pkg/authctx"
	gwpg "github.com/alphauslabs/jennah/pkg/gatewaystore/postgres"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func TestGatewayPricesSetRequest(t *testing.T) {
	answers := map[string]string{"PUT /v1/gateway/prices": `{"price":{"pattern":"m"}}`}
	for _, tc := range []struct{ args, want string }{
		{"m --input-usd 1.80 --output-usd 14.4", `{"pattern":"m","terms":{"rates":{"inputMicrosPerMillion":"1800000","outputMicrosPerMillion":"14400000"}}}`},
		{"a/*-x --input-usd 0 --output-usd 0", `{"pattern":"a/*-x","terms":{"rates":{"inputMicrosPerMillion":"0","outputMicrosPerMillion":"0"}}}`},
		{"m --input-usd 2 --output-usd 12 --cached-input-usd 0.0825 --cache-write-input-usd 2.5 --long-above 200000 --long-input-usd 4 --long-output-usd 18 --long-cached-input-usd 0.4 --long-cache-write-input-usd 5",
			`{"pattern":"m","terms":{"rates":{"inputMicrosPerMillion":"2000000","outputMicrosPerMillion":"12000000","cachedInputMicrosPerMillion":"82500","cacheWriteInputMicrosPerMillion":"2500000"},` +
				`"longContextRates":{"inputMicrosPerMillion":"4000000","outputMicrosPerMillion":"18000000","cachedInputMicrosPerMillion":"400000","cacheWriteInputMicrosPerMillion":"5000000"},"longContextAboveTokens":"200000"}}`},
	} {
		_, _, calls, err := gatewayCall(t, "", "", answers, append([]string{"prices", "set"}, strings.Fields(tc.args)...)...)
		if err != nil || len(calls) != 1 || calls[0] != "PUT /v1/gateway/prices "+tc.want {
			t.Errorf("set %s\n got %v, %v\nwant %s", tc.args, calls, err, tc.want)
		}
	}
	// Each of these is refused before anything is sent.
	for _, args := range []string{
		"m --input-usd 1", "m --output-usd 1", "m --input-usd -1 --output-usd 1", "m --input-usd NaN --output-usd 1", "m --input-usd 1 --output-usd 1001",
		"m --input-usd 1 --output-usd 1 --cached-input-usd 0", "m --input-usd 1 --output-usd 1 --cache-write-input-usd 0", "m --input-usd 1 --output-usd 1 --cached-input-usd 0.0000001", "m --input-usd 1 --output-usd 1 --long-input-usd 2 --long-output-usd 2",
		"m --input-usd 1 --output-usd 1 --long-above 100 --long-input-usd 2", "m --input-usd 1 --output-usd 1 --long-above 100 --long-input-usd 2 --long-output-usd Inf",
	} {
		if _, _, calls, err := gatewayCall(t, "", "", answers, append([]string{"prices", "set"}, strings.Fields(args)...)...); err == nil || len(calls) != 0 {
			t.Errorf("set %s = %v, %v, want a local error", args, calls, err)
		}
	}
	params.DryRun = true
	defer func() { params.DryRun = false }()
	if out, _, calls, _ := gatewayCall(t, "", "", answers, "prices", "delete", "a/*"); len(calls) != 0 || !strings.Contains(out, "/v1/gateway/prices?pattern=a%2F%2A") {
		t.Errorf("dry-run delete = %q, %v", out, calls)
	}
}

// TestGatewayPricesEndToEnd runs the commands against the real service behind
// the real HTTP API, because patterns carry '*' and '/' through a URL.
func TestGatewayPricesEndToEnd(t *testing.T) {
	ctx := context.Background()
	appdata := &app.Data{
		Config:       app.Config{Gateway: &app.GatewayConfig{Enabled: true, ModelPricing: []app.GatewayModelPriceConfig{{Pattern: "server-model", InputMicrosPer1M: 50_000}}}},
		GatewayStore: gwpg.New(pgtest.Open(t, gwpg.ControlPlaneDDL...)),
	}
	srv := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
		return h(authctx.With(ctx, &authctx.Identity{UserID: "u-admin", EnterpriseID: "ent-1"}), req)
	}))
	gatewaypb.RegisterGatewayServiceServer(srv, services.NewGateway(ctx, appdata))
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	mux := runtime.NewServeMux()
	if err := gatewaypb.RegisterGatewayServiceHandler(ctx, mux, conn); err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(mux)
	t.Cleanup(httpSrv.Close)

	for _, step := range []struct {
		args string
		want []string // joined by any amount of space
	}{
		{"list", []string{"No prices set"}},
		{"history", []string{"No price changes recorded"}},
		{"check gpt-6.2-sol", []string{"built-in list price", "$2.00"}},
		{"check server-model", []string{"server configuration", "$0.05"}},
		{"check acme/llm-7", []string{"acme/llm-7 has no price", "jnh gateway prices set acme/llm-7"}},
		{"set Acme/LLM-* --input-usd 0.1 --output-usd 0.0825", []string{"acme/llm-*", "$0.10", "$0.0825", "u-admin"}},
		{"check acme/llm-7", []string{"enterprise", "acme/llm-*", "$0.0825"}},
		{"set gpt-6.2-sol --input-usd 1.8 --output-usd 10 --long-above 1000 --long-input-usd 3 --long-output-usd 11", []string{"$1.80", "$3.00 / $11.00 above 1000"}},
		{"check gpt-6.2-sol-2026-12-01", []string{"enterprise", "$1.80", "$2.00 /"}},
		{"list", []string{"acme/llm-*", "gpt-6.2-sol", "USD per 1M tokens"}},
		{"delete Acme/LLM-*", []string{"Deleted the price of Acme/LLM-*"}},
		{"delete acme/llm-*", []string{"no price for acme/llm-*"}},
		{"history", []string{"$0.10 / $0.0825", "- ", "$1.80 / $10.00 ($3.00 / $11.00 above 1000)", "u-admin"}},
	} {
		out, _, err := gatewayRun(t, httpSrv.URL, "", "", append([]string{"prices"}, strings.Fields(step.args)...)...)
		if err != nil {
			t.Fatalf("%s: %v", step.args, err)
		}
		for _, want := range step.want {
			if !strings.Contains(out, want) {
				t.Errorf("%s: output lacks %q:\n%s", step.args, want, out)
			}
		}
	}
	if out, _, err := gatewayRun(t, httpSrv.URL, "", FormatName, "prices", "list"); err != nil || strings.TrimSpace(out) != "gpt-6.2-sol" {
		t.Errorf("list -o name = %q, %v", out, err)
	}
	// Refusals from the platform reach the user.
	if _, _, err := gatewayRun(t, httpSrv.URL, "", "", "prices", "set", "**", "--input-usd", "1", "--output-usd", "1"); err == nil || !strings.Contains(err.Error(), "letter or digit") {
		t.Errorf("set ** = %v", err)
	}
}
