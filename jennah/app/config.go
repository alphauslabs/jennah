package app

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/cluster"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/embed"
	"github.com/alphauslabs/jennah/pkg/gateway"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	jstorage "github.com/alphauslabs/jennah/pkg/storage"
	"github.com/golang/glog"
)

// Config is the top-level jennah configuration, loaded from config.yaml.
type Config struct {
	GcpProject   string              `yaml:"gcpProject"`
	Storage      *StorageConfig      `yaml:"storage"`
	Cluster      *ClusterConfig      `yaml:"cluster"`
	ControlPlane *ControlPlaneConfig `yaml:"controlPlane"`
	Auth         *AuthConfig         `yaml:"auth"`
	DataPlane    *DataPlaneConfig    `yaml:"dataPlane"`
	Datastore    *DatastoreConfig    `yaml:"datastore"`
	Billing      *BillingConfig      `yaml:"billing"`
	Mail         *MailConfig         `yaml:"mail"`
	// FreeTierDormancy configures the sweeper that deletes inactive Free accounts
	// (add-free-tier). Absent means the defaults: stage "report", 90 days, notices
	// 30 and 7 days before deletion.
	FreeTierDormancy *FreeTierDormancyConfig `yaml:"freeTierDormancy"`
	// ByoFormation configures how the platform reaches enterprises' OWN formation
	// models (add-byo-formation-model, design D12). Absent, or a provider's values
	// absent, means that provider is not available on this deployment: preparing or
	// setting a model on it is refused, and an enterprise that already has one is
	// refused formation. Never re-routed to the platform's model.
	ByoFormation *ByoFormationConfig `yaml:"byoFormation"`
	// Approvals holds approval feature switches. Absent means every switch off.
	Approvals *ApprovalsConfig `yaml:"approvals"`
	// Gateway configures the optional agentgateway Envoy v3 ext_authz gRPC
	// endpoint on a dedicated internal listener (default :8085 when enabled).
	Gateway *GatewayConfig `yaml:"gateway"`
}

// ApprovalsConfig holds the approval feature switches.
type ApprovalsConfig struct {
	// QuestionsEnabled admits creating approvals of kind QUESTION
	// (add-approval-questions, design D8). Off by default: the backend's refusals
	// and the console's question rendering must be live everywhere before callers
	// can ask. It gates CREATION only. Reading, answering, and cancelling a question
	// work regardless, so turning it off later strands nothing.
	QuestionsEnabled bool `yaml:"questionsEnabled"`
}

// QuestionsEnabled reports whether questions may be created. Nil-safe.
func (c *Config) QuestionsEnabled() bool {
	return c != nil && c.Approvals != nil && c.Approvals.QuestionsEnabled
}

// ClusterConfig configures fleet orchestration and leader election:
//   - "hedge":    Cloud Spanner-backed hedge/v3 (GCP GKE / MIGs).
//   - "hedge-cb": PostgreSQL / Aurora DSQL + AWS ClockBound 3.0 hedge-cb (AWS ASG / EKS).
//   - "none":     Single-node standalone mode (local Docker Compose / dev).
//
// When omitted, Spanner deployments default to "hedge" and PostgreSQL
// deployments default to "none".
type ClusterConfig struct {
	Backend           string `yaml:"backend"`
	HostPort          string `yaml:"hostPort"`
	GrpcHostPort      string `yaml:"grpcHostPort"`
	LockTable         string `yaml:"lockTable"`
	LockName          string `yaml:"lockName"`
	LeaseSeconds      int64  `yaml:"leaseSeconds"`
	GroupSyncInterval string `yaml:"groupSyncInterval"`
	// EnsureTable controls whether hedge-cb creates its lock table on startup.
	// Nil defaults to true.
	EnsureTable *bool `yaml:"ensureTable"`
}

// ResolvedClusterConfig is the validated, defaulted form of ClusterConfig.
type ResolvedClusterConfig struct {
	Backend           cluster.Backend
	HostPort          string
	GrpcHostPort      string
	LockTable         string
	LockName          string
	LeaseSeconds      int64
	GroupSyncInterval time.Duration
	EnsureTable       bool
}

// ResolveCluster validates and defaults the cluster configuration for driver.
func (c *Config) ResolveCluster(driver jstorage.Driver, flagLockTable, flagLockName string) (ResolvedClusterConfig, error) {
	var raw ClusterConfig
	if c != nil && c.Cluster != nil {
		raw = *c.Cluster
	}

	var backend cluster.Backend
	if strings.TrimSpace(raw.Backend) == "" {
		if driver == jstorage.DriverSpanner {
			backend = cluster.BackendHedge
		} else {
			backend = cluster.BackendNone
		}
	} else {
		var err error
		backend, err = cluster.ParseBackend(raw.Backend)
		if err != nil {
			return ResolvedClusterConfig{}, fmt.Errorf("cluster.backend: %w", err)
		}
	}

	if backend == cluster.BackendHedge && driver != jstorage.DriverSpanner {
		return ResolvedClusterConfig{}, fmt.Errorf("cluster.backend %q requires storage.driver %q (got %q)", backend, jstorage.DriverSpanner, driver)
	}
	if backend == cluster.BackendHedgeCB && driver != jstorage.DriverPostgres {
		return ResolvedClusterConfig{}, fmt.Errorf("cluster.backend %q requires storage.driver %q (got %q)", backend, jstorage.DriverPostgres, driver)
	}

	leaseSeconds := raw.LeaseSeconds
	if leaseSeconds == 0 {
		leaseSeconds = cluster.DefaultLeaseSeconds
	} else if leaseSeconds < cluster.MinLeaseSeconds {
		return ResolvedClusterConfig{}, fmt.Errorf("cluster.leaseSeconds %d must be at least %d", leaseSeconds, cluster.MinLeaseSeconds)
	}

	syncInterval := cluster.DefaultGroupSyncInterval
	if s := strings.TrimSpace(raw.GroupSyncInterval); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil {
			return ResolvedClusterConfig{}, fmt.Errorf("cluster.groupSyncInterval %q: %w", s, err)
		}
		if d < cluster.MinGroupSyncInterval {
			return ResolvedClusterConfig{}, fmt.Errorf("cluster.groupSyncInterval %v must be at least %v", d, cluster.MinGroupSyncInterval)
		}
		syncInterval = d
	}

	lockTable := strings.TrimSpace(raw.LockTable)
	if lockTable == "" {
		if backend == cluster.BackendHedgeCB {
			if flagLockTable == "" || flagLockTable == cluster.DefaultSpannerLockTable {
				lockTable = cluster.DefaultPostgresLockTable
			} else {
				lockTable = flagLockTable
			}
		} else {
			lockTable = flagLockTable
			if lockTable == "" {
				lockTable = cluster.DefaultSpannerLockTable
			}
		}
	}

	lockName := strings.TrimSpace(raw.LockName)
	if lockName == "" {
		lockName = flagLockName
	}
	if lockName == "" {
		lockName = "jennah"
	}

	ensureTable := true
	if raw.EnsureTable != nil {
		ensureTable = *raw.EnsureTable
	}

	return ResolvedClusterConfig{
		Backend:           backend,
		HostPort:          strings.TrimSpace(raw.HostPort),
		GrpcHostPort:      strings.TrimSpace(raw.GrpcHostPort),
		LockTable:         lockTable,
		LockName:          lockName,
		LeaseSeconds:      leaseSeconds,
		GroupSyncInterval: syncInterval,
		EnsureTable:       ensureTable,
	}, nil
}

// GatewayConfig configures Jennah's agentgateway governance integration (Envoy
// v3 ext_authz gRPC server, native OTLP/gRPC TraceService receiver, pricing
// overrides, and optional S3 immutable audit sink).
type GatewayConfig struct {
	// Enabled turns on the dedicated ext_authz + OTLP gRPC listener. Default false.
	Enabled bool `yaml:"enabled"`
	// ExtAuthzAddr is the TCP listen address for envoy.service.auth.v3.Authorization
	// (and TraceService when otlpAddr is empty). Default ":8085".
	ExtAuthzAddr string `yaml:"extAuthzAddr"`
	// OTLPAddr is an optional separate TCP listen address for OTLP/gRPC
	// TraceService, LogsService, and MetricsService (for example, ":4317").
	// Empty shares ExtAuthzAddr.
	OTLPAddr string `yaml:"otlpAddr"`
	// OTLPHTTPAddr is an optional direct TCP listen address for OTLP/HTTP
	// (/v1/traces, /v1/logs, and /v1/metrics, for example, ":4318").
	OTLPHTTPAddr string `yaml:"otlpHTTPAddr"`
	// SharedSecret is an optional secret reference (env://, file://, aws-sm://,
	// aws-ssm://, or gcp-sm://) that agentgateway must send in gRPC metadata
	// header x-jennah-gateway-secret on Check and OTLP Export calls.
	SharedSecret string `yaml:"sharedSecret"`
	// RequireAuth refuses gateways that present neither SharedSecret nor an active
	// per-enterprise jennah_gw_ token, even when SharedSecret is empty. Default false.
	RequireAuth bool `yaml:"requireAuth"`
	// PublicControlPlaneURL is the address remote agentgateway instances connect to
	// (for example, "https://jennah-gw.example.com"), shown to admins who set one
	// up. It requires RequireAuth or SharedSecret.
	PublicControlPlaneURL string `yaml:"publicControlPlaneURL"`
	// PublicOTLPHTTPURL is the public base URL OTLP/HTTP exporters send
	// /v1/traces, /v1/logs, and /v1/metrics requests to (for example,
	// "https://jennah.example.com"). It requires RequireAuth or SharedSecret.
	PublicOTLPHTTPURL string `yaml:"publicOTLPHTTPURL"`
	// OTLPSink configures passive OTLP telemetry sink defaults (traces, logs,
	// and metrics).
	OTLPSink *GatewayOTLPSinkConfig `yaml:"otlpSink"`
	// DefaultEffect is "allow" (default) or "deny" when no rule matches.
	DefaultEffect string `yaml:"defaultEffect"`
	// FailureMode is "deny" (default, fail-closed) or "allow" (fail-open on
	// transient store and extension evaluator errors while keeping auth, static
	// YAML guardrails, header stripping, and requireApproval holds enforced).
	FailureMode string `yaml:"failureMode"`
	// StripAuthHeaders removes incoming authorization and x-api-key headers, and
	// x-goog-api-key when it holds the caller's Jennah credential,
	// before agentgateway forwards to upstream LLM providers. Nil defaults to true.
	StripAuthHeaders *bool `yaml:"stripAuthHeaders"`
	// StripAuthExcludePaths lists path prefixes or globs where incoming auth
	// headers are preserved (for example, ["/mcp"] so Jennah's remote MCP server
	// receives the caller's bearer token). Nil defaults to ["/mcp"].
	StripAuthExcludePaths []string `yaml:"stripAuthExcludePaths"`
	// MaxRequestsPerMinute limits gateway requests per enterprise (0 = unlimited).
	MaxRequestsPerMinute int `yaml:"maxRequestsPerMinute"`
	// PolicyCacheTTL bounds how long per-enterprise budget usage snapshots stay
	// cached in ext_authz (Go duration, default "5s").
	PolicyCacheTTL string `yaml:"policyCacheTTL"`
	// ConfigCacheTTL bounds how long per-enterprise DB policies and budget
	// definitions stay cached in ext_authz (Go duration, default "60s").
	ConfigCacheTTL string `yaml:"configCacheTTL"`
	// PriceCacheTTL bounds how long per-enterprise model prices stay cached
	// (Go duration, default "60s").
	PriceCacheTTL string `yaml:"priceCacheTTL"`
	// TokenCacheTTL bounds how long resolved jennah_gw_ tokens stay cached on
	// each node (Go duration, default "30s").
	TokenCacheTTL string `yaml:"tokenCacheTTL"`
	// DashboardUsageCacheTTL bounds how long GetGatewayUsage and
	// GetGatewayUsageSeries responses stay cached per node (Go duration, default
	// "60s"; "0s" disables caching).
	DashboardUsageCacheTTL string `yaml:"dashboardUsageCacheTTL"`
	// DashboardEventsCacheTTL bounds how long page-1 ListGatewayEvents responses
	// stay cached per node (Go duration, default "15s"; "0s" disables caching).
	DashboardEventsCacheTTL string `yaml:"dashboardEventsCacheTTL"`
	// BudgetHighWaterRatio is the budget utilization threshold in (0, 1] at or
	// above which OTLP ingestion triggers peer "usage" invalidations and ext_authz
	// bypasses bounded-staleness usage reads. Nil defaults to 0.8.
	BudgetHighWaterRatio *float64 `yaml:"budgetHighWaterRatio"`
	// BudgetInvalidationDebounce coalesces high-water peer "usage" invalidation
	// broadcasts per enterprise (Go duration, default "300ms").
	BudgetInvalidationDebounce string `yaml:"budgetInvalidationDebounce"`
	// TelemetryGapWindow sets the rolling window for comparing allowed LLM calls
	// against ingested OTLP LLM spans per gateway token (Go duration, default "5m").
	TelemetryGapWindow string `yaml:"telemetryGapWindow"`
	// TelemetryGapMinCalls sets the minimum allowed LLM calls within
	// TelemetryGapWindow before a telemetry-gap alert can fire. Nil defaults to 20.
	TelemetryGapMinCalls *int `yaml:"telemetryGapMinCalls"`
	// TelemetryGapAction is "warn" (default) or "deny" (HTTP 503
	// telemetry_unavailable on prolonged OTLP silence for LLM requests).
	TelemetryGapAction string `yaml:"telemetryGapAction"`
	// EventRetentionDays sets audit event TTL in days (default 90).
	EventRetentionDays int `yaml:"eventRetentionDays"`
	// Policies lists ordered static allow/deny and approval-gate rules.
	Policies []GatewayPolicyConfig `yaml:"policies"`
	// ModelPricing overrides or extends the built-in micro-USD pricing table.
	ModelPricing []GatewayModelPriceConfig `yaml:"modelPricing"`
	// UnpricedModels is "deny" (default) or "allow": what happens when a caller
	// covered by a USD budget asks for a model that has no price. Callers without
	// a USD budget are not affected.
	UnpricedModels string `yaml:"unpricedModels"`
	// EnforcePlan, on a metered server (Jennah Cloud), refuses the gateway
	// traffic of an enterprise whose plan stopped including the gateway more than
	// 14 days ago (gateway-in-trial). Default true. A self-hosted server has no
	// plans and never refuses for one, whatever this says.
	EnforcePlan *bool `yaml:"enforcePlan"`
	// MaxApprovalRequestsPerHour limits how many approvals one caller's held tool
	// calls can create on each replica (0 = unlimited). Nil defaults to 60.
	MaxApprovalRequestsPerHour *int `yaml:"maxApprovalRequestsPerHour"`
	// AuditS3 optionally batches gzipped JSONL audit events to S3 using ambient
	// AWS SDK v2 credentials. Nil disables S3 export.
	AuditS3 *GatewayAuditS3Config `yaml:"auditS3"`
}

