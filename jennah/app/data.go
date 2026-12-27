package app

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/storage"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/byomodel"
	"github.com/alphauslabs/jennah/pkg/cluster"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/cpcache"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/extension"
	"github.com/alphauslabs/jennah/pkg/gateway"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/mailer"
	"github.com/alphauslabs/jennah/pkg/oauth"
	"github.com/alphauslabs/jennah/pkg/querygate"
	"github.com/alphauslabs/jennah/pkg/reauth"
	jstorage "github.com/alphauslabs/jennah/pkg/storage"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/flowerinthenight/timedoff"
)

// BYOModelSource builds the model an enterprise's formations call, as that
// enterprise. *byomodel.Models in production; an interface so a service test can
// stand a scripted model in for a customer's.
type BYOModelSource interface {
	// Configured reports whether this deployment can reach provider p at all.
	Configured(p cognition.Provider) bool
	// For returns the (cached) model for t's enterprise and configuration version.
	For(ctx context.Context, t byomodel.Target) (cognition.Model, error)
	// Build returns an uncached model for t, for the probe at set time.
	Build(ctx context.Context, t byomodel.Target) (cognition.Model, error)
	// BedrockPrincipal is the AWS principal a customer's role must trust.
	BedrockPrincipal() string
	// BedrockAmbientEnabled reports whether Bedrock models may omit role_arn
	// and authenticate with the serving process's ambient AWS IAM role.
	BedrockAmbientEnabled() bool
	// EnsureServiceAccount creates (or finds) the enterprise's Vertex service
	// account and returns its email.
	EnsureServiceAccount(ctx context.Context, enterpriseID string) (string, error)
	// AddAnthropicKey stores an enterprise's Claude API key and returns the name of
	// the numbered version holding it, which is what the model row pins.
	AddAnthropicKey(ctx context.Context, enterpriseID, key string) (string, error)
	// ReleaseAnthropicKeys destroys every stored key of the enterprise other than
	// keep (the version its row now names), and deletes its secret outright when
	// keep is empty. Idempotent.
	ReleaseAnthropicKeys(ctx context.Context, enterpriseID, keep string) error
	// SealOpenAIKey encrypts an OpenAI-compatible bearer API key bound to
	// enterpriseID for storage in the control plane.
	SealOpenAIKey(enterpriseID, apiKey string) ([]byte, error)
}

var _ BYOModelSource = (*byomodel.Models)(nil)

