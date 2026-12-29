// Package gatewaystore defines the dual-storage control-plane store for
// enterprise LLM and MCP gateway governance policies, token and USD budgets,
// UTC budget usage rollups, and governed gateway audit events.
//
// The package root holds the backend-neutral domain types, Backend interface,
// validation helpers, keyset cursor encoding, and Cloud Spanner implementation.
// Package pkg/gatewaystore/postgres provides the PostgreSQL 16+ implementation.
package gatewaystore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// DefaultEventRetentionDays is the default audit event retention window when
// gateway.eventRetentionDays is unset.
const DefaultEventRetentionDays = 90

// DefaultListEventsPageSize and MaxListEventsPageSize bound ListEvents pages.
const (
	DefaultListEventsPageSize = 50
	MaxListEventsPageSize     = 200
)

// Effect is the outcome of a gateway policy rule or fallback default.
type Effect string

const (
	EffectAllow Effect = "allow"
	EffectDeny  Effect = "deny"
)

// BudgetScope selects whether a budget applies to an entire enterprise or one
// API key.
type BudgetScope string

const (
	ScopeEnterprise BudgetScope = "enterprise"
	ScopeAPIKey     BudgetScope = "api_key"
)

// BudgetPeriod selects the fixed UTC accumulation window for a budget.
type BudgetPeriod string

const (
	PeriodDaily   BudgetPeriod = "daily"
	PeriodMonthly BudgetPeriod = "monthly"
)

// Outcome is the final disposition recorded for a governed gateway event.
type Outcome string

const (
	OutcomeAllow Outcome = "allow"
	OutcomeDeny  Outcome = "deny"
	OutcomeError Outcome = "error"
)

// AdmissionReason starts the reason of an allowed event that ext_authz records
// when an approval admits a request ("approval_admitted <approval ID>"). The
// gateway's trace of the same call is recorded as well, so usage summaries leave
// these events out.
const AdmissionReason = "approval_admitted"

// AdmissionReasonPrefix is what an admission event's reason starts with. Stores
// match it to leave admission events out of usage summaries.
const AdmissionReasonPrefix = AdmissionReason + " "

// PricingStatus records whether USD cost attribution matched a pricing entry.
type PricingStatus string

const (
	PricingPriced        PricingStatus = "priced"
	PricingUnpriced      PricingStatus = "unpriced"
	PricingNotApplicable PricingStatus = "na"
)

// Typed sentinel errors returned by Backend implementations.
var (
	ErrPolicyNotFound = errors.New("gatewaystore: policy not found")
	ErrBudgetNotFound = errors.New("gatewaystore: budget not found")
	ErrBudgetConflict = errors.New("gatewaystore: budget already exists for target and period")
	ErrTokenNotFound  = errors.New("gatewaystore: gateway token not found")
	ErrPriceLimit     = errors.New("gatewaystore: enterprise has the maximum number of prices")
	ErrInvalidRule    = errors.New("gatewaystore: invalid gateway rule or budget")
)

