// Package entitlements is the data-plane model of what each pricing tier grants
// and the per-caller state derived from a verified access token. It is the
// hot-path counterpart to control-plane billing: the catalog is a small,
// in-memory map consulted with no DB lookup, and the per-request State is
// carried through the context the same way authctx carries identity.
//
// Entitlements are named, typed grants — never a table keyed by gRPC method
// name. The same RPC (memory/commit, memory/query) is callable on every tier;
// what differs is how much, how far, and where. Each field therefore belongs to
// exactly one enforcement group, and each group is enforced at exactly one
// point:
//
//	Capability      (bool)  → the entitlemw interceptor  → PermissionDenied
//	Parameter       (typed) → inside the handler          → clamp to the tier max
//	Counted ceiling (int64) → control plane, create-time  → ResourceExhausted
//	Metered         (int64) → recorded for billing        → never fails a request
//
// The metered group is named for completeness but ships no fields: a field is
// added only together with the code that reads it, so the struct never grows a
// value nothing enforces.
package entitlements

import (
	"context"
	"time"

	"github.com/golang/glog"
)

// Machine-readable error contract for the entitlement gates. The interceptor
// attaches these to the rejection (as a google.rpc.ErrorInfo), and the web
// console keys on this Reason/Domain pair rather than on human-readable message
// text.
const (
	// ReasonTrialExpired is the ErrorInfo.Reason for a lapsed trial — a
	// time-bounded tier past its deadline. The console keys on it to render a
	// trial-specific upgrade prompt, which is why a cancelled subscription must
	// NOT reuse it.
	ReasonTrialExpired = "TRIAL_EXPIRED"
	// ReasonSubscriptionCancelled is the ErrorInfo.Reason for a caller on a
	// terminal tier: a subscription that ended, as opposed to a trial that lapsed.
	ReasonSubscriptionCancelled = "SUBSCRIPTION_CANCELLED"
	// ReasonEntitlementRequired is the ErrorInfo.Reason for a caller whose tier
	// does not grant a capability the invoked method requires. Its Metadata names
	// the required entitlement and the caller's tier.
	ReasonEntitlementRequired = "ENTITLEMENT_REQUIRED"
	// ReasonScopeVolumeExceeded is the ErrorInfo.Reason for a commit refused by the
	// per-scope volume ceiling (add-scope-volume-bounds).
	ReasonScopeVolumeExceeded = "SCOPE_VOLUME_EXCEEDED"
	// ReasonScanBudgetExceeded is the ErrorInfo.Reason for a query naming several
	// scopes refused by the per-query scan budget (add-scope-volume-bounds). A query
	// naming one scope, which includes every formation recall, is never refused by it.
	ReasonScanBudgetExceeded = "SCAN_BUDGET_EXCEEDED"
	// Domain is the ErrorInfo.Domain for entitlement errors from this service.
	Domain = "jennah.alphaus.cloud"

	// MetadataTier is the ErrorInfo.Metadata key carrying the caller's tier. Every
	// entitlement rejection sets it, so a client can tell what it was evaluated as.
	MetadataTier = "tier"
	// MetadataTrialEndsAt is the ErrorInfo.Metadata key carrying a lapsed
	// time-bounded tier's deadline (RFC3339 UTC).
	MetadataTrialEndsAt = "trial_ends_at"
	// MetadataEntitlement is the ErrorInfo.Metadata key naming the entitlement a
	// capability-gated method required.
	MetadataEntitlement = "entitlement"
	// MetadataScope, MetadataCount and MetadataLimit carry a volume refusal's
	// dominant scope, that scope's counted chunk rows, and the limit it was measured
	// against.
	MetadataScope = "scope_id"
	MetadataCount = "chunk_count"
	MetadataLimit = "limit"
)

// Unlimited is the counted-ceiling and parameter value meaning "no bound". It is
// deliberately negative so that the zero value of a numeric entitlement field
// means "nothing allowed" rather than "everything allowed": a tier that forgot
// to declare a limit fails loudly instead of silently granting the world.
const Unlimited int64 = -1

// The formation overage multiple, stored in halves so validation and SQL never
// compare floats (add-marketplace-overage-metering, design D2). An enterprise with
// no stored multiple has the default.
const (
	// DefaultOverageMultipleHalves is 0x: overage is off by default (opt-in).
	DefaultOverageMultipleHalves int64 = 0
	// MaxOverageMultipleHalves is 10x, the most an enterprise may set.
	MaxOverageMultipleHalves int64 = 20
)

// OverageBand returns the overage units an enterprise with the given multiple (in
// halves) is admitted past its allowance: the multiple times the tier's unit band,
// rounded down. Zero on a tier with no band, and for a multiple of zero or below.
func (e Entitlements) OverageBand(multipleHalves int64) int64 {
	if multipleHalves <= 0 || e.OverageUnitBand <= 0 {
		return 0
	}
	return multipleHalves * e.OverageUnitBand / 2
}

// Tier is a pricing/entitlement tier. Every entitlement decision in the data
// plane derives from this one string, persisted on the enterprise row and
// carried on the caller's credential.
type Tier string

const (
	// TierTrial is the tier every enterprise starts on. It is time-bounded by the
	// enterprise's immutable TrialEndsAt.
	TierTrial Tier = "trial"

	// TierFree is the permanent free tier (add-free-tier): active-class, never
	// purchased, reached by a trial's transition. It is the floor of the catalog and
	// the unknown-tier fallback, and every limit on it enforces from introduction.
	TierFree Tier = "free"

	// The paid tiers, cheapest first. There is no "base" tier: it was retired with
	// add-free-tier, and a stored "base" resolves as an unknown tier (to Free).
	TierPro        Tier = "pro"
	TierScale      Tier = "scale"
	TierTeam       Tier = "team"
	TierEnterprise Tier = "enterprise"

	// TierCancelled is the terminal tier a subscription lands on when it ends. It
	// exists so an ended paid subscription is not represented as an expired trial:
	// TrialEndsAt is immutable and long past for a former annual subscriber, so
	// routing cancellation back to TierTrial would block them (correct) while
	// telling them their *trial* ended (wrong) and would raise TRIAL_EXPIRED,
	// which the console keys on to render a trial-specific upgrade prompt.
	TierCancelled Tier = "cancelled"
)

// Lifecycle is how a tier's usability is decided. It is a declared property of
// each tier, so Active() switches on the class rather than comparing against any
// particular tier's identity — adding a tier never edits Active().
type Lifecycle uint8