// GatewayPolicyConfig is one YAML policy rule for pkg/gateway.
type GatewayPolicyConfig struct {
	ID              string   `yaml:"id"`
	Effect          string   `yaml:"effect"`
	Description     string   `yaml:"description"`
	EnterpriseIDs   []string `yaml:"enterpriseIDs"`
	Roles           []string `yaml:"roles"`
	KeyIDs          []string `yaml:"keyIDs"`
	Models          []string `yaml:"models"`
	MCPTools        []string `yaml:"mcpTools"`
	Paths           []string `yaml:"paths"`
	RequireApproval bool     `yaml:"requireApproval"`
	// Approvers lists the email addresses asked when RequireApproval holds a
	// request. Required for rules that name MCPTools, and needs an ID.
	Approvers []string `yaml:"approvers"`
	// ApprovalQuorum is "anyOne" (default) or "all" of the approvers.
	ApprovalQuorum string `yaml:"approvalQuorum"`
	// ApprovalTTL is how long the approvers have to decide, and the approval to be
	// used (Go duration, default "72h", at most "720h").
	ApprovalTTL      string `yaml:"approvalTTL"`
	CaptureDataset   string `yaml:"captureDataset"`
	CaptureBodies    bool   `yaml:"captureBodies"`
	OperatorEnforced bool   `yaml:"operatorEnforced"`
}

// PricingTable returns the server's model prices: ModelPricing, then the
// built-in table.
func (c ResolvedGatewayConfig) PricingTable() *gateway.PricingTable {
	overrides := make([]gateway.ModelPrice, 0, len(c.ModelPricing))
	for _, p := range c.ModelPricing {
		overrides = append(overrides, gateway.ModelPrice{
			Pattern:                    p.Pattern,
			InputMicrosPer1M:           p.InputMicrosPer1M,
			OutputMicrosPer1M:          p.OutputMicrosPer1M,
			CachedInputMicrosPer1M:     p.CachedInputMicrosPer1M,
			CacheWriteInputMicrosPer1M: p.CacheWriteInputMicrosPer1M,
			Long:                       (*gateway.LongContextPrice)(p.LongContext),
		})
	}
	return gateway.NewPricingTable(overrides)
}

// GatewayModelPriceConfig declares micro-USD per 1M token rates for a model
// name or '*' glob pattern.
type GatewayModelPriceConfig struct {
	Pattern                    string `yaml:"pattern"`
	InputMicrosPer1M           int64  `yaml:"inputMicrosPer1M"`
	OutputMicrosPer1M          int64  `yaml:"outputMicrosPer1M"`
	CachedInputMicrosPer1M     int64  `yaml:"cachedInputMicrosPer1M"`
	CacheWriteInputMicrosPer1M int64  `yaml:"cacheWriteInputMicrosPer1M"`
	// LongContext optionally sets the rates for long prompts.
	LongContext *GatewayLongContextPriceConfig `yaml:"longContext"`
}

// GatewayLongContextPriceConfig declares the rates for every token of a request
// whose input is longer than AboveInputTokens.
type GatewayLongContextPriceConfig struct {
	AboveInputTokens           int64 `yaml:"aboveInputTokens"`
	InputMicrosPer1M           int64 `yaml:"inputMicrosPer1M"`
	OutputMicrosPer1M          int64 `yaml:"outputMicrosPer1M"`
	CachedInputMicrosPer1M     int64 `yaml:"cachedInputMicrosPer1M"`
	CacheWriteInputMicrosPer1M int64 `yaml:"cacheWriteInputMicrosPer1M"`
}

// GatewayOTLPSinkConfig configures passive OTLP telemetry sink defaults.
type GatewayOTLPSinkConfig struct {
	// DefaultEnterpriseID is an optional fallback when an OTLP item omits an org
	// attribute under sharedSecret or unauthenticated local dev.
	DefaultEnterpriseID string `yaml:"defaultEnterpriseID"`
	// CountTowardBudgets controls whether passive OTLP telemetry increments
	// inline GatewayBudgetUsage rollups. Defaults to false.
	CountTowardBudgets bool `yaml:"countTowardBudgets"`
	// MaxRequestBytes bounds raw and gzip-decompressed OTLP/HTTP request bodies.
	// Defaults to 8 MiB (8388608).
	MaxRequestBytes int `yaml:"maxRequestBytes"`
	// CaptureDataset is an optional operator default Dataset name for opt-in
	// trace, event, and metric capture.
	CaptureDataset string `yaml:"captureDataset"`
	// CaptureBodies enables prompt, response, and user-prompt body capture by
	// default. Requires CaptureDataset.
	CaptureBodies bool `yaml:"captureBodies"`
	// MetricsTable is the table name inside the capture dataset used for OTLP
	// metrics. Defaults to "otel_metrics".
	MetricsTable string `yaml:"metricsTable"`
}

// GatewayAuditS3Config configures optional gzipped JSONL audit batching to S3.
type GatewayAuditS3Config struct {
	Bucket        string `yaml:"bucket"`
	Prefix        string `yaml:"prefix"`
	Region        string `yaml:"region"`
	FlushInterval string `yaml:"flushInterval"`
	MaxBatchSize  int    `yaml:"maxBatchSize"`
}

// ResolvedGatewayAuditS3Config is the validated form of GatewayAuditS3Config.
type ResolvedGatewayAuditS3Config struct {
	Bucket        string
	Prefix        string
	Region        string
	FlushInterval time.Duration
	MaxBatchSize  int
}

// ResolvedGatewayConfig is the validated, defaulted form of GatewayConfig.
type ResolvedGatewayConfig struct {
	Enabled                    bool
	ExtAuthzAddr               string
	OTLPAddr                   string
	OTLPHTTPAddr               string
	SharedSecret               string
	RequireAuth                bool
	PublicControlPlaneURL      string
	PublicOTLPHTTPURL          string
	OTLPSink                   gateway.OTLPSinkConfig
	Policy                     gateway.PolicySet
	FailureMode                gateway.FailureMode
	StripAuthHeaders           bool
	StripAuthExcludePaths      []string
	MaxRequestsPerMinute       int
	PolicyCacheTTL             time.Duration
	ConfigCacheTTL             time.Duration
	PriceCacheTTL              time.Duration
	TokenCacheTTL              time.Duration
	DashboardUsageCacheTTL     time.Duration
	DashboardEventsCacheTTL    time.Duration
	BudgetHighWaterRatio       float64
	BudgetInvalidationDebounce time.Duration
	TelemetryGapWindow         time.Duration
	TelemetryGapMinCalls       int
	TelemetryGapAction         gateway.TelemetryGapAction
	EventRetentionDays         int
	ModelPricing               []GatewayModelPriceConfig
	AllowUnpricedModels        bool
	// EnforcePlan is gateway.enforcePlan, default true. The server also turns it
	// off when it is unmetered.
	EnforcePlan bool
	// MaxApprovalRequestsPerHour is per caller and replica; 0 is unlimited.
	MaxApprovalRequestsPerHour int
	AuditS3                    *ResolvedGatewayAuditS3Config
}

func resolvePublicGatewayURL(field, raw string, g *GatewayConfig) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil ||
		strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%s %q must be an http or https URL with only a host and optional port", field, raw)
	}
	if !g.RequireAuth && strings.TrimSpace(g.SharedSecret) == "" {
		return "", fmt.Errorf("%s requires gateway.requireAuth or gateway.sharedSecret", field)
	}
	return u.Scheme + "://" + u.Host, nil
}

// resolvePublicControlPlaneURL validates gateway.publicControlPlaneURL. A public
// address without authentication would let anyone call ext_authz and write usage
// for any enterprise, so that combination is an error.
func resolvePublicControlPlaneURL(g *GatewayConfig) (string, error) {
	return resolvePublicGatewayURL("gateway.publicControlPlaneURL", g.PublicControlPlaneURL, g)
}

func resolveOTLPSink(g *GatewayOTLPSinkConfig) (gateway.OTLPSinkConfig, error) {
	out := gateway.OTLPSinkConfig{
		MaxRequestBytes: gateway.DefaultOTLPMaxRequestBytes,
		MetricsTable:    gateway.DefaultMetricsTableName,
	}
	if g == nil {
		return out, nil
	}
	out.DefaultEnterpriseID = strings.TrimSpace(g.DefaultEnterpriseID)
	out.CountTowardBudgets = g.CountTowardBudgets
	if g.MaxRequestBytes < 0 {
		return gateway.OTLPSinkConfig{}, fmt.Errorf("gateway.otlpSink.maxRequestBytes %d must be non-negative", g.MaxRequestBytes)
	}
	if g.MaxRequestBytes > 0 {
		out.MaxRequestBytes = g.MaxRequestBytes
	}
	out.CaptureDataset = strings.TrimSpace(g.CaptureDataset)
	out.CaptureBodies = g.CaptureBodies
	if out.CaptureBodies && out.CaptureDataset == "" {
		return gateway.OTLPSinkConfig{}, errors.New("gateway.otlpSink.captureBodies requires gateway.otlpSink.captureDataset")
	}
	if tbl := strings.TrimSpace(g.MetricsTable); tbl != "" {
		out.MetricsTable = tbl
	}
	return out, nil
}

// resolveApprovalTerms reads who a static rule asks for approval. Whether the
// caller's enterprise may address them is known only when it is asked.
func resolveApprovalTerms(r GatewayPolicyConfig) (gatewaystore.ApprovalTerms, error) {
	terms := gatewaystore.ApprovalTerms{Approvers: r.Approvers}
	switch strings.ToLower(strings.TrimSpace(r.ApprovalQuorum)) {
	case "":
	case "anyone":
		terms.Quorum = approvals.QuorumAnyOne
	case "all":
		terms.Quorum = approvals.QuorumAll
	default:
		return terms, fmt.Errorf("approvalQuorum %q must be \"anyOne\" or \"all\"", r.ApprovalQuorum)
	}
	if raw := strings.TrimSpace(r.ApprovalTTL); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return terms, fmt.Errorf("approvalTTL %q must be a positive Go duration", raw)
		}
		terms.TTL = d
	}
	terms, err := terms.Normalize(r.RequireApproval, r.MCPTools)
	if err != nil {
		return terms, err
	}
	// The ID is part of what an approval covers. Without one it would be the
	// rule's position, which changes when another rule is added above it.
	if len(terms.Approvers) > 0 && strings.TrimSpace(r.ID) == "" {
		return terms, errors.New("a policy that names approvers needs an id")
	}
	return terms, nil
}