// Policy is one ordered enterprise governance rule stored in the control plane.
type Policy struct {
	EnterpriseID    string
	PolicyID        string
	Priority        int32
	Enabled         bool
	Effect          Effect
	Description     string
	Roles           []string
	KeyIDs          []string
	Models          []string
	MCPTools        []string
	Paths           []string
	RequireApproval bool
	Approval        ApprovalTerms
	CaptureDataset  string
	CaptureBodies   bool
	CreatedBy       string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// Budget is one token and/or micro-USD spend cap enforced fail-closed by
// ext_authz. Zero for MaxTokens or MaxUSDMicros means no cap on that dimension.
type Budget struct {
	EnterpriseID string
	BudgetID     string
	ScopeKind    BudgetScope
	ScopeID      string
	Period       BudgetPeriod
	MaxTokens    int64
	MaxUSDMicros int64
	Enabled      bool
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// BudgetUsage holds accumulated usage for one target in one fixed UTC window.
type BudgetUsage struct {
	EnterpriseID     string
	ScopeKind        BudgetScope
	ScopeID          string
	Period           BudgetPeriod
	WindowStart      time.Time
	InputTokens      int64
	OutputTokens     int64
	CachedTokens     int64
	CacheWriteTokens int64
	TotalTokens      int64
	USDMicros        int64
	RequestCount     int64
	UpdatedAt        time.Time
}

// BudgetWithUsage pairs a configured Budget with its active UTC window usage.
type BudgetWithUsage struct {
	Budget Budget
	Usage  BudgetUsage
}

// Event is one governed LLM or MCP request recorded from OTLP ingestion or an
// ext_authz denial.
type Event struct {
	EnterpriseID     string
	EventID          string
	OccurredAt       time.Time
	TraceID          string
	SpanID           string
	ActorID          string
	AuthType         string
	KeyID            string
	Role             string
	Method           string
	Path             string
	Model            string
	MCPMethod        string
	MCPTool          string
	PolicyID         string
	Outcome          Outcome
	Reason           string
	HTTPStatus       int32
	LatencyMS        int32
	InputTokens      int64
	OutputTokens     int64
	CachedTokens     int64
	CacheWriteTokens int64
	USDMicros        int64
	PricingStatus    PricingStatus
	CaptureDataset   string
	GatewayTokenID   string
	ExpiresAt        time.Time
}

// EventFilter narrows ListEvents queries.
type EventFilter struct {
	PageSize       int
	PageToken      string
	Outcome        Outcome
	Model          string
	MCPTool        string
	KeyID          string
	ActorID        string
	GatewayTokenID string
	Since          time.Time
	Until          time.Time
}

// Gateway token kinds distinguish inline agentgateway instances from passive
// ingest-only OTLP telemetry sinks.
const (
	TokenKindGateway = "gateway"
	TokenKindOTLP    = "otlp"
)

// NormalizeTokenKind trims and lowercases raw, returning TokenKindOTLP for
// "otlp" and TokenKindGateway for empty or all other values.
func NormalizeTokenKind(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), TokenKindOTLP) {
		return TokenKindOTLP
	}
	return TokenKindGateway
}

// GatewayToken represents one enterprise-scoped remote gateway token
// (`jennah_gw_`). Only TokenHash (SHA-256 hex) is persisted; raw secrets are
// never stored.
type GatewayToken struct {
	EnterpriseID    string
	TokenID         string
	Name            string
	TokenHash       string
	Last4           string
	Kind            string
	CreatedBy       string
	CreatedAt       time.Time
	LastUsedAt      time.Time
	RevokedAt       time.Time
	LastSeenVersion string
}

// EventPage is one newest-first page returned by ListEvents.
type EventPage struct {
	Events        []Event
	NextPageToken string
}

// ModelUsage summarizes gateway usage for one model in a time window.
type ModelUsage struct {
	Model            string
	RequestCount     int64
	InputTokens      int64
	OutputTokens     int64
	CachedTokens     int64
	CacheWriteTokens int64
	USDMicros        int64
	HasUnpriced      bool
}

// KeyUsage summarizes gateway usage for one API key in a time window.
type KeyUsage struct {
	KeyID            string
	RequestCount     int64
	InputTokens      int64
	OutputTokens     int64
	CachedTokens     int64
	CacheWriteTokens int64
	TotalTokens      int64
	USDMicros        int64
	UnpricedRequests int64
	HasUnpriced      bool
}

// ActorUsage summarizes gateway usage for one non-API-key actor (empty KeyID,
// non-empty ActorID) in a time window.
type ActorUsage struct {
	ActorID          string
	AuthType         string
	RequestCount     int64
	InputTokens      int64
	OutputTokens     int64
	CachedTokens     int64
	CacheWriteTokens int64
	TotalTokens      int64
	USDMicros        int64
	UnpricedRequests int64
	HasUnpriced      bool
}

// TokenActorRef identifies one distinct non-API-key actor observed through a
// gateway token.
type TokenActorRef struct {
	ActorID  string
	AuthType string
}

// GatewayTokenUsage summarizes gateway usage and observed topology links for
// one remote gateway token (or empty string for local / shared-secret calls)
// in a bounded time window.
type GatewayTokenUsage struct {
	GatewayTokenID   string
	RequestCount     int64
	AllowedRequests  int64
	DeniedRequests   int64
	ErrorRequests    int64
	InputTokens      int64
	OutputTokens     int64
	CachedTokens     int64
	CacheWriteTokens int64
	TotalTokens      int64
	USDMicros        int64
	HasUnpriced      bool
	Models           []string
	MCPTools         []string
	KeyIDs           []string
	Actors           []TokenActorRef
}

