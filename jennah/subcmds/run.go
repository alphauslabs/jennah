package subcmds

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/storage"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/jennah/fleet"
	"github.com/alphauslabs/jennah/jennah/params"
	"github.com/alphauslabs/jennah/jennah/services"
	"github.com/alphauslabs/jennah/pkg/aclmw"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authmw"
	"github.com/alphauslabs/jennah/pkg/authorizemw"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/cluster"
	hedgecluster "github.com/alphauslabs/jennah/pkg/cluster/hedge"
	hedgecbcluster "github.com/alphauslabs/jennah/pkg/cluster/hedgecb"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/cpcache"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/entitlemw"
	"github.com/alphauslabs/jennah/pkg/extension"
	"github.com/alphauslabs/jennah/pkg/gateway"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/logmw"
	"github.com/alphauslabs/jennah/pkg/oauth"
	"github.com/alphauslabs/jennah/pkg/querygate"
	"github.com/alphauslabs/jennah/pkg/reauth"
	"github.com/alphauslabs/jennah/pkg/redact"
	"github.com/alphauslabs/jennah/pkg/reranker"
	"github.com/alphauslabs/jennah/pkg/schemachk"
	"github.com/alphauslabs/jennah/pkg/secrets"
	_ "github.com/alphauslabs/jennah/pkg/secrets/aws"
	_ "github.com/alphauslabs/jennah/pkg/secrets/gcp"
	jstorage "github.com/alphauslabs/jennah/pkg/storage"
	_ "github.com/alphauslabs/jennah/pkg/storage/postgres"
	"github.com/alphauslabs/jennah/pkg/token"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	"github.com/flowerinthenight/timedoff"
	yaml "github.com/goccy/go-yaml"
	"github.com/golang/glog"
	"github.com/spf13/cobra"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
	reflectionv1alpha "google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
)

// accessTokenAudience is the fixed `aud` stamped into and required on jennah
// access tokens.
const accessTokenAudience = "jennah"

func RunCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run as a daemon",
		Long:  `Run as a daemon.`,
		Run: func(cmd *cobra.Command, args []string) {
			glog.Infof("Running jennah as daemon (%v)", time.Now().Format(time.RFC3339))
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error)

			go run(ctx, done)

			go func() {
				sigch := make(chan os.Signal, 1)
				signal.Notify(sigch, syscall.SIGINT, syscall.SIGTERM)
				glog.Infof("signal: %v", <-sigch)
				cancel()
			}()

			<-done
		},
	}

	cmd.Flags().SortFlags = false
	cmd.Flags().StringVar(&params.RunEnv, "env", "prod", "Runtime environment (e.g. dev, next, prod)")
	cmd.Flags().StringVar(&params.LockTable, "lock-table", "JennahLock", "Spanner table name for the hedge/spindle distributed lock")
	cmd.Flags().StringVar(&params.LockName, "lock-name", "jennah", "Hedge/spindle distributed lock name")
	return cmd
}

