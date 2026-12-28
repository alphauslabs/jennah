package main

import (
	"context"
	"errors"
	goflag "flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/golang/glog"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	// Register google.rpc.ErrorInfo (and the other standard error details) in this
	// binary's global proto type registry. The gRPC handlers attach an ErrorInfo
	// detail to machine-readable rejections (e.g. trial expiry); without this
	// import the type URL is unresolvable here, so
	// grpc-gateway's error handler cannot protojson-marshal the status Any and
	// falls back to {"code":13,"message":"failed to marshal error message"},
	// dropping the real code/message/detail. Blank import: linked for its
	// registration init() only.
	_ "google.golang.org/genproto/googleapis/rpc/errdetails"
)

var (
	listenAddr          = goflag.String("listen", ":8090", "Address for the HTTP/JSON gateway to listen on")
	grpcEndpoint        = goflag.String("grpc-endpoint", "127.0.0.1:8080", "Target jennah gRPC server")
	corsOrigins         = goflag.String("cors-origins", "", "Comma-separated exact origins allowed to call the API from a browser (e.g. https://app.example.com). Loopback origins are always allowed for local dev.")
	publicBaseURL       = goflag.String("public-base-url", "", "Public origin of the proxy (e.g. https://jennah.example.com), used to build absolute device-login redirect URIs and OAuth metadata URLs. Falls back to https://<request-host> (or http:// for plain-HTTP loopback) when empty.")
	consoleBaseURL      = goflag.String("console-base-url", "", "Public origin of the Web Console (e.g. https://app.example.com). When set, enables MCP OAuth 2.1 discovery and /oauth/* endpoints on jennah-proxy.")
	otlpEndpoint        = goflag.String("otlp-endpoint", "", "Target jennah OTLP/gRPC server (for example, 127.0.0.1:8085) for POST /v1/traces, /v1/logs, and /v1/metrics. Unset returns HTTP 501.")
	enableManagedAgents = goflag.Bool("enable-managed-agents", defaultEnableManagedAgents == "true", "Publish Enterprise managed-agents MCP tools (list_managed_agents and describe_managed_agent) on /mcp")
)

func main() {
	log.SetOutput(os.Stdout)
	goflag.Set("logtostderr", "true")
	goflag.Parse() // for glog flags
	defer glog.Flush()

	if err := run(); err != nil {
		glog.Fatalf("jennah-proxy failed: %v", err)
	}
}