// GatewayUsageAccumulator aggregates per-gateway counters and distinct observed
// models, MCP tools, caller API key IDs, and non-API-key actor refs across
// bounded event scans.
type GatewayUsageAccumulator struct {
	entries map[string]*gatewayTokenUsageAcc
}

type gatewayTokenUsageAcc struct {
	usage    GatewayTokenUsage
	models   map[string]struct{}
	mcpTools map[string]struct{}
	keyIDs   map[string]struct{}
	actors   map[TokenActorRef]struct{}
}

// Add folds one non-admission gateway event into the accumulator.
func (a *GatewayUsageAccumulator) Add(
	tokenID string,
	outcome Outcome,
	model, mcpTool, keyID, actorID, authType string,
	inTok, outTok, cachedTok, cacheWriteTok, usdMicros int64,
	pricingStatus PricingStatus,
) {
	if a.entries == nil {
		a.entries = map[string]*gatewayTokenUsageAcc{}
	}
	acc := a.entries[tokenID]
	if acc == nil {
		acc = &gatewayTokenUsageAcc{
			usage:    GatewayTokenUsage{GatewayTokenID: tokenID},
			models:   map[string]struct{}{},
			mcpTools: map[string]struct{}{},
			keyIDs:   map[string]struct{}{},
			actors:   map[TokenActorRef]struct{}{},
		}
		a.entries[tokenID] = acc
	}
	acc.usage.RequestCount++
	switch outcome {
	case OutcomeAllow:
		acc.usage.AllowedRequests++
	case OutcomeDeny:
		acc.usage.DeniedRequests++
	case OutcomeError:
		acc.usage.ErrorRequests++
	}
	acc.usage.InputTokens += inTok
	acc.usage.OutputTokens += outTok
	acc.usage.CachedTokens += cachedTok
	acc.usage.CacheWriteTokens += cacheWriteTok
	acc.usage.TotalTokens += inTok + outTok
	acc.usage.USDMicros += usdMicros
	if pricingStatus == PricingUnpriced {
		acc.usage.HasUnpriced = true
	}
	if model != "" {
		acc.models[model] = struct{}{}
	}
	if mcpTool != "" {
		acc.mcpTools[mcpTool] = struct{}{}
	}
	if keyID != "" {
		acc.keyIDs[keyID] = struct{}{}
	} else if actorID != "" {
		acc.actors[TokenActorRef{ActorID: actorID, AuthType: authType}] = struct{}{}
	}
}

// Sorted returns aggregated rows ordered by USDMicros DESC, RequestCount DESC,
// and GatewayTokenID ASC, with each row's distinct slices sorted ascending.
func (a *GatewayUsageAccumulator) Sorted() []GatewayTokenUsage {
	if len(a.entries) == 0 {
		return nil
	}
	out := make([]GatewayTokenUsage, 0, len(a.entries))
	for _, acc := range a.entries {
		u := acc.usage
		u.Models = sortedSetKeys(acc.models)
		u.MCPTools = sortedSetKeys(acc.mcpTools)
		u.KeyIDs = sortedSetKeys(acc.keyIDs)
		u.Actors = sortedActorRefs(acc.actors)
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].USDMicros != out[j].USDMicros {
			return out[i].USDMicros > out[j].USDMicros
		}
		if out[i].RequestCount != out[j].RequestCount {
			return out[i].RequestCount > out[j].RequestCount
		}
		return out[i].GatewayTokenID < out[j].GatewayTokenID
	})
	return out
}

func sortedSetKeys(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedActorRefs(set map[TokenActorRef]struct{}) []TokenActorRef {
	if len(set) == 0 {
		return nil
	}
	out := make([]TokenActorRef, 0, len(set))
	for ref := range set {
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ActorID != out[j].ActorID {
			return out[i].ActorID < out[j].ActorID
		}
		return out[i].AuthType < out[j].AuthType
	})
	return out
}

// UsageSummary aggregates request counts, tokens, and USD spend over a window.
type UsageSummary struct {
	Since            time.Time
	Until            time.Time
	TotalRequests    int64
	AllowedRequests  int64
	DeniedRequests   int64
	ErrorRequests    int64
	InputTokens      int64
	OutputTokens     int64
	CachedTokens     int64
	CacheWriteTokens int64
	TotalTokens      int64
	USDMicros        int64
	UnpricedRequests int64
	ByModel          []ModelUsage
	ByKey            []KeyUsage
	ByActor          []ActorUsage
	ByGateway        []GatewayTokenUsage
}