func run(ctx context.Context, done chan error) {
	appdata := &app.Data{
		Extensions: extension.NewRegistry(),
		LeaderActive: timedoff.New(time.Minute*30, &timedoff.CallbackT{
			Callback: func(args any) {
				glog.Errorf("failed: no leader for the past 30mins?")
			},
		}),
	}

	err := func() error {
		if params.Config == "" {
			return fmt.Errorf("Config file is required, see --config flag.")
		}

		b, err := os.ReadFile(params.Config)
		if err != nil {
			return fmt.Errorf("ReadFile failed: %w", err)
		}

		var config app.Config
		err = yaml.Unmarshal(b, &config)
		if err != nil {
			return fmt.Errorf("Unmarshal failed: %w", err)
		}

		// Checked here rather than lazily at request time: a place whose two blocks
		// disagree about its geography has no correct value to publish, and the
		// listing that would expose the contradiction is the one a tenant uses to make
		// a PERMANENT placement choice. Better to refuse to start than to serve one
		// side of the disagreement.
		if err := config.ValidateGeographies(); err != nil {
			return fmt.Errorf("invalid geography config: %w", err)
		}

		// Refuse to start on a sweep designation that names a Jennah region rather than
		// a deployment region. The two vocabularies look alike and are deliberately
		// disjoint, and the consequence of confusing them is silent: no node's region
		// would ever match, so reconciliation would never run and nothing would appear
		// wrong. Failing here is the only place that confusion is cheap to catch.
		if err := config.ValidateReconcileDeploymentRegion(); err != nil {
			return fmt.Errorf("invalid reconciliation config: %w", err)
		}

		// Run any plugin-registered config validators (for example, dormancy bounds
		// in hosted enterprise deployments).
		for _, p := range registeredPlugins() {
			if p.ValidateConfig != nil {
				if err := p.ValidateConfig(&config); err != nil {
					return err
				}
			}
		}

		// Refuse to start on a generative endpoint pointing outside its own region.
		// Memory formation ships caller conversation content to that endpoint, and a
		// region-pinned workspace inferred elsewhere breaks a residency commitment in
		// the one direction nothing downstream can detect: the stored memory looks
		// correct either way.
		if err := config.ValidateGenerativeEndpoints(); err != nil {
			return fmt.Errorf("invalid generative config: %w", err)
		}
		if err := config.ValidateEmbeddingConfigs(); err != nil {
			return fmt.Errorf("invalid embedding config: %w", err)
		}

		// Same refusal for the other external inference this platform performs.
		// Reranking ships stored chunk content to its endpoint, so a region-pinned
		// workspace scored elsewhere breaks the same commitment in the same
		// undetectable way: the returned ranking looks correct either way.
		if err := config.ValidateRerankerEndpoints(); err != nil {
			return fmt.Errorf("invalid reranker config: %w", err)
		}

		// Refuse to start on an unknown storage driver, missing backend settings,
		// or conflicting Spanner control-plane database paths.
		if _, err := config.ResolveStorageConfig(); err != nil {
			return fmt.Errorf("invalid storage config: %w", err)
		}

		appdata.Config = config
		glog.Infof("config found (%v)", params.Config)
		return nil
	}()

	if err != nil {
		glog.Fatalf("config error: %v", err)
	}

	// Build auth runtime objects (the JWT signer) from AuthConfig, once. Fail
	// fast if auth is configured but the signing key can't be resolved/parsed;
	// otherwise the interceptor would silently run without enforcement.
	if ac := appdata.Config.Auth; ac != nil {
		if err := buildAuth(ctx, appdata, ac); err != nil {
			glog.Fatalf("auth setup failed: %v", err)
		}
		glog.Infof("auth: access-token signer ready (issuer=%q)", ac.PublicBaseURL)
	} else {
		glog.Warningf("auth: no 'auth' config block; gRPC auth interceptor DISABLED")
	}

	// Billing sources (add-aws-marketplace-billing): off unless configured. Resolve
	// after auth, because the console bind URL is validated against the same
	// app-redirect allowlist the login flow uses. Every check in here fails a
	// customer's *purchase* if it slips through — a mistyped dimension resolves to
	// no tier, a cross-region queue receives nothing — so a violation is fatal at
	// startup rather than discovered by a buyer.
	appdata.MarketplaceParams, err = appdata.Config.ResolveMarketplaceParams()
	if err != nil {
		glog.Fatalf("billing config error: %v", err)
	}
	if appdata.Config.MarketplaceEnabled() {
		glog.Infof("billing: AWS Marketplace ENABLED (region=%s products=%v grace=%v)",
			appdata.MarketplaceParams.Region, appdata.MarketplaceParams.ProductCodes(),
			appdata.MarketplaceParams.CancellationGrace)
	} else {
		glog.Infof("billing: no 'billing.awsMarketplace' config block; marketplace integration DISABLED")
	}

	// Outbound mail (add-human-approvals): the platform's only sender. Built
	// before anything that might send, and never nil — an unconfigured deployment
	// gets the logging implementation, which is what makes "deploy the code, enable
	// sending later" a safe rollout step rather than a half-working one. A
	// misconfigured block is fatal here rather than at the first send, because the
	// alternative is a customer's approver never hearing from us.
	appdata.Mailer, err = appdata.Config.NewMailSender(ctx)
	if err != nil {
		glog.Fatalf("mail config error: %v", err)
	}

	storageCfg, err := appdata.Config.ResolveStorageConfig()
	if err != nil {
		glog.Fatalf("storage config error: %v", err)
	}
	if err := resolveStorageSecrets(ctx, &storageCfg); err != nil {
		glog.Fatalf("storage secret resolution failed: %v", err)
	}
	clusterCfg, err := appdata.Config.ResolveCluster(storageCfg.Driver, params.LockTable, params.LockName)
	if err != nil {
		glog.Fatalf("cluster config error: %v", err)
	}

	var waitChans []chan error

	switch storageCfg.Driver {
	case jstorage.DriverPostgres:
		bundle, err := jstorage.Open(ctx, storageCfg)
		if err != nil {
			glog.Fatalf("storage open (%s) failed: %v", storageCfg.Driver, err)
		}
		appdata.Storage = bundle
		defer func() {
			if cerr := appdata.Storage.CloseBundle(); cerr != nil {
				glog.Errorf("storage close failed: %v", cerr)
			}
		}()
		glog.Infof("storage: driver=%s capabilities=%+v", appdata.Storage.Driver, appdata.Storage.Capabilities)

		appdata.AuthStore = bundle.Auth
		appdata.ApprovalStore = bundle.Approvals
		appdata.GatewayStore = bundle.Gateway
		appdata.QueryGate = querygate.New(bundle.QueryGate, nil)
		appdata.WriteGate = querygate.NewGate(querygate.WriteSpec, bundle.WriteGate, nil)

		wirePostgresEmbedders(ctx, appdata, bundle)

		if appdata.Config.DataPlane != nil {
			appdata.AgentStore = bundle.Agent
			glog.Infof("agent platform: PostgreSQL data plane ready (default region=%q)", appdata.Config.DataPlane.DefaultRegion)
			wireAgentInference(ctx, appdata)
		} else {
			glog.Warningf("agent platform: no 'dataPlane' config block; /v1/agents DISABLED")
		}

		if appdata.Config.Datastore != nil {
			appdata.DatasetStore = bundle.Datasets
			appdata.DatasetPlacer = dsstore.NewPlacer(appdata.DatasetStore)
			glog.Infof("app datastore: PostgreSQL ready (default location=%q, configs=%v)",
				appdata.Config.Datastore.DefaultLocation, appdata.Config.Datastore.LocationIDs())
		} else {
			glog.Warningf("app datastore: no 'datastore' config block; /v1/datasets DISABLED")
		}

		// Wire fleet orchestration: hedge-cb on AWS (PostgreSQL / Aurora DSQL +
		// ClockBound 3.0) or standalone single-node mode for local Docker Compose.
		doneLock := make(chan error, 1)
		switch clusterCfg.Backend {
		case cluster.BackendHedgeCB:
			hostPort := resolveClusterHostPort(clusterCfg.HostPort)
			lockName := clusterCfg.LockName
			if region := detectAWSRegion(appdata.Config); region != "" {
				appdata.Region = region
				lockName = fmt.Sprintf("%s-%s", lockName, region)
			}
			appdata.LockName = lockName
			glog.Infof("cluster: starting hedge-cb (hostPort=%s grpcHostPort=%q lockTable=%s lockName=%s lease=%ds)",
				hostPort, clusterCfg.GrpcHostPort, clusterCfg.LockTable, lockName, clusterCfg.LeaseSeconds)
			appdata.Cluster = hedgecbcluster.New(hedgecbcluster.Config{
				DB:                bundle.SQLDB,
				HostPort:          hostPort,
				GrpcHostPort:      clusterCfg.GrpcHostPort,
				LockTable:         clusterCfg.LockTable,
				LockName:          lockName,
				LeaseSeconds:      clusterCfg.LeaseSeconds,
				GroupSyncInterval: clusterCfg.GroupSyncInterval,
				EnsureTable:       clusterCfg.EnsureTable,
				LeaderData:        appdata,
				LeaderHandler:     fleet.LeaderHandler,
				LeaderCallback:    fleet.LeaderCallback,
				BroadcastData:     appdata,
				BroadcastHandler:  fleet.BroadcastHandler,
			})
			go appdata.Cluster.Run(ctx, doneLock)
			waitChans = append(waitChans, doneLock)
			waitForClusterLeader(ctx, appdata)
		default:
			appdata.LockName = clusterCfg.LockName
			appdata.Cluster = cluster.NewStandalone(cluster.StandaloneConfig{
				HostPort:         clusterCfg.HostPort,
				LeaderData:       appdata,
				LeaderHandler:    fleet.LeaderHandler,
				LeaderCallback:   fleet.LeaderCallback,
				BroadcastData:    appdata,
				BroadcastHandler: fleet.BroadcastHandler,
			})
			appdata.IsLeader.Store(1)
			go appdata.Cluster.Run(ctx, doneLock)
			waitChans = append(waitChans, doneLock)
		}

	case jstorage.DriverSpanner:
		appdata.Storage, err = jstorage.NewBundle(jstorage.DriverSpanner, nil)
		if err != nil {
			glog.Fatalf("storage bundle failed: %v", err)
		}
		glog.Infof("storage: driver=%s capabilities=%+v", appdata.Storage.Driver, appdata.Storage.Capabilities)

		appdata.SpannerClient, err = spanner.NewClient(ctx, storageCfg.Spanner.ControlPlaneDB)
		if err != nil {
			glog.Fatalf("spanner.NewClient failed: %v", err)
		}
		defer appdata.SpannerClient.Close()

		// Control-plane data layer (users/enterprises/memberships/sessions/oauth
		// state). Needs the Spanner client, so it's built here rather than buildAuth.
		spAuth := authstore.New(appdata.SpannerClient)
		appdata.AuthStore = spAuth

		// Query admission gate (add-free-tier, design D6b). Its daily count lives on
		// the control plane beside the auth store.
		appdata.QueryGate = querygate.New(querygate.SpannerStore{Client: appdata.SpannerClient}, nil)
		// Memory write gate (add-free-cost-bounds, design D3), counting into its own table.
		appdata.WriteGate = querygate.NewGate(querygate.WriteSpec,
			querygate.SpannerStore{Client: appdata.SpannerClient, Table: querygate.WriteCountsTable}, nil)

		// Human approvals (add-human-approvals).
		appdata.ApprovalStore = approvals.New(appdata.SpannerClient)
		// Gateway governance policies, budgets, and audit events.
		spGateway := gatewaystore.New(appdata.SpannerClient)
		appdata.GatewayStore = spGateway

		// Agent-workspace data layer: the control-plane AgentDirectory in MainDB plus
		// per-enterprise data-plane schemas provisioned via the database admin client.
		var spAgent *agentstore.Store
		if appdata.Config.DataPlane != nil {
			dbAdmin, err := database.NewDatabaseAdminClient(ctx)
			if err != nil {
				glog.Fatalf("database admin client: %v", err)
			}
			defer dbAdmin.Close()
			spAgent = agentstore.New(appdata.SpannerClient, dbAdmin, appdata.DataPlaneClient)
			appdata.AgentStore = spAgent
			glog.Infof("agent platform: data plane ready (default region=%q)", appdata.Config.DataPlane.DefaultRegion)
			wireAgentInference(ctx, appdata)
		} else {
			glog.Warningf("agent platform: no 'dataPlane' config block; /v1/agents DISABLED")
		}

		// Application datastore (add-app-datastore). Independent of the agent data
		// plane above: a deployment may run either surface without the other, so this
		// is gated on its own config block rather than sharing dataPlane's.
		var spDS *dsstore.Store
		if appdata.Config.Datastore != nil {
			dsAdmin, err := database.NewDatabaseAdminClient(ctx)
			if err != nil {
				glog.Fatalf("database admin client (app datastore): %v", err)
			}
			defer dsAdmin.Close()
			spDS = dsstore.New(appdata.SpannerClient, dsAdmin, appdata.DataPlaneClient)
			appdata.DatasetStore = spDS
			appdata.DatasetPlacer = dsstore.NewPlacer(appdata.DatasetStore)
			glog.Infof("app datastore: ready (default location=%q, configs=%v)",
				appdata.Config.Datastore.DefaultLocation, appdata.Config.Datastore.LocationIDs())
		} else {
			glog.Warningf("app datastore: no 'datastore' config block; /v1/datasets DISABLED")
		}

		// Control-plane cache (add-controlplane-cache): off unless configured. When on,
		// build the cache and hand it to the stores so their hot resolvers read it
		// first (Spanner fall-through on miss). Bootstrap warms it before we serve.
		appdata.CacheParams = appdata.Config.ResolveCacheParams()
		spAuth.SetTouchCoalesceWindow(appdata.CacheParams.TouchCoalesceWindow)
		spAuth.SetReadMaxStaleness(appdata.CacheParams.ReadMaxStaleness)
		spGateway.SetReadMaxStaleness(appdata.CacheParams.ReadMaxStaleness)
		if spAgent != nil {
			spAgent.SetReadMaxStaleness(appdata.CacheParams.ReadMaxStaleness)
		}
		if spDS != nil {
			spDS.SetReadMaxStaleness(appdata.CacheParams.ReadMaxStaleness)
			spDS.UseCatalogCache(appdata.CacheParams.CatalogMaxAge, appdata.CacheParams.CatalogMaxEntries)
			spDS.SetCatalogInvalidationPublisher(func(enterpriseID, datasetID string) {
				fleet.PublishCatalogInvalidation(context.Background(), appdata, enterpriseID, datasetID)
			})
		}
		if appdata.CacheParams.Enabled {
			appdata.CPCache = cpcache.New()
			spAuth.UseCache(appdata.CPCache, appdata.CacheParams.StalenessBudget)
			spAuth.SetKeyPublisher(func(d cpcache.Delta) {
				fleet.PublishRow(context.Background(), appdata, d)
			})
			if spAgent != nil {
				spAgent.UseCache(appdata.CPCache)
			}
			if spDS != nil {
				spDS.UseCache(appdata.CPCache)
			}
			glog.Infof("control-plane cache: ENABLED (poll=%v margin=%v reload=%v staleness=%v)",
				appdata.CacheParams.PollInterval, appdata.CacheParams.SafetyMargin,
				appdata.CacheParams.ReloadInterval, appdata.CacheParams.StalenessBudget)
		} else {
			glog.Infof("control-plane cache: disabled (live Spanner reads)")
		}

		// Dial every configured data-plane database before serving.
		for _, dbPath := range appdata.Config.DataPlaneDatabases() {
			start := time.Now()
			if _, derr := appdata.DataPlaneClient(ctx, dbPath); derr != nil {
				glog.Warningf("data-plane prewarm %s: %v (falling back to lazy dial)", dbPath, derr)
				continue
			}
			glog.Infof("data-plane prewarm %s: ready in %v", dbPath, time.Since(start))
		}

		// Control-plane schema currency: names the missing objects when a migration was
		// skipped, instead of leaving it to the first request that needs one.
		cpInv := ControlPlaneInventory()
		app.CheckControlPlaneSchema(ctx, storageCfg.Spanner.ControlPlaneDB,
			schemachk.SpannerReader(appdata.SpannerClient, cpInv), cpInv)

		// Data-plane schema currency (fix-region-schema-drift).
		appdata.EvaluateSchemaCurrency(ctx)

		// Setup our distributed coordinator object.
		doneLock := make(chan error, 1)
		switch clusterCfg.Backend {
		case cluster.BackendHedge:
			err = waitForMetaServer(ctx)
			if err != nil {
				glog.Fatalf("waitForMetaServer failed: %v", err)
			}

			hostPort := clusterCfg.HostPort
			if hostPort == "" {
				ip, _ := getInternalIP(ctx) // empty if error, which is ok
				hostPort = ip + ":8081"
			}

			glog.Infof("host:port (tcp) set to %s (:8082 is gRPC)", hostPort)

			lockName := clusterCfg.LockName
			region, err := getRegion(ctx)
			if err != nil {
				glog.Warningf("getRegion failed: %v", err)
			} else {
				appdata.Region = region
				lockName = fmt.Sprintf("%s-%s", lockName, region)
			}

			appdata.LockName = lockName
			glog.Infof("lock name set to %s", lockName)

			appdata.Cluster = hedgecluster.New(hedgecluster.Config{
				Client:            appdata.SpannerClient,
				HostPort:          hostPort,
				LockTable:         clusterCfg.LockTable,
				LockName:          lockName,
				GroupSyncInterval: clusterCfg.GroupSyncInterval,
				LeaderData:        appdata,
				LeaderHandler:     fleet.LeaderHandler,
				LeaderCallback:    fleet.LeaderCallback,
				BroadcastData:     appdata,
				BroadcastHandler:  fleet.BroadcastHandler,
			})
			go appdata.Cluster.Run(ctx, doneLock)
			waitChans = append(waitChans, doneLock)
			waitForClusterLeader(ctx, appdata)
		default:
			appdata.LockName = clusterCfg.LockName
			appdata.Cluster = cluster.NewStandalone(cluster.StandaloneConfig{
				HostPort:         clusterCfg.HostPort,
				LeaderData:       appdata,
				LeaderHandler:    fleet.LeaderHandler,
				LeaderCallback:   fleet.LeaderCallback,
				BroadcastData:    appdata,
				BroadcastHandler: fleet.BroadcastHandler,
			})
			appdata.IsLeader.Store(1)
			go appdata.Cluster.Run(ctx, doneLock)
			waitChans = append(waitChans, doneLock)
		}

		appdata.GCSClient, err = storage.NewClient(ctx)
		if err != nil {
			glog.Errorf("storage.NewClient failed: %v", err)
		} else {
			defer appdata.GCSClient.Close()
		}

		// Warm the control-plane cache from Spanner before serving.
		fleet.Bootstrap(ctx, appdata)

	default:
		glog.Fatalf("unsupported storage driver %q", storageCfg.Driver)
	}

	// Run plugin runtime initializers (for example, enterprise billing, Ripple
	// sign-in, dormancy sweepers, and onboarding notifiers).
	plugins := registeredPlugins()
	for _, p := range plugins {
		if p.SetupRuntime != nil {
			if err := p.SetupRuntime(ctx, appdata); err != nil {
				glog.Fatalf("plugin %s setup failed: %v", p.Name, err)
			}
		}
	}
	// Pure self-hosted OSS deployments have no commercial billing/plan plugin;
	// grant full enterprise-tier entitlements rather than gating features behind
	// hosted SaaS trial/paid plans.
	if len(plugins) == 0 && !appdata.Config.MarketplaceEnabled() {
		appdata.Unmetered = true
	}

	gwCfg, err := appdata.Config.ResolveGateway()
	if err != nil {
		glog.Fatalf("gateway config error: %v", err)
	}
	if gwCfg.Enabled {
		if gwCfg.SharedSecret != "" {
			sec, err := secrets.Resolve(ctx, gwCfg.SharedSecret)
			if err != nil {
				glog.Fatalf("resolve gateway.sharedSecret: %v", err)
			}
			gwCfg.SharedSecret = strings.TrimSpace(string(sec))
		}
		// Shared by ext_authz and OTLP, so that a revoked token stops working on both.
		gwAuth := gateway.NewGatewayAuthenticator(gateway.GatewayAuthConfig{
			SharedSecret:  gwCfg.SharedSecret,
			RequireAuth:   gwCfg.RequireAuth,
			Tokens:        appdata.GatewayStore,
			TokenCacheTTL: gwCfg.TokenCacheTTL,
		})
		appdata.GatewayAuth = gwAuth
		// Shared by ext_authz and OTLP, so that both use the same price.
		prices := gateway.NewPriceSource(gateway.PriceSourceConfig{
			Table:    gwCfg.PricingTable(),
			Catalog:  appdata.Extensions.GatewayPriceCatalog(),
			Store:    appdata.GatewayStore,
			CacheTTL: gwCfg.PriceCacheTTL,
		})

		appdata.GatewayEnforcePlan = gwCfg.EnforcePlan && !appdata.Unmetered
		var retentionFn extension.GatewayRetentionResolver
		var eventMeter extension.GatewayEventMeter
		if !appdata.Unmetered {
			retentionFn = appdata.Extensions.GatewayRetentionResolver()
			eventMeter = appdata.Extensions.GatewayEventMeter()
		}
		requester := services.NewGatewayApprovals(ctx, appdata)
		defer requester.Close()
		var roles gateway.RoleLookup
		if appdata.AuthStore != nil {
			roles = cachedRoleLookup{st: appdata.AuthStore}
		}
		telemetryGap := gateway.NewTelemetryGapTracker(gateway.TelemetryGapConfig{
			Window:   gwCfg.TelemetryGapWindow,
			MinCalls: gwCfg.TelemetryGapMinCalls,
			Action:   gwCfg.TelemetryGapAction,
		})
		gwSrv, err := gateway.NewServer(gateway.Config{
			Auth:                  gwAuth,
			Policy:                gwCfg.Policy,
			FailureMode:           gwCfg.FailureMode,
			StripAuthHeaders:      gwCfg.StripAuthHeaders,
			StripAuthExcludePaths: gwCfg.StripAuthExcludePaths,
			MaxRequestsPerMinute:  gwCfg.MaxRequestsPerMinute,
			PolicyCacheTTL:        gwCfg.PolicyCacheTTL,
			ConfigCacheTTL:        gwCfg.ConfigCacheTTL,
			BudgetHighWaterRatio:  gwCfg.BudgetHighWaterRatio,
			TelemetryGap:          telemetryGap,
			EventRetentionDays:    gwCfg.EventRetentionDays,
			EventRetentionDaysFor: retentionFn,
			EventMeter:            eventMeter,
			Signer:                appdata.TokenSigner,
			Keys:                  appdata.AuthStore,
			Roles:                 roles,
			Approvals:             appdata.ApprovalStore,
			Requester:             requester,
			Store:                 appdata.GatewayStore,
			Extensions:            appdata.Extensions,
			Prices:                prices,
			AllowUnpricedModels:   gwCfg.AllowUnpricedModels,
			// A self-hosted (unmetered) server has no plans to enforce.
			EnforcePlan: appdata.GatewayEnforcePlan,
			Plans:       appdata.AuthStore,

			MaxApprovalRequestsPerHour: gwCfg.MaxApprovalRequestsPerHour,
		})
		if err != nil {
			glog.Fatalf("gateway ext_authz init failed: %v", err)
		}
		defer gwSrv.Close()
		appdata.GatewayServer = gwSrv
		appdata.GatewayInvalidatePublisher = func(kind, enterpriseID, tokenID string) {
			fleet.PublishGatewayInvalidation(context.Background(), appdata, kind, enterpriseID, tokenID)
		}

		var s3Sink *gateway.S3AuditSink
		if gwCfg.AuditS3 != nil {
			s3Sink, err = gateway.NewS3AuditSink(ctx, gateway.AuditS3Config{
				Bucket:        gwCfg.AuditS3.Bucket,
				Prefix:        gwCfg.AuditS3.Prefix,
				Region:        gwCfg.AuditS3.Region,
				FlushInterval: gwCfg.AuditS3.FlushInterval,
				MaxBatchSize:  gwCfg.AuditS3.MaxBatchSize,
			})
			if err != nil {
				glog.Fatalf("gateway auditS3 init failed: %v", err)
			}
			defer s3Sink.Close()
		}

		usageBroadcaster := gateway.NewUsageBroadcaster(gateway.UsageBroadcasterConfig{
			HighWaterRatio: gwCfg.BudgetHighWaterRatio,
			Debounce:       gwCfg.BudgetInvalidationDebounce,
			Evaluate:       gwSrv.EvaluateBudgetUtilization,
			Publish: func(pubCtx context.Context, enterpriseID string) {
				fleet.PublishGatewayInvalidation(pubCtx, appdata, fleet.GatewayInvalidateUsage, enterpriseID, "")
			},
		})
		defer usageBroadcaster.Close()

		capturer := gateway.NewDatasetCapturer(appdata.DatasetStore, redact.None{})
		otlpRec := gateway.NewOTLPReceiver(gateway.OTLPConfig{
			Auth:     gwAuth,
			Store:    appdata.GatewayStore,
			Prices:   prices,
			Capturer: capturer,
			S3Sink:   s3Sink,
			OnUsageUpdated: func(enterpriseID string) {
				gwSrv.InvalidateEnterpriseUsage(enterpriseID)
				usageBroadcaster.OnUsageUpdated(enterpriseID)
			},
			TelemetryGap:          telemetryGap,
			EventRetentionDays:    gwCfg.EventRetentionDays,
			EventRetentionDaysFor: retentionFn,
			EventMeter:            eventMeter,
			EnforcePlan:           appdata.GatewayEnforcePlan,
			Plans:                 appdata.AuthStore,
			OTLPSink:              gwCfg.OTLPSink,
		})
		appdata.GatewayOTLPEnabled = true
		appdata.GatewayBodyRedaction = capturer.RedactionActive()

		if gwCfg.OTLPAddr == "" || gwCfg.OTLPAddr == gwCfg.ExtAuthzAddr {
			doneExtAuthz := make(chan error, 1)
			go runExtAuthzGrpc(ctx, gwCfg.ExtAuthzAddr, gwSrv, otlpRec, doneExtAuthz)
			waitChans = append(waitChans, doneExtAuthz)
		} else {
			doneExtAuthz := make(chan error, 1)
			go runExtAuthzGrpc(ctx, gwCfg.ExtAuthzAddr, gwSrv, nil, doneExtAuthz)
			waitChans = append(waitChans, doneExtAuthz)

			doneOTLP := make(chan error, 1)
			go runOTLPGrpc(ctx, gwCfg.OTLPAddr, otlpRec, doneOTLP)
			waitChans = append(waitChans, doneOTLP)
		}
		if gwCfg.OTLPHTTPAddr != "" {
			doneOTLPHTTP := make(chan error, 1)
			go runOTLPHttp(ctx, gwCfg.OTLPHTTPAddr, otlpRec, gwCfg.OTLPSink.MaxRequestBytes, doneOTLPHTTP)
			waitChans = append(waitChans, doneOTLPHTTP)
		}
	}

	doneGrpc := make(chan error, 1)
	go runGrpc(ctx, appdata, "8080", doneGrpc)
	waitChans = append(waitChans, doneGrpc)

	if clusterCfg.Backend != cluster.BackendNone {
		// Setup internal heartbeat and leader-active broadcaster for clustered
		// deployments (hedge/v3 on GCP and hedge-cb on AWS).
		doneHeartbeat := make(chan error, 1)
		go fleet.Do(ctx, appdata, doneHeartbeat)
	}

	if appdata.StorageDriver() == jstorage.DriverSpanner {
		// Control-plane cache lifecycle: per-node self-heal reload plus the
		// leader-only Spanner poller/producer (no-op when disabled).
		doneCacheSync := make(chan error, 1)
		go fleet.RunCacheSync(ctx, appdata, doneCacheSync)

		// Lifecycle reconciliation: finishes two-plane transitions that stopped part-way.
		doneLifecycleSync := make(chan error, 1)
		go fleet.LifecycleSync(ctx, appdata, doneLifecycleSync)
	}

	// Launch extension-registered background workers (for example, marketplace
	// billing sync and dormancy sweeps in hosted enterprise deployments).
	for _, w := range appdata.Extensions.Workers() {
		w := w
		doneWorker := make(chan error, 1)
		go w.Run(ctx, doneWorker)
	}

	// Background TTL sweeper for backends without native row TTL (for example, PostgreSQL).
	if appdata.Storage != nil && !appdata.Storage.Capabilities.NativeRowTTL && appdata.Storage.SweepTTL != nil {
		doneTTLSweep := make(chan error, 1)
		go runTTLSweeper(ctx, appdata, storageCfg.Postgres.TTLSweepInterval, doneTTLSweep)
		waitChans = append(waitChans, doneTTLSweep)
	}

	// Approval delivery and expiry (add-human-approvals).
	doneApprovalSync := make(chan error, 1)
	go fleet.ApprovalSync(ctx, appdata, doneApprovalSync)

	// Submitted-formation recovery (add-remote-mcp).
	doneFormationSync := make(chan error, 1)
	go fleet.FormationSync(ctx, appdata, doneFormationSync)

	// Query gate flusher: EVERY node runs it, not just the leader, because each
	// node holds its own local deltas of the fleet-shared daily count.
	go appdata.QueryGate.Run(ctx, querygate.DefaultFlushInterval)
	go appdata.WriteGate.Run(ctx, querygate.DefaultFlushInterval)

	<-ctx.Done()
	for _, d := range waitChans {
		<-d
	}

	done <- nil
}