const (
	// lifecycleUnset is the zero value: a catalog entry that failed to declare a
	// class. It is never usable, and TestEveryTierDeclaresALifecycle rejects it
	// outright, so the fail-closed behavior is a backstop and not a live path.
	lifecycleUnset Lifecycle = iota
	// LifecycleActive is usable unconditionally — the paid tiers.
	LifecycleActive
	// LifecycleTimeBounded is governed by a per-enterprise deadline stored on the
	// enterprise record. Only TierTrial is in this class. At the deadline a tier that
	// declares a transitionTo is treated as that tier from then on (trial becomes
	// Free), and one that declares none becomes unusable with ReasonTrialExpired.
	// The catalog no longer holds a tier of the second kind; the path is kept so the
	// class stays complete.
	LifecycleTimeBounded
	// LifecycleTerminal is never usable. It represents an account that has ended
	// rather than one that is limited, so its entitlement field values are not
	// relied on anywhere — no non-exempt handler runs for a caller on one.
	LifecycleTerminal
)

// Two fields are deliberately absent, both for the same reason: nothing in this
// change would read them, and a grant nothing enforces is exactly the dead
// scaffolding this change exists to remove. Each lands with the code that reads it.
//
//   - A region-scope field bounding how broadly an enterprise's agents may be
//     placed. It was the one field the pre-catalog scaffolding carried, and it had
//     no reader then either. Enforcing it needs a notion of an enterprise's region
//     footprint ("single" means one region — which one?), which does not exist yet
//     and which add-lazy-region-provisioning owns. The region-resolution path
//     (app.DataPlaneConfig.ResolveRegion) stays the seam.
//
//   - A dedicated-instances capability. add-dedicated-instances owns the service
//     that would be gated by it; until that service exists, the capability could
//     bind to no method, so the gate would be a declared no-op — indistinguishable
//     from the RegionScope mistake. The mechanism it needs is already here: the
//     change adds a bool to this struct, a Capability in entitlemw, and its method
//     names to the binding, and the completeness test forces it to do so.