// UsageGranularity selects UTC day or UTC month buckets for GetUsageSeries.
type UsageGranularity string

const (
	GranularityDaily   UsageGranularity = "daily"
	GranularityMonthly UsageGranularity = "monthly"
)

// Window defaults and upper bounds for GetUsageSeries queries.
const (
	DefaultUsageSeriesDays   = 30
	MaxUsageSeriesDays       = 366
	DefaultUsageSeriesMonths = 12
	MaxUsageSeriesMonths     = 60
)

// UsageSeriesQuery configures GetUsageSeries over the persistent daily rollup tables.
type UsageSeriesQuery struct {
	Granularity UsageGranularity
	Since       time.Time
	Until       time.Time
	Model       string
	KeyID       string
	KeyIDs      []string
	ActorID     string
	ActorIDs    []string
}

// UsageBucket holds aggregated request, token, and USD counters for one UTC
// day or UTC month.
type UsageBucket struct {
	BucketStart      time.Time
	TotalRequests    int64
	AllowedRequests  int64
	DeniedRequests   int64
	ErrorRequests    int64
	UnpricedRequests int64
	InputTokens      int64
	OutputTokens     int64
	CachedTokens     int64
	CacheWriteTokens int64
	TotalTokens      int64
	USDMicros        int64
}

// UsageSeries holds contiguous, zero-filled ascending UTC usage buckets.
type UsageSeries struct {
	Granularity UsageGranularity
	Since       time.Time
	Until       time.Time
	Buckets     []UsageBucket
}

// NormalizeUsageSeriesQuery applies default UTC windows, truncates explicit
// bounds to UTC day or month starts, validates spans, canonicalizes caller
// filters, and trims optional filters.
func NormalizeUsageSeriesQuery(q UsageSeriesQuery, now time.Time) (UsageSeriesQuery, error) {
	g := q.Granularity
	if g == "" {
		g = GranularityDaily
	}
	if g != GranularityDaily && g != GranularityMonthly {
		return UsageSeriesQuery{}, fmt.Errorf("%w: unsupported granularity %q", ErrInvalidRule, g)
	}
	keyIDs := canonicalizeFilterList(q.KeyID, q.KeyIDs, false)
	actorIDs := canonicalizeFilterList(q.ActorID, q.ActorIDs, true)
	model := strings.TrimSpace(q.Model)
	if model != "" && len(actorIDs) > 0 {
		return UsageSeriesQuery{}, fmt.Errorf("%w: model filter cannot be combined with actor filters", ErrInvalidRule)
	}
	nq := UsageSeriesQuery{
		Granularity: g,
		Model:       model,
		KeyIDs:      keyIDs,
		ActorIDs:    actorIDs,
	}
	if len(keyIDs) == 1 {
		nq.KeyID = keyIDs[0]
	}
	if len(actorIDs) == 1 {
		nq.ActorID = actorIDs[0]
	}
	uNow := now.UTC()
	if g == GranularityDaily {
		today := WindowStart(uNow, PeriodDaily)
		if q.Until.IsZero() {
			nq.Until = today.AddDate(0, 0, 1)
		} else {
			nq.Until = WindowStart(q.Until.UTC(), PeriodDaily)
		}
		if q.Since.IsZero() {
			nq.Since = nq.Until.AddDate(0, 0, -DefaultUsageSeriesDays)
		} else {
			nq.Since = WindowStart(q.Since.UTC(), PeriodDaily)
		}
		if !nq.Since.Before(nq.Until) {
			return UsageSeriesQuery{}, fmt.Errorf("%w: since must be before until", ErrInvalidRule)
		}
		days := 0
		for cur := nq.Since; cur.Before(nq.Until); cur = cur.AddDate(0, 0, 1) {
			days++
			if days > MaxUsageSeriesDays {
				return UsageSeriesQuery{}, fmt.Errorf("%w: daily range cannot exceed %d days", ErrInvalidRule, MaxUsageSeriesDays)
			}
		}
	} else {
		curMonth := WindowStart(uNow, PeriodMonthly)
		if q.Until.IsZero() {
			nq.Until = curMonth.AddDate(0, 1, 0)
		} else {
			nq.Until = WindowStart(q.Until.UTC(), PeriodMonthly)
		}
		if q.Since.IsZero() {
			nq.Since = nq.Until.AddDate(0, -DefaultUsageSeriesMonths, 0)
		} else {
			nq.Since = WindowStart(q.Since.UTC(), PeriodMonthly)
		}
		if !nq.Since.Before(nq.Until) {
			return UsageSeriesQuery{}, fmt.Errorf("%w: since must be before until", ErrInvalidRule)
		}
		months := (nq.Until.Year()-nq.Since.Year())*12 + int(nq.Until.Month()-nq.Since.Month())
		if months > MaxUsageSeriesMonths {
			return UsageSeriesQuery{}, fmt.Errorf("%w: monthly range cannot exceed %d months", ErrInvalidRule, MaxUsageSeriesMonths)
		}
	}
	return nq, nil
}

