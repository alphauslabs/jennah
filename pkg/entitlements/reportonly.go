package entitlements

import "github.com/golang/glog"

// This file holds the report-only rollout switch. Enforcing a limit that was
// previously unlimited breaks existing callers, and no amount of care in choosing
// the number substitutes for knowing the real distribution first. So every
// counted ceiling and parameter clamp introduced by this change lands here in
// report-only mode: it evaluates the limit, records the decision it *would* have
// made, and admits the call unchanged. Once the logs show what production
// actually does, limits move to enforcing one at a time — each flip is its own
// reviewable step, which is why the switch is per-limit and not global.

// Limit identifies one individually-switchable enforced limit. Only limits that
// constrain behavior previously unconstrained need an entry.
type Limit string

const (
	// LimitQueryResults is the parameter clamp on a memory query's result count.
	LimitQueryResults Limit = "query_results"
	// LimitAgents is the counted ceiling on agent workspaces per enterprise.
	LimitAgents Limit = "agents"
	// LimitAPIKeys is the counted ceiling on live API keys per enterprise.
	LimitAPIKeys Limit = "api_keys"
	// LimitSeats is the counted ceiling on members per enterprise.
	LimitSeats Limit = "seats"
	// LimitGatewayTokens is the counted ceiling on active remote gateway tokens per
	// enterprise (gateway-in-trial).
	LimitGatewayTokens Limit = "gateway_tokens"
	// LimitOTLPTokens is the counted ceiling on active ingest-only OTLP telemetry
	// sink tokens per enterprise (add-otlp-token-kind).
	LimitOTLPTokens Limit = "otlp_tokens"
	// LimitGatewayEvents is the monthly soft cap on governed gateway events per
	// enterprise (enforce-gateway-event-limits). When enforcing, reaching it
	// pauses storing new GatewayEvents audit rows while live enforcement continues.
	LimitGatewayEvents Limit = "gateway_events"

	// The application-datastore limits (add-app-datastore).

	// LimitDataQueryResults is the parameter clamp on an application data query's
	// result count.
	LimitDataQueryResults Limit = "data_query_results"
	// LimitDatasets is the counted ceiling on datasets per enterprise.
	LimitDatasets Limit = "datasets"
	// LimitTablesPerDataset is the counted ceiling on tables declared in one dataset.
	LimitTablesPerDataset Limit = "tables_per_dataset"
	// LimitColumnsPerTable is the counted ceiling on columns in one declared table.
	LimitColumnsPerTable Limit = "columns_per_table"
	// The human-approval limits (add-human-approvals). Both ship report-only:
	// nothing constrained approvals before, so the numbers are guesses until the
	// logs show what real usage looks like.

	// LimitPendingApprovals is the counted ceiling on outstanding approvals per
	// enterprise.
	LimitPendingApprovals Limit = "pending_approvals"
	// LimitApprovalNotifications is the monthly ceiling on approval messages sent
	// per enterprise, counting retries and resends.
	LimitApprovalNotifications Limit = "approval_notifications"

	// LimitIndexesPerDataset is the counted ceiling on secondary indexes in one
	// dataset.
	LimitIndexesPerDataset Limit = "indexes_per_dataset"

	// The memory-scope limits (add-memory-scopes). Both ship report-only: subject
	// scopes are new surface with no prior behavior to preserve, and the
	// scopes-per-query ceiling needs a measured per-scope KNN scan cost before any
	// number is defensible.

	// LimitSubjectScopes is the counted ceiling on SUBJECT scopes per enterprise. It
	// is its own dimension rather than a share of LimitAgents because the two count
	// different things: an agent workspace is a worker an enterprise runs, a subject
	// scope is a person it holds memory about, and the second scales with the
	// customer's own user base rather than with their engineering.
	LimitSubjectScopes Limit = "subject_scopes"
	// LimitScopesPerQuery is the ceiling on how many scopes one query may evaluate.
	// It REFUSES rather than clamps (see ParamExceeded): silently dropping scopes
	// would answer a question nobody asked.
	LimitScopesPerQuery Limit = "scopes_per_query"

	// The memory-volume limits (add-scope-volume-bounds). Two dimensions, flipped
	// independently, because they bound different costs at different moments.

	// LimitChunksPerScope is the ceiling on chunk rows one scope may hold, checked
	// inside the commit that would add them. A refused commit writes nothing.
	LimitChunksPerScope Limit = "chunks_per_scope"
	// LimitScanRowsPerQuery is the budget on chunk rows one query's semantic section
	// may scan across the scopes it names. It REFUSES rather than clamps, for the
	// same reason as LimitScopesPerQuery.
	LimitScanRowsPerQuery Limit = "scan_rows_per_query"

	// LimitFormations is the windowed ceiling on formation units per enterprise
	// (add-memory-cognition; counted in units since add-formation-units, which kept
	// this key so the enforcing decision below survives the change of unit). It ships report-only, and it needs the window more
	// than most: formation is the first data-plane operation whose marginal cost is
	// model inference, so nothing in the platform's existing usage data says what a
	// month of it looks like. The declared numbers are placeholders until it does.
	LimitFormations Limit = "formations"

	// The query admission limits (add-free-tier, design D6b). LimitQueriesPerDay is
	// the fleet-shared daily count of memory and data queries; LimitQueryRate is the
	// per-node token bucket. Both ship report-only for every tier that is not
	// enforced from introduction, so today they refuse only for Free.
	LimitQueriesPerDay Limit = "queries_per_day"
	LimitQueryRate     Limit = "query_rate"

	// The Free cost bounds (add-free-cost-bounds). LimitFormationOutputTokens is the
	// windowed formation output budget; LimitConcurrentFormations the per-node count
	// of formations in flight; LimitMemoryWritesPerDay and LimitMemoryWriteRate the
	// write gate's daily item count and per-node token bucket; LimitMemoryItemBytes
	// the per-item size cap.
	LimitFormationOutputTokens Limit = "formation_output_tokens"
	LimitConcurrentFormations  Limit = "concurrent_formations"
	LimitMemoryWritesPerDay    Limit = "memory_writes_per_day"
	LimitMemoryWriteRate       Limit = "memory_write_rate"
	LimitMemoryItemBytes       Limit = "memory_item_bytes"
)