// Entitlements is what a tier grants, grouped by enforcement point. Every field
// here has a reader; see the package comment for the group/enforcement/failure
// mapping.
type Entitlements struct {
	// --- Capability group (bool) — gated by the entitlemw interceptor ---

	// CustomRoles allows managing enterprise-scoped custom RBAC roles. Granted on
	// every non-terminal tier, which is what every tier could do before capability
	// gating existed; it is bound to a method subset of the shared AuthService and
	// so exercises subset-gating without changing who can call what.
	CustomRoles bool

	// ExternalApprovers allows an approval to name an approver who is NOT a member
	// of the enterprise (an address admitted by the approver allowlist). It is a
	// tier-level grant rather than a ceiling because the risk it carries is
	// categorical, not proportional: mailing people outside the organization is the
	// abuse surface, and one such message is the step worth gating.
	//
	// Members are always addressable on every tier — this grant is only about
	// non-members.
	ExternalApprovers bool

	// Datasets allows CREATING and GROWING application datasets (add-app-datastore):
	// creating a dataset, declaring tables, and writing rows. Every tier grants it
	// except Free (add-free-tier). Reading, querying, listing and deleting datasets
	// are deliberately NOT bound to it, so an enterprise that created datasets during
	// its trial can still reach and remove them on Free.
	//
	// A capability rather than MaxDatasets: 0, because a non-positive ceiling reads
	// as "no ceiling" in CeilingExceeded, so a zero would grant unlimited datasets.
	Datasets bool

	// ByoFormationModel allows configuring the enterprise's OWN formation model
	// (add-byo-formation-model): preparing and setting one. Granted on the paid
	// tiers only. Reading and removing a configured model are NOT bound to it, so an
	// enterprise whose plan stops granting it can still see its model and remove it;
	// its formations are refused (at formation time, not by this gate) until it does
	// or upgrades.
	ByoFormationModel bool

	// GatewayGovernance allows configuring agent gateway governance: writing
	// policies and budgets, and creating remote gateway tokens. Granted on the trial
	// and the paid tiers (gateway-in-trial). Reading, deleting, and revoking are NOT
	// bound to it, so a downgraded enterprise can still inspect and clean up its
	// configuration. On a metered server, an enterprise whose tier stopped granting
	// it keeps its gateway traffic for GatewayGrace, then the gateway refuses it.
	GatewayGovernance bool

	// DomainJoin allows an enterprise to register and verify email domains for
	// explicit, opt-in self-join by verified organization users (add-domain-team-join).
	// Granted on paid tiers only (pro, scale, team, and enterprise). Listing and
	// removing existing domains stay ungated so downgraded enterprises can inspect
	// and clean up previously configured domains.
	DomainJoin bool

	// --- Parameter group — clamped inside the handler ---

	// MaxQueryResults is the largest result count a memory query may return. The
	// handler clamps the caller's requested limit to it rather than rejecting, so
	// asking for more than the tier allows is served short, not refused.
	MaxQueryResults int64

	// MaxScopesPerQuery is the most memory scopes one query may evaluate
	// (add-memory-scopes). It sits in the parameter group by shape but REFUSES
	// rather than clamps: dropping scopes to fit would return a partial answer
	// indistinguishable from a complete one. It bounds exact-KNN scan work, which
	// scales with the count because each scope is its own contiguous key range.
	MaxScopesPerQuery int64

	// MaxScanRowsPerQuery is the most chunk rows one query's semantic section may
	// scan, summed over every scope it names, as counted by the per-scope volume
	// (add-scope-volume-bounds). MaxScopesPerQuery bounds one factor of that
	// product; this bounds the product, which is what exact KNN actually costs.
	//
	// Parameter group by shape, and like MaxScopesPerQuery it REFUSES rather than
	// clamps: a search scanned only up to a budget returns the nearest results OF A
	// PREFIX, a wrong answer indistinguishable from a right one. The estimate is
	// deliberately crude (it ignores filters), so a heavily filtered query over a
	// large scope is refused even when it would have been cheap.
	MaxScanRowsPerQuery int64

	// MaxDataQueryResults is the same clamp for an APPLICATION data query
	// (add-app-datastore), clamped by the same helper. It is a separate field rather
	// than a reuse of MaxQueryResults because the two surfaces bound different work
	// — a memory query ranks vectors within one agent, an application query may join
	// several tenant tables — so a tier must be able to price them apart later. The
	// declared values start identical, which makes the split free today and
	// available when it is not.
	MaxDataQueryResults int64

	// MaxFormationInputTokens is the largest formation submission, in estimated
	// tokens of the rendered conversation, the tier accepts (add-free-tier). Parameter
	// group by shape, and it REFUSES before any model call rather than clamping:
	// truncating a conversation would form memory from part of it without saying so.
	MaxFormationInputTokens int64

	// FormationThinkingRegionDefault reports whether this tier's formations use the
	// thinking level the region configures. When false the formation's model calls
	// carry no thinking setting, so the model applies its own default level
	// (add-free-tier, design D6a). It can only choose between the region's level and
	// the model's default, never raise a level, so a region's time and output bounds,
	// sized for its configured level, stay valid for every tier.
	FormationThinkingRegionDefault bool

	// MaxQueriesPerDay is the most memory and data queries the enterprise may make in
	// a UTC day, counted across the fleet (add-free-tier, design D6b). Formation
	// recall and inspection reads are not counted.
	MaxQueriesPerDay int64
	// QueryRatePerSecond and QueryBurst are the sustained rate and burst of the
	// per-enterprise query token bucket on each serving node. Inspection reads are
	// limited by it too. The daily ceiling, not this, bounds cost.
	QueryRatePerSecond int64
	QueryBurst         int64

	// FormationMaxOutputTokens bounds the output, reasoning included, of each model
	// call a formation makes (add-free-cost-bounds, design D1). A call is bounded at
	// the LOWER of this and the region's bound, so a tier can never raise a call above
	// what the region validated at startup. Unlimited means the region's bound.
	FormationMaxOutputTokens int64

	// MaxConcurrentFormations is how many of the enterprise's formations one serving
	// node may run at once (add-free-cost-bounds, design D2). Per node and
	// uncoordinated: it exists so concurrent requests cannot all read the same
	// formation count, which bounds the ceilings' overshoot by the node count.
	MaxConcurrentFormations int64

	// MaxMemoryWritesPerDay is the most memory items (chunks, nodes, edges, log steps
	// and supersessions) the enterprise may write in a UTC day through the public
	// write RPCs, counted across the fleet (add-free-cost-bounds, design D3). A
	// rewrite counts like a new item: it is embedded and written again. Formation's
	// own commit is not counted.
	MaxMemoryWritesPerDay int64
	// MemoryWriteRatePerSecond and MemoryWriteBurst are the sustained rate and burst
	// of the per-enterprise write token bucket on each serving node, in requests.
	MemoryWriteRatePerSecond int64
	MemoryWriteBurst         int64

	// MaxMemoryItemBytes is the largest memory item a caller may write, in bytes of
	// the content it supplies (raw content, label, type, properties, metadata), not
	// counting a precomputed embedding (add-free-cost-bounds, design D4). Parameter
	// group by shape, and it REFUSES rather than clamps: a truncated item would store
	// something the caller did not write.
	MaxMemoryItemBytes int64
	// MaxLogStepBytes is the same cap for an execution-log step (thought process,
	// tool used, tool input and output, and metadata). Larger than
	// MaxMemoryItemBytes on purpose: a log step is not embedded, so it costs only
	// storage, and an agent's tool output routinely passes 8 KB. Same limit
	// (LimitMemoryItemBytes), its own value.
	MaxLogStepBytes int64

	// --- Counted-ceiling group (int64) — checked at create-time ---

	// MaxAgents is the most agent workspaces the enterprise may have.
	MaxAgents int64
	// MaxSubjectScopes is the most SUBJECT scopes the enterprise may have
	// (add-memory-scopes): its own dimension so subject scopes do not silently
	// consume the agent ceiling. The two count different things: an agent workspace
	// is a worker the enterprise runs, a subject scope is a person it holds memory
	// about, so the second scales with the customer's user base rather than with
	// their engineering, and pricing them together would make the agent ceiling fire
	// for a reason nobody could act on.
	MaxSubjectScopes int64
	// MaxChunksPerScope is the most chunk rows one memory scope may hold
	// (add-scope-volume-bounds), checked inside the commit that would add them.
	//
	// Its job is stopping PATHOLOGICAL growth (a writer in a loop, a misconfigured
	// formation pass), NOT rationing memory, so it is set well above anything a
	// working agent reaches. It is a separate dimension from MaxScanRowsPerQuery
	// because it bounds a different cost at a different moment: this one bounds a
	// scope's storage and the cost of erasing it, at write time; the budget bounds a
	// query's latency, at read time.
	//
	// The scan budget never refuses a query naming ONE scope (a lone scope over it,
	// say after a downgrade, must stay searchable), so this ceiling is the only bound
	// on what a single-scope query scans. It is set EQUAL to MaxScanRowsPerQuery on
	// every tier (2026-09-29, task 4.4), and TestChunkCeilingNotAboveScanBudget holds
	// it there, so a single-scope query costs at most what the budget allows a
	// multi-scope one.
	MaxChunksPerScope int64
	// MaxAPIKeys is the most live API keys the enterprise may have.
	MaxAPIKeys int64
	// MaxSeats is the most members the enterprise may have.
	MaxSeats int64
	// MaxGatewayTokens is the most active (not revoked) remote gateway tokens the
	// enterprise may have (gateway-in-trial). It is the per-plan gateway count the
	// pricing page sells. A downgrade that leaves an enterprise above it revokes
	// nothing; it only refuses new tokens until the count is below it.
	MaxGatewayTokens int64
	// MaxOTLPTokens is the most active (not revoked) ingest-only OTLP telemetry
	// sink tokens the enterprise may have (add-otlp-token-kind). A downgrade
	// that leaves an enterprise above it revokes nothing; it only refuses new
	// OTLP sink tokens until the count is below it.
	MaxOTLPTokens int64
	// MaxGatewayEventsPerMonth is the monthly governed gateway event allowance
	// (enforce-gateway-event-limits). Reaching it is a soft cap: live policy,
	// budget, and approval enforcement continues while storing new GatewayEvents
	// audit rows pauses until the next UTC month or an upgrade.
	MaxGatewayEventsPerMonth int64

	// The application-datastore ceilings (add-app-datastore). These bound what a
	// TENANT may declare; they are not the fleet-level bounds that protect the
	// platform. Tables per shared data-plane database and Spanner's schema-change
	// throughput are deliberately NOT here: no tier may buy past them, so they are
	// placement and serialization concerns, and pricing them as entitlements would
	// let a tier upgrade promise capacity the database cannot give.

	// MaxDatasets is the most datasets the enterprise may have.
	MaxDatasets int64
	// MaxTablesPerDataset is the most tables one dataset may declare.
	MaxTablesPerDataset int64
	// MaxColumnsPerTable is the most columns one declared table may carry. The
	// catalog-minted truncation columns that a managed vector column brings with it
	// count against this, because they occupy the table that opted into managed
	// embedding rather than being free platform overhead.
	MaxColumnsPerTable int64
	// MaxIndexesPerDataset is the most secondary indexes one dataset may declare.
	MaxIndexesPerDataset int64

	// MaxFormationUnits is the most formation units (`memory:form`) the enterprise's
	// formations may consume within FormationWindow (add-memory-cognition; windowed
	// per tier by add-free-tier; counted in units by add-formation-units). Every
	// formation that reaches the model counts, whatever its outcome, with the units
	// cognition.Units gives it: an ordinary formation is 1, and one with a large
	// submission or a lot of output is more, so the ceiling bounds what formations
	// cost rather than how many there were. The formation that crosses the ceiling
	// is allowed to finish.
	//
	// ITS OWN DIMENSION because it bounds a different cost from everything else
	// here. Every other ceiling bounds storage or Spanner throughput; a formation's
	// marginal cost is dominated by LLM inference, and a limit calibrated for commit
	// volume does not bound it at all. An enterprise well inside its commit ceiling
	// can spend arbitrarily on formation, which is precisely the case this exists
	// for.
	//
	// WINDOWED rather than a standing count, because a formation is an EVENT and not
	// a resource: there is nothing to delete to get back under the ceiling, so a count
	// with no window would be a lifetime cap that eventually refuses everyone. The
	// trial is the exception by design: its window is the whole trial, so it is
	// granted its allowance once rather than once per calendar month it spans.
	MaxFormationUnits int64
	// FormationWindow is the window MaxFormationUnits is counted over. Every tier with a
	// finite MaxFormationUnits declares one; the zero value is a bug, not a default.
	FormationWindow Window
	// MaxFormationOutputTokens is the most formation output tokens, reasoning
	// included, the enterprise's formations may report within FormationWindow
	// (add-free-cost-bounds, design D1). The formation count does not bound cost,
	// because one formation can spend 100x another; this does. It is checked at
	// admission and also clamps each model call to what remains, so a formation in
	// flight cannot spend past it.
	MaxFormationOutputTokens int64
	// OverageUnitBand is the number of formation units of overage whose price equals
	// one month of the tier's fee, rounded down (add-marketplace-overage-metering).
	// An enterprise billable for overage is admitted past MaxFormationUnits by its
	// overage multiple times this band, and refused at the end of it. Zero on every
	// tier that offers no overage.
	//
	// It is a unit count rather than a price, because the listing owns prices: a
	// price in code would be a second source that can disagree with what AWS
	// charges. When a price changes, this is recomputed in the same change that
	// updates the listing, and TestOverageUnitBandMatchesFees records the
	// arithmetic.
	OverageUnitBand int64

	// The human-approval ceilings (add-human-approvals).

	// MaxPendingApprovals is the most approvals the enterprise may have
	// outstanding at once. It bounds a runaway agent filling the control plane with
	// questions nobody will answer; it is measured against EFFECTIVE pending, so a
	// slot frees the instant an approval's deadline passes rather than when a sweep
	// notices.
	MaxPendingApprovals int64
	// MaxApprovalNotificationsPerMonth is the most approval messages the enterprise
	// may send in a calendar month, counting retries and resends. This is the ANTI-
	// ABUSE ceiling rather than a capacity one: the platform's sending reputation is
	// shared across every tenant, so one enterprise mailing a list it should not have
	// is everyone else's deliverability problem.
	MaxApprovalNotificationsPerMonth int64

	// --- Metered group (int64) — deferred; see the package comment ---
}