// ResolveGateway validates and defaults the gateway configuration.
func (c *Config) ResolveGateway() (ResolvedGatewayConfig, error) {
	if c == nil || c.Gateway == nil || !c.Gateway.Enabled {
		return ResolvedGatewayConfig{}, nil
	}
	g := c.Gateway
	addr := strings.TrimSpace(g.ExtAuthzAddr)
	if addr == "" {
		addr = ":8085"
	}
	defEffect, err := gateway.ParseEffect(g.DefaultEffect)
	if err != nil {
		return ResolvedGatewayConfig{}, fmt.Errorf("gateway.defaultEffect: %w", err)
	}
	failureMode, err := gateway.ParseFailureMode(g.FailureMode)
	if err != nil {
		return ResolvedGatewayConfig{}, fmt.Errorf("gateway.failureMode: %w", err)
	}
	publicURL, err := resolvePublicControlPlaneURL(g)
	if err != nil {
		return ResolvedGatewayConfig{}, err
	}
	publicOTLPURL, err := resolvePublicGatewayURL("gateway.publicOTLPHTTPURL", g.PublicOTLPHTTPURL, g)
	if err != nil {
		return ResolvedGatewayConfig{}, err
	}
	otlpSink, err := resolveOTLPSink(g.OTLPSink)
	if err != nil {
		return ResolvedGatewayConfig{}, err
	}
	if g.MaxRequestsPerMinute < 0 {
		return ResolvedGatewayConfig{}, fmt.Errorf("gateway.maxRequestsPerMinute %d must be non-negative", g.MaxRequestsPerMinute)
	}
	approvalsPerHour := 60
	if g.MaxApprovalRequestsPerHour != nil {
		if approvalsPerHour = *g.MaxApprovalRequestsPerHour; approvalsPerHour < 0 {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.maxApprovalRequestsPerHour %d must be non-negative", approvalsPerHour)
		}
	}
	if g.EventRetentionDays < 0 {
		return ResolvedGatewayConfig{}, fmt.Errorf("gateway.eventRetentionDays %d must be non-negative", g.EventRetentionDays)
	}
	retentionDays := g.EventRetentionDays
	if retentionDays == 0 {
		retentionDays = 90
	}
	cacheTTL := 5 * time.Second
	if raw := strings.TrimSpace(g.PolicyCacheTTL); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.policyCacheTTL %q must be a positive Go duration", raw)
		}
		cacheTTL = d
	}
	configCacheTTL := 60 * time.Second
	if raw := strings.TrimSpace(g.ConfigCacheTTL); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.configCacheTTL %q must be a positive Go duration", raw)
		}
		configCacheTTL = d
	}
	priceCacheTTL := 60 * time.Second
	if raw := strings.TrimSpace(g.PriceCacheTTL); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.priceCacheTTL %q must be a positive Go duration", raw)
		}
		priceCacheTTL = d
	}
	tokenCacheTTL := 30 * time.Second
	if raw := strings.TrimSpace(g.TokenCacheTTL); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.tokenCacheTTL %q must be a positive Go duration", raw)
		}
		tokenCacheTTL = d
	}
	dashboardUsageCacheTTL := 60 * time.Second
	if raw := strings.TrimSpace(g.DashboardUsageCacheTTL); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.dashboardUsageCacheTTL %q must be a non-negative Go duration", raw)
		}
		dashboardUsageCacheTTL = d
	}
	dashboardEventsCacheTTL := 15 * time.Second
	if raw := strings.TrimSpace(g.DashboardEventsCacheTTL); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.dashboardEventsCacheTTL %q must be a non-negative Go duration", raw)
		}
		dashboardEventsCacheTTL = d
	}
	budgetHighWaterRatio := 0.8
	if g.BudgetHighWaterRatio != nil {
		v := *g.BudgetHighWaterRatio
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > 1 {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.budgetHighWaterRatio %v must be in (0, 1]", v)
		}
		budgetHighWaterRatio = v
	}
	budgetInvalidationDebounce := 300 * time.Millisecond
	if raw := strings.TrimSpace(g.BudgetInvalidationDebounce); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.budgetInvalidationDebounce %q must be a positive Go duration", raw)
		}
		budgetInvalidationDebounce = d
	}
	telemetryGapWindow := 5 * time.Minute
	if raw := strings.TrimSpace(g.TelemetryGapWindow); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.telemetryGapWindow %q must be a positive Go duration", raw)
		}
		telemetryGapWindow = d
	}
	telemetryGapMinCalls := 20
	if g.TelemetryGapMinCalls != nil {
		if *g.TelemetryGapMinCalls <= 0 {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.telemetryGapMinCalls %d must be positive", *g.TelemetryGapMinCalls)
		}
		telemetryGapMinCalls = *g.TelemetryGapMinCalls
	}
	telemetryGapAction, err := gateway.ParseTelemetryGapAction(g.TelemetryGapAction)
	if err != nil {
		return ResolvedGatewayConfig{}, fmt.Errorf("gateway.telemetryGapAction: %w", err)
	}

	rules := make([]gateway.Rule, 0, len(g.Policies))
	for i, r := range g.Policies {
		eff, err := gateway.ParseEffect(r.Effect)
		if err != nil {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.policies[%d].effect: %w", i, err)
		}
		captureDS := strings.TrimSpace(r.CaptureDataset)
		if r.CaptureBodies && captureDS == "" {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.policies[%d]: captureBodies requires captureDataset", i)
		}
		terms, err := resolveApprovalTerms(r)
		if err != nil {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.policies[%d]: %w", i, err)
		}
		rules = append(rules, gateway.Rule{
			ID:               strings.TrimSpace(r.ID),
			Effect:           eff,
			Description:      strings.TrimSpace(r.Description),
			EnterpriseIDs:    r.EnterpriseIDs,
			Roles:            r.Roles,
			KeyIDs:           r.KeyIDs,
			Models:           r.Models,
			MCPTools:         r.MCPTools,
			Paths:            r.Paths,
			RequireApproval:  r.RequireApproval,
			Approval:         terms,
			CaptureDataset:   captureDS,
			CaptureBodies:    r.CaptureBodies,
			OperatorEnforced: r.OperatorEnforced,
		})
	}

	pricing := make([]GatewayModelPriceConfig, 0, len(g.ModelPricing))
	for i, p := range g.ModelPricing {
		pat := strings.TrimSpace(p.Pattern)
		if pat == "" {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.modelPricing[%d].pattern is required", i)
		}
		if p.InputMicrosPer1M < 0 || p.OutputMicrosPer1M < 0 || p.CachedInputMicrosPer1M < 0 || p.CacheWriteInputMicrosPer1M < 0 {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.modelPricing[%d]: rates must be non-negative", i)
		}
		if l := p.LongContext; l != nil {
			if l.AboveInputTokens <= 0 {
				return ResolvedGatewayConfig{}, fmt.Errorf("gateway.modelPricing[%d].longContext.aboveInputTokens must be positive", i)
			}
			if l.InputMicrosPer1M < 0 || l.OutputMicrosPer1M < 0 || l.CachedInputMicrosPer1M < 0 || l.CacheWriteInputMicrosPer1M < 0 {
				return ResolvedGatewayConfig{}, fmt.Errorf("gateway.modelPricing[%d].longContext: rates must be non-negative", i)
			}
		}
		pricing = append(pricing, GatewayModelPriceConfig{
			Pattern:                    pat,
			InputMicrosPer1M:           p.InputMicrosPer1M,
			OutputMicrosPer1M:          p.OutputMicrosPer1M,
			CachedInputMicrosPer1M:     p.CachedInputMicrosPer1M,
			CacheWriteInputMicrosPer1M: p.CacheWriteInputMicrosPer1M,
			LongContext:                p.LongContext,
		})
	}

	var allowUnpriced bool
	switch strings.ToLower(strings.TrimSpace(g.UnpricedModels)) {
	case "", "deny":
	case "allow":
		allowUnpriced = true
	default:
		return ResolvedGatewayConfig{}, fmt.Errorf("gateway.unpricedModels %q must be \"deny\" or \"allow\"", g.UnpricedModels)
	}

	var auditS3 *ResolvedGatewayAuditS3Config
	if g.AuditS3 != nil {
		bucket := strings.TrimSpace(g.AuditS3.Bucket)
		if bucket == "" {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.auditS3.bucket is required")
		}
		flush := 30 * time.Second
		if raw := strings.TrimSpace(g.AuditS3.FlushInterval); raw != "" {
			d, err := time.ParseDuration(raw)
			if err != nil || d <= 0 {
				return ResolvedGatewayConfig{}, fmt.Errorf("gateway.auditS3.flushInterval %q must be a positive Go duration", raw)
			}
			flush = d
		}
		batch := g.AuditS3.MaxBatchSize
		if batch < 0 {
			return ResolvedGatewayConfig{}, fmt.Errorf("gateway.auditS3.maxBatchSize %d must be non-negative", batch)
		}
		if batch == 0 {
			batch = 500
		}
		auditS3 = &ResolvedGatewayAuditS3Config{
			Bucket:        bucket,
			Prefix:        strings.Trim(strings.TrimSpace(g.AuditS3.Prefix), "/"),
			Region:        strings.TrimSpace(g.AuditS3.Region),
			FlushInterval: flush,
			MaxBatchSize:  batch,
		}
	}

	stripAuth := true
	if g.StripAuthHeaders != nil {
		stripAuth = *g.StripAuthHeaders
	}
	excludes := g.StripAuthExcludePaths
	if excludes == nil {
		excludes = []string{"/mcp"}
	}
	return ResolvedGatewayConfig{
		Enabled:               true,
		ExtAuthzAddr:          addr,
		OTLPAddr:              strings.TrimSpace(g.OTLPAddr),
		OTLPHTTPAddr:          strings.TrimSpace(g.OTLPHTTPAddr),
		SharedSecret:          strings.TrimSpace(g.SharedSecret),
		RequireAuth:           g.RequireAuth,
		PublicControlPlaneURL: publicURL,
		PublicOTLPHTTPURL:     publicOTLPURL,
		OTLPSink:              otlpSink,
		Policy: gateway.PolicySet{
			DefaultEffect: defEffect,
			Rules:         rules,
		},
		FailureMode:                failureMode,
		StripAuthHeaders:           stripAuth,
		StripAuthExcludePaths:      excludes,
		MaxRequestsPerMinute:       g.MaxRequestsPerMinute,
		PolicyCacheTTL:             cacheTTL,
		ConfigCacheTTL:             configCacheTTL,
		PriceCacheTTL:              priceCacheTTL,
		TokenCacheTTL:              tokenCacheTTL,
		DashboardUsageCacheTTL:     dashboardUsageCacheTTL,
		DashboardEventsCacheTTL:    dashboardEventsCacheTTL,
		BudgetHighWaterRatio:       budgetHighWaterRatio,
		BudgetInvalidationDebounce: budgetInvalidationDebounce,
		TelemetryGapWindow:         telemetryGapWindow,
		TelemetryGapMinCalls:       telemetryGapMinCalls,
		TelemetryGapAction:         telemetryGapAction,
		EventRetentionDays:         retentionDays,
		ModelPricing:               pricing,
		MaxApprovalRequestsPerHour: approvalsPerHour,
		AllowUnpricedModels:        allowUnpriced,
		EnforcePlan:                g.EnforcePlan == nil || *g.EnforcePlan,
		AuditS3:                    auditS3,
	}, nil
}

// ByoFormationConfig is the identity configuration behind BYO formation models.
// Every value is an identifier; nothing here is a secret. (Enterprises' Claude API
// keys are held in AnthropicSecretProject, never here.)
type ByoFormationConfig struct {
	// AWSBrokerRoleARN is the platform's broker role, assumed by web-identity
	// federation from the serving VM's Google identity and trusted by customers'
	// roles. Set together with IDTokenAudience, or neither: Bedrock is then off.
	AWSBrokerRoleARN string `yaml:"awsBrokerRoleArn"`
	// IDTokenAudience is the audience of the Google ID token presented to AWS. It
	// must match the audience the broker role's OIDC trust condition names.
	IDTokenAudience string `yaml:"idTokenAudience"`
	// AWSSTSRegion is the STS regional endpoint both role hops use. Default
	// us-east-1.
	AWSSTSRegion string `yaml:"awsStsRegion"`
	// VertexServiceAccountProject is the GCP project holding the per-enterprise
	// service accounts. Empty: Vertex is off.
	VertexServiceAccountProject string `yaml:"vertexServiceAccountProject"`
	// AWSRoleTemplateURL is the published CloudFormation template that creates a
	// customer's Bedrock role (deploy/byo/bedrock-role.yaml), at an immutable
	// versioned S3 key. Optional: without it, Bedrock setup offers only the manual
	// trust policy.
	AWSRoleTemplateURL string `yaml:"awsRoleTemplateUrl"`
	// AnthropicSecretProject is the GCP project whose Secret Manager holds each
	// enterprise's Claude API key, one `jbyo-anthropic-` secret per enterprise. The
	// serving identity's Secret Manager rights there are limited by an IAM
	// condition to those secrets, since the project may also hold the platform's
	// own secrets. Changing it to another project is a migration,
	// not a config edit: stored models name their key's version in this project.
	// Empty: Anthropic is off.
	AnthropicSecretProject string `yaml:"anthropicSecretProject"`
	// BedrockAllowAmbientCredentials allows Bedrock formation models with an
	// empty role_arn to authenticate with the serving process's ambient AWS
	// credentials (IRSA, EKS Pod Identity, ECS task role, or EC2 instance
	// profile). Intended for single-tenant or self-hosted AWS VPC deployments;
	// keep false on multi-tenant SaaS deployments.
	BedrockAllowAmbientCredentials bool `yaml:"bedrockAllowAmbientCredentials"`
	// OpenAICompatible enables OpenAI-compatible formation model endpoints
	// (such as agentgateway, vLLM, SGLang, Ollama, or OpenAI).
	OpenAICompatible bool `yaml:"openAICompatible"`
}

// gcpProjectIDRe is a GCP project id: 6-30 lowercase letters, digits and hyphens,
// starting with a letter and not ending with a hyphen.
var gcpProjectIDRe = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