// wireAgentInference configures memory formation models, BYO formation models,
// and the retrieval reranker onto appdata. Shared by both storage drivers.
func wireAgentInference(ctx context.Context, appdata *app.Data) {
	var err error
	appdata.FormationModels, err = cognition.NewRegistry(appdata.Config.GenerativeSpecs())
	if err != nil {
		glog.Fatalf("memory formation: %v", err)
	}
	if regions := appdata.FormationModels.Regions(); len(regions) == 0 {
		glog.Warningf("memory formation: no region has a platform formation model configured; memory:form requires a BYO formation model")
	} else {
		appdata.FormationModel, err = buildPlatformFormationModel(ctx, appdata.Config, appdata.FormationModels)
		if err != nil {
			glog.Errorf("memory formation: platform model unavailable (%v); default memory:form DISABLED "+
				"(BYO formation models, memory:commit, and memory:query are unaffected)", err)
		} else if appdata.StorageDriver() == jstorage.DriverPostgres && !appdata.AgentEmbedderReady {
			glog.Warningf("memory formation: platform model wired (regions=%v), but no PostgreSQL embeddingProvider is configured; "+
				"memory:form will be refused until embeddingProvider is configured", regions)
		} else {
			glog.Infof("memory formation: ready (regions=%v)", regions)
		}
	}

	appdata.BYOFormationModels = newBYOFormationModels(ctx, appdata.Config, appdata.AuthStateKey)

	rr, err := newRerankerFor(ctx, appdata.Config)
	if err != nil {
		glog.Fatalf("reranking: %v", err)
	}
	if rr.Configured() {
		appdata.AgentStore.SetReranker(rr)
		glog.Infof("reranking: ready (regions with an endpoint=%d)", rr.Regions())
	} else {
		glog.Warningf("reranking: no region has a rerankerEndpoint; a request setting rerank is REFUSED everywhere")
	}
}