// Window is the period a windowed ceiling is counted over.
type Window uint8

const (
	// windowUnset is the zero value; TestFormationWindowDeclared rejects it on any
	// tier with a finite formation ceiling.
	windowUnset Window = iota
	// WindowMonth counts from the first instant of the current UTC month.
	WindowMonth
	// WindowDay counts from the current UTC midnight.
	WindowDay
	// WindowTrial counts every formation the enterprise has made. An enterprise is
	// created on the trial, so while it is on the trial those are exactly its trial
	// formations; the 400-day usage retention outlasts any trial.
	WindowTrial
)

// Since returns the start of the window containing now. WindowTrial (and an unset
// window) returns the zero time, which counts everything retained.
func (w Window) Since(now time.Time) time.Time {
	now = now.UTC()
	switch w {
	case WindowMonth:
		return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	case WindowDay:
		return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	default:
		return time.Time{}
	}
}

// Noun names the window for a refusal message, so a caller knows when it resets.
func (w Window) Noun() string {
	switch w {
	case WindowMonth:
		return "this month (resets at the start of the next UTC month)"
	case WindowDay:
		return "today (resets at the next UTC midnight)"
	case WindowTrial:
		return "during the trial"
	default:
		return "in this period"
	}
}

// tierDef is one catalog entry: a tier's lifecycle class plus what it grants.
type tierDef struct {
	lifecycle Lifecycle
	ent       Entitlements
	// transitionTo is, for a time-bounded tier, the tier it is treated as once its
	// deadline passes. It must be active-class (TestTransitionTiersAreActive), so a
	// deadline can never move an account onto a tier that blocks it.
	transitionTo Tier
	// enforcedFromIntroduction makes every limit enforce for a caller on this tier,
	// whatever the per-limit report-only switch says (see EnforcedFor). Only a tier
	// whose limits are what make it safe to offer at all may set it.
	enforcedFromIntroduction bool
}