// BuildUsageSeries materializes ascending contiguous zero-filled UTC buckets
// over [q.Since, q.Until), merging aggregated rows from byBucket.
func BuildUsageSeries(q UsageSeriesQuery, byBucket map[time.Time]UsageBucket) UsageSeries {
	out := UsageSeries{
		Granularity: q.Granularity,
		Since:       q.Since,
		Until:       q.Until,
		Buckets:     []UsageBucket{},
	}
	step := func(t time.Time) time.Time {
		if q.Granularity == GranularityMonthly {
			return t.AddDate(0, 1, 0)
		}
		return t.AddDate(0, 0, 1)
	}
	for cur := q.Since; cur.Before(q.Until); cur = step(cur) {
		b := byBucket[cur]
		b.BucketStart = cur
		out.Buckets = append(out.Buckets, b)
	}
	return out
}

// ReconcileUsageOptions configures an idempotent per-UTC-day rebuild of the
// persistent daily usage rollup table from retained GatewayEvents rows.
type ReconcileUsageOptions struct {
	// EnterpriseID restricts reconciliation to one enterprise when non-empty.
	// When empty, every enterprise with rows in GatewayEvents or
	// GatewayUsageDaily inside [SinceDay, UntilDay] is reconciled.
	EnterpriseID string
	// SinceDay and UntilDay are inclusive UTC calendar days.
	SinceDay time.Time
	UntilDay time.Time
	// DryRun computes and reports diffs without modifying the rollup table.
	DryRun bool
}

// ReconcileUsageDayDiff summarizes the delta between stored daily rollup rows
// and the recomputed aggregate from GatewayEvents for one (enterprise, day).
type ReconcileUsageDayDiff struct {
	EnterpriseID          string
	Day                   time.Time
	RowsDeleted           int
	RowsUpserted          int
	ActorRowsDeleted      int
	ActorRowsUpserted     int
	DeltaTotalRequests    int64
	DeltaAllowed          int64
	DeltaDenied           int64
	DeltaError            int64
	DeltaUnpriced         int64
	DeltaInputTokens      int64
	DeltaOutputTokens     int64
	DeltaCachedTokens     int64
	DeltaCacheWriteTokens int64
	DeltaTotalTokens      int64
	DeltaUSDMicros        int64
}

// ReconcileUsageResult reports the outcome of ReconcileUsageDays.
type ReconcileUsageResult struct {
	SinceDay          time.Time
	UntilDay          time.Time
	DryRun            bool
	Enterprises       int
	DaysChecked       int
	DaysChanged       int
	RowsDeleted       int
	RowsUpserted      int
	ActorRowsDeleted  int
	ActorRowsUpserted int
	Diffs             []ReconcileUsageDayDiff
}

// IsAdmissionOnlyAllow reports whether ev is an ext_authz approval admission
// marker row that must be excluded from usage summaries and daily rollups.
func IsAdmissionOnlyAllow(ev Event) bool {
	return ev.Outcome == OutcomeAllow && strings.HasPrefix(ev.Reason, AdmissionReasonPrefix)
}

func isAdmissionOnlyAllow(ev Event) bool {
	return IsAdmissionOnlyAllow(ev)
}

// NormalizeReconcileDays clamps since and until to UTC midnight and verifies
// both are set with since <= until.
func NormalizeReconcileDays(since, until time.Time) (time.Time, time.Time, error) {
	if since.IsZero() || until.IsZero() {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: since and until days are required", ErrInvalidRule)
	}
	s := WindowStart(since, PeriodDaily)
	u := WindowStart(until, PeriodDaily)
	if s.After(u) {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: since day %s is after until day %s",
			ErrInvalidRule, s.Format("2006-01-02"), u.Format("2006-01-02"))
	}
	return s, u, nil
}