func run() error {
	glog.Infof("running jennah-proxy %v (%v)", proxyVersion, time.Now().Format(time.RFC3339))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		sigch := make(chan os.Signal, 1)
		signal.Notify(sigch, syscall.SIGINT, syscall.SIGTERM)
		glog.Infof("signal: %v", <-sigch)
		cancel()
	}()

	// One gRPC conn to the backend, shared by the generated gateway and the
	// hand-written /auth/* handlers (which need a typed AuthServiceClient).
	opts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	conn, err := grpc.NewClient(*grpcEndpoint, opts...)
	if err != nil {
		return err
	}
	defer conn.Close()

	// Translate incoming HTTP/JSON requests into gRPC calls against the backend.
	gwMux := runtime.NewServeMux()
	if err := authpb.RegisterAuthServiceHandler(ctx, gwMux, conn); err != nil {
		return err
	}
	if err := authpb.RegisterOAuthServiceHandler(ctx, gwMux, conn); err != nil {
		return err
	}
	// Agent-workspace REST routes (/v1/agents*): pure gateway routes, so they
	// fall through the root mux to gwMux; no hand-written proxy handler needed.
	if err := agentpb.RegisterAgentServiceHandler(ctx, gwMux, conn); err != nil {
		return err
	}
	// Memory-scope lifecycle REST routes (/v1/scopes*): the general form of the
	// agent routes above, serving both scope kinds. Pure gateway routes too.
	if err := agentpb.RegisterScopeServiceHandler(ctx, gwMux, conn); err != nil {
		return err
	}
	// Agent memory REST routes (/v1/agents/{id}/memory:commit, :query and
	// :inspect): also pure gateway routes served by MemoryService on the backend.
	// Each of these RPCs carries a second binding under /v1/scopes/{id}/..., which
	// this one registration covers: the mirror is another path on the same method,
	// not another service.
	if err := agentpb.RegisterMemoryServiceHandler(ctx, gwMux, conn); err != nil {
		return err
	}
	// Placement topology (/v1/locations), replacing the retired /v1/regions. Public
	// discovery: it carries no tenant data and a pre-login picker needs it before any
	// resource exists to authorize against.
	if err := platformpb.RegisterPlatformServiceHandler(ctx, gwMux, conn); err != nil {
		return err
	}
	// Billing REST routes (/v1/billing, /v1/billing/aws:bind): authenticated
	// gateway routes the console consumes. Registered UNCONDITIONALLY, unlike the
	// public registration route below — a backend without billing configured
	// answers Unimplemented (501), whereas an unregistered handler would 404, and
	// "route does not exist" is the least legible way for a missing config flag to
	// present itself.
	if err := billingpb.RegisterBillingServiceHandler(ctx, gwMux, conn); err != nil {
		return err
	}
	// Application-datastore REST routes (add-app-datastore): dataset lifecycle
	// (/v1/datasets*), the schema catalog (/v1/datasets/{id}/schema*), and the row
	// transport (/v1/datasets/{id}/data:commit, :query). Pure gateway routes, and
	// registered unconditionally for the same reason billing is — an unimplemented
	// handler answering 501 is a far more legible failure than a 404 route.
	if err := datastorepb.RegisterDatasetServiceHandler(ctx, gwMux, conn); err != nil {
		return err
	}
	if err := datastorepb.RegisterSchemaServiceHandler(ctx, gwMux, conn); err != nil {
		return err
	}
	if err := datastorepb.RegisterDataServiceHandler(ctx, gwMux, conn); err != nil {
		return err
	}
	// Human-approval REST routes (add-human-approvals): the requesting side
	// (/v1/approvals*), the approver allowlist (/v1/approvers*), and the two
	// PUBLIC token-authenticated routes (/v1/approvals:describe, :decide).
	//
	// Those last two are why this registration is load-bearing in a way the others
	// are not: they are the surface an emailed link lands on, reached by a human
	// who may have no jennah account at all. A missing route here is not a degraded
	// feature, it is an approver holding a link that 404s — and the request then
	// expires fail-closed into a denial nobody chose.
	if err := approvalpb.RegisterApprovalServiceHandler(ctx, gwMux, conn); err != nil {
		return err
	}
	// Gateway governance REST routes (/v1/gateway/*): policies, budgets, events,
	// usage, and deployment status. Registered unconditionally so an unconfigured
	// deployment returns GetGatewayStatus(enabled=false) rather than 404.
	if err := gatewaypb.RegisterGatewayServiceHandler(ctx, gwMux, conn); err != nil {
		return err
	}

	// Root mux fronts the generated gateway so we can mount hand-written routes
	// (/healthz, /auth/*) alongside it. Everything not matched by a more specific
	// pattern falls through to the grpc-gateway.
	authh := &authHandlers{client: authpb.NewAuthServiceClient(conn), publicBaseURL: *publicBaseURL}
	billingh := newBillingHandlers(billingpb.NewBillingServiceClient(conn))
	var oauthh *oauthHandlers
	if *consoleBaseURL != "" {
		oauthh = newOAuthHandlers(authpb.NewOAuthServiceClient(conn), *publicBaseURL, *consoleBaseURL)
	}
	mcph := newMCPHandler(conn, proxyVersion)
	mcph.enableManagedAgents = *enableManagedAgents
	mcph.oauthEnabled = oauthh != nil
	mcph.publicBaseURL = *publicBaseURL
	otlph, closeOTLP, err := newOTLPHandler(*otlpEndpoint)
	if err != nil {
		return err
	}
	if closeOTLP != nil {
		defer closeOTLP()
	}
	mux := newMuxWithOAuthAndOTLP(authh, billingh, oauthh, mcph, otlph, gwMux)

	srv := &http.Server{Addr: *listenAddr, Handler: withCORS(mux, *corsOrigins)}

	go func() {
		<-ctx.Done()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			glog.Errorf("http Shutdown failed: %v", err)
		}
	}()

	glog.Infof("serving jennah-proxy (http/json) at %v, forwarding to grpc %v", *listenAddr, *grpcEndpoint)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}

	return nil
}

// handleHealthz is a liveness probe for the external LB backend-service health
// check. It reports only that the proxy itself is serving; it deliberately does
// not dial the backend, so a transient backend blip can't cascade into every
// MIG instance being marked unhealthy and pulled from rotation at once.
func handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

// newMux assembles the root mux: hand-written routes mounted explicitly, with
// everything unmatched falling through to the generated gateway.
//
// It is a function rather than inline setup so a test can build the exact routing
// table the binary serves and assert on it — including the negatives, which are
// the part that would otherwise silently regress.
//
// Every route here is mounted unconditionally, billing included. The edge cannot
// know whether the backend has a billing source configured — it would be a second
// copy of that decision, maintained by hand, and the two can disagree. When they
// do, the failure lands on a buyer: the backend is configured but the edge is not,
// so AWS posts a paying customer at a 404.
//
// Serving the route always is equally inert when billing is off, because the
// backend answers Unimplemented and nothing reaches AWS — but it fails legibly
// (501, "billing is not configured") instead of illegibly (404, indistinguishable
// from a typo or a missing load-balancer rule).
func newMux(authh *authHandlers, billingh *billingHandlers, mcph http.Handler, gwMux http.Handler) *http.ServeMux {
	return newMuxWithOAuth(authh, billingh, nil, mcph, gwMux)
}