// Numeric values marked UNDECIDED below are placeholders for a business decision
// that is independent of this mechanism. They are safe to ship because a counted
// ceiling or parameter clamp on a paid or trial tier runs in report-only mode until
// it is flipped on measured evidence (see reportonly.go), so a placeholder records
// rather than refuses. The formation, window, submission-cap, thinking-level and
// query fields are settled (add-free-tier) and carry no marker.
//
// Free is the exception to report-only: it is enforced from introduction, so every
// number on it refuses from the first deploy. Its numbers are the product, not
// placeholders.
//
// catalog is the in-memory tier -> definition map: the data-plane source of
// truth for what a tier grants. Consulted with no DB access.
var catalog = map[Tier]tierDef{
	TierFree: {
		lifecycle:                LifecycleActive,
		enforcedFromIntroduction: true,
		ent: Entitlements{
			// Sized so one agent in daily use is served (add-free-tier, design D5).
			// Every allowance is per ENTERPRISE, so keys, seats and scopes multiply
			// nothing: they are guardrails.
			CustomRoles: true,
			// Not granted: mailing people outside the organization is the abuse surface
			// of an account anyone can open.
			ExternalApprovers: false,
			// Not granted: no application datastore on Free. The datastore ceilings
			// below are unreachable while this is false, and stay positive so no numeric
			// limit on a usable tier is zero.
			Datasets:            false,
			MaxQueryResults:     priorMaxQueryResults,
			MaxDataQueryResults: priorMaxQueryResults,
			MaxScopesPerQuery:   8,
			// The scan budget and the chunk ceiling are equal, as on every tier. With 5 +
			// 5 scopes that bounds Free's memory at 250,000 chunks (about 4 GB).
			MaxScanRowsPerQuery: 25000,
			MaxChunksPerScope:   25000,
			MaxAgents:           5,
			MaxSubjectScopes:    5,
			MaxAPIKeys:          5,
			MaxSeats:            5,
			// Unreachable: Free does not grant GatewayGovernance. Positive, as every
			// numeric limit on a usable tier is.
			MaxGatewayTokens:                 2,
			MaxOTLPTokens:                    5,
			MaxGatewayEventsPerMonth:         500000,
			MaxDatasets:                      2,
			MaxTablesPerDataset:              10,
			MaxColumnsPerTable:               64,
			MaxIndexesPerDataset:             5,
			MaxPendingApprovals:              10,
			MaxApprovalNotificationsPerMonth: 50,
			MaxFormationUnits:                10,
			FormationWindow:                  WindowDay,
			MaxFormationInputTokens:          8192,
			// The model's default thinking level: the Free cost figures were measured
			// there, and the regions' configured level costs several times more.
			FormationThinkingRegionDefault: false,
			MaxQueriesPerDay:               1000,
			QueryRatePerSecond:             5,
			QueryBurst:                     20,
			// Free's cost bounds (add-free-cost-bounds, design D5). The output bound is
			// about 1.5x the largest legitimate call measured at the default thinking
			// level (20,972); the budget is what bounds cost, and holds a normal day of
			// 10 formations (~15,000) plus one runaway (~25,000).
			FormationMaxOutputTokens: 32768,
			MaxFormationOutputTokens: 50000,
			MaxConcurrentFormations:  1,
			// About 100 formations' worth of items a day, far more than one agent
			// writing turn by turn needs; bulk import is what the trial is for.
			MaxMemoryWritesPerDay:    1000,
			MemoryWriteRatePerSecond: 2,
			MemoryWriteBurst:         10,
			// About 11x the mean chunk (721 bytes) and about the embedding window.
			MaxMemoryItemBytes: 8192,
			// About the log step a formation writes for a submission at Free's 8,192-token
			// cap, so an agent logging its own steps can record as much as formation does.
			MaxLogStepBytes: 32768,
		},
	},
	TierTrial: {
		lifecycle:    LifecycleTimeBounded,
		transitionTo: TierFree,
		ent: Entitlements{
			CustomRoles: true,
			Datasets:    true,
			// The trial evaluates the gateway as Pro has it: the capability and Pro's
			// token limit (gateway-in-trial, design D1). TestTrialGrantsProAllowances
			// pins both.
			GatewayGovernance:        true,
			MaxGatewayTokens:         2,
			MaxOTLPTokens:            5,
			MaxGatewayEventsPerMonth: 500000,
			MaxQueryResults:          priorMaxQueryResults,
			MaxDataQueryResults:      priorMaxQueryResults,
			// A trial is an evaluation of Pro: its COST-BEARING allowances (formations,
			// submission cap, scan budget, chunk ceiling, thinking level) are Pro's, and
			// TestTrialGrantsProAllowances pins them together. Its guardrail fields stay
			// the bounded evaluation values below, so what it carries into Free when it
			// ends is bounded too.
			//
			// 25 agents, not 5: a workspace holding no memory costs a row, and the trial
			// is where a prospect evaluates the agent-per-end-user shape.
			MaxAgents: 25,
			// 25, down from 1,000 (add-free-tier, design D6c): a trial keeps every scope
			// it created when it transitions, and Free's storage bound is scopes times
			// chunks per scope. LimitSubjectScopes enforces, so this number is real.
			MaxSubjectScopes:    25,
			MaxScopesPerQuery:   8,      // UNMEASURED, see reportonly.go
			MaxScanRowsPerQuery: 100000, // ENFORCING; ~46ms + 8.6ms per 1,000 rows, see reportonly.go
			MaxChunksPerScope:   100000, // = the scan budget, so every admitted scope stays queryable alone; see reportonly.go
			MaxAPIKeys:          5,      // UNDECIDED
			MaxSeats:            5,      // UNDECIDED
			// The application-datastore ceilings are new surface with no prior behavior
			// to preserve, so they land report-only (see reportonly.go) and the numbers
			// below are placeholders until the live-instance measurement of per-database
			// DDL throughput and table/index limits settles them.
			MaxDatasets:                      5,   // UNDECIDED
			MaxTablesPerDataset:              25,  // UNDECIDED
			MaxColumnsPerTable:               64,  // UNDECIDED
			MaxIndexesPerDataset:             10,  // UNDECIDED
			MaxPendingApprovals:              50,  // UNDECIDED
			MaxApprovalNotificationsPerMonth: 200, // UNDECIDED
			// Pro's monthly 550, granted ONCE over the whole trial.
			MaxFormationUnits:              550,
			FormationWindow:                WindowTrial,
			MaxFormationInputTokens:        16384,
			FormationThinkingRegionDefault: true,
			// Report-only for the trial (LimitQueriesPerDay, LimitQueryRate); Free
			// enforces its own from introduction.
			MaxQueriesPerDay:   20000,
			QueryRatePerSecond: 20,
			QueryBurst:         50,
			// Report-only for the trial (LimitMemoryWritesPerDay, LimitMemoryWriteRate),
			// like its query limits: evidence first. Its formation cost bounds are Pro's
			// (no output bound or budget, and Pro's in-flight limit), as
			// TestTrialGrantsProAllowances requires.
			FormationMaxOutputTokens: Unlimited,
			MaxFormationOutputTokens: Unlimited,
			MaxConcurrentFormations:  8,
			MaxMemoryWritesPerDay:    50000,
			MemoryWriteRatePerSecond: 20,
			MemoryWriteBurst:         50,
			MaxMemoryItemBytes:       Unlimited,
			MaxLogStepBytes:          Unlimited,
		},
	},
	TierPro: {
		lifecycle: LifecycleActive,
		ent: Entitlements{
			CustomRoles:         true,
			Datasets:            true,
			ByoFormationModel:   true,
			GatewayGovernance:   true,
			DomainJoin:          true,
			MaxQueryResults:     500, // UNDECIDED
			MaxDataQueryResults: 500, // UNDECIDED
			// ~10x the 100 the pricing page advertises for Pro. Agents are a GUARDRAIL,
			// not a pricing lever: what costs money is memory volume, not the number of
			// workspaces holding it, and rationing workspaces teaches customers to cram
			// unrelated things into one — worse retrieval for them, worse product for us.
			// The advertised number is guidance about what the plan is for; this ceiling
			// only ever fires on a runaway loop, or on a cheap plan being used as
			// multi-tenant infrastructure. Real differentiation waits for metering.
			MaxAgents:                        1000,
			MaxSubjectScopes:                 100000, // UNDECIDED
			MaxScopesPerQuery:                8,      // measured 2026-08-19
			MaxScanRowsPerQuery:              100000, // ENFORCING; ~46ms + 8.6ms per 1,000 rows, see reportonly.go
			MaxChunksPerScope:                100000, // = the scan budget, so every admitted scope stays queryable alone; see reportonly.go
			MaxAPIKeys:                       25,     // UNDECIDED
			MaxSeats:                         25,     // UNDECIDED
			MaxGatewayTokens:                 2,      // the pricing page
			MaxOTLPTokens:                    5,      // the pricing page
			MaxGatewayEventsPerMonth:         500000, // the pricing page (soft cap)
			MaxDatasets:                      25,     // UNDECIDED
			MaxTablesPerDataset:              100,    // UNDECIDED
			MaxColumnsPerTable:               128,    // UNDECIDED
			MaxIndexesPerDataset:             50,     // UNDECIDED
			MaxPendingApprovals:              500,    // UNDECIDED
			MaxApprovalNotificationsPerMonth: 5000,   // UNDECIDED
			// The 2027 sheet's bundle (notes/pricing-and-cost-model.md section 13).
			MaxFormationUnits:              550,
			FormationWindow:                WindowMonth,
			OverageUnitBand:                496,
			MaxFormationInputTokens:        16384,
			FormationThinkingRegionDefault: true,
			// Paid query allowances and overage belong with add-usage-metering.
			MaxQueriesPerDay:   Unlimited,
			QueryRatePerSecond: Unlimited,
			QueryBurst:         Unlimited,
			// Paid write allowances belong with add-usage-metering (add-free-cost-bounds).
			FormationMaxOutputTokens: Unlimited,
			MaxFormationOutputTokens: Unlimited,
			// Formations in flight per serving node (add-formation-units, design D6).
			// Each counts as 1 unit toward the ceiling until it finishes but can
			// consume about 16, so this bounds how far a burst can carry the month past
			// its ceiling. About 4x the busiest paid caller's observed peak of 2.
			MaxConcurrentFormations:  8,
			MaxMemoryWritesPerDay:    Unlimited,
			MemoryWriteRatePerSecond: Unlimited,
			MemoryWriteBurst:         Unlimited,
			MaxMemoryItemBytes:       Unlimited,
			MaxLogStepBytes:          Unlimited,
			ExternalApprovers:        true,
		},
	},
	TierScale: {
		lifecycle: LifecycleActive,
		ent: Entitlements{
			CustomRoles:       true,
			Datasets:          true,
			ByoFormationModel: true,
			GatewayGovernance: true,
			DomainJoin:        true,
			// The rung the pricing page added because the Pro→Team jump was too big.
			// Agents are the advertised number (500); keys and seats sit between Pro's
			// 25 and Team's 100.
			MaxQueryResults:                  750,     // UNDECIDED
			MaxDataQueryResults:              750,     // UNDECIDED
			MaxAgents:                        5000,    // ~10x the advertised 500; a guardrail, see TierPro
			MaxSubjectScopes:                 500000,  // UNDECIDED
			MaxScopesPerQuery:                8,       // measured 2026-08-19
			MaxScanRowsPerQuery:              250000,  // ENFORCING; ~46ms + 8.6ms per 1,000 rows, see reportonly.go
			MaxChunksPerScope:                250000,  // = the scan budget, so every admitted scope stays queryable alone; see reportonly.go
			MaxAPIKeys:                       50,      // UNDECIDED
			MaxSeats:                         50,      // UNDECIDED
			MaxGatewayTokens:                 6,       // the pricing page
			MaxOTLPTokens:                    15,      // the pricing page
			MaxGatewayEventsPerMonth:         2500000, // the pricing page (soft cap)
			MaxDatasets:                      50,      // UNDECIDED
			MaxTablesPerDataset:              200,     // UNDECIDED
			MaxColumnsPerTable:               192,     // UNDECIDED
			MaxIndexesPerDataset:             100,     // UNDECIDED
			MaxPendingApprovals:              2000,    // UNDECIDED
			MaxApprovalNotificationsPerMonth: 25000,   // UNDECIDED
			MaxFormationUnits:                1800,
			FormationWindow:                  WindowMonth,
			OverageUnitBand:                  1496,
			MaxFormationInputTokens:          16384,
			FormationThinkingRegionDefault:   true,
			MaxQueriesPerDay:                 Unlimited,
			QueryRatePerSecond:               Unlimited,
			QueryBurst:                       Unlimited,
			FormationMaxOutputTokens:         Unlimited,
			MaxFormationOutputTokens:         Unlimited,
			MaxConcurrentFormations:          16, // per node; see TierPro
			MaxMemoryWritesPerDay:            Unlimited,
			MemoryWriteRatePerSecond:         Unlimited,
			MemoryWriteBurst:                 Unlimited,
			MaxMemoryItemBytes:               Unlimited,
			MaxLogStepBytes:                  Unlimited,
			ExternalApprovers:                true,
		},
	},
	TierTeam: {
		lifecycle: LifecycleActive,
		ent: Entitlements{
			CustomRoles:         true,
			Datasets:            true,
			ByoFormationModel:   true,
			GatewayGovernance:   true,
			DomainJoin:          true,
			MaxQueryResults:     1000, // UNDECIDED
			MaxDataQueryResults: 1000, // UNDECIDED
			// Headroom for the agent-per-end-user shape at real scale, where the count
			// tracks the CUSTOMER'S user base rather than their engineering team. Above
			// Scale's 5000 because the page sells Team on higher agent limits, but the
			// gap is wide enough that nobody picks a tier on this number.
			// TestTierLadderIsMonotonic keeps the ordering honest either way.
			MaxAgents:                        25000,
			MaxSubjectScopes:                 Unlimited, // UNDECIDED
			MaxScopesPerQuery:                8,         // measured 2026-08-19
			MaxScanRowsPerQuery:              500000,    // ENFORCING; ~46ms + 8.6ms per 1,000 rows, see reportonly.go
			MaxChunksPerScope:                500000,    // = the scan budget, so every admitted scope stays queryable alone; see reportonly.go
			MaxAPIKeys:                       100,       // UNDECIDED
			MaxSeats:                         100,       // UNDECIDED
			MaxGatewayTokens:                 20,        // the pricing page
			MaxOTLPTokens:                    50,        // the pricing page
			MaxGatewayEventsPerMonth:         10000000,  // the pricing page (soft cap)
			MaxDatasets:                      100,       // UNDECIDED
			MaxTablesPerDataset:              500,       // UNDECIDED
			MaxColumnsPerTable:               256,       // UNDECIDED
			MaxIndexesPerDataset:             200,       // UNDECIDED
			MaxPendingApprovals:              5000,      // UNDECIDED
			MaxApprovalNotificationsPerMonth: 50000,     // UNDECIDED
			MaxFormationUnits:                6500,
			FormationWindow:                  WindowMonth,
			OverageUnitBand:                  4996,
			MaxFormationInputTokens:          16384,
			FormationThinkingRegionDefault:   true,
			MaxQueriesPerDay:                 Unlimited,
			QueryRatePerSecond:               Unlimited,
			QueryBurst:                       Unlimited,
			FormationMaxOutputTokens:         Unlimited,
			MaxFormationOutputTokens:         Unlimited,
			MaxConcurrentFormations:          32, // per node; see TierPro
			MaxMemoryWritesPerDay:            Unlimited,
			MemoryWriteRatePerSecond:         Unlimited,
			MemoryWriteBurst:                 Unlimited,
			MaxMemoryItemBytes:               Unlimited,
			MaxLogStepBytes:                  Unlimited,
			ExternalApprovers:                true,
		},
	},
	TierEnterprise: {
		lifecycle: LifecycleActive,
		ent: Entitlements{
			CustomRoles:                      true,
			Datasets:                         true,
			ByoFormationModel:                true,
			GatewayGovernance:                true,
			DomainJoin:                       true,
			MaxQueryResults:                  2000,      // UNDECIDED
			MaxDataQueryResults:              2000,      // UNDECIDED
			MaxAgents:                        Unlimited, // UNDECIDED
			MaxSubjectScopes:                 Unlimited, // UNDECIDED
			MaxScopesPerQuery:                16,        // 2x the measured tier; see reportonly.go
			MaxScanRowsPerQuery:              1000000,   // ENFORCING; ~46ms + 8.6ms per 1,000 rows, see reportonly.go
			MaxChunksPerScope:                1000000,   // = the scan budget, so every admitted scope stays queryable alone; see reportonly.go
			MaxAPIKeys:                       Unlimited, // UNDECIDED
			MaxSeats:                         Unlimited, // UNDECIDED
			MaxGatewayTokens:                 100,       // the pricing page says "custom"; an operator raises it per contract
			MaxOTLPTokens:                    200,       // the pricing page says "custom"; an operator raises it per contract
			MaxGatewayEventsPerMonth:         Unlimited, // the pricing page says "custom"
			MaxDatasets:                      Unlimited, // UNDECIDED
			MaxTablesPerDataset:              Unlimited, // UNDECIDED
			MaxColumnsPerTable:               Unlimited, // UNDECIDED
			MaxIndexesPerDataset:             Unlimited, // UNDECIDED
			MaxPendingApprovals:              Unlimited, // UNDECIDED
			MaxApprovalNotificationsPerMonth: Unlimited, // UNDECIDED
			MaxFormationUnits:                Unlimited,
			FormationWindow:                  WindowMonth,
			// The platform's prior constant: enterprise keeps what every tier had.
			MaxFormationInputTokens:        100000,
			FormationThinkingRegionDefault: true,
			MaxQueriesPerDay:               Unlimited,
			QueryRatePerSecond:             Unlimited,
			QueryBurst:                     Unlimited,
			FormationMaxOutputTokens:       Unlimited,
			MaxFormationOutputTokens:       Unlimited,
			MaxConcurrentFormations:        Unlimited,
			MaxMemoryWritesPerDay:          Unlimited,
			MemoryWriteRatePerSecond:       Unlimited,
			MemoryWriteBurst:               Unlimited,
			MaxMemoryItemBytes:             Unlimited,
			MaxLogStepBytes:                Unlimited,
			ExternalApprovers:              true,
		},
	},
	TierCancelled: {
		lifecycle: LifecycleTerminal,
		// Terminal: no non-exempt handler runs for a caller on this tier, so these
		// values are never read. They are all-deny so that a hypothetical reader
		// cannot mistake a cancelled account for an entitled one.
		ent: Entitlements{},
	},
}