// awsRoleARNRe is an IAM role ARN in the commercial partition or GovCloud/China.
var awsRoleARNRe = regexp.MustCompile(`^arn:aws(-[a-z]+)*:iam::\d{12}:role/[\w+=,.@/-]+$`)

// ByoFormationSettings resolves and validates the BYO formation configuration.
// The server refuses to start on an error: a half-configured provider would start
// clean and then refuse every formation of every enterprise that uses it.
func (c *Config) ByoFormationSettings() (ByoFormationConfig, error) {
	if c.ByoFormation == nil {
		return ByoFormationConfig{}, nil
	}
	b := *c.ByoFormation
	switch {
	case (b.AWSBrokerRoleARN == "") != (b.IDTokenAudience == ""):
		return ByoFormationConfig{}, fmt.Errorf("byoFormation: awsBrokerRoleArn and idTokenAudience are set together or not at all")
	case b.AWSBrokerRoleARN != "" && !awsRoleARNRe.MatchString(b.AWSBrokerRoleARN):
		return ByoFormationConfig{}, fmt.Errorf("byoFormation: awsBrokerRoleArn %q is not an IAM role ARN", b.AWSBrokerRoleARN)
	}
	if p := b.AnthropicSecretProject; p != "" && !gcpProjectIDRe.MatchString(p) {
		return ByoFormationConfig{}, fmt.Errorf("byoFormation: anthropicSecretProject %q is not a GCP project id", p)
	}
	if u := b.AWSRoleTemplateURL; u != "" && !strings.HasPrefix(u, "https://") {
		return ByoFormationConfig{}, fmt.Errorf("byoFormation: awsRoleTemplateUrl %q must be an https URL", u)
	}
	if b.AWSBrokerRoleARN != "" && b.AWSSTSRegion == "" {
		b.AWSSTSRegion = "us-east-1"
	}
	return b, nil
}

// BedrockEnabled, VertexEnabled, AnthropicEnabled, and OpenAICompatibleEnabled
// report which providers the settings configure.
func (b ByoFormationConfig) BedrockEnabled() bool {
	return b.AWSBrokerRoleARN != "" || b.BedrockAllowAmbientCredentials
}
func (b ByoFormationConfig) BedrockBrokerEnabled() bool    { return b.AWSBrokerRoleARN != "" }
func (b ByoFormationConfig) VertexEnabled() bool           { return b.VertexServiceAccountProject != "" }
func (b ByoFormationConfig) AnthropicEnabled() bool        { return b.AnthropicSecretProject != "" }
func (b ByoFormationConfig) OpenAICompatibleEnabled() bool { return b.OpenAICompatible }

// FreeTierDormancyConfig is the dormancy sweeper's configuration. Days rather
// than durations, because the thresholds are calendar-scale and a duration string
// has no day unit.
type FreeTierDormancyConfig struct {
	// Stage is "report" (evaluate and log only; the default), "notify" (send
	// notices, delete nothing), or "delete".
	Stage string `yaml:"stage"`
	// InactiveAfterDays is how long a Free enterprise must be inactive before it is
	// deleted. At least 60; default 90.
	InactiveAfterDays int `yaml:"inactiveAfterDays"`
	// NoticeLeadDays are the notice leads before deletion, longest first; default
	// [30, 7].
	NoticeLeadDays []int `yaml:"noticeLeadDays"`
}

// ControlPlaneConfig groups the control-plane settings under one key: MainDB
// (the Spanner database holding all control-plane state — users, enterprises,
// API keys, sessions, the agent routing directory) and the optional in-process
// control-plane cache that fronts the hot resolvers over that database.
type ControlPlaneConfig struct {
	// MainDB is the full Spanner database path for the control plane, e.g.
	// projects/<project>/instances/<instance>/databases/main.
	MainDB string `yaml:"mainDB"`
	// Cache tunes the in-process control-plane cache; optional, defaults OFF.
	Cache *ControlPlaneCacheConfig `yaml:"cache"`
	// ReconcileDeploymentRegion designates WHICH deployment's leader runs the
	// lifecycle reconciliation sweep. It is the GCE region of the MIG, as
	// subcmds.getRegion reports it (e.g. "us-central1"), NOT a Jennah region id.
	//
	// WHY A DESIGNATION IS NEEDED AT ALL. The hedge lock name is suffixed with the
	// deployment region (`jennah-<region>`, see subcmds/run.go), so leadership is
	// PER-REGION: with N regional MIGs there are N simultaneous leaders, each with
	// IsLeader==1. A sweep gated on leadership alone would therefore run once per
	// region, and since the configured database list is fleet-uniform, every one of
	// them would sweep the same scopes. That is not a correctness problem — the
	// journal's Claim is a compare-and-set, so two sweepers cannot drive one intent —
	// but it multiplies schema-change traffic against shared data-plane databases by
	// the number of regions, and schema-change throughput is the real Spanner bound
	// those databases are packed against.
	//
	// FLEET-UNIFORM, AND NOT OVERRIDABLE PER REGION. This value must be identical in
	// every deployment's config: it names one owner for a fleet-wide singleton. Set
	// per-region through an overlay, it would produce either several owners or none.
	// It belongs to the same class as MainDB and the auth block — global by nature —
	// which is why it lives in this block rather than under dataPlane.regions.
	//
	// EMPTY MEANS THE SWEEP DOES NOT RUN, and that is reported loudly rather than
	// assumed: a silently disabled reconciler is the same shape of defect the
	// reconciler exists to fix. The operator subcommand still works, so an unset
	// value degrades to manual repair rather than to nothing.
	ReconcileDeploymentRegion string `yaml:"reconcileDeploymentRegion"`
}

// reconcileRegionLooksLikeJennahID reports whether s has the shape of a Jennah
// region identifier, which is exactly the wrong thing to put in
// ReconcileDeploymentRegion.
//
// The two vocabularies look similar and are deliberately disjoint: a Jennah region
// id is provider-neutral `<geo>-<direction>-<ordinal>` ("us-east-1"), while this
// field takes the cloud provider's region ("us-central1"). Pasting one for the other
// is the likely mistake, and its consequence is silent — no leader's region would
// ever match, so the sweep would never run and nothing would look wrong. Catching
// the confusion by shape turns that into a startup error.
func reconcileRegionLooksLikeJennahID(s string) bool { return regionIDRe.MatchString(s) }

// ReconcileDeploymentRegion returns the designated sweep owner, or "" when no
// controlPlane block is present. Nil-safe for the same reason MainDB is.
func (c *Config) ReconcileDeploymentRegion() string {
	if c.ControlPlane == nil {
		return ""
	}
	return c.ControlPlane.ReconcileDeploymentRegion
}

// ValidateDeploymentRegionKey rejects a value shaped like a Jennah region id, naming
// the offending key so the error is actionable. Empty is valid and means the job it
// designates does not run.
//
// Shared rather than written per key: every fleet-wide singleton designation takes a
// DEPLOYMENT region, and every one of them can be broken the same quiet way — a Jennah
// region id matches no deployment, so the job silently never runs. One validator means
// a second singleton cannot ship with a weaker check than the first.
func ValidateDeploymentRegionKey(key, value string) error {
	if value == "" {
		return nil
	}
	if reconcileRegionLooksLikeJennahID(value) {
		return fmt.Errorf("%s %q looks like a Jennah region id; this field takes the MIG's "+
			"cloud region as reported by the instance metadata (e.g. \"us-central1\"), not a "+
			"Jennah region id (e.g. \"us-east-1\")", key, value)
	}
	return nil
}

// ownsSingleton reports whether the node running in deploymentRegion is the owner
// designated by configured.
//
// Both empties are deliberate refusals rather than conveniences. An unset designation
// means the job runs NOWHERE — the alternative, "everyone runs it", is the
// per-region fan-out a designation exists to prevent, and it would surface only once a
// second region was deployed. An unknown running region never owns anything either:
// subcmds.getRegion fails off GCE, and a developer's laptop must not decide it owns a
// production singleton.
func ownsSingleton(configured, deploymentRegion string) bool {
	return configured != "" && deploymentRegion != "" && configured == deploymentRegion
}

// ValidateReconcileDeploymentRegion rejects a value that is shaped like a Jennah
// region id. Empty is valid and means the sweep does not run.
func (c *Config) ValidateReconcileDeploymentRegion() error {
	return ValidateDeploymentRegionKey("controlPlane.reconcileDeploymentRegion", c.ReconcileDeploymentRegion())
}

// ShouldRunReconcileSweep reports whether the node running in deploymentRegion is
// the designated sweep owner. Callers additionally require leadership.
//
// Evaluated per tick rather than captured once, so losing an election — or a config
// reload that moves ownership — stops this node sweeping without a restart.
func (c *Config) ShouldRunReconcileSweep(deploymentRegion string) bool {
	return ownsSingleton(c.ReconcileDeploymentRegion(), deploymentRegion)
}

// MainDB returns the configured Spanner control-plane database path, or "" when
// none is set. Checks controlPlane.mainDB first and falls back to
// storage.spanner.controlPlaneDB so legacy and new config shapes both work.
func (c *Config) MainDB() string {
	if c == nil {
		return ""
	}
	if c.ControlPlane != nil && c.ControlPlane.MainDB != "" {
		return c.ControlPlane.MainDB
	}
	if c.Storage != nil && c.Storage.Spanner != nil {
		return c.Storage.Spanner.ControlPlaneDB
	}
	return ""
}

// ControlPlaneCacheConfig tunes the in-process control-plane cache
// (add-controlplane-cache). It is optional and defaults OFF: with no block (or
// enabled=false) the hot resolvers read Spanner live, exactly as before. The
// duration fields are Go durations (e.g. "1s", "5m"); empty values fall back to
// the defaults documented on CacheParams.
type ControlPlaneCacheConfig struct {
	Enabled         bool   `yaml:"enabled"`         // master switch (default false)
	PollInterval    string `yaml:"pollInterval"`    // leader poll gap (default 1s)
	SafetyMargin    string `yaml:"safetyMargin"`    // scan ceiling below now() (default 2s)
	ReloadInterval  string `yaml:"reloadInterval"`  // per-node self-heal reload (default 5m)
	StalenessBudget string `yaml:"stalenessBudget"` // D8 revocation TTL (default 5s)
	// TouchCoalesceWindow bounds how often an API key's LastUsedAt is written back
	// (default 5m). TouchAPIKey fires per API-key request and each write commits
	// through the control-plane leader, so this collapses per-request write churn
	// to one write per key per window. Independent of Enabled — coalescing applies
	// even with the cache off — but lives here as it tunes the same write path.
	TouchCoalesceWindow string `yaml:"touchCoalesceWindow"`
	// ReadMaxStaleness sets the read mode for the cache-fronted control-plane hot
	// resolvers (API-key/enterprise/agent-directory lookups). This is a per-
	// deployment knob: each regional MIG ships its own config. Empty/absent =
	// default 15s bounded staleness (weak) — the caller-local replica serves the
	// read with no cross-region hop to the nam leader, right for a MIG far from the
	// leader (e.g. asia). Set "0s" to opt into strong reads, sensible only for a
	// MIG co-located with the nam leader (near-zero latency, up-to-the-moment).
	// Applies whether or not the cache is enabled (it is the cache fall-through /
	// live read path).
	ReadMaxStaleness string `yaml:"readMaxStaleness"`
	// CatalogMaxAge enables and bounds the per-dataset schema-catalog cache
	// (add-catalog-cache). Empty or "0s" leaves it OFF, which is the default and the
	// pre-existing behavior: every application request reads the dataset's catalog
	// from the control plane.
	//
	// A DURATION IS THE WHOLE SWITCH — there is no separate `enabled` flag, so a
	// deployment cannot end up nominally enabled with a zero bound.
	//
	// It is INDEPENDENT of Enabled above. The catalog cache is a different mechanism
	// with a different target (a per-dataset assembled catalog, not a replicated row),
	// and it must not be silently switched off because the control-plane row cache
	// happens to be disabled.
	//
	// It MUST NOT exceed ReadMaxStaleness where that is > 0, and ResolveCacheParams
	// clamps it if it does — see the clamp there for why.
	CatalogMaxAge string `yaml:"catalogMaxAge"`
	// CatalogMaxEntries bounds how many datasets' catalogs one node holds (default
	// 512). Counted rather than sized in bytes: a catalog runs from three columns to
	// hundreds of tables of hundreds of columns across tiers, so byte accounting would
	// be guesswork. Ignored when CatalogMaxAge leaves the cache off.
	CatalogMaxEntries int `yaml:"catalogMaxEntries"`
}

// CacheParams is the resolved (parsed, defaulted) form of ControlPlaneCacheConfig,
// built once in run() and shared by the leader producer, the self-heal loop, and
// the security-sensitive resolvers (StalenessBudget drives the D8 TTL re-check).
type CacheParams struct {
	Enabled             bool
	PollInterval        time.Duration
	SafetyMargin        time.Duration
	ReloadInterval      time.Duration
	StalenessBudget     time.Duration
	TouchCoalesceWindow time.Duration
	// ReadMaxStaleness is the resolved control-plane read mode: > 0 = bounded
	// staleness of that duration (weak, caller-local replica); 0 = strong reads.
	ReadMaxStaleness time.Duration
	// CatalogMaxAge > 0 enables the per-dataset schema-catalog cache and bounds an
	// entry's life; 0 leaves it off. CatalogMaxEntries bounds how many datasets are
	// held. Independent of Enabled.
	CatalogMaxAge     time.Duration
	CatalogMaxEntries int
}