// resolveStorageSecrets resolves any secret references (env://, file://,
// aws-sm://, aws-ssm://, or gcp-sm://) carried in storage connection settings.
func resolveStorageSecrets(ctx context.Context, cfg *jstorage.Config) error {
	if cfg == nil || cfg.Driver != jstorage.DriverPostgres {
		return nil
	}
	if cfg.Postgres.DSN != "" {
		b, err := secrets.Resolve(ctx, cfg.Postgres.DSN)
		if err != nil {
			return fmt.Errorf("resolve storage.postgres.dsn: %w", err)
		}
		cfg.Postgres.DSN = strings.TrimSpace(string(b))
		if cfg.Postgres.DSN == "" {
			return fmt.Errorf("resolve storage.postgres.dsn: resolved value is empty")
		}
	}
	if cfg.Postgres.ReadReplicaDSN != "" {
		b, err := secrets.Resolve(ctx, cfg.Postgres.ReadReplicaDSN)
		if err != nil {
			return fmt.Errorf("resolve storage.postgres.readReplicaDSN: %w", err)
		}
		cfg.Postgres.ReadReplicaDSN = strings.TrimSpace(string(b))
	}
	return nil
}

// waitForClusterLeader blocks until the cluster mesh acknowledges an active
// leader or ctx cancels.
func waitForClusterLeader(ctx context.Context, appdata *app.Data) {
	var lm string
	defer func(line *string, begin time.Time) {
		glog.Infof("%v %v", *line, time.Since(begin))
	}(&lm, time.Now())

	glog.Infof("attempt leader wait...")
	ok, err := fleet.EnsureLeaderActive(appdata, ctx)
	switch {
	case !ok:
		lm = fmt.Sprintf("failed: %v, no leader after", err)
	default:
		lm = "confirm: leader active after"
	}
}