func newMuxWithOAuth(authh *authHandlers, billingh *billingHandlers, oauthh *oauthHandlers, mcph http.Handler, gwMux http.Handler) *http.ServeMux {
	return newMuxWithOAuthAndOTLP(authh, billingh, oauthh, mcph, nil, gwMux)
}

func newMuxWithOAuthAndOTLP(authh *authHandlers, billingh *billingHandlers, oauthh *oauthHandlers, mcph http.Handler, otlph http.Handler, gwMux http.Handler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", handleHealthz)
	mux.HandleFunc("/auth/google/login", authh.googleLogin)
	mux.HandleFunc("/auth/google/callback", authh.googleCallback)
	mux.HandleFunc("/auth/github/login", authh.githubLogin)
	mux.HandleFunc("/auth/github/callback", authh.githubCallback)
	mux.HandleFunc("/auth/microsoft/login", authh.microsoftLogin)
	mux.HandleFunc("/auth/microsoft/callback", authh.microsoftCallback)
	mux.HandleFunc("/auth/oidc/login", authh.oidcLogin)
	mux.HandleFunc("/auth/oidc/callback", authh.oidcCallback)
	mux.HandleFunc("/auth/device", authh.devicePage)
	mux.HandleFunc("/auth/device/complete", authh.deviceComplete)
	mux.HandleFunc("/auth/device/start", authh.deviceStart)
	mux.HandleFunc("/auth/device/poll", authh.devicePoll)
	mux.HandleFunc("/auth/token", authh.token)
	mux.HandleFunc("/auth/refresh", authh.refresh)
	mux.HandleFunc("/auth/logout", authh.logout)
	mux.HandleFunc("/auth/ripple/login", authh.rippleLogin)
	mux.HandleFunc("/auth/ripple/email-code", authh.rippleEmailCode)
	// The ONLY billing route the proxy serves by hand. There is deliberately no
	// notification endpoint: AWS Marketplace delivers events to the seller's own
	// EventBridge bus, which the backend polls off SQS, so there is nothing here to
	// sign-verify, no signing certificate to fetch, and no subscription handshake to
	// answer.
	//
	// Note this route is inside the same withCORS wrapper as everything else — it is
	// not exempted, and does not need to be. CORS simply has no bearing on it: AWS
	// drives a top-level cross-site form POST, which is a navigation rather than an
	// XHR, so the browser neither preflights it nor consults
	// Access-Control-Allow-Origin. AWS's Origin header arrives, fails the allowlist
	// check, no CORS headers are echoed, and the request proceeds — which is the
	// correct outcome.
	//
	// The rule that follows: never add aws.amazon.com to --cors-origins. It would
	// buy this route nothing (a navigation ignores CORS either way) while granting
	// real cross-origin XHR access to every other route behind the wrapper.
	//
	// It is also cookie-independent by construction: the buyer has no session here,
	// and may have no account at all.
	mux.HandleFunc("/billing/aws/register", billingh.awsRegister)
	// The formation-model writes, parsed strictly before the gateway sees them (see
	// strictFormationModel). Still served BY the gateway: the wrapper only refuses.
	mux.Handle("/v1/formation-model", strictFormationModel(gwMux, newSetFormationModelRequest))
	mux.Handle("/v1/formation-model:prepare", strictFormationModel(gwMux, newPrepareFormationModelRequest))
	// The remote MCP endpoint (rebuild-mcp-surface). Outside CORS (see withCORS):
	// it refuses browser requests outright rather than negotiating with them. The
	// old per-workspace form under /mcp/ reaches the same handler, which answers
	// with a pointer to /mcp.
	if oauthh != nil {
		mux.HandleFunc(oauthProtectedResourcePath, oauthh.protectedResourceMetadata)
		mux.HandleFunc(oauthProtectedResourceMCPPath, oauthh.protectedResourceMetadata)
		mux.HandleFunc(oauthAuthServerMetaPath, oauthh.authServerMetadata)
		mux.HandleFunc(oauthRegisterPath, oauthh.register)
		mux.HandleFunc(oauthAuthorizePath, oauthh.authorize)
		mux.HandleFunc(oauthTokenPath, oauthh.token)
		mux.HandleFunc(oauthRevokePath, oauthh.revoke)
	}
	if otlph == nil {
		otlph = unconfiguredOTLPHandler()
	}
	mux.Handle("/v1/traces", otlph)
	mux.Handle("/v1/logs", otlph)
	mux.Handle("/v1/metrics", otlph)
	mux.Handle(mcpPath, mcph)
	mux.Handle(mcpPathPrefix, mcph)
	mux.Handle("/", gwMux)
	return mux
}

// proxyVersion is reported to MCP hosts at initialization. Overridden at build
// time with -ldflags "-X main.proxyVersion=...".
var proxyVersion = "dev"

// defaultEnableManagedAgents controls the default value of -enable-managed-agents.
// Pure OSS builds leave it "false"; Enterprise builds can override it at link
// time with -ldflags "-X main.defaultEnableManagedAgents=true".
var defaultEnableManagedAgents = "false"