// BatchEvent pairs an Event with its per-event budget increment flag for
// RecordEventsBatch.
type BatchEvent struct {
	Event            Event
	IncrementBudgets bool
}

// BatchRecorder is an optional interface implemented by Backend stores (Cloud
// Spanner and PostgreSQL) that persists a batch of events or budget usage
// updates in a single transaction per enterprise, pre-aggregating daily and
// budget rollup deltas in memory to reduce row lock contention.
type BatchRecorder interface {
	RecordEventsBatch(ctx context.Context, events []BatchEvent) ([]bool, error)
	RecordBudgetUsageBatch(ctx context.Context, events []Event) error
}

// Backend is the storage contract implemented by Cloud Spanner (this package)
// and PostgreSQL (pkg/gatewaystore/postgres).
type Backend interface {
	ListPolicies(ctx context.Context, enterpriseID string) ([]Policy, error)
	UpsertPolicy(ctx context.Context, p Policy) (Policy, error)
	DeletePolicy(ctx context.Context, enterpriseID, policyID string) (bool, error)

	ListBudgets(ctx context.Context, enterpriseID string, now time.Time) ([]BudgetWithUsage, error)
	ListBudgetDefs(ctx context.Context, enterpriseID string) ([]Budget, error)
	ListBudgetUsage(ctx context.Context, enterpriseID string, now time.Time) ([]BudgetUsage, error)
	UpsertBudget(ctx context.Context, b Budget) (Budget, error)
	DeleteBudget(ctx context.Context, enterpriseID, budgetID string) (bool, error)

	// ListPrices returns the enterprise's own model prices ordered by pattern.
	ListPrices(ctx context.Context, enterpriseID string) ([]Price, error)
	// SetPrice and DeletePrice record every change in the same transaction.
	// Setting the rates a price already has changes and records nothing.
	// Creating more than MaxPricesPerEnterprise returns ErrPriceLimit.
	SetPrice(ctx context.Context, p Price) (Price, error)
	DeletePrice(ctx context.Context, enterpriseID, pattern, deletedBy string) (bool, error)
	ListPriceChanges(ctx context.Context, enterpriseID string, limit int) ([]PriceChange, error)

	// RecordEvent persists one gateway audit event. When ev.TraceID and
	// ev.SpanID are both non-empty, duplicate (enterprise_id, trace_id, span_id)
	// retries are ignored atomically and return (false, nil). When inserted is
	// true and incrementBudgets is true, matching UTC daily and monthly
	// enterprise (and API-key, when ev.KeyID is non-empty) budget usage counters
	// are incremented in the same transaction.
	RecordEvent(ctx context.Context, ev Event, incrementBudgets bool) (inserted bool, err error)

	// RecordBudgetUsage increments matching UTC daily and monthly enterprise
	// (and API-key, when ev.KeyID is non-empty) GatewayBudgetUsage buckets
	// without inserting a GatewayEvents row. Used when audit event storage is
	// paused so fail-closed token and USD budgets keep enforcing accurately.
	RecordBudgetUsage(ctx context.Context, ev Event) error

	ListEvents(ctx context.Context, enterpriseID string, filter EventFilter) (EventPage, error)
	GetUsage(ctx context.Context, enterpriseID string, since, until time.Time) (UsageSummary, error)
	// GetUsageAllTime aggregates every row for enterpriseID from the persistent
	// daily usage rollup table using strong reads.
	GetUsageAllTime(ctx context.Context, enterpriseID string) (UsageSummary, error)
	// GetUsageDailyRange aggregates UTC day rows in [since, until) from the
	// persistent daily usage rollup tables using strong reads. When until is
	// zero, it defaults to tomorrow UTC midnight so today's in-progress day is
	// included.
	GetUsageDailyRange(ctx context.Context, enterpriseID string, since, until time.Time) (UsageSummary, error)
	// GetEarliestUsageMonth returns the earliest recorded UTC rollup month
	// ("YYYY-MM") across GatewayUsageDaily and GatewayActorUsageDaily, or ""
	// when no rollup rows exist.
	GetEarliestUsageMonth(ctx context.Context, enterpriseID string) (string, error)
	// GetUsageSeries aggregates daily or monthly UTC buckets from the persistent
	// daily usage rollup table with contiguous zero-filled buckets.
	GetUsageSeries(ctx context.Context, enterpriseID string, q UsageSeriesQuery) (UsageSeries, error)
	// ReconcileUsageDays idempotently recomputes [SinceDay, UntilDay] UTC days
	// from retained GatewayEvents rows and replaces mismatched daily rollup rows.
	// Days outside the target range are never modified.
	ReconcileUsageDays(ctx context.Context, opts ReconcileUsageOptions) (ReconcileUsageResult, error)
	SweepExpiredEvents(ctx context.Context, now time.Time) (int64, error)

	CreateToken(ctx context.Context, tok GatewayToken) (GatewayToken, error)
	ListTokens(ctx context.Context, enterpriseID string, includeRevoked bool) ([]GatewayToken, error)
	RevokeToken(ctx context.Context, enterpriseID, tokenID string) (bool, error)
	GetTokenByHash(ctx context.Context, tokenHash string) (GatewayToken, error)
	TouchToken(ctx context.Context, enterpriseID, tokenID string, usedAt time.Time) error
	SetTokenVersion(ctx context.Context, enterpriseID, tokenID, version string) error
}