// resolveClusterHostPort returns an explicit host:port when configured, or
// resolves a private IPv4 address from environment (POD_IP / HOST_IP) or local
// network interfaces paired with :8081.
func resolveClusterHostPort(configured string) string {
	if configured != "" {
		return configured
	}
	for _, env := range []string{"POD_IP", "HOST_IP"} {
		if ip := strings.TrimSpace(os.Getenv(env)); ip != "" {
			return net.JoinHostPort(ip, "8081")
		}
	}
	if ifaces, err := net.InterfaceAddrs(); err == nil {
		for _, a := range ifaces {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() {
				continue
			}
			if ip4 := ipNet.IP.To4(); ip4 != nil {
				return net.JoinHostPort(ip4.String(), "8081")
			}
		}
	}
	return ":8081"
}

// detectAWSRegion resolves the AWS deployment region from environment variables
// or falls back to dataPlane.defaultRegion.
func detectAWSRegion(cfg app.Config) string {
	for _, env := range []string{"AWS_REGION", "AWS_DEFAULT_REGION"} {
		if r := strings.TrimSpace(os.Getenv(env)); r != "" {
			return r
		}
	}
	if cfg.DataPlane != nil && strings.TrimSpace(cfg.DataPlane.DefaultRegion) != "" {
		return strings.TrimSpace(cfg.DataPlane.DefaultRegion)
	}
	return ""
}

// runTTLSweeper periodically runs bundle.SweepTTL on storage drivers that do
// not provide native row expiration (Capabilities.NativeRowTTL == false). On
// clustered deployments only the elected leader executes sweeps.
func runTTLSweeper(ctx context.Context, appdata *app.Data, interval time.Duration, done chan error) {
	defer func() { done <- nil }()
	bundle := appdata.Storage
	if interval <= 0 {
		interval = jstorage.DefaultPostgresTTLSweepInterval
	}
	glog.Infof("storage: TTL sweeper started (driver=%s interval=%v)", bundle.Driver, interval)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if appdata.IsLeader.Load() != 1 {
				continue
			}
			sctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			stats, err := bundle.SweepTTL(sctx, time.Now().UTC())
			cancel()
			if err != nil {
				glog.Errorf("storage: TTL sweep error: %v", err)
			}
			if stats.Total() > 0 {
				glog.Infof("storage: TTL sweep removed %d expired row(s) (%+v)", stats.Total(), stats)
			}
		}
	}
}