type Data struct {
	// Storage holds the active storage backend identity, capabilities, and
	// lifecycle hooks. Nil in unit tests that construct app.Data directly, in
	// which case StorageDriver and StorageCapabilities default to Spanner.
	Storage *jstorage.Bundle
	// Extensions holds optional server plugins (identity providers, audit sinks,
	// policy evaluators, interceptors, and extra gRPC services) registered by
	// downstream compositions such as jennah-enterprise. Nil when none are registered.
	Extensions    *extension.Registry
	SpannerClient *spanner.Client
	GCSClient     *storage.Client
	Config        Config
	ViewPrompt    bool // when true, print the prompt and skip Gemini
	GenAIContext  string
	LeslieAESKey  []byte // AES-256 key for encrypting per-user Pondr PATs

	// Region is the GCE region this instance runs in (e.g. "us-central1"),
	// derived from the metadata server in run(). Empty when off GCE or when the
	// metadata lookup fails, so callers must tolerate "".
	Region string

	// LockName is the hedge lock name this instance joined (`<lock-name>-<Region>`,
	// or the bare `<lock-name>` when Region is unknown), set in run() before any
	// fleet loop starts. It IS the hedge group's identity: nodes sharing it elect
	// one leader and are the only peers a Broadcast reaches. The control-plane
	// cache keys its puller checkpoint by it, since a checkpoint records what one
	// group's followers have been sent.
	LockName string

	// TokenSigner mints and verifies jennah access-token JWTs (EdDSA). Nil when
	// no auth config is present; built once in run() from AuthConfig.
	TokenSigner *token.Signer

	// AuthStore is the control-plane data layer (users, enterprises,
	// memberships, sessions, oauth state).
	AuthStore authstore.Backend

	// QueryGate is the query admission gate (add-free-tier): a per-node token bucket
	// and a fleet-shared daily count per enterprise. Nil admits everything, which is
	// what an in-process harness without a control plane gets.
	QueryGate *querygate.Gate

	// WriteGate is the memory write gate (add-free-cost-bounds, design D3): the same
	// mechanism over the public memory write RPCs, counting items into its own table.
	// Nil admits everything; formation's own commit never reaches it.
	WriteGate *querygate.Gate

	// AgentStore is the agent-workspace data layer (control-plane AgentDirectory
	// and per-enterprise data-plane memory tables).
	AgentStore agentstore.Backend

	// DatasetStore is the application-datastore data layer (control-plane
	// DatasetDirectory, schema catalog, and row transport). Nil when no
	// 'datastore' config block is present, which causes datastore RPCs to
	// report FailedPrecondition.
	DatasetStore dsstore.Backend

	// DatasetPlacer chooses which data-plane database a new dataset lands on.
	// Non-nil exactly when DatasetStore is.
	DatasetPlacer *dsstore.Placer

	// cur holds the startup data-plane schema-currency evaluation, per database and
	// per capability (fix-region-schema-drift). Read by request routing and by the
	// location listing; written once by EvaluateSchemaCurrency before serving. Its
	// zero value reports every place UNDETERMINED, which is the safe direction: an
	// unevaluated deployment serves and advertises exactly as it did before this
	// existed, and only a POSITIVE answer that objects are missing changes behavior.
	cur currency

	// dpClients caches data-plane Spanner clients by database path, resolved
	// lazily via DataPlaneClient. The MainDB client (SpannerClient) is reused for
	// any region whose database is MainDB, so it is never duplicated here.
	dpMu      sync.Mutex
	dpClients map[string]*spanner.Client

	// OAuth holds the configured social-login providers (Google, GitHub, and OIDC).
	// Built in buildAuth from AuthConfig; providers absent from config are nil.
	OAuth *oauth.Registry

	// AuthStateKey is the AES-256 key sealing the web OAuth state cookie. Derived
	// from the signing key so every MIG instance agrees with no extra secret.
	AuthStateKey []byte

	// AccessTTL/RefreshTTL are the token lifetimes parsed from AuthConfig; the
	// auth RPCs report AccessTTL as expires_in and stamp RefreshTTL on sessions.
	AccessTTL  time.Duration
	RefreshTTL time.Duration

	Cluster      cluster.Mesh       // app-level cluster orchestrator (hedge/v3, hedge-cb, or standalone)
	IsLeader     atomic.Int32       // 1 if leader, 0 otherwise
	LeaderActive *timedoff.TimedOff // when active/on, we have a live leader in the group

	// CPCache is the in-process control-plane cache (add-controlplane-cache): a
	// full-replication cache of the hot API-key/enterprise-trial/agent-directory
	// resolutions, fed by a leader-driven Spanner changelog fanned out over hedge.
	// Nil when the cache is disabled (Config.ControlPlane.Cache.Enabled=false), in
	// which case the resolvers read Spanner live as before. Built in run().
	CPCache *cpcache.Cache

	// CacheParams is the resolved control-plane-cache tuning (poll/reload
	// intervals, safety margin, D8 staleness budget), built once in run() from
	// Config.ControlPlane.Cache. Read by the leader producer, the self-heal loop,
	// and the security-sensitive resolvers.
	CacheParams CacheParams

	// ApprovalStore is the human-approval data layer in the control plane.
	// Nil when the deployment has no control-plane config, which causes
	// ApprovalService RPCs to report FailedPrecondition.
	ApprovalStore approvals.Backend

	// GatewayStore is the control-plane store for enterprise LLM/MCP gateway
	// policies, token and USD budgets, usage rollups, and audit events.
	GatewayStore gatewaystore.Backend

	// GatewayServer is the live ext_authz server when gateway.enabled is true,
	// used by GatewayService to invalidate per-enterprise policy/budget caches
	// immediately after admin mutations.
	GatewayServer *gateway.Server

	// GatewayAuth authenticates agentgateway instances when gateway.enabled is
	// true. GatewayService drops revoked tokens from its cache.
	GatewayAuth *gateway.GatewayAuthenticator

	// GatewayInvalidatePublisher optionally broadcasts gateway cache invalidations
	// ("config", "prices", or "token") to peer nodes over hedge after local
	// invalidation. Nil when cluster broadcasting is not wired.
	GatewayInvalidatePublisher func(kind, enterpriseID, tokenID string)

	// GatewayTokenCountInvalidator optionally drops the cached active gateway
	// token count for one enterprise when a token is revoked on a peer node.
	GatewayTokenCountInvalidator func(enterpriseID string)

	// GatewayOTLPEnabled and GatewayBodyRedaction report the active OTLP
	// receiver and redact.Scrubber status for GetGatewayStatus.
	GatewayOTLPEnabled   bool
	GatewayBodyRedaction bool
	// GatewayEnforcePlan is true when ext_authz refuses the traffic of an
	// enterprise past its gateway grace (gateway-in-trial), so WhoAmI tells the
	// console when that happens.
	GatewayEnforcePlan bool

	// Mailer is the platform's outbound mail path. NEVER nil once run() has built
	// it: an unconfigured deployment holds the logging implementation, so no caller
	// nil-checks before sending and no feature grows a "mail is off" branch. Whether
	// a message actually leaves the building is a property of which implementation
	// is behind this interface, and nothing above the seam can tell.
	Mailer mailer.Sender

	// FormationModels resolves a workspace's region to the generative model memory
	// formation runs in THAT region (add-memory-cognition). It is the only path from
	// a region to an endpoint, and it has no default: a region with no configured
	// model refuses formation rather than inferring in another region's. Nil when no
	// data-plane config is present, which refuses formation everywhere.
	FormationModels *cognition.Registry

	// FormationModel is the generative client formation calls through. Nil when
	// credentials could not be resolved at startup, in which case formation is
	// unavailable and every other surface is unaffected: this is the platform's only
	// direct outbound inference dependency, and nothing else routes through it.
	FormationModel cognition.Model

	// BYOFormationModels reaches enterprises' OWN formation models
	// (add-byo-formation-model) as each enterprise. Nil, or a source with neither
	// provider configured, when the deployment sets no `byoFormation` block: an
	// enterprise that has a model stored is then refused formation with "not
	// available on this deployment", never re-routed to FormationModel.
	BYOFormationModels BYOModelSource

	// MarketplaceParams is the resolved, validated AWS Marketplace billing config,
	// built once in run() from Config.Billing.AWSMarketplace. Its zero value means
	// the integration is not configured, which is what keeps the proxy route
	// unregistered, the SQS consumer stopped, and the BillingService RPCs inert.
	MarketplaceParams MarketplaceParams

	// Unmetered grants full enterprise-tier entitlements (no trial expiry or paid
	// plan gates) on self-hosted OSS deployments where no commercial billing or
	// plan plugin is registered.
	Unmetered bool

	// AgentEmbedderReady and DatasetEmbedderReady report whether a server-side
	// embedder has been installed on the active PostgreSQL agent/dataset stores.
	AgentEmbedderReady   bool
	DatasetEmbedderReady bool

	// Authority re-establishes a principal's authority for work the platform runs
	// after its request has gone (add-remote-mcp: submitted formations), through
	// the same interceptors the gRPC server chain runs. Built with that chain in
	// run(); nil when the server chain is not built, which leaves submitted
	// formations unable to run rather than running unauthorized.
	Authority *reauth.Authority

	// SubmittedFormations runs a submitted formation recovery found owed
	// (add-remote-mcp). Set by the memory service when it is constructed, since the
	// runner is the service's own formation path; nil before that, and on a node
	// that serves no memory, where recovery has nothing to run them with.
	SubmittedFormations FormationResumer
}