// priorMaxQueryResults is the query result ceiling that was compiled into every
// query statement builder before the catalog was enforced (semantic search, log
// recency, and graph traversal all capped at 200 — see internal/agentstore).
// TierTrial carries exactly this value so enabling the clamp changes nothing for
// an existing caller.
const priorMaxQueryResults int64 = 200

// fallbackTier is what For yields for an unrecognized tier string, including a
// stored "base" from before that tier was retired. No non-terminal tier grants
// less than Free, which is the floor of the catalog by construction;
// TestFallbackTierIsMostRestrictive proves that against every tier, so a future
// tier cheaper than Free cannot quietly invalidate this comment.
//
// Free is also active-class, so the fallback is usable unconditionally: falling
// back to a time-bounded tier would subject an unrecognized tier to a TrialEndsAt
// deadline that has nothing to do with it.
//
// And deliberately NOT a terminal tier. Once TierCancelled exists with everything
// denied it is the most restrictive tier overall, and falling back to it would hand
// a blocked account to any caller whose tier string is merely misspelled —
// precisely the failure the fallback exists to prevent.
const fallbackTier = TierFree

// For returns the entitlements granted by tier and whether that tier was known.
// An unknown tier yields the most restrictive non-terminal tier's entitlements —
// never the zero value, and never a terminal tier's — so a bad tier string
// degrades to the cheapest real plan instead of silently zeroing every limit
// while still passing the usability gate.
//
// This is the single resolution site: the interceptor calls it once per request
// and handlers read the resolved values off the context State, so the log below
// is per-request at worst, not per limit read.
func For(tier Tier) (Entitlements, bool) {
	if def, ok := catalog[tier]; ok {
		return def.ent, true
	}
	glog.Warningf("entitlements: unknown tier %q; falling back to %q", tier, fallbackTier)
	return catalog[fallbackTier].ent, false
}