// unaryInterceptors is the server's unary interceptor chain, in order. A function
// so the chain a test drives is the one the server installs.
//
// Order matters: logmw runs first so its timer brackets the whole RPC and
// logs the full per-call latency; authmw runs next and injects the verified
// identity (incl. tier/trial claims); entitlemw reads that identity and
// enforces trial state; authorizemw enforces per-method RBAC permissions and
// attaches the caller's resolved grant; aclmw runs LAST and enforces
// which agent the call may touch, reading the selectors authorizemw attached.
// All pass through calls with no identity (unauthenticated/allowlisted
// methods).
//
// aclmw MUST stay after authorizemw: it fails closed when no resolved
// selectors are on the context, so putting it earlier would deny every
// agent-scoped call rather than open them.
func unaryInterceptors(appdata *app.Data) []grpc.UnaryServerInterceptor {
	// API-key auth needs the store to resolve keys. Leave the resolver nil when
	// there's no store (dev/auth-disabled) so it stays a genuinely-nil interface
	// — a nil *authstore.Store wrapped in the interface would be non-nil and
	// panic on use. With it nil, jennah_sk_ credentials are simply rejected.
	var keyResolver authmw.APIKeyResolver
	var principalResolver authmw.PrincipalResolver
	if appdata.AuthStore != nil {
		if appdata.Unmetered {
			u := unmeteredAuthResolver{Backend: appdata.AuthStore}
			keyResolver = u
			principalResolver = u
		} else {
			keyResolver = appdata.AuthStore
			principalResolver = appdata.AuthStore
		}
	}

	// The RBAC authorization gate resolves the caller's effective permissions
	// (from the live membership role, or an API key's scopes) and enforces the
	// per-method permission registry. It is only meaningful with auth on; nil
	// leaves user-principal enforcement open (dev/auth-disabled).
	var permResolver authorizemw.Resolver
	if appdata.Config.Auth != nil {
		permResolver = appdata.AuthStore
	}

	// Which selector namespace governs a named scope, resolved from the scope's
	// KIND (add-memory-scopes phase 3). An agent workspace and a subject scope share
	// one identifier space and arrive in the same request field, so the request
	// cannot say which namespace applies; only the kind can.
	//
	// It reads the CONTROL-PLANE directory, cache-first, and never the data plane:
	// this decision runs before routing has chosen a data-plane database, and for a
	// scope homed in another region a data-plane read would be a cross-region round
	// trip in front of every memory request. A nil AgentStore (no agent platform
	// configured) leaves the resolver nil, which governs every scope through the
	// agent namespace, exactly as it did before subject scopes existed.
	var scopeKinds aclmw.ScopeKindResolver
	if appdata.AgentStore != nil {
		scopeKinds = func(ctx context.Context, enterpriseID, scopeID string) (authz.Namespace, error) {
			ns, err := appdata.AgentStore.ScopeNamespace(ctx, enterpriseID, scopeID)
			if errors.Is(err, agentstore.ErrAgentNotFound) {
				// Translated at the boundary: aclmw treats an absent scope differently
				// from a failure to answer, and must not depend on the store's error type
				// to tell them apart.
				return "", aclmw.ErrScopeNotFound
			}
			return ns, err
		}
	}
	// The interceptors that follow credential verification are also what deferred
	// work is authorized through (add-remote-mcp), so a submitted formation runs
	// with exactly the authority an equivalent request would get. Built from the
	// SAME values as the server chain, never a second construction of them.
	authorization := []grpc.UnaryServerInterceptor{
		entitlemw.UnaryInterceptor(),
		authorizemw.UnaryInterceptor(permResolver),
		aclmw.UnaryInterceptor(scopeKinds),
	}
	if principalResolver != nil {
		appdata.Authority = reauth.New(principalResolver, authorization...)
	}
	return append([]grpc.UnaryServerInterceptor{
		logmw.UnaryInterceptor(infraMethods()),
		authmw.UnaryInterceptor(appdata.TokenSigner, keyResolver),
	}, authorization...)
}

// runGrpc starts the jennah/auth/v1 gRPC server, blocking until ctx is cancelled.
// It signals completion (or a startup error) through done.
func runExtAuthzGrpc(ctx context.Context, addr string, srv authv3.AuthorizationServer, otlp *gateway.OTLPReceiver, done chan error) {
	defer func() { done <- nil }()
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		glog.Fatalf("gateway ext_authz listen %s failed: %v", addr, err)
	}
	// Twice the example agentgateway maxRequestBytes (4 MiB): grpc-go's default
	// is exactly 4 MiB, which a complete body plus headers would exceed.
	gs := grpc.NewServer(grpc.MaxRecvMsgSize(8 << 20))
	authv3.RegisterAuthorizationServer(gs, srv)
	hs := health.NewServer()
	hs.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	hs.SetServingStatus(authv3.Authorization_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	if otlp != nil {
		registerOTLPServices(gs, hs, otlp)
	}
	healthpb.RegisterHealthServer(gs, hs)

	go func() {
		<-ctx.Done()
		hs.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
		gs.GracefulStop()
	}()
	if otlp != nil {
		glog.Infof("gateway ext_authz + OTLP/gRPC (traces/logs/metrics) listening on %s", addr)
	} else {
		glog.Infof("gateway ext_authz gRPC listening on %s", addr)
	}
	if err := gs.Serve(lis); err != nil {
		glog.Errorf("gateway ext_authz Serve failed: %v", err)
	}
}

func runOTLPGrpc(ctx context.Context, addr string, otlp *gateway.OTLPReceiver, done chan error) {
	defer func() { done <- nil }()
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		glog.Fatalf("gateway OTLP listen %s failed: %v", addr, err)
	}
	// Same 8 MiB limit as the ext_authz server, so both OTLP paths accept the same export.
	gs := grpc.NewServer(grpc.MaxRecvMsgSize(8 << 20))
	hs := health.NewServer()
	hs.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	registerOTLPServices(gs, hs, otlp)
	healthpb.RegisterHealthServer(gs, hs)

	go func() {
		<-ctx.Done()
		hs.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
		gs.GracefulStop()
	}()
	glog.Infof("gateway OTLP/gRPC (traces/logs/metrics) listening on %s", addr)
	if err := gs.Serve(lis); err != nil {
		glog.Errorf("gateway OTLP Serve failed: %v", err)
	}
}