// FormationResumer runs one owed submitted formation to an outcome.
type FormationResumer interface {
	ResumeFormation(dbPath string, ref agentstore.FormationRef)
}

// StorageDriver returns the active storage driver, defaulting to Cloud Spanner
// when Storage was not explicitly opened (for example, in tests that construct
// app.Data directly).
func (d *Data) StorageDriver() jstorage.Driver {
	if d == nil || d.Storage == nil || d.Storage.Driver == "" {
		return jstorage.DriverSpanner
	}
	return d.Storage.Driver
}

// StorageCapabilities returns the active storage backend's declared
// capabilities. Defaults to Spanner capabilities when Storage is nil so
// direct-constructed test fixtures preserve existing behavior.
func (d *Data) StorageCapabilities() jstorage.Capabilities {
	if d != nil && d.Storage != nil {
		return d.Storage.Capabilities
	}
	caps, _ := jstorage.CapabilitiesFor(jstorage.DriverSpanner)
	return caps
}

// RegionEmbeddingReady reports whether server-side embeddings are actually
// usable for rc on the active storage backend.
func (d *Data) RegionEmbeddingReady(rc *RegionConfig) bool {
	if rc == nil {
		return false
	}
	if d != nil && d.Storage != nil && d.Storage.Driver == jstorage.DriverPostgres {
		return strings.TrimSpace(rc.EmbeddingProvider) != "" && d.AgentEmbedderReady
	}
	return rc.EmbeddingConfigured()
}

// LocationEmbeddingReady reports whether server-side embeddings are actually
// usable for le on the active storage backend.
func (d *Data) LocationEmbeddingReady(le *LocationEntry) bool {
	if le == nil {
		return false
	}
	if d != nil && d.Storage != nil && d.Storage.Driver == jstorage.DriverPostgres {
		return strings.TrimSpace(le.EmbeddingProvider) != "" && d.DatasetEmbedderReady
	}
	return le.EmbeddingConfigured()
}