// classOf returns the tier's declared lifecycle class. An unrecognized tier
// resolves to the fallback tier's class, matching For: a misspelled tier string
// is limited to the cheapest plan, never blocked.
func classOf(tier Tier) Lifecycle {
	if def, ok := catalog[tier]; ok {
		return def.lifecycle
	}
	return catalog[fallbackTier].lifecycle
}

// PurchasableTiers returns the tiers that may be offered as a plan, cheapest
// first. Terminal tiers are excluded: they remain assignable by the tier-change
// path (that is how a cancellation lands) but are not something anyone buys. Free
// is excluded too, since nothing is bought to reach it; it stays assignable, and a
// trial reaches it by transition.
func PurchasableTiers() []Tier {
	order := []Tier{TierTrial, TierPro, TierScale, TierTeam, TierEnterprise, TierCancelled}
	out := make([]Tier, 0, len(order))
	for _, t := range order {
		if classOf(t) == LifecycleTerminal {
			continue
		}
		out = append(out, t)
	}
	return out
}

// State is the caller's resolved entitlement state for a single request, derived
// from the verified access-token claims (no DB lookup).
type State struct {
	// Tier is the caller's EFFECTIVE tier: the tier every entitlement decision and
	// every error's tier metadata uses. For a time-bounded tier past its deadline
	// that declares a transitionTo, NewState sets this to the transition tier (a
	// lapsed trial is Free), so every reader of Tier sees the effective one without
	// knowing about transitions.
	Tier Tier
	// Recorded is the tier on the credential (the enterprise record's tier) when it
	// differs from Tier because of a transition, and empty otherwise. It is for
	// display and logging, never for a decision.
	Recorded    Tier
	TrialEndsAt time.Time // zero when unknown (pre-change token / un-backfilled row)
	// ent is the entitlements resolved for Tier. It is unexported so Ent() is the
	// only read path: a handler reads the limits this request was admitted under
	// rather than consulting the catalog again, which is what keeps one request
	// evaluating against one consistent set of grants.
	ent Entitlements
	// resolved distinguishes "ent holds a resolved value" from the zero value, so a
	// State built as a literal (WhoAmI, tests) still answers Ent() correctly rather
	// than reporting every limit as zero.
	resolved bool
}