func registerOTLPServices(gs *grpc.Server, hs *health.Server, otlp *gateway.OTLPReceiver) {
	coltracepb.RegisterTraceServiceServer(gs, otlp)
	hs.SetServingStatus(coltracepb.TraceService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	collogspb.RegisterLogsServiceServer(gs, otlp.LogsServiceServer())
	hs.SetServingStatus(collogspb.LogsService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	colmetricspb.RegisterMetricsServiceServer(gs, otlp.MetricsServiceServer())
	hs.SetServingStatus(colmetricspb.MetricsService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
}

func runOTLPHttp(ctx context.Context, addr string, otlp *gateway.OTLPReceiver, maxRequestBytes int, done chan error) {
	defer func() { done <- nil }()
	srv := &http.Server{
		Addr:    addr,
		Handler: gateway.NewOTLPHTTPHandler(otlp, maxRequestBytes),
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			glog.Errorf("gateway OTLP/HTTP Shutdown failed: %v", err)
		}
	}()
	glog.Infof("gateway OTLP/HTTP (/v1/traces, /v1/logs, /v1/metrics) listening on %s", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		glog.Errorf("gateway OTLP/HTTP Serve failed: %v", err)
	}
}

func runGrpc(ctx context.Context, appdata *app.Data, port string, done chan error) {
	l, err := net.Listen("tcp", ":"+port)
	if err != nil {
		glog.Errorf("net.Listen failed: %v", err)
		done <- err
		return
	}

	defer l.Close()

	gs := grpc.NewServer(
		grpc.ChainUnaryInterceptor(unaryInterceptors(appdata)...),
		// The chain above is unary-only, so a streaming method would reach its handler
		// governed by nothing. Only the infrastructure streams (health's Watch,
		// reflection) are served; everything else is refused. See authmw.StreamInterceptor.
		grpc.ChainStreamInterceptor(
			authmw.StreamInterceptor(infraMethods()),
		),
	)
	registerServices(gs, ctx, appdata)

	go func() {
		<-ctx.Done()
		gs.GracefulStop()
	}()

	glog.Infof("serving jennah %v grpc at :%v", params.Version, port)
	if err := gs.Serve(l); err != nil {
		glog.Errorf("grpc Serve failed: %v", err)
	}

	done <- nil
}

// ServiceDescs is the exact set of TENANT-FACING gRPC services the server serves.
// Registration is driven by this list (see registerServices), which is what makes
// it safe for the entitlement classification test to enumerate: a service added to
// the server but missing here is not served at all, so it cannot quietly escape
// classification. Every method of every descriptor here must be classified as
// either capability-gated or explicitly ungated (see internal/entitlemw).
//
// The one exception is InfraServiceDescs, whose members are served but governed by
// none of the guards that read this list. That exemption is enumerable and asserted
// on rather than implicit — see the comment there.
//
// All three services are unary-only — the descriptors declare no streaming
// methods, which is why the interceptor chain is unary-only. The classification
// test asserts that too, so adding a streaming method surfaces as a failure
// rather than as an ungoverned RPC.
func ServiceDescs() []*grpc.ServiceDesc {
	return []*grpc.ServiceDesc{
		&authpb.AuthService_ServiceDesc,
		&authpb.OAuthService_ServiceDesc,
		&agentpb.AgentService_ServiceDesc,
		// The general scope lifecycle surface (add-memory-scopes). AgentService is
		// retained beside it as the agent-kind view, so both are served: one route
		// set is not a migration of the other.
		&agentpb.ScopeService_ServiceDesc,
		&agentpb.MemoryService_ServiceDesc,
		// Listed unconditionally even though the integration is off by default. A
		// config-dependent list would make the classification test's completeness
		// guarantee config-dependent too — the one place it must not be — and an
		// unregistered service 404s at the gateway where an unconfigured one
		// answers Unimplemented, which is the more legible failure.
		&billingpb.BillingService_ServiceDesc,
		// The application datastore (add-app-datastore). Listed from the moment the
		// surface exists so every coverage guard governs it before any handler does
		// — the guards enumerate what is SERVED, so a service registered later would
		// be a service whose authorization was verified later.
		&datastorepb.DatasetService_ServiceDesc,
		&datastorepb.SchemaService_ServiceDesc,
		&datastorepb.DataService_ServiceDesc,
		&platformpb.PlatformService_ServiceDesc,
		// Human approvals (add-human-approvals). Listed unconditionally for the same
		// reason BillingService is: the coverage guards enumerate what is SERVED, and
		// two of this service's methods are on the unauthenticated allowlist — the
		// last surface that should be governed conditionally.
		&approvalpb.ApprovalService_ServiceDesc,
		&gatewaypb.GatewayService_ServiceDesc,
	}
}

// registerServices registers every service in ServiceDescs with its
// implementation. A descriptor with no implementation, or an implementation with
// no listed descriptor, is a programming error and fails at startup rather than
// producing a server that silently omits (or ungovernedly serves) a service.
// InfraServiceDescs is the set of gRPC services served for the INFRASTRUCTURE
// rather than for tenants. Its members are deliberately absent from ServiceDescs,
// and therefore from every guard that enumerates it — entitlement classification,
// permission coverage, agent-selector coverage, gateway-route coverage.
//
// The bar for membership: carries no tenant data, resolves no caller identity, and
// answers the same for every caller. Each entry is justified individually, and the
// list is asserted on, so a fourth has to be argued for rather than absorbed.
//
//   - The standard HEALTH service. The load balancer probes it to decide whether
//     this instance receives gRPC traffic (see the grpc-transport spec). It also
//     declares the server-streaming Watch — a method the unary-only interceptor
//     chain cannot gate, which is precisely why the classification test rejects
//     streaming methods in ServiceDescs. Listing it there would trip that guard for
//     a service that governs nothing.
//
//   - REFLECTION, v1 and v1alpha. It serves the API's own schema so a generic
//     client (grpcurl, Postman) can drive the endpoint without being handed
//     descriptors out of band. It discloses nothing new: the same protos are
//     published in the public jennah-api and jennah-sdk-go repositories, so the
//     schema is already an artifact any integrator has. Both versions are
//     registered because older generic clients ask for v1alpha and would otherwise
//     see a server with no reflection at all.
//
// Every member here is served OUTSIDE the unary interceptor chain's reach in at
// least one method, which is why the stream gate exists — see the chain wiring in
// runGrpc.
func InfraServiceDescs() []*grpc.ServiceDesc {
	return []*grpc.ServiceDesc{
		&healthpb.Health_ServiceDesc,
		&reflectionv1.ServerReflection_ServiceDesc,
		&reflectionv1alpha.ServerReflection_ServiceDesc,
	}
}

// infraMethods is every full method name served by InfraServiceDescs. It is what
// logmw silences while it succeeds: the health probe runs every few seconds per
// prober on every instance, and left logging it is the highest-volume method on
// the server by a wide margin.
//
// DERIVED from the descriptors rather than written out, so the quiet set cannot
// drift from the served set — a second infra service becomes quiet on the same
// commit that serves it, and a health method renamed upstream cannot leave a stale
// string here silencing nothing.
func infraMethods() map[string]bool {
	out := map[string]bool{}
	for _, d := range InfraServiceDescs() {
		for _, m := range d.Methods {
			out["/"+d.ServiceName+"/"+m.MethodName] = true
		}
		for _, s := range d.Streams {
			out["/"+d.ServiceName+"/"+s.StreamName] = true
		}
	}
	return out
}

func registerServices(gs *grpc.Server, ctx context.Context, appdata *app.Data) {
	impls := map[string]any{
		authpb.AuthService_ServiceDesc.ServiceName:    services.NewAuth(ctx, appdata),
		authpb.OAuthService_ServiceDesc.ServiceName:   services.NewOAuth(ctx, appdata),
		agentpb.AgentService_ServiceDesc.ServiceName:  services.NewAgent(ctx, appdata),
		agentpb.ScopeService_ServiceDesc.ServiceName:  services.NewScope(ctx, appdata),
		agentpb.MemoryService_ServiceDesc.ServiceName: services.NewMemory(ctx, appdata),
		// Unconfigured deployments answer Unimplemented for commercial billing RPCs
		// while still serving GetFormationTokenUsage.
		billingpb.BillingService_ServiceDesc.ServiceName: services.NewBilling(ctx, appdata),
		// Handlers are filled in per the add-app-datastore task list; until then
		// each answers Unimplemented through its generated embed.
		datastorepb.DatasetService_ServiceDesc.ServiceName: services.NewDataset(ctx, appdata),
		datastorepb.SchemaService_ServiceDesc.ServiceName:  services.NewSchema(ctx, appdata),
		datastorepb.DataService_ServiceDesc.ServiceName:    services.NewData(ctx, appdata),
		// Placement topology (ListLocations), replacing AgentService.ListRegions.
		// Registered unconditionally: it reports what IS configured, so a deployment
		// with neither surface answers FailedPrecondition rather than 404.
		platformpb.PlatformService_ServiceDesc.ServiceName: services.NewPlatform(ctx, appdata),
		// Human approvals. A nil ApprovalStore (no control-plane config) is how every
		// RPC answers FailedPrecondition rather than half-working.
		approvalpb.ApprovalService_ServiceDesc.ServiceName: services.NewApproval(ctx, appdata),
		gatewaypb.GatewayService_ServiceDesc.ServiceName:   services.NewGateway(ctx, appdata),
	}
	descs := ServiceDescs()
	if len(impls) != len(descs) {
		glog.Fatalf("registerServices: %d implementations for %d listed service(s)", len(impls), len(descs))
	}
	for _, d := range descs {
		impl, ok := impls[d.ServiceName]
		if !ok {
			glog.Fatalf("registerServices: no implementation for listed service %s", d.ServiceName)
		}
		gs.RegisterService(d, impl)
	}

	// Infrastructure services, from their own list for the reasons in
	// InfraServiceDescs. The health server is marked SERVING for the whole server
	// (empty service name) as soon as it is registered: registration happens on the
	// way into gs.Serve, so by the time a probe can connect, the listener is up.
	gs.RegisterService(&healthpb.Health_ServiceDesc, newHealthServer())

	// Reflection registers BOTH v1 and v1alpha itself, which is why it is not driven
	// from an implementation map the way everything else is. That is exactly the
	// drift the check below exists to catch: a service can now reach the server
	// without passing through a list this file controls.
	reflection.Register(gs)

	// What the server ACTUALLY serves must equal what these two lists claim. Every
	// guard in the tree enumerates the lists; none of them can see a service that
	// was registered by some other means, and the one bug this whole discipline
	// exists to prevent — ApprovalService shipping unregistered while every coverage
	// guard passed — was precisely a divergence between the two. Asking the server
	// closes that loop at startup rather than at the first 404 in production.
	claimed := map[string]bool{}
	for _, d := range append(ServiceDescs(), InfraServiceDescs()...) {
		claimed[d.ServiceName] = true
	}
	for name := range gs.GetServiceInfo() {
		if !claimed[name] {
			glog.Fatalf("registerServices: service %s is registered on the server but listed in neither "+
				"ServiceDescs nor InfraServiceDescs, so no coverage guard governs it", name)
		}
		delete(claimed, name)
	}
	for name := range claimed {
		glog.Fatalf("registerServices: service %s is listed but never registered; every caller gets Unimplemented", name)
	}
}

// newHealthServer builds the standard health server reporting SERVING for the
// server as a whole. Per-service statuses are deliberately not published: the load
// balancer's question is whether to send this instance gRPC traffic at all, and a
// per-service answer would invite a backend that drains for one service while the
// listener that actually receives traffic is fine.
func newHealthServer() *health.Server {
	h := health.NewServer()
	h.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	return h
}

// buildAuth resolves the signing key (via Secret Manager if it's a reference),
// parses the TTLs, builds the access-token signer, derives the OAuth state key,
// and assembles the provider registry — all onto appdata. Called once at startup
// from run(). The AuthStore is built separately in run() (it needs Spanner).
func buildAuth(ctx context.Context, appdata *app.Data, ac *app.AuthConfig) error {
	keyPEM, err := secrets.Resolve(ctx, ac.JWTSigningKey)
	if err != nil {
		return fmt.Errorf("resolve jwtSigningKey: %w", err)
	}
	accessTTL := time.Hour
	if ac.AccessTTL != "" {
		if accessTTL, err = time.ParseDuration(ac.AccessTTL); err != nil {
			return fmt.Errorf("parse accessTTL %q: %w", ac.AccessTTL, err)
		}
	}
	refreshTTL := 720 * time.Hour
	if ac.RefreshTTL != "" {
		if refreshTTL, err = time.ParseDuration(ac.RefreshTTL); err != nil {
			return fmt.Errorf("parse refreshTTL %q: %w", ac.RefreshTTL, err)
		}
	}
	issuer := ac.PublicBaseURL
	if issuer == "" {
		issuer = "jennah"
	}
	signer, err := token.NewSigner(keyPEM, issuer, accessTokenAudience, accessTTL)
	if err != nil {
		return err
	}
	appdata.TokenSigner = signer
	appdata.AccessTTL = accessTTL
	appdata.RefreshTTL = refreshTTL

	// Derive the web OAuth-state cookie key from the signing key material,
	// domain-separated. High-entropy input, deterministic across MIG instances,
	// and no additional secret to provision or rotate independently.
	stateKey := sha256.Sum256(append([]byte("jennah/oauth-state-key/v1\x00"), keyPEM...))
	appdata.AuthStateKey = stateKey[:]

	// Provider registry. Only providers present in config are wired; a missing
	// block leaves the provider nil and its RPCs return Unimplemented.
	reg := &oauth.Registry{}
	if ac.Google != nil && ac.Google.ClientID != "" {
		sec, err := secrets.Resolve(ctx, ac.Google.ClientSecret)
		if err != nil {
			return fmt.Errorf("resolve google clientSecret: %w", err)
		}
		redirectURL := strings.TrimRight(ac.PublicBaseURL, "/") + "/auth/google/callback"
		reg.SetGoogle(oauth.NewGoogle(ac.Google.ClientID, string(sec), redirectURL))
		glog.Infof("auth: google provider configured (redirect=%s)", redirectURL)
	}
	if ac.GitHub != nil && ac.GitHub.ClientID != "" {
		sec, err := secrets.Resolve(ctx, ac.GitHub.ClientSecret)
		if err != nil {
			return fmt.Errorf("resolve github clientSecret: %w", err)
		}
		redirectURL := strings.TrimRight(ac.PublicBaseURL, "/") + "/auth/github/callback"
		reg.SetGitHub(oauth.NewGitHub(ac.GitHub.ClientID, string(sec), redirectURL))
		glog.Infof("auth: github provider configured (redirect=%s)", redirectURL)
	}
	if ac.Microsoft != nil && ac.Microsoft.ClientID != "" {
		sec, err := secrets.Resolve(ctx, ac.Microsoft.ClientSecret)
		if err != nil {
			return fmt.Errorf("resolve microsoft clientSecret: %w", err)
		}
		redirectURL := strings.TrimRight(ac.PublicBaseURL, "/") + "/auth/microsoft/callback"
		msProv, err := oauth.NewMicrosoft(oauth.MicrosoftConfig{
			ClientID:     ac.Microsoft.ClientID,
			ClientSecret: string(sec),
			RedirectURL:  redirectURL,
			Tenant:       ac.Microsoft.Tenant,
		})
		if err != nil {
			return fmt.Errorf("configure microsoft provider: %w", err)
		}
		reg.SetMicrosoft(msProv)
		tenant := ac.Microsoft.Tenant
		if tenant == "" {
			tenant = "common"
		}
		glog.Infof("auth: microsoft provider configured (tenant=%s redirect=%s)", tenant, redirectURL)
	}
	if ac.OIDC != nil && ac.OIDC.IssuerURL != "" {
		var clientSecret string
		if ac.OIDC.ClientSecret != "" {
			sec, err := secrets.Resolve(ctx, ac.OIDC.ClientSecret)
			if err != nil {
				return fmt.Errorf("resolve oidc clientSecret: %w", err)
			}
			clientSecret = string(sec)
		}
		redirectURL := strings.TrimRight(ac.PublicBaseURL, "/") + "/auth/oidc/callback"
		oidcProv, err := oauth.NewOIDC(ctx, oauth.OIDCConfig{
			IssuerURL:          ac.OIDC.IssuerURL,
			InternalBaseURL:    ac.OIDC.InternalBaseURL,
			ClientID:           ac.OIDC.ClientID,
			ClientSecret:       clientSecret,
			RedirectURL:        redirectURL,
			Scopes:             ac.OIDC.Scopes,
			TrustEmailVerified: ac.OIDC.TrustEmailVerified,
		})
		if err != nil {
			return fmt.Errorf("configure oidc provider: %w", err)
		}
		reg.SetOIDC(oidcProv)
		glog.Infof("auth: oidc provider configured (issuer=%s redirect=%s)", ac.OIDC.IssuerURL, redirectURL)
	}
	appdata.OAuth = reg
	return nil
}

// cachedRoleLookup adapts authstore.Backend.RoleForCached to gateway.RoleLookup.
type cachedRoleLookup struct {
	st authstore.Backend
}

func (c cachedRoleLookup) RoleFor(ctx context.Context, userID, enterpriseID string) (string, error) {
	return c.st.RoleForCached(ctx, userID, enterpriseID)
}

// newRerankerFor builds the reranking client from the resolved config. It is a
// thin adapter rather than a method on either side, so app keeps no dependency on
// the reranker package and the reranker keeps none on app.
func newRerankerFor(ctx context.Context, cfg app.Config) (*reranker.Reranker, error) {
	regions := cfg.RerankerConfigs()
	cfgs := make([]reranker.Config, 0, len(regions))
	for _, r := range regions {
		cfgs = append(cfgs, reranker.Config{DBPath: r.DBPath, Endpoint: r.Endpoint, Model: r.Model})
	}
	return reranker.New(ctx, cfgs)
}