// Default control-plane-cache tunables (see the design's Open Questions).
const (
	defaultCachePollInterval        = 1 * time.Second
	defaultCacheSafetyMargin        = 2 * time.Second
	defaultCacheReloadInterval      = 5 * time.Minute
	defaultCacheStalenessBudget     = 5 * time.Second
	defaultCacheTouchCoalesceWindow = 5 * time.Minute
	defaultCacheReadMaxStaleness    = 15 * time.Second
	// defaultCatalogMaxEntries is the per-node ceiling on cached dataset catalogs. It
	// is a default for the SIZE only — the feature stays off until catalogMaxAge is
	// set, so this value is inert on a deployment that never opts in.
	defaultCatalogMaxEntries = 512
)

// ResolveCacheParams parses the (possibly nil) config block into CacheParams,
// applying defaults for empty/invalid durations. A nil block or enabled=false
// yields Enabled=false with defaults filled in (harmless, unused).
func (c *Config) ResolveCacheParams() CacheParams {
	p := CacheParams{
		PollInterval:        defaultCachePollInterval,
		SafetyMargin:        defaultCacheSafetyMargin,
		ReloadInterval:      defaultCacheReloadInterval,
		StalenessBudget:     defaultCacheStalenessBudget,
		TouchCoalesceWindow: defaultCacheTouchCoalesceWindow,
		ReadMaxStaleness:    defaultCacheReadMaxStaleness,
		CatalogMaxEntries:   defaultCatalogMaxEntries,
	}
	var cc *ControlPlaneCacheConfig
	if c.ControlPlane != nil {
		cc = c.ControlPlane.Cache
	}
	if cc == nil {
		return p
	}
	p.Enabled = cc.Enabled
	if d, err := time.ParseDuration(cc.PollInterval); err == nil && d > 0 {
		p.PollInterval = d
	}
	if d, err := time.ParseDuration(cc.SafetyMargin); err == nil && d > 0 {
		p.SafetyMargin = d
	}
	if d, err := time.ParseDuration(cc.ReloadInterval); err == nil && d > 0 {
		p.ReloadInterval = d
	}
	if d, err := time.ParseDuration(cc.StalenessBudget); err == nil && d > 0 {
		p.StalenessBudget = d
	}
	if d, err := time.ParseDuration(cc.TouchCoalesceWindow); err == nil && d > 0 {
		p.TouchCoalesceWindow = d
	}
	// Unlike the others, an explicit "0s" is meaningful here (strong reads), so the
	// guard is d >= 0; an empty/invalid value keeps the weak default.
	if cc.ReadMaxStaleness != "" {
		if d, err := time.ParseDuration(cc.ReadMaxStaleness); err == nil && d >= 0 {
			p.ReadMaxStaleness = d
		}
	}
	if d, err := time.ParseDuration(cc.CatalogMaxAge); err == nil && d > 0 {
		p.CatalogMaxAge = d
	}
	if cc.CatalogMaxEntries > 0 {
		p.CatalogMaxEntries = cc.CatalogMaxEntries
	}
	// THE CLAMP, AND WHY IT IS CONDITIONAL.
	//
	// Where reads are weak, a declaration is already invisible for up to
	// ReadMaxStaleness, and a cache entry outliving that would WIDEN the
	// declare-then-use window rather than merely relocate it. Clamping keeps the window
	// exactly what it is today, so enabling the cache changes latency and nothing else.
	//
	// Where reads are STRONG (ReadMaxStaleness == 0) the comparison is meaningless —
	// there is no existing window to preserve — and clamping to zero would silently
	// disable the cache on precisely the deployment D5 was written to support. So the
	// clamp applies only when there is a bound to clamp to.
	//
	// Clamped and logged rather than rejected: the tighter bound is unambiguously the
	// intended one, and refusing to start over a too-generous cache setting would be a
	// worse failure than quietly honoring the safe value. It is logged at WARNING
	// because the running value then differs from the file, which an operator reading
	// only the file would otherwise never learn.
	if p.ReadMaxStaleness > 0 && p.CatalogMaxAge > p.ReadMaxStaleness {
		glog.Warningf("catalogcache: catalogMaxAge %v exceeds readMaxStaleness %v; clamped to %v "+
			"(a cached catalog must not outlive the read it replaces)",
			p.CatalogMaxAge, p.ReadMaxStaleness, p.ReadMaxStaleness)
		p.CatalogMaxAge = p.ReadMaxStaleness
	}
	return p
}

// DataPlaneConfig declares the data-plane region topology: the accepted Jennah
// regions (the configured keys are the allowlist) and, for each, its backing
// Spanner database. This is operational topology — identical for all tenants,
// operator-owned, rarely changing — so it lives in config, not Spanner. Region
// membership and region→database resolution live here; per-agent region
// assignment lives in the control-plane directory.
type DataPlaneConfig struct {
	// DefaultRegion is the Jennah region id a spawn uses when it names none.
	DefaultRegion string `yaml:"defaultRegion"`
	// Regions maps a Jennah region id (e.g. "us-east-1") to its backing config.
	Regions map[string]*RegionConfig `yaml:"regions"`
}

// RegionConfig is one Jennah region's backing configuration. Database is the
// full Spanner database path holding that region's agent data (data plane).
// GcpInstanceConfig and EmbeddingLocation are consumed by the (deferred) lazy
// instance provisioning and managed-embedding paths respectively; they may be
// empty until those land.
//
// EmbeddingEndpoint / EmbeddingDimensions pin this database's managed-embedding
// generation: EmbeddingEndpoint is the Vertex AI text-embedding endpoint the
// shared model (CREATE MODEL, default schema) references, and EmbeddingDimensions
// is the output width N that MUST equal the AgentVectorContext.Embedding
// vector_length (see the vector-memory spec). When
// EmbeddingDimensions is zero the platform default (agentstore.DefaultEmbeddingDimensions)
// is used; when EmbeddingEndpoint is empty the shared model is not registered
// (managed generation via ML.PREDICT stays unavailable, bring-your-own-vector
// still works).
//
// GenerativeLocation / GenerativeEndpoint pin where this region's TEXT GENERATION
// runs (memory formation, `memory:form`). They are deliberately separate from the
// embedding pair even though both name Vertex: embedding reaches Vertex through
// Spanner's ML.PREDICT, while generation is a direct outbound call from this
// process, so the two are provisioned, quota'd, and withdrawn independently. An
// empty GenerativeEndpoint means formation is UNAVAILABLE in this region and is
// refused there; it never falls back to another region's endpoint, because that
// would ship a region-pinned workspace's conversation content out of its region
// while nothing about the stored result looked wrong.
type RegionConfig struct {
	Database string `yaml:"database"` // full Spanner db path (data plane)
	Location string `yaml:"location"` // free-form human-readable location, e.g. "Tokyo, Japan"; published by ListLocations
	// Geography is what kind of placement this region names; see Geography. Empty
	// means undeclared, which publishes as unspecified rather than failing startup.
	Geography               Geography `yaml:"geography"`
	GcpInstanceConfig       string    `yaml:"gcpInstanceConfig"`       // for lazy CREATE INSTANCE (deferred)
	EmbeddingLocation       string    `yaml:"embeddingLocation"`       // Vertex location (Spanner) or AWS region (Bedrock)
	EmbeddingEndpoint       string    `yaml:"embeddingEndpoint"`       // Vertex text-embedding endpoint for Spanner CREATE MODEL REMOTE
	EmbeddingProvider       string    `yaml:"embeddingProvider"`       // PostgreSQL/YugabyteDB embedder: "openai_compatible" or "bedrock"
	EmbeddingBaseURL        string    `yaml:"embeddingBaseURL"`        // OpenAI-compatible embeddings base URL (e.g. http://ollama:11434/v1)
	EmbeddingModel          string    `yaml:"embeddingModel"`          // embedding model ID for openai_compatible or bedrock
	EmbeddingAPIKey         string    `yaml:"embeddingAPIKey"`         // optional secret ref (env://, file://, aws-sm://, aws-ssm://, gcp-sm://) for openai_compatible
	EmbeddingSendDimensions bool      `yaml:"embeddingSendDimensions"` // include "dimensions" in OpenAI-compatible request JSON (Matryoshka models)
	EmbeddingDimensions     int       `yaml:"embeddingDimensions"`     // output width N; must match the vector index width
	// GenerativeProvider selects the platform-default formation provider for this
	// region: "" or "vertex" (default when generativeEndpoint is set),
	// "openai_compatible" (agentgateway, vLLM, SGLang, Ollama, or OpenAI),
	// "bedrock" (ambient AWS IAM role), or "anthropic" (Claude API).
	GenerativeProvider string `yaml:"generativeProvider"`
	// GenerativeLocation is the cloud region a formation's inference runs in, e.g.
	// "asia-northeast1" (Vertex) or "us-east-1" (Bedrock), or an optional Claude
	// API inference geography such as "us" (Anthropic). For Vertex it is stated
	// separately from GenerativeEndpoint so residency intent is declared and
	// checked; see Config.ValidateGenerativeEndpoints.
	GenerativeLocation string `yaml:"generativeLocation"`
	// GenerativeEndpoint is the Vertex generative model this region forms memory
	// with, in the same //aiplatform.googleapis.com/projects/P/locations/L/publishers/...
	// form EmbeddingEndpoint uses. Used when GenerativeProvider is "" or "vertex".
	GenerativeEndpoint string `yaml:"generativeEndpoint"`
	// GenerativeBaseURL is the OpenAI-compatible chat completions base URL (for
	// example, "http://ollama:11434/v1" or "https://api.openai.com/v1"). Used
	// when GenerativeProvider is "openai_compatible".
	GenerativeBaseURL string `yaml:"generativeBaseURL"`
	// GenerativeModel is the model identifier for non-Vertex providers
	// ("openai_compatible", "bedrock", or "anthropic").
	GenerativeModel string `yaml:"generativeModel"`
	// GenerativeAPIKey is a secret reference (env://, file://, aws-sm://,
	// aws-ssm://, or gcp-sm://) or literal bearer key used by "anthropic"
	// (required) and "openai_compatible" (optional for local/in-VPC endpoints).
	GenerativeAPIKey string `yaml:"generativeAPIKey"`
	// GenerativeTimeout bounds ONE generative call in this region, e.g. "90s".
	// Empty means the platform default (cognition.DefaultModelTimeout).
	//
	// Per region because the MODEL is per region: a thinking model's tail latency
	// is not a plain model's, and one global knob would force the slowest region's
	// bound on every region. It is a bound on one call and not a budget shared
	// across a formation's calls, so the worst case a caller sees is the calls a
	// formation makes multiplied by this value, plus retrieval and commit.
	//
	// A value above cognition.MaxGenerativeTimeout REFUSES STARTUP, because that
	// worst case would outlive the request the formation is carried on and a
	// client would be told a formation failed while the server committed it; see
	// Config.ValidateGenerativeEndpoints.
	GenerativeTimeout time.Duration `yaml:"generativeTimeout"`
	// GenerativeThinking is how much reasoning this region's model spends before
	// answering: "low", "medium" or "high". Unset leaves the model on its own
	// default, which is what every deployment sent before this field existed.
	//
	// It is a per-region knob for the same reason the bound is: it belongs to the
	// model a region runs. An unrecognised value REFUSES STARTUP naming the region
	// (Config.ValidateGenerativeEndpoints), because the API rejects it per call and
	// the alternative is a region that starts clean and fails every formation.
	GenerativeThinking string `yaml:"generativeThinking"`
	// GenerativeMaxOutputTokens bounds ONE generative call's output in this region,
	// reasoning included. Unset (zero) means the platform default
	// (cognition.DefaultMaxOutputTokens), NEVER unbounded: without a bound a call's
	// output is limited only by GenerativeTimeout, which on a thinking model is the
	// expensive way to find out it was runaway (add-formation-output-bound).
	//
	// Per region because what a call legitimately produces depends on the model and
	// the thinking level, both of which are per region. A negative value, or one
	// above cognition.MaxGenerativeOutputTokens, REFUSES STARTUP naming the region
	// (Config.ValidateGenerativeEndpoints), because the model rejects it per call.
	GenerativeMaxOutputTokens int `yaml:"generativeMaxOutputTokens"`
	// RerankerLocation is the cloud region this region's RERANKING inference runs
	// in, declared on exactly the terms GenerativeLocation is and checked the same
	// way (Config.ValidateRerankerEndpoints). Reranking sends chunk CONTENT to an
	// external model, so it is the same residency question formation asks, and it
	// gets the same answer rather than a second one.
	//
	// In practice this is `global` today, because the Ranking API publishes no
	// regional endpoint. That is a declared choice to give up region pinning, not a
	// default: it has to be spelled out here AND appear in the endpoint path.
	RerankerLocation string `yaml:"rerankerLocation"`
	// RerankerEndpoint is the Vertex Ranking API ranking config this region reranks
	// with, e.g.
	// //discoveryengine.googleapis.com/projects/P/locations/global/rankingConfigs/default_ranking_config
	//
	// It names a ranking CONFIG rather than a model, which is where this pair stops
	// mirroring the generative one: the Ranking API takes its model as a request
	// field, so the model lives in RerankerModel below rather than in the path.
	// Empty means reranking is REFUSED in this region, never served unreranked and
	// never borrowed from another region.
	RerankerEndpoint string `yaml:"rerankerEndpoint"`
	// RerankerModel is the ranking model to score with, e.g.
	// "semantic-ranker-default-004". Empty means DefaultRerankerModel.
	//
	// Unlike the location, this carries no residency meaning: it selects quality and
	// cost (the -004 models take 1,024 tokens per record, the -003 and -002 models
	// 512), so it defaults rather than being required. A caller cannot choose it;
	// see the reranking spec on why depth and model are platform constants.
	RerankerModel string `yaml:"rerankerModel"`
}