// WindowStart returns the UTC start timestamp for period containing t.
func WindowStart(t time.Time, period BudgetPeriod) time.Time {
	u := t.UTC()
	switch period {
	case PeriodMonthly:
		return time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
	default:
		return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
	}
}

// ValidatePolicy checks that p carries valid identifiers and enum values.
func ValidatePolicy(p Policy) error {
	if strings.TrimSpace(p.EnterpriseID) == "" {
		return fmt.Errorf("%w: enterprise_id is required", ErrInvalidRule)
	}
	if strings.TrimSpace(p.PolicyID) == "" {
		return fmt.Errorf("%w: policy_id is required", ErrInvalidRule)
	}
	if len(p.PolicyID) > 128 {
		return fmt.Errorf("%w: policy_id must be at most 128 characters", ErrInvalidRule)
	}
	if p.Effect != EffectAllow && p.Effect != EffectDeny {
		return fmt.Errorf("%w: effect must be allow or deny, got %q", ErrInvalidRule, p.Effect)
	}
	if p.CaptureBodies && strings.TrimSpace(p.CaptureDataset) == "" {
		return fmt.Errorf("%w: capture_bodies requires capture_dataset", ErrInvalidRule)
	}
	_, err := p.Approval.Normalize(p.RequireApproval, p.MCPTools)
	return err
}

// NormalizePolicy validates p and returns it as both backends store it.
func NormalizePolicy(p Policy) (Policy, error) {
	if err := ValidatePolicy(p); err != nil {
		return Policy{}, err
	}
	terms, err := p.Approval.Normalize(p.RequireApproval, p.MCPTools)
	if err != nil {
		return Policy{}, err
	}
	p.Approval = terms
	p.Roles = NormalizeStringSlice(p.Roles)
	p.KeyIDs = NormalizeStringSlice(p.KeyIDs)
	p.Models = NormalizeStringSlice(p.Models)
	p.MCPTools = NormalizeStringSlice(p.MCPTools)
	p.Paths = NormalizeStringSlice(p.Paths)
	return p, nil
}

// ValidateBudget checks that b carries valid identifiers, scope, period, and
// at least one positive cap.
func ValidateBudget(b Budget) error {
	if strings.TrimSpace(b.EnterpriseID) == "" {
		return fmt.Errorf("%w: enterprise_id is required", ErrInvalidRule)
	}
	if strings.TrimSpace(b.BudgetID) == "" {
		return fmt.Errorf("%w: budget_id is required", ErrInvalidRule)
	}
	if len(b.BudgetID) > 128 {
		return fmt.Errorf("%w: budget_id must be at most 128 characters", ErrInvalidRule)
	}
	switch b.ScopeKind {
	case ScopeEnterprise:
		if strings.TrimSpace(b.ScopeID) != "" {
			return fmt.Errorf("%w: scope_id must be empty for enterprise scope", ErrInvalidRule)
		}
	case ScopeAPIKey:
		if strings.TrimSpace(b.ScopeID) == "" {
			return fmt.Errorf("%w: scope_id is required for api_key scope", ErrInvalidRule)
		}
	default:
		return fmt.Errorf("%w: scope_kind must be enterprise or api_key, got %q", ErrInvalidRule, b.ScopeKind)
	}
	if b.Period != PeriodDaily && b.Period != PeriodMonthly {
		return fmt.Errorf("%w: period must be daily or monthly, got %q", ErrInvalidRule, b.Period)
	}
	if b.MaxTokens < 0 || b.MaxUSDMicros < 0 {
		return fmt.Errorf("%w: max_tokens and max_usd_micros must be non-negative", ErrInvalidRule)
	}
	if b.MaxTokens == 0 && b.MaxUSDMicros == 0 {
		return fmt.Errorf("%w: at least one of max_tokens or max_usd_micros must be positive", ErrInvalidRule)
	}
	return nil
}