// enforcing records which limits act on their decision rather than only
// recording it. EVERY limit starts false: shipping the mechanism must not change
// any caller's outcome. Flip one entry at a time, after reviewing that limit's
// report-only logs — a limit whose observed distribution is unknown is a limit
// that is not ready to enforce.
var enforcing = map[Limit]bool{
	// The query-result clamp is the exception, and ships enforced: it does not
	// constrain behavior previously unconstrained. The builders already capped every
	// query at 200, which is exactly what the trial and base tiers declare, so the
	// tier maximum replacing that literal is a no-op below base and a *grant* above
	// it. Report-only is still wired in, because it is what a future tier lowering
	// the ceiling below 200 would need.
	LimitQueryResults: true,

	// The counted ceilings are genuinely new: nothing limited an enterprise's agents,
	// keys, or seats before, so each is observed in report-only before it may refuse a
	// call, and each is flipped on its own evidence.
	//
	// All three flipped 2026-07-28, measured against production first (see
	// openspec/changes/add-billing-entitlements/rollout.md): the busiest enterprise
	// held 1 agent, 1 active key, and 2 seats against ceilings of 5, so enforcing
	// refuses nothing at observed usage.
	LimitAgents:  true,
	LimitAPIKeys: true,

	// Seats was flipped last and deliberately: it is the tightest ceiling relative to
	// real usage (2.5x headroom against 5x for the other two) and the one an
	// evaluating team meets during a trial, which is the worst moment to refuse. It
	// was raised 3 -> 5 before being enforced, settling the trial-team-size question
	// at 5. A team of 6 evaluating on trial now hits this ceiling mid-trial; that is
	// the accepted trade for having a seat ceiling at all.
	//
	// Bounded at both ends: InviteMember counts live memberships PLUS pending
	// invitations (an unaccepted invite is a claim on a seat), and AcceptInvitation
	// re-checks inside the granting transaction, which is the moment a seat is
	// actually taken and the only place two accepts racing for the last one can be
	// serialized.
	LimitSeats: true,

	// Gateway tokens ship ENFORCING (gateway-in-trial, design D4). The limit is the
	// pricing page's gateway count, a commercial promise rather than a guess at a
	// cost bound. Enforcing revokes nothing: an enterprise already above its limit
	// keeps its tokens and is only refused new ones.
	LimitGatewayTokens: true,
	// OTLP sink tokens ship ENFORCING alongside LimitGatewayTokens
	// (add-otlp-token-kind). Enforcing revokes nothing: an enterprise already
	// above its limit keeps its tokens and is only refused new ones.
	LimitOTLPTokens: true,
	// Monthly governed gateway events (enforce-gateway-event-limits). Flipped to
	// enforcing on 2026-12-20 after the v0.211.0 report-only soak verified
	// EnterpriseGatewayEventCounts matched governed ext_authz traffic (5 governed
	// calls across AWS and GCP remote gateways), excluded pre-governance 401
	// denials, fired no pause notices, and showed no errors or latency regressions.
	LimitGatewayEvents: true,

	// The application-datastore limits all ship report-only, without exception.
	//
	// The reasoning differs from the agent ceilings in one way worth recording. For
	// agents there was prior UNLIMITED behavior to protect, so report-only guarded
	// existing callers. Here the surface is brand new and has no callers at all, so
	// report-only guards US: the numbers above are placeholders standing in for a
	// live-instance measurement of per-database DDL throughput and table/index
	// limits that has not been taken. Enforcing a ceiling nobody measured would
	// refuse a legitimate tenant on the strength of a guess, and a schema ceiling is
	// the worst kind to get wrong — a tenant who hits it mid-build cannot work
	// around it, unlike a query clamp that merely serves short.
	//
	// Flip each on its own evidence once real usage exists, one reviewable step at
	// a time, exactly as the agent ceilings were.
	LimitDataQueryResults:  false,
	LimitDatasets:          false,
	LimitTablesPerDataset:  false,
	LimitColumnsPerTable:   false,
	LimitIndexesPerDataset: false,

	// The memory-scope limits ship report-only for the datastore reason too: subject
	// scopes are new surface, so nothing existing is at risk, and the numbers are
	// guesses until real usage exists.
	//
	// LimitScopesPerQuery's VALUE is now measured, on live db0001 at production
	// embedding width with 2,000 chunks per scope (`jennah dp-smoke --scan-cost`,
	// 2026-08-19). The semantic section fits
	//
	//	cost ~= 23ms + 19ms per scope
	//
	// so it is LINEAR in the scope count, which is the affordable shape, and 8
	// scopes lands at ~177ms best case and ~239ms typical.
	//
	// The per-scope term is a function of CHUNKS PER SCOPE, not a constant: the same
	// sweep at 200 chunks per scope measured ~2ms per scope, so the term tracks rows
	// scanned exactly as exact KNN implies. This ceiling therefore bounds one factor
	// of a product whose other factor, chunks per scope, no ceiling bounds today. A
	// tenant with very large scopes can still make a permitted query expensive, and
	// closing that is a separate limit rather than a smaller number here.
	//
	// What is still missing before the flip is the USAGE half: subject scopes reached
	// production on 2026-08-19, so no distribution of real scope counts exists yet.
	//
	// LimitSubjectScopes is ENFORCING (2026-09-29, add-free-tier task 4.3). The trial
	// ceiling dropped from 1,000 to 25 because a trial keeps every scope it created
	// when it transitions to Free, and a lower number is inert while report-only. The
	// evidence, from the prod directory (add-free-tier rollout.md 1.5): the only
	// subject scope in production belongs to a Pro enterprise (ceiling 100,000), and
	// no trial holds a scope of any kind, so enforcing refuses nobody.
	LimitSubjectScopes:  true,
	LimitScopesPerQuery: false,

	// The memory-volume limits (add-scope-volume-bounds). Neither may be enforcing
	// while any scope is UNCOUNTED. A scope written before the counter existed has no
	// count until its next chunk commit or `jennah scope-volume --establish`, and an
	// uncounted scope contributes nothing to the budget's estimate, so enforcing
	// before every scope is counted would under-refuse exactly the oldest, and likely
	// largest, scopes. `jennah scope-volume` reports whether any remain.
	//
	// LimitScanRowsPerQuery is ENFORCING (2026-09-29, task 4.4). Its evidence:
	//
	//   - Every scope counted, and every count exact (`scope-volume --verify`).
	//   - The cost model measured at the chunk counts real scopes reach
	//     (`jennah dp-smoke --scan-cost --scan-chunks 177,616,2000`, the production
	//     p50 and max plus 2,000). One line fits every shape within 9%:
	//
	//	cost ~= base + 0.0086ms per chunk row scanned
	//
	//     summed across the named scopes however the rows are split between them,
	//     which is why the budget is in rows. The smallest tier's 100,000 rows is
	//     about 0.9s of scan.
	//   - What it would have refused: nothing. The widest query real data allows is
	//     8 scopes at the largest scope, 4,928 rows, about 1/20 of that smallest
	//     budget, and no would-refuse was logged in the 30 days of log retention.
	//   - It never refuses a query naming ONE scope, including every formation
	//     recall. A lone scope over the budget (after a downgrade to a smaller
	//     budget, or while the ceiling is report-only) stays searchable and formable;
	//     the budget refuses only multi-scope queries, whose remedy (name fewer
	//     scopes) is in the error.
	//   - The ceiling checked against the budget. They are EQUAL on every tier, so
	//     the ceiling, which is what bounds a single-scope scan, caps it at what the
	//     budget allows a multi-scope query.
	//
	// The records are `measurement-scan-cost.md` and `measurement-volume-distribution.md`
	// in the change.
	//
	// LimitChunksPerScope stays report-only. Its flip waits on a distribution of
	// WORKING agents' scope volumes, which production does not carry yet (every
	// scope in it is benchmark data), so there is no evidence it fires on runaway
	// growth rather than on real use. Its values were lowered to the budget's for
	// the reason above, which refused nobody: it was report-only, and the largest
	// scope is ~1/160 of the smallest ceiling.
	LimitChunksPerScope:   false,
	LimitScanRowsPerQuery: true,

	// Memory formation (add-memory-cognition). ENFORCING since 2026-09-29
	// (add-free-tier task 5.5), together with the change that meters every formation
	// reaching the model rather than only those that committed. The evidence
	// (add-free-tier rollout.md 1.2):
	//
	//   - The only enterprise that has formed memory through the served path is one Pro
	//     enterprise: 30 committed formations in total across August and September,
	//     and at most 7 in one UTC day in the token rows (2 of those 7 stored nothing,
	//     which the new meter now counts). Pro's ceiling is 1,000 a month.
	//   - No trial enterprise has ever formed memory.
	//   - The default test enterprise (00000000-0000-4000-8000-000000000001), whose
	//     benchmark sweeps are far past any ceiling, is NOT exposed by this flip. It
	//     has no Enterprises row, and its formations come from in-process harnesses
	//     that put no entitlements state on the context, which checkCeiling skips. The
	//     note that stood here saying it needed a raised limit first was mistaken.
	//
	// Free enforced its own formation ceiling from introduction regardless.
	LimitFormations: true,

	// The query admission limits (add-free-tier, design D6b) ship report-only: the
	// trial is the only other tier with finite values, and it has live callers. Free
	// enforces them from introduction. The fleet's busiest day in the 30 days before
	// release was 68 counted queries across every enterprise (rollout.md 1.4), so the
	// trial's 20,000 would refuse nobody when it is flipped.
	LimitQueriesPerDay: false,
	LimitQueryRate:     false,

	// The Free cost bounds (add-free-cost-bounds) ship report-only. Free enforces
	// them from introduction; the trial's write limits are the only other finite
	// values, and the evidence for flipping them is the trial's own report-only
	// logs, which do not exist yet.
	LimitFormationOutputTokens: false,
	// LimitConcurrentFormations is ENFORCING since add-formation-units (design D6),
	// which gave the trial and paid tiers finite values (8 / 16 / 32 per node). The
	// evidence (that change's rollout.md 1.1): the only paid caller, the PR review
	// agent on one Pro enterprise, has had at most 2 formations finish within any 30
	// seconds across 35 formations, and no trial enterprise has formed memory, so the
	// smallest limit is about 4x the observed peak.
	LimitConcurrentFormations: true,
	LimitMemoryWritesPerDay:   false,
	LimitMemoryWriteRate:      false,
	LimitMemoryItemBytes:      false,

	// The approval limits ship report-only for the datastore reason, not the agent
	// one: the surface is brand new, so report-only guards US rather than existing
	// callers, and the numbers above are guesses.
	//
	// The notification ceiling deserves a note of its own, because it is the one
	// limit here whose failure mode is not a refused customer. It is an ANTI-ABUSE
	// ceiling on a SHARED resource — the platform's sending reputation belongs to
	// every tenant at once, so one enterprise mailing a list it should not have
	// degrades everyone's deliverability. Report-only is still right to start with
	// (a ceiling that refuses a legitimate burst of approvals is its own outage),
	// but it should be the FIRST of these two to be flipped, and it should not wait
	// for a leisurely measurement window the way a capacity ceiling can.
	//
	// Its count used to miss approvals requiring an authenticated decider (they mint
	// no token, and the token table was the count). add-free-tier closed that: every
	// claimed send writes an ApprovalSends row, which is what
	// approvals.CountNotificationsThisMonth now counts. So the stated prerequisite for
	// flipping it is met, and Free enforces it from introduction already.
	LimitPendingApprovals:      false,
	LimitApprovalNotifications: false,
}