// DefaultRerankerModel is the ranking model used when a region configures an
// endpoint but names no model. The -004 generation is chosen for its 1,024-token
// record limit, double the -003 and -002 models', because every token past the
// limit is silently dropped from what the ranker scores.
const DefaultRerankerModel = "semantic-ranker-default-004"

// endpointLocationRe extracts the cloud region from a Vertex endpoint path. It
// matches the one segment residency depends on rather than validating the whole
// path: the rest of the path is the operator's business, the location is the
// platform's.
var endpointLocationRe = regexp.MustCompile(`(?:^|/)locations/([a-z0-9-]+)(?:/|$)`)

// EndpointLocation returns the cloud region named by a Vertex endpoint path, or ""
// when the path names none.
func EndpointLocation(endpoint string) string {
	m := endpointLocationRe.FindStringSubmatch(endpoint)
	if m == nil {
		return ""
	}
	return m[1]
}

// EmbeddingConfigured reports whether this region configures managed
// server-side embeddings (either via Spanner EmbeddingEndpoint or an external
// EmbeddingProvider such as openai_compatible or bedrock).
func (r *RegionConfig) EmbeddingConfigured() bool {
	if r == nil {
		return false
	}
	return strings.TrimSpace(r.EmbeddingEndpoint) != "" ||
		strings.TrimSpace(r.EmbeddingProvider) != ""
}

// GenerativeConfigured reports whether this region can form memory. A region that
// is not configured refuses formation; it does not borrow another region's model.
func (r *RegionConfig) GenerativeConfigured() bool {
	if r == nil {
		return false
	}
	return strings.TrimSpace(r.GenerativeProvider) != "" ||
		strings.TrimSpace(r.GenerativeEndpoint) != "" ||
		strings.TrimSpace(r.GenerativeBaseURL) != "" ||
		strings.TrimSpace(r.GenerativeModel) != "" ||
		strings.TrimSpace(r.GenerativeAPIKey) != ""
}

// RerankerConfigured reports whether this region can rerank. A region that is not
// configured REFUSES reranking; it does not borrow another region's endpoint and it
// does not quietly serve the request unreranked.
//
// That second clause is the one worth stating. An unreranked result is not a
// degraded result a caller could spot, it is an ordinary result with no field to
// inspect, so falling back would tell a caller who asked for a quality guarantee
// something untrue and leave them no way to find out.
func (r *RegionConfig) RerankerConfigured() bool {
	return r != nil && strings.TrimSpace(r.RerankerEndpoint) != ""
}

// RerankerModelOrDefault is the ranking model for this region, defaulting when the
// config names none.
func (r *RegionConfig) RerankerModelOrDefault() string {
	if r == nil {
		return ""
	}
	if m := strings.TrimSpace(r.RerankerModel); m != "" {
		return m
	}
	return DefaultRerankerModel
}

// ValidateGenerativeEndpoints refuses to start on a generative endpoint that would
// send one region's conversation content to a DIFFERENT region's model.
//
// Checked at startup rather than at request time, and a hard failure rather than a
// warning, because what it guards against is invisible from the outside: a
// workspace pinned to Tokyo whose turns are inferred in Iowa produces memory that
// looks entirely correct, so nothing downstream ever surfaces the residency breach.
// A config typo is the whole of the exposure, and startup is the only place it is
// cheap to catch.
//
// Three checks, in order of what they catch:
//
//   - An endpoint with no declared location. The declaration is what makes the
//     intent auditable; parsing the endpoint alone would let a copy-pasted path
//     define its own residency.
//   - An endpoint whose locations/ segment disagrees with the declared location.
//     This is the copy-paste case, and the one that actually exports data.
//   - A generative location disagreeing with the region's EMBEDDING location. Both
//     name the same thing (this region's cloud region), so a disagreement means one
//     of them was edited against the wrong region. Only checked when both are
//     declared: an undeclared embedding location is an incomplete config, not a
//     contradiction.
//
// And one that is not about residency at all: a generativeTimeout the deployment
// could not honour (fix-formation-model-timeout). It sits here because it is the
// other way a generative config is wrong in a manner only startup can see: a
// bound whose worst-case formation outlives the request would let the load
// balancer return 504 for a formation the server goes on to commit, and nothing
// at request time can tell that apart from a formation that simply failed. It is
// checked for EVERY region that states one, endpoint or not, because unlike the
// residency checks it is a value-range check: a stated value is either honourable
// or a mistake, and a mistake startup ignored would be discovered on the day the
// region gained a model.
//
// A region with no generative endpoint at all is valid and silent. Formation is
// simply unavailable there, which is the designed outcome rather than a mistake.
func (c *Config) ValidateGenerativeEndpoints() error {
	if c.DataPlane == nil {
		return nil
	}
	for _, id := range c.DataPlane.RegionIDs() {
		rc := c.DataPlane.Regions[id]
		if rc != nil && rc.GenerativeTimeout != 0 {
			// One rule, stated once in the package that owns the ceiling, applied
			// wherever a bound is accepted.
			if err := cognition.ValidateTimeout(rc.GenerativeTimeout); err != nil {
				return fmt.Errorf("dataPlane.regions[%s]: %w", id, err)
			}
		}
		if rc != nil {
			if err := cognition.ValidateThinkingLevel(strings.TrimSpace(rc.GenerativeThinking)); err != nil {
				return fmt.Errorf("dataPlane.regions[%s]: %w", id, err)
			}
			if err := cognition.ValidateMaxOutputTokens(rc.GenerativeMaxOutputTokens); err != nil {
				return fmt.Errorf("dataPlane.regions[%s]: %w", id, err)
			}
		}
		if !rc.GenerativeConfigured() {
			continue
		}
		prov, err := cognition.NormalizeProvider(rc.GenerativeProvider)
		if err != nil {
			return fmt.Errorf("dataPlane.regions[%s]: %w", id, err)
		}
		switch prov {
		case cognition.ProviderVertex:
			if strings.TrimSpace(rc.GenerativeBaseURL) != "" || strings.TrimSpace(rc.GenerativeModel) != "" || strings.TrimSpace(rc.GenerativeAPIKey) != "" {
				return fmt.Errorf("dataPlane.regions[%s] uses vertex generative provider and cannot set generativeBaseURL, generativeModel, or generativeAPIKey (set generativeProvider for non-Vertex models)", id)
			}
			if strings.TrimSpace(rc.GenerativeEndpoint) == "" {
				return fmt.Errorf("dataPlane.regions[%s] sets generativeProvider %q without generativeEndpoint", id, cognition.ProviderVertex)
			}
			declared := strings.TrimSpace(rc.GenerativeLocation)
			if declared == "" {
				return fmt.Errorf("dataPlane.regions[%s] sets generativeEndpoint but no generativeLocation; "+
					"the region a formation's inference runs in must be declared, not inferred from the endpoint path", id)
			}
			if got := EndpointLocation(rc.GenerativeEndpoint); got != declared {
				return fmt.Errorf("dataPlane.regions[%s].generativeEndpoint names location %q but generativeLocation is %q; "+
					"formation would send this region's conversation content to another region's model", id, got, declared)
			}
			// `global` is a DECLARED choice to give up region pinning, so it is exempt
			// from the cross-check below rather than failing it.
			if declared == cognition.GlobalLocation {
				continue
			}
			if emb := strings.TrimSpace(rc.EmbeddingLocation); emb != "" && emb != declared {
				return fmt.Errorf("dataPlane.regions[%s] declares generativeLocation %q and embeddingLocation %q; "+
					"both name this region's own cloud region, so a disagreement means one was edited against the wrong region", id, declared, emb)
			}
		case cognition.ProviderOpenAICompatible:
			if strings.TrimSpace(rc.GenerativeEndpoint) != "" {
				return fmt.Errorf("dataPlane.regions[%s] sets generativeProvider \"openai_compatible\" and cannot also set generativeEndpoint; use generativeBaseURL and generativeModel", id)
			}
			if _, err := cognition.ValidateOpenAIBaseURL(rc.GenerativeBaseURL); err != nil {
				return fmt.Errorf("dataPlane.regions[%s].generativeBaseURL: %w", id, err)
			}
			if strings.TrimSpace(rc.GenerativeModel) == "" {
				return fmt.Errorf("dataPlane.regions[%s] sets generativeProvider \"openai_compatible\" without generativeModel", id)
			}
		case cognition.ProviderBedrock:
			if strings.TrimSpace(rc.GenerativeEndpoint) != "" || strings.TrimSpace(rc.GenerativeBaseURL) != "" || strings.TrimSpace(rc.GenerativeAPIKey) != "" {
				return fmt.Errorf("dataPlane.regions[%s] sets generativeProvider %q and cannot set generativeEndpoint, generativeBaseURL, or generativeAPIKey", id, cognition.ProviderBedrock)
			}
			if strings.TrimSpace(rc.GenerativeLocation) == "" {
				return fmt.Errorf("dataPlane.regions[%s] sets generativeProvider %q without generativeLocation (AWS region)", id, cognition.ProviderBedrock)
			}
			if strings.TrimSpace(rc.GenerativeModel) == "" {
				return fmt.Errorf("dataPlane.regions[%s] sets generativeProvider %q without generativeModel", id, cognition.ProviderBedrock)
			}
		case cognition.ProviderAnthropic:
			if strings.TrimSpace(rc.GenerativeEndpoint) != "" || strings.TrimSpace(rc.GenerativeBaseURL) != "" {
				return fmt.Errorf("dataPlane.regions[%s] sets generativeProvider %q and cannot set generativeEndpoint or generativeBaseURL", id, cognition.ProviderAnthropic)
			}
			if strings.TrimSpace(rc.GenerativeModel) == "" {
				return fmt.Errorf("dataPlane.regions[%s] sets generativeProvider %q without generativeModel", id, cognition.ProviderAnthropic)
			}
			if strings.TrimSpace(rc.GenerativeAPIKey) == "" {
				return fmt.Errorf("dataPlane.regions[%s] sets generativeProvider %q without generativeAPIKey", id, cognition.ProviderAnthropic)
			}
		}
	}
	return nil
}

// regionIDRe validates a Jennah region identifier: provider-neutral
// <geo>-<direction>-<ordinal>, e.g. "us-east-1". The ordinal is always present.
var regionIDRe = regexp.MustCompile(`^[a-z]{2,4}-[a-z]+-[0-9]+$`)

// ResolveRegion validates a requested Jennah region id against the allowlist and
// returns the canonical name and its backing config. An empty request resolves
// to DefaultRegion. It errors on a malformed id or one absent from the
// configured allowlist, so a spawn can never target an unconfigured region.
func (d *DataPlaneConfig) ResolveRegion(req string) (string, *RegionConfig, error) {
	if d == nil {
		return "", nil, fmt.Errorf("no dataPlane config")
	}
	name := strings.TrimSpace(req)
	if name == "" {
		name = d.DefaultRegion
	}
	if !regionIDRe.MatchString(name) {
		return "", nil, fmt.Errorf("invalid region id %q", name)
	}
	rc, ok := d.Regions[name]
	if !ok || rc == nil {
		return "", nil, fmt.Errorf("region %q not in allowlist %v", name, d.RegionIDs())
	}
	return name, rc, nil
}