// ValidateToken checks that tok carries valid identifiers, name, and hash.
func ValidateToken(tok GatewayToken) error {
	if strings.TrimSpace(tok.EnterpriseID) == "" {
		return fmt.Errorf("%w: enterprise_id is required", ErrInvalidRule)
	}
	if strings.TrimSpace(tok.TokenID) == "" {
		return fmt.Errorf("%w: token_id is required", ErrInvalidRule)
	}
	if len(tok.TokenID) > 128 {
		return fmt.Errorf("%w: token_id must be at most 128 characters", ErrInvalidRule)
	}
	if strings.TrimSpace(tok.Name) == "" {
		return fmt.Errorf("%w: name is required", ErrInvalidRule)
	}
	if len(tok.Name) > 128 {
		return fmt.Errorf("%w: name must be at most 128 characters", ErrInvalidRule)
	}
	if strings.TrimSpace(tok.TokenHash) == "" {
		return fmt.Errorf("%w: token_hash is required", ErrInvalidRule)
	}
	if len(tok.TokenHash) > 128 {
		return fmt.Errorf("%w: token_hash must be at most 128 characters", ErrInvalidRule)
	}
	if len(tok.Last4) > 16 {
		return fmt.Errorf("%w: last4 must be at most 16 characters", ErrInvalidRule)
	}
	switch strings.ToLower(strings.TrimSpace(tok.Kind)) {
	case "", TokenKindGateway, TokenKindOTLP:
	default:
		return fmt.Errorf("%w: kind must be %q or %q", ErrInvalidRule, TokenKindGateway, TokenKindOTLP)
	}
	return nil
}

type eventCursor struct {
	OccurredAt int64  `json:"t"`
	EventID    string `json:"i"`
}

// EncodeEventCursor serializes the newest-first keyset cursor for ListEvents.
func EncodeEventCursor(occurredAt time.Time, eventID string) string {
	b, _ := json.Marshal(eventCursor{
		OccurredAt: occurredAt.UTC().UnixMicro(),
		EventID:    eventID,
	})
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeEventCursor parses a cursor previously produced by EncodeEventCursor.
func DecodeEventCursor(tok string) (time.Time, string, error) {
	if tok == "" {
		return time.Time{}, "", nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("%w: invalid page_token", ErrInvalidRule)
	}
	var c eventCursor
	if err := json.Unmarshal(raw, &c); err != nil || c.EventID == "" {
		return time.Time{}, "", fmt.Errorf("%w: invalid page_token", ErrInvalidRule)
	}
	return time.UnixMicro(c.OccurredAt).UTC(), c.EventID, nil
}

// NormalizePageSize clamps a requested page size into [1, MaxListEventsPageSize].
func NormalizePageSize(n int) int {
	if n <= 0 {
		return DefaultListEventsPageSize
	}
	if n > MaxListEventsPageSize {
		return MaxListEventsPageSize
	}
	return n
}

// MaxGatewayVersionLen bounds the persisted length of a remote gateway's
// reported service.version attribute in runes.
const MaxGatewayVersionLen = 64

// NormalizeGatewayVersion trims whitespace, rejects strings containing ASCII
// control characters, and caps the result to MaxGatewayVersionLen runes.
func NormalizeGatewayVersion(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	runes := []rune(v)
	if len(runes) > MaxGatewayVersionLen {
		v = string(runes[:MaxGatewayVersionLen])
	}
	return v
}

// NormalizeStringSlice returns a non-nil copy of ss with trimmed non-empty items.
func NormalizeStringSlice(ss []string) []string {
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func canonicalizeFilterList(single string, many []string, lower bool) []string {
	seen := map[string]struct{}{}
	add := func(raw string) {
		v := strings.TrimSpace(raw)
		if v == "" {
			return
		}
		if lower {
			v = strings.ToLower(v)
		}
		seen[v] = struct{}{}
	}
	add(single)
	for _, s := range many {
		add(s)
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}