// Enforced reports whether limit acts on its decision under the global per-limit
// switch. An unlisted limit is treated as enforcing: a limit nobody chose to roll
// out gradually is one with no prior behavior to protect, so the safe default there
// is to enforce rather than to silently admit.
//
// Decisions about a caller use EnforcedFor, which also honors a tier enforced from
// introduction. Enforced is the rollout state alone, which is what
// TestEnforcementModesAreDeliberate pins.
func Enforced(limit Limit) bool {
	mode, listed := enforcing[limit]
	return !listed || mode
}

// EnforcedFor reports whether limit acts on its decision for a caller whose
// effective tier is tier: always for a tier enforced from introduction (Free),
// otherwise per the global switch. Being enforced from introduction changes the
// mode for that tier only.
func EnforcedFor(limit Limit, tier Tier) bool {
	if def, ok := catalog[tier]; ok && def.enforcedFromIntroduction {
		return true
	}
	return Enforced(limit)
}

// ClampParam bounds requested by max for a parameter-group limit and returns the
// value the caller should use. A max of Unlimited (or non-positive, which no tier
// declares) imposes no bound. When requested exceeds max the outcome is recorded;
// the clamp is applied only once the limit is enforcing, so while report-only the
// caller is served exactly what it asked for.
//
// Clamping rather than rejecting is deliberate: asking for more results than the
// plan allows is served short, not refused.
func ClampParam(limit Limit, tier Tier, requested, max int64) int64 {
	if max == Unlimited || max <= 0 || requested <= max {
		return requested
	}
	enforced := EnforcedFor(limit, tier)
	glog.Warningf("entitlements: limit=%s tier=%s requested=%d max=%d enforced=%v action=%s",
		limit, tier, requested, max, enforced, clampAction(enforced))
	if enforced {
		return max
	}
	return requested
}