// NewState resolves tier's entitlements once and returns the caller state
// carrying them, plus whether the tier was known. The interceptor builds State
// this way so the catalog is consulted — and an unknown tier logged — exactly
// once per request, no matter how many limits the handler goes on to read.
//
// The transition is resolved here, at the current time, from the credential's tier
// and deadline alone: a lapsed trial is resolved as Free on the first request
// after its deadline, with no database write standing between the two.
func NewState(tier Tier, trialEndsAt time.Time) (State, bool) {
	eff := effectiveTier(tier, trialEndsAt, time.Now())
	ent, known := For(eff)
	st := State{Tier: eff, TrialEndsAt: trialEndsAt, ent: ent, resolved: true}
	if eff != tier {
		st.Recorded = tier
	}
	return st, known
}

// effectiveTier returns the tier a caller holding tier with deadline trialEndsAt is
// treated as at now. A zero deadline never transitions: it means the deadline is
// unknown (a pre-trial-claim token), and treating unknown as lapsed would move a
// live trial onto Free.
func effectiveTier(tier Tier, trialEndsAt, now time.Time) Tier {
	def, ok := catalog[tier]
	if !ok || def.lifecycle != LifecycleTimeBounded || def.transitionTo == "" {
		return tier
	}
	if trialEndsAt.IsZero() || now.Before(trialEndsAt) {
		return tier
	}
	return def.transitionTo
}

// EffectiveTier returns the tier the caller is treated as at now. For a State
// built by NewState it is Tier; for a literal it resolves the transition on demand.
func (s State) EffectiveTier(now time.Time) Tier {
	return effectiveTier(s.Tier, s.TrialEndsAt, now)
}

// RecordedTier returns the tier on the caller's credential: Recorded when a
// transition applied, else Tier.
func (s State) RecordedTier() Tier {
	if s.Recorded != "" {
		return s.Recorded
	}
	return s.Tier
}

// Ent returns the entitlements resolved for the caller's tier. A State built as a
// literal rather than by NewState resolves on demand, so this never reports a
// zero limit for a state someone forgot to resolve.
func (s State) Ent() Entitlements {
	if s.resolved {
		return s.ent
	}
	ent, _ := For(s.EffectiveTier(time.Now()))
	return ent
}

// Lifecycle returns the declared lifecycle class of the caller's effective tier.
func (s State) Lifecycle() Lifecycle { return classOf(s.EffectiveTier(time.Now())) }

// InactiveReason returns the machine-readable ErrorInfo Reason describing why an
// inactive caller cannot proceed, chosen by the tier's lifecycle class:
// ReasonTrialExpired for a lapsed time-bounded tier that declares no transition
// (the catalog holds none today), ReasonSubscriptionCancelled for a terminal one. It lives here, beside the classes it switches on, so a new
// class cannot be added without confronting the reason it reports. The value for
// a caller whose state is Active is not meaningful.
func (s State) InactiveReason() string {
	if s.Lifecycle() == LifecycleTimeBounded {
		return ReasonTrialExpired
	}
	return ReasonSubscriptionCancelled
}

// Active reports whether the caller may use the platform at time now, from the
// tier's declared lifecycle class:
//
//   - active         — always usable.
//   - time-bounded   — usable while now is before TrialEndsAt. A zero
//     TrialEndsAt is treated as active (fail-open) so tokens minted before the
//     trial claim existed are not locked out during rollout. Past the deadline a
//     tier that declares a transitionTo is judged as that tier (a lapsed trial is
//     Free, which is active); one that declares none is inactive.
//   - terminal       — never usable, regardless of any deadline.
//
// Adding a tier to the catalog never requires editing this function.
func (s State) Active(now time.Time) bool {
	switch classOf(s.EffectiveTier(now)) {
	case LifecycleActive:
		return true
	case LifecycleTimeBounded:
		if s.TrialEndsAt.IsZero() {
			return true
		}
		return now.Before(s.TrialEndsAt)
	default:
		// Terminal, and the unset zero value as a fail-closed backstop.
		return false
	}
}

// ctxKey is unexported so no other package can collide with or forge the value.
type ctxKey struct{}

// With returns a copy of ctx carrying st. The entitlements interceptor injects
// State after auth so handlers can read the caller's tier/trial state.
func With(ctx context.Context, st *State) context.Context {
	return context.WithValue(ctx, ctxKey{}, st)
}

// From returns the State previously stored with With. ok is false when the
// context carries no state (e.g. an unauthenticated/allowlisted call).
func From(ctx context.Context) (st *State, ok bool) {
	st, ok = ctx.Value(ctxKey{}).(*State)
	return st, ok && st != nil
}

// LimitsFrom returns the entitlements resolved for the caller on ctx. This is the
// accessor handlers use to read a tier-dependent limit: it yields the grants the
// request was admitted under instead of consulting the catalog again. ok is false
// when the context carries no entitlement state (an unauthenticated, allowlisted
// call), in which case there is no caller to limit.
func LimitsFrom(ctx context.Context) (Entitlements, bool) {
	st, ok := From(ctx)
	if !ok {
		return Entitlements{}, false
	}
	return st.Ent(), true
}