// RegionIDs returns the configured region ids (the allowlist) sorted
// ascending, so callers and error messages can enumerate valid regions
// deterministically. Nil config yields nil.
func (d *DataPlaneConfig) RegionIDs() []string {
	if d == nil {
		return nil
	}
	ids := make([]string, 0, len(d.Regions))
	for id := range d.Regions {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// ValidateRerankerEndpoints refuses to start on a reranking endpoint that would
// send one region's chunk content to a DIFFERENT region's model.
//
// It is ValidateGenerativeEndpoints applied to the other external inference this
// platform performs, and it is a separate function rather than a flag on that one
// because the two describe different endpoints that can be configured
// independently: a region may form and not rerank, or the reverse.
//
// The checks and their order are deliberately identical, because the exposure is
// identical. Reranking sends chunk CONTENT to the endpoint, exactly as formation
// sends conversation content, and a workspace pinned to Tokyo whose chunks are
// scored in Iowa produces a ranking that looks entirely correct from the outside.
// A config typo is the whole of the exposure and startup is the only place it is
// cheap to catch.
//
// A region with no reranking endpoint at all is valid and silent. Reranking is
// simply refused there, which is the designed outcome rather than a mistake.
func (c *Config) ValidateRerankerEndpoints() error {
	if c.DataPlane == nil {
		return nil
	}
	for _, id := range c.DataPlane.RegionIDs() {
		rc := c.DataPlane.Regions[id]
		if !rc.RerankerConfigured() {
			continue
		}
		declared := strings.TrimSpace(rc.RerankerLocation)
		if declared == "" {
			return fmt.Errorf("dataPlane.regions[%s] sets rerankerEndpoint but no rerankerLocation; "+
				"the region a reranking call runs in must be declared, not inferred from the endpoint path", id)
		}
		if got := EndpointLocation(rc.RerankerEndpoint); got != declared {
			return fmt.Errorf("dataPlane.regions[%s].rerankerEndpoint names location %q but rerankerLocation is %q; "+
				"reranking would send this region's chunk content to another region's model", id, got, declared)
		}
		// `global` is a DECLARED choice to give up region pinning, exempt from the
		// cross-check below on exactly the terms the generative pair is exempt.
		//
		// It is the expected value here rather than the exception: the Ranking API
		// publishes no regional endpoint, so a compliant reranking config is a global
		// one. That does not make it automatic. It still has to be spelled out in
		// rerankerLocation AND appear in the endpoint path, so the accident this check
		// exists for (a us-central1 path pasted into the Tokyo block) is still caught.
		if declared == cognition.GlobalLocation {
			continue
		}
		if emb := strings.TrimSpace(rc.EmbeddingLocation); emb != "" && emb != declared {
			return fmt.Errorf("dataPlane.regions[%s] declares rerankerLocation %q and embeddingLocation %q; "+
				"both name this region's own cloud region, so a disagreement means one was edited against the wrong region", id, declared, emb)
		}
	}
	return nil
}

// GenerativeEndpoints returns the region id -> configured generative endpoint
// path map. Regions with no endpoint are included with an empty value, so a
// consumer sees the whole configured topology and can distinguish "this region
// has no model" from "this region does not exist". Both refuse formation, but
// only the second is a caller naming a region that is not there.
//
// The registry is built from GenerativeSpecs below, which carries this plus each
// region's call bound. This one remains the answer to "which regions declare an
// endpoint", for a caller that wants the endpoints alone.
func (c *Config) GenerativeEndpoints() map[string]string {
	if c.DataPlane == nil {
		return nil
	}
	out := make(map[string]string, len(c.DataPlane.Regions))
	for id, rc := range c.DataPlane.Regions {
		if rc == nil {
			continue
		}
		out[id] = strings.TrimSpace(rc.GenerativeEndpoint)
	}
	return out
}

// GenerativeSpecs is GenerativeEndpoints plus each region's call bound: what
// cognition.NewRegistry consumes, so a region's endpoint and the bound calls to
// it are held to arrive together and cannot be wired up for different sets of
// regions.
//
// Every caller that builds a registry uses this, the harness and dp-smoke
// included, which is what keeps a measurement and the served deployment agreeing
// on the bound without anyone remembering to keep two constants in step.
func (c *Config) GenerativeSpecs() map[string]cognition.GenerativeSpec {
	if c.DataPlane == nil {
		return nil
	}
	out := make(map[string]cognition.GenerativeSpec, len(c.DataPlane.Regions))
	for id, rc := range c.DataPlane.Regions {
		if rc == nil {
			continue
		}
		out[id] = cognition.GenerativeSpec{
			Provider:        cognition.Provider(strings.TrimSpace(rc.GenerativeProvider)),
			Endpoint:        strings.TrimSpace(rc.GenerativeEndpoint),
			BaseURL:         strings.TrimSpace(rc.GenerativeBaseURL),
			Location:        strings.TrimSpace(rc.GenerativeLocation),
			Model:           strings.TrimSpace(rc.GenerativeModel),
			Timeout:         rc.GenerativeTimeout,
			ThinkingLevel:   strings.TrimSpace(rc.GenerativeThinking),
			MaxOutputTokens: rc.GenerativeMaxOutputTokens,
		}
	}
	return out
}

// Geography is what KIND of placement a location names. It is declared per place
// rather than derived, because nothing in a location id reliably says: an id is an
// operator's own label, and inferring "multi-region" from its shape would be a
// guess that silently mislabels the moment someone names a place differently.
//
// It exists to be PUBLISHED. A tenant choosing where a dataset lives is choosing
// between write latency and read geography, the choice is permanent, and they
// cannot make it from an opaque identifier. The values are spelled to map 1:1 onto
// the wire enum (single-region -> GEOGRAPHY_SINGLE_REGION) so the conversion is
// mechanical and the two cannot drift into disagreement.
type Geography string

const (
	// GeographySingleRegion is one cloud region: lowest write latency, and reads
	// from elsewhere pay the round trip.
	GeographySingleRegion Geography = "single-region"
	// GeographyMultiRegion spans regions within a continent: strongly consistent
	// low-latency reads across them, paid for in write latency.
	GeographyMultiRegion Geography = "multi-region"
	// GeographyGlobal spans continents: the widest read geography, the highest
	// write cost.
	GeographyGlobal Geography = "global"
)

// Geographies lists the valid values in a stable order, for error messages.
func Geographies() []Geography {
	return []Geography{GeographySingleRegion, GeographyMultiRegion, GeographyGlobal}
}

// Valid reports whether g is a recognised geography. The EMPTY value is valid and
// means "not declared": the API then reports it as unspecified and a client renders
// the location without the latency trade rather than refusing to list it. Empty is
// tolerated rather than required so that adding this key does not invalidate a
// deployment that predates it.
func (g Geography) Valid() bool {
	if g == "" {
		return true
	}
	for _, k := range Geographies() {
		if g == k {
			return true
		}
	}
	return false
}

// ValidateGeographies checks every declared geography and rejects a place that
// declares CONFLICTING geographies across the two blocks.
//
// The conflict check is the point. A place may be configured for agents, for
// datasets, or both, and the two blocks are edited independently — so the same
// place can end up declared single-region in one and multi-region in the other.
// The public listing merges them into ONE entry per place, so a disagreement has
// no correct answer to publish. Failing at startup is the only honest outcome:
// picking a side would publish a latency promise the other half of the fleet does
// not keep.
func (c *Config) ValidateGeographies() error {
	regions := map[string]Geography{}
	if c.DataPlane != nil {
		for id, rc := range c.DataPlane.Regions {
			if rc == nil {
				continue
			}
			if !rc.Geography.Valid() {
				return fmt.Errorf("dataPlane.regions[%s].geography %q is not one of %v", id, rc.Geography, Geographies())
			}
			regions[id] = rc.Geography
		}
	}
	if c.Datastore != nil {
		for id, le := range c.Datastore.Locations {
			if le == nil {
				continue
			}
			if !le.Geography.Valid() {
				return fmt.Errorf("datastore.locations[%s].geography %q is not one of %v", id, le.Geography, Geographies())
			}
			// Only a disagreement between two DECLARED values is a conflict; one side
			// leaving it unset is an incomplete config, not a contradiction, and the
			// declared side is then the answer.
			if other, both := regions[id]; both && other != "" && le.Geography != "" && other != le.Geography {
				return fmt.Errorf("location %q declares geography %q under dataPlane.regions and %q under datastore.locations; "+
					"a place has one geography and the public listing merges them into one entry, so there is no correct value to publish",
					id, other, le.Geography)
			}
		}
	}
	return nil
}

// AuthConfig holds social-login and session settings. Secret values (OAuth
// client secrets, the JWT signing key) are given as GCP Secret Manager
// references of the form projects/.../secrets/.../versions/... and resolved at
// startup; non-secret values (client IDs, base URL) are plain strings.
type AuthConfig struct {
	PublicBaseURL string `yaml:"publicBaseURL"` // public origin fronting the proxy, e.g. https://jennah.example.com
	// AllowedAppOrigins are extra origins (scheme://host) permitted as an OAuth
	// app_redirect target beyond the public base URL and loopback, e.g. the web
	// console BFF at https://app.jennah.example.com. Exact origin match.
	AllowedAppOrigins []string                 `yaml:"allowedAppOrigins"`
	JWTSigningKey     string                   `yaml:"jwtSigningKey"` // Secret Manager ref to the access-token signing key
	AccessTTL         string                   `yaml:"accessTTL"`     // access-token lifetime as a Go duration, e.g. "1h"
	RefreshTTL        string                   `yaml:"refreshTTL"`    // refresh-token lifetime as a Go duration, e.g. "720h"
	Google            *OAuthProvider           `yaml:"google"`
	GitHub            *OAuthProvider           `yaml:"github"`
	Microsoft         *MicrosoftProviderConfig `yaml:"microsoft"`
	OIDC              *OIDCProviderConfig      `yaml:"oidc"`
	Ripple            *RippleConfig            `yaml:"ripple"`
}

// RippleConfig enables Ripple username/password sign-in (add-ripple-login).
// jennah relays the credentials to Ripple's login service (ouchan authd) with
// its own Ripple client and verifies the token it returns. One client per
// environment serves every Ripple org; its OPENID_CLIENT user_id must name no
// MSP, or the client secret alone would act as that MSP.
type RippleConfig struct {
	// Enabled turns the Ripple RPCs on. Off (or the block absent), they return
	// Unimplemented.
	Enabled bool `yaml:"enabled"`
	// TokenURL is the Ripple password-grant endpoint, e.g.
	// https://login.example.com/ripple/access_token.
	TokenURL string `yaml:"tokenURL"`
	// EmailCodeURL is the email one-time-code request endpoint. Empty
	// disables RequestRippleEmailCode (users with email codes cannot sign in).
	EmailCodeURL string `yaml:"emailCodeURL"`
	// WhoAmIURL returns the signed-in user's email, e.g.
	// https://api.example.com/iam/v1/whoami.
	WhoAmIURL string `yaml:"whoAmIURL"`
	// ClientID is jennah's Ripple client id; it must start with "ripple".
	ClientID string `yaml:"clientID"`
	// ClientSecret is a Secret Manager ref to the plaintext client secret.
	ClientSecret string `yaml:"clientSecret"`
	// PublicKey is Ripple's RSA token-signing public key for this environment,
	// as PEM (it is public) or a Secret Manager ref. Copied from ouchan
	// pkg/auth/publickeys.go; a Ripple key rotation is a config push.
	PublicKey string `yaml:"publicKey"`
	// AllowedOrgs lists the Ripple org (MSP) ids that may sign in, e.g.
	// "MSP-example". authd's password grant does not tie a client to an
	// org, so this is what keeps other Ripple orgs out. Empty admits no org.
	AllowedOrgs []string `yaml:"allowedOrgs"`
}

// OAuthProvider is one provider's OAuth2 client credentials.
type OAuthProvider struct {
	ClientID     string `yaml:"clientID"`     // public identifier, safe in plaintext config
	ClientSecret string `yaml:"clientSecret"` // secret reference (env://, file://, aws-sm://, gcp-sm://)
}

// MicrosoftProviderConfig configures Microsoft Entra ID (v2.0 OIDC) sign-in.
type MicrosoftProviderConfig struct {
	ClientID     string `yaml:"clientID"`     // Entra Application (client) ID
	ClientSecret string `yaml:"clientSecret"` // secret reference resolved via pkg/secrets
	Tenant       string `yaml:"tenant"`       // "common" (default), "organizations", "consumers", or a tenant UUID
}

// OIDCProviderConfig configures a generic OpenID Connect identity provider such
// as Okta, Microsoft Entra ID, Keycloak, AWS Cognito, or Auth0.
type OIDCProviderConfig struct {
	// IssuerURL is the OIDC issuer URL whose /.well-known/openid-configuration
	// document exposes authorization, token, and JWKS endpoints.
	IssuerURL string `yaml:"issuerURL"`
	// InternalBaseURL optionally overrides the base URL used for server-to-server
	// OIDC calls (discovery, token exchange, JWKS, and userinfo) when the IdP's
	// browser-facing IssuerURL differs from its internal container or VPC address.
	InternalBaseURL string `yaml:"internalBaseURL"`
	// ClientID is the public OAuth2/OIDC client identifier.
	ClientID string `yaml:"clientID"`
	// ClientSecret is an optional secret reference resolved via pkg/secrets.
	// Leave empty for public PKCE clients.
	ClientSecret string `yaml:"clientSecret"`
	// Scopes overrides the default ["openid", "email", "profile"] scopes.
	Scopes []string `yaml:"scopes"`
	// TrustEmailVerified treats a non-empty email claim as verified when the
	// IdP omits the email_verified claim (common in enterprise directories).
	TrustEmailVerified bool `yaml:"trustEmailVerified"`
}

// DatastoreConfig declares the application-datastore topology
// (add-app-datastore): the locations a dataset may be placed on and, for each, the
// shared data-plane databases available to hold datasets.
//
// The block is named `datastore` to match every other name this surface carries —
// the datastore.* permission group, the datastore/v1 proto package, the
// datastore-* capabilities, and the docs page. A config key a reader cannot guess
// from the permission they were granted is a key they have to be told about.
//
// It is a sibling of DataPlaneConfig, not a reuse of it — but NOT because a region
// and a location are different kinds of thing. They are the same kind: an
// operator-defined placement id, validated by allowlist membership and never
// against a pattern, and NEITHER is required to be a single cloud region (see
// Geography). The public API publishes them as one merged list.
//
// They are separate blocks because a place is provisioned for each surface
// independently: an agent region names one backing database, while a location names
// a database LIST plus the managed-embedding settings a dataset column needs. The
// cost of that separation is that the two can drift, which ValidateGeographies
// turns into a startup failure rather than a silent disagreement.
//
// Like DataPlaneConfig this is operational topology — operator-owned, identical
// for every tenant, rarely changing — so it lives in config rather than a table.
// Which dataset sits on which database is per-tenant state and lives in the
// control-plane directory.
type DatastoreConfig struct {
	// DefaultLocation is the location a dataset is placed on when it names none.
	DefaultLocation string `yaml:"defaultLocation"`
	// Locations maps a location id (e.g. "regional-us-central1"
	// or "nam-eur-asia1") to its backing databases. The configured keys are the
	// allowlist: a dataset can never be placed on a configuration absent here.
	Locations map[string]*LocationEntry `yaml:"locations"`
	// CommitKeyRetentionDays is how long a data:commit idempotency key is remembered,
	// in WHOLE DAYS (Spanner's row deletion policy accepts no finer unit). Zero means
	// the platform default.
	//
	// It is fleet-uniform rather than per-location, deliberately: the window is part
	// of the published API contract, and a caller cannot be expected to know that
	// resending is safe for longer in Tokyo than in Iowa. Raising it costs table size
	// and nothing else; lowering it shortens how long a lost response stays
	// recoverable, so it should not be tuned below the largest client retry budget.
	//
	// The configured value is a FLOOR. An expired record stays readable until
	// Spanner's background deleter collects it, so a key may answer a resend after
	// this window; nothing may depend on it becoming unsafe at a particular moment.
	CommitKeyRetentionDays int `yaml:"commitKeyRetentionDays"`
}

// CommitKeyRetention returns the effective commit-key retention in days, applying
// the platform default when unset. Reading it through a method rather than the field
// keeps the default in one place: a caller that used the raw zero would provision a
// table with no retention at all.
func (c *DatastoreConfig) CommitKeyRetention() int {
	if c == nil || c.CommitKeyRetentionDays <= 0 {
		return dsstore.DefaultCommitKeyRetentionDays
	}
	return c.CommitKeyRetentionDays
}

// LocationEntry is one location's backing topology.
type LocationEntry struct {
	// Databases are the shared data-plane databases available to hold datasets on
	// this configuration, in preference order. Multiple datasets are PACKED onto
	// one database — isolation is the (EnterpriseId, DatasetId)-led key, not a
	// database boundary — because Spanner databases are far heavier and slower to
	// create than tables, and per-database quotas would cap tenant count hard.
	//
	// More than one entry is how the fleet grows past a single database's table
	// bound: placement picks the first with room. That bound is a FLEET-level
	// operational limit protecting the platform, deliberately not an entitlement —
	// no tier may buy past it, so pricing it would promise capacity the database
	// cannot give.
	//
	// An EMPTY list means the configuration is declared but not yet provisioned;
	// placement then reports that the database must be created first rather than
	// failing obscurely. (Actually creating it lazily is add-lazy-region-provisioning's
	// state machine, deliberately not a second provisioning path here.)
	Databases []string `yaml:"databases"`
	// Description is free-form human-readable text, e.g. "Tokyo" or "North America,
	// Europe and Asia (multi-region)", for a caller choosing a location.
	//
	// Named Description rather than Location, which the rename to `location` made
	// unreadable: a `location:` key nested inside a `locations:` map keyed BY
	// location would leave a reader guessing which one meant what.
	Description string `yaml:"description"`
	// GcpInstanceConfig is the GCP instance config id used when a database on this
	// configuration must be created (consumed by lazy provisioning).
	GcpInstanceConfig string `yaml:"gcpInstanceConfig"`
	// EmbeddingEndpoint / EmbeddingDimensions pin managed embedding generation for
	// application vector columns on this configuration, exactly as the region
	// equivalents do for agent memory. When EmbeddingEndpoint is empty the shared
	// model is not registered, so a vector column declaring a source column cannot
	// be served here — caller-supplied vectors still work.
	EmbeddingEndpoint       string `yaml:"embeddingEndpoint"`
	EmbeddingProvider       string `yaml:"embeddingProvider"`
	EmbeddingBaseURL        string `yaml:"embeddingBaseURL"`
	EmbeddingModel          string `yaml:"embeddingModel"`
	EmbeddingAPIKey         string `yaml:"embeddingAPIKey"`
	EmbeddingSendDimensions bool   `yaml:"embeddingSendDimensions"`
	EmbeddingLocation       string `yaml:"embeddingLocation"`
	EmbeddingDimensions     int    `yaml:"embeddingDimensions"`
	// Geography is what kind of placement this location names; see Geography. It is
	// the field the create-a-dataset form needs to state the permanent trade it is
	// asking the owner to make. Empty means undeclared, which publishes as
	// unspecified: a client then lists the location without the trade rather than
	// hiding a usable place.
	Geography Geography `yaml:"geography"`
}

// EmbeddingConfigured reports whether this location configures managed
// server-side embeddings (either via Spanner EmbeddingEndpoint or an external
// EmbeddingProvider).
func (l *LocationEntry) EmbeddingConfigured() bool {
	if l == nil {
		return false
	}
	return strings.TrimSpace(l.EmbeddingEndpoint) != "" ||
		strings.TrimSpace(l.EmbeddingProvider) != ""
}

// ValidateEmbeddingConfigs validates embeddingProvider and embeddingEndpoint
// settings across dataPlane.regions and datastore.locations at startup.
func (c *Config) ValidateEmbeddingConfigs() error {
	isPostgres := c.Storage != nil && strings.EqualFold(strings.TrimSpace(c.Storage.Driver), string(jstorage.DriverPostgres))

	validateOne := func(scope, endpoint, provider, baseURL, location, model, apiKey string, dims int) error {
		endpoint = strings.TrimSpace(endpoint)
		provider = strings.TrimSpace(provider)
		baseURL = strings.TrimSpace(baseURL)
		location = strings.TrimSpace(location)
		model = strings.TrimSpace(model)
		apiKey = strings.TrimSpace(apiKey)

		if dims < 0 {
			return fmt.Errorf("%s: embeddingDimensions %d must be non-negative", scope, dims)
		}
		if provider == "" {
			if baseURL != "" || model != "" || apiKey != "" {
				return fmt.Errorf("%s sets embeddingBaseURL, embeddingModel, or embeddingAPIKey without embeddingProvider", scope)
			}
			if isPostgres && endpoint != "" {
				return fmt.Errorf("%s sets embeddingEndpoint (Spanner ML.PREDICT only); on PostgreSQL use embeddingProvider (\"openai_compatible\" or \"bedrock\")", scope)
			}
			return nil
		}
		if endpoint != "" {
			return fmt.Errorf("%s sets both embeddingProvider and embeddingEndpoint; use embeddingProvider on PostgreSQL or embeddingEndpoint on Spanner", scope)
		}
		p, err := embed.NormalizeProvider(provider)
		if err != nil {
			return fmt.Errorf("%s: %w", scope, err)
		}
		switch p {
		case embed.ProviderOpenAICompatible:
			if _, err := cognition.ValidateOpenAIBaseURL(baseURL); err != nil {
				return fmt.Errorf("%s.embeddingBaseURL: %w", scope, err)
			}
			if model == "" {
				return fmt.Errorf("%s sets embeddingProvider \"openai_compatible\" without embeddingModel", scope)
			}
		case embed.ProviderBedrock:
			if baseURL != "" || apiKey != "" {
				return fmt.Errorf("%s sets embeddingProvider %q and cannot set embeddingBaseURL or embeddingAPIKey", scope, embed.ProviderBedrock)
			}
			if location == "" {
				return fmt.Errorf("%s sets embeddingProvider %q without embeddingLocation (AWS region)", scope, embed.ProviderBedrock)
			}
			if model == "" {
				return fmt.Errorf("%s sets embeddingProvider %q without embeddingModel", scope, embed.ProviderBedrock)
			}
		}
		return nil
	}

	if c.DataPlane != nil {
		for _, id := range c.DataPlane.RegionIDs() {
			rc := c.DataPlane.Regions[id]
			if rc == nil {
				continue
			}
			if err := validateOne(fmt.Sprintf("dataPlane.regions[%s]", id),
				rc.EmbeddingEndpoint, rc.EmbeddingProvider, rc.EmbeddingBaseURL,
				rc.EmbeddingLocation, rc.EmbeddingModel, rc.EmbeddingAPIKey, rc.EmbeddingDimensions); err != nil {
				return err
			}
		}
	}
	if c.Datastore != nil {
		for _, id := range c.Datastore.LocationIDs() {
			le := c.Datastore.Locations[id]
			if le == nil {
				continue
			}
			if err := validateOne(fmt.Sprintf("datastore.locations[%s]", id),
				le.EmbeddingEndpoint, le.EmbeddingProvider, le.EmbeddingBaseURL,
				le.EmbeddingLocation, le.EmbeddingModel, le.EmbeddingAPIKey, le.EmbeddingDimensions); err != nil {
				return err
			}
		}
	}
	return nil
}

// LocationIDs returns the configured location ids (the
// allowlist) sorted ascending, so callers and error messages can enumerate the
// valid choices deterministically. Nil config yields nil.
func (a *DatastoreConfig) LocationIDs() []string {
	if a == nil {
		return nil
	}
	out := make([]string, 0, len(a.Locations))
	for id := range a.Locations {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// DataPlaneDatabases returns every data-plane Spanner database this node may
// serve, from BOTH topologies — the agent regions and the datastore locations —
// deduplicated and sorted. The two lists overlap today (a location's `databases`
// commonly reuses a region's `database`), which is exactly why the union is taken
// here rather than by iterating the two separately at the call site.
//
// It exists for startup prewarming (see run.go). Building a data-plane client is
// lazy, so without it the first request to reach each database pays the gRPC dial,
// the TLS handshake and the multiplexed session's creation — and pays them while
// holding the client-map mutex, so concurrent first-requests for the same database
// serialize behind it. Enumerating the databases up front turns that into startup
// cost, which no caller is waiting on.
//
// MainDB is deliberately absent: it is dialed eagerly at startup already, and
// DataPlaneClient short-circuits to it rather than building a second client.
func (c *Config) DataPlaneDatabases() []string {
	seen := map[string]bool{}
	if c.DataPlane != nil {
		for _, rc := range c.DataPlane.Regions {
			if rc != nil && rc.Database != "" {
				seen[rc.Database] = true
			}
		}
	}
	if c.Datastore != nil {
		for _, le := range c.Datastore.Locations {
			if le == nil {
				continue
			}
			for _, db := range le.Databases {
				if db != "" {
					seen[db] = true
				}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for db := range seen {
		out = append(out, db)
	}
	sort.Strings(out)
	return out
}

// ResolveLocation validates a requested location id against the
// allowlist and returns the canonical id with its entry. An empty request resolves
// to DefaultLocation. It errors on an id absent from the configured allowlist, so
// a dataset can never be placed on an unconfigured location.
//
// Unlike ResolveRegion there is no id GRAMMAR to validate against, and that is
// deliberate: a location may be MULTI-region, so it is not region-shaped, and a
// hand-rolled pattern would eventually reject a legitimate one. Allowlist
// membership is the check, which is strictly stronger than a pattern anyway —
// it is also what lets an operator name locations however reads best to tenants
// rather than inheriting a backend's naming.
func (a *DatastoreConfig) ResolveLocation(req string) (string, *LocationEntry, error) {
	if a == nil {
		return "", nil, fmt.Errorf("no datastore config")
	}
	id := strings.TrimSpace(req)
	if id == "" {
		id = a.DefaultLocation
	}
	if id == "" {
		return "", nil, fmt.Errorf("no location requested and no defaultLocation set")
	}
	e, ok := a.Locations[id]
	if !ok || e == nil {
		return "", nil, fmt.Errorf("location %q not in allowlist %v", id, a.LocationIDs())
	}
	return id, e, nil
}

// RerankerConfigs returns one entry per configured data-plane region for the
// reranker to resolve on. Regions with no endpoint are OMITTED rather than
// included empty, which is the opposite of GenerativeEndpoints and deliberate: the
// registry that consumes those distinguishes "no model here" from "no such region"
// so formation can report which, while reranking has one answer for both (refuse)
// and no need to tell them apart.
func (c *Config) RerankerConfigs() []RerankerRegion {
	if c.DataPlane == nil {
		return nil
	}
	var out []RerankerRegion
	for _, id := range c.DataPlane.RegionIDs() {
		rc := c.DataPlane.Regions[id]
		if !rc.RerankerConfigured() {
			continue
		}
		out = append(out, RerankerRegion{
			DBPath:   strings.TrimSpace(rc.Database),
			Endpoint: strings.TrimSpace(rc.RerankerEndpoint),
			Model:    rc.RerankerModelOrDefault(),
		})
	}
	return out
}

// RerankerRegion is one region's reranking configuration, keyed by the data-plane
// database path because that is what a query has in hand.
type RerankerRegion struct {
	DBPath   string
	Endpoint string
	Model    string
}