// ParamExceeded reports whether a requested parameter exceeds the tier's maximum
// and the caller should therefore be REFUSED.
//
// It is the third shape in this file, and it exists because neither of the other
// two fits a bound that must refuse. ClampParam serves a caller short, which is
// right for a result count and wrong for a scope set: a query computed over fewer
// scopes than the caller named returns a partial answer indistinguishable from a
// complete one. CeilingExceeded asks "is there room for one more" about a STORED
// count, which would make the log read `current=N-1` for a request naming N.
//
// Report-only behaves as it does everywhere else: the outcome is recorded and false
// is returned, so the over-wide request is served until the limit is flipped.
func ParamExceeded(limit Limit, tier Tier, requested, max int64) bool {
	if max == Unlimited || max <= 0 || requested <= max {
		return false
	}
	enforced := EnforcedFor(limit, tier)
	glog.Warningf("entitlements: limit=%s tier=%s requested=%d max=%d enforced=%v action=%s",
		limit, tier, requested, max, enforced, ceilingAction(enforced))
	return enforced
}

// clampAction names the outcome for the report-only log so a reader can grep for
// what would have happened without re-deriving it from the flag.
func clampAction(enforced bool) string {
	if enforced {
		return "clamped"
	}
	return "would-clamp"
}

// CeilingExceeded reports whether creating one more countable object would exceed
// the tier's ceiling — i.e. whether the caller should be refused with
// ResourceExhausted. current is the count that already exists. A max of Unlimited
// (or non-positive, which no tier declares) imposes no ceiling. When the ceiling
// is passed the outcome is recorded; false is returned while the limit is
// report-only, so the object is still created and the would-be refusal is only
// logged.
func CeilingExceeded(limit Limit, tier Tier, current, max int64) bool {
	if max == Unlimited || max <= 0 || current < max {
		return false
	}
	enforced := EnforcedFor(limit, tier)
	glog.Warningf("entitlements: limit=%s tier=%s current=%d max=%d enforced=%v action=%s",
		limit, tier, current, max, enforced, ceilingAction(enforced))
	return enforced
}

func ceilingAction(enforced bool) string {
	if enforced {
		return "refused"
	}
	return "would-refuse"
}
