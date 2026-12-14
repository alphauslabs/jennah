package agentstore

import (
	"context"
	"errors"
	"time"

	"cloud.google.com/go/civil"
	"cloud.google.com/go/spanner"
)

// RecordFormation notes that a formation happened, with the formation units it
// consumed (cognition.Units), for the formation ceiling to count.
//
// BEST-EFFORT BY DESIGN, and the caller is expected to log a failure and carry on.
// The memory is already durable by the time this runs, and a formation that
// succeeded must not be reported as failed because a usage row did not land. The
// cost of a lost row is that one formation goes uncounted against a ceiling, which
// is the right way for a meter to fail.
//
// It is deliberately NOT part of the formation's transaction. It could not be: the
// memory commits on a data-plane database and this row lives on the control plane,
// and enlisting two databases in one transaction is not a thing Spanner does. That
// is exactly why the formation KEY is on the data plane instead, where atomicity is
// a correctness requirement rather than a metering nicety.
func (s *Store) RecordFormation(ctx context.Context, entID, scopeID, region, formationID string, units int64) error {
	_, err := s.cp.Apply(ctx, []*spanner.Mutation{
		spanner.Insert("AgentFormationUsage",
			[]string{"EnterpriseId", "CreatedAt", "FormationId", "ScopeId", "Region", "Units"},
			[]any{entID, spanner.CommitTimestamp, formationID, scopeID, region, units}),
	})
	return err
}

// RecordBYOFormation is RecordFormation for a formation that ran on the
// enterprise's own model (add-byo-formation-model, design D9): metered exactly once
// like any other, so the count of BYO formations stays visible, but with Units 0
// WRITTEN EXPLICITLY (a NULL unit counts as 1) and Byo true, which every sum toward
// the ceiling, the output budget and overage filters out. The enterprise pays its
// provider for that inference, not the platform.
func (s *Store) RecordBYOFormation(ctx context.Context, entID, scopeID, region, formationID string) error {
	_, err := s.cp.Apply(ctx, []*spanner.Mutation{
		spanner.Insert("AgentFormationUsage",
			[]string{"EnterpriseId", "CreatedAt", "FormationId", "ScopeId", "Region", "Units", "Byo"},
			[]any{entID, spanner.CommitTimestamp, formationID, scopeID, region, int64(0), true}),
	})
	return err
}

// FormationTokens is one formation's model-reported token usage, summed across
// its model calls. See the AgentFormationTokens DDL for what each column means.
type FormationTokens struct {
	EnterpriseID string
	FormationID  string
	ScopeID      string
	Region       string
	Model        string
	CallerKind   string // "user" or "api_key"
	CallerID     string
	InputTokens  int64
	OutputTokens int64
	// Units is what the formation consumed, the same value its meter row carries.
	Units       int64
	CommittedAt time.Time // zero when the formation stored nothing or failed
	// Byo marks a formation on the enterprise's own model, whose output the
	// formation output budget does not count. Model then names the provider and
	// the customer's model (cognition.Endpoint.QualifiedModel).
	Byo bool
}

// Caller kinds recorded in AgentFormationTokens.CallerKind.
const (
	CallerKindUser   = "user"
	CallerKindAPIKey = "api_key"
)

// RecordFormationTokens writes one formation's token usage row.
//
// Best-effort in the same sense as RecordFormation: the caller logs a failure and
// the formation's outcome does not change. It is a separate row from the meter's,
// and written for formations the meter does not count (stored nothing, or failed
// after a model call), so it never feeds the formation ceiling.
func (s *Store) RecordFormationTokens(ctx context.Context, t FormationTokens) error {
	var committedAt spanner.NullTime
	if !t.CommittedAt.IsZero() {
		committedAt = spanner.NullTime{Time: t.CommittedAt, Valid: true}
	}
	_, err := s.cp.Apply(ctx, []*spanner.Mutation{
		spanner.Insert("AgentFormationTokens",
			[]string{"EnterpriseId", "CreatedAt", "FormationId", "ScopeId", "Region", "Model",
				"CallerKind", "CallerId", "InputTokens", "OutputTokens", "Units", "CommittedAt", "Byo"},
			[]any{t.EnterpriseID, spanner.CommitTimestamp, t.FormationID, t.ScopeID, t.Region, t.Model,
				t.CallerKind, t.CallerID, t.InputTokens, t.OutputTokens, t.Units, committedAt, t.Byo}),
	})
	return err
}

// Token usage grouping dimensions, as FormationTokenUsage takes them. The empty
// string groups nothing.
const (
	TokenUsageByScope  = "scope"
	TokenUsageByCaller = "caller"
	TokenUsageByModel  = "model"
	TokenUsageByRegion = "region"
)

// TokenUsageQuery selects and groups one enterprise's formation token usage.
// Empty filter fields match everything; CallerKind and CallerID filter together.
type TokenUsageQuery struct {
	Start, End time.Time // half-open [Start, End) over CreatedAt
	TimeZone   string    // IANA zone the calendar day is taken in; validated by the caller
	GroupBy    string    // one of the TokenUsageBy* constants, or ""
	Scope      string
	CallerKind string
	CallerID   string
	Model      string
	Region     string
	RowCap     int // the most (day, key) rows the caller will accept
}

// TokenUsageRow is one calendar day's usage for one value of the grouping
// dimension (Key is "" when nothing is grouped). The caller rolls days up to a
// coarser grain.
type TokenUsageRow struct {
	Day          civil.Date
	Key          string
	Formations   int64
	InputTokens  int64
	OutputTokens int64
	// Units sums each formation's units, never the units of the summed tokens.
	Units int64
}

// ErrTokenUsageTooLarge is returned when a query would produce more rows than
// its RowCap. The caller refuses the request rather than answering from a
// truncated aggregate, which would read as a complete one.
var ErrTokenUsageTooLarge = errors.New("token usage result exceeds its cap")

// FormationTokenUsage aggregates one enterprise's AgentFormationTokens rows by
// calendar day in q.TimeZone and by q.GroupBy.
//
// Units are summed per formation from each row's stored value. A row from before
// units were stored gets them from its own tokens, by the same formula as
// cognition.Units. TestLegacyUnitFallbacksMatchCognition in jennah/services pins
// the two (not a test here, because cognition imports this package). The literal
// 16384 and 8192 are cognition.UnitInputTokens and UnitOutputTokens: the tenancy
// guard forbids assembling query text, so they cannot be spliced in.
//
// ONE LITERAL STATEMENT for every dimension, grain and filter combination. The
// tenancy guard forbids assembling query text, so the dimension is chosen by a
// CASE over a bound parameter, each filter is an "empty or equal" predicate, and
// the grain is not in the SQL at all: the day is DATE(CreatedAt, @tz), and weeks
// and months are rolled up from calendar dates by the caller, which needs no
// instant arithmetic across DST or half-hour offsets.
//
// Enterprise-wide by design (see enterpriseScopedTables): usage is an enterprise's
// spend, so the scan is the enterprise's key range for [Start, End) and ScopeId
// is data, not a boundary. Whether a caller may see a per-scope breakdown is
// decided before this runs.
func (s *Store) FormationTokenUsage(ctx context.Context, entID string, q TokenUsageQuery) ([]TokenUsageRow, error) {
	iter := s.cp.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT DATE(CreatedAt, @tz) AS day,
		             CASE @dim
		               WHEN 'scope'  THEN ScopeId
		               WHEN 'caller' THEN CONCAT(CallerKind, ':', CallerId)
		               WHEN 'model'  THEN Model
		               WHEN 'region' THEN IFNULL(Region, '')
		               ELSE '' END AS k,
		             COUNT(*), SUM(InputTokens), SUM(OutputTokens),
		             SUM(COALESCE(Units, GREATEST(1, CAST(CEIL(InputTokens / 16384) AS INT64),
		                                             CAST(CEIL(OutputTokens / 8192) AS INT64))))
		      FROM AgentFormationTokens
		      WHERE EnterpriseId = @ent AND CreatedAt >= @start AND CreatedAt < @end
		        AND (@scope = '' OR ScopeId = @scope)
		        AND (@callerKind = '' OR (CallerKind = @callerKind AND CallerId = @callerId))
		        AND (@model = '' OR Model = @model)
		        AND (@region = '' OR IFNULL(Region, '') = @region)
		      GROUP BY day, k
		      ORDER BY day, k
		      LIMIT @limit`,
		Params: map[string]any{
			"ent": entID, "start": q.Start, "end": q.End, "tz": q.TimeZone, "dim": q.GroupBy,
			"scope": q.Scope, "callerKind": q.CallerKind, "callerId": q.CallerID,
			"model": q.Model, "region": q.Region,
			// One past the cap, so "exactly at the cap" and "over it" are distinguishable.
			"limit": int64(q.RowCap) + 1,
		},
	})
	defer iter.Stop()
	var out []TokenUsageRow
	err := iter.Do(func(r *spanner.Row) error {
		var row TokenUsageRow
		if err := r.Columns(&row.Day, &row.Key, &row.Formations, &row.InputTokens, &row.OutputTokens, &row.Units); err != nil {
			return err
		}
		out = append(out, row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(out) > q.RowCap {
		return nil, ErrTokenUsageTooLarge
	}
	return out, nil
}

// FormationWindowUsage returns, in ONE round trip, the formation units the
// enterprise consumed and the output tokens (reasoning included) its formations
// reported since the given instant: the formation ceiling's count and the output
// budget's (add-free-cost-bounds, design D1). One statement rather than a count
// plus a second read, because each is a strong control-plane read on the formation
// path, about 218ms from the asia nodes, and running them back to back doubled it.
//
// Units are summed from each meter row's stored value. A row written before units
// were stored counts as 1, which is exactly what it counted when the ceiling
// counted formations, so nobody's window jumps when this ships.
//
// withOutput false skips the output sum (a tier with no output budget), so a tier
// that does not need it pays nothing for it. The output comes from the token rows,
// which exist for every formation that received a model response, including ones
// that stored nothing or failed, which is where runaway output lands.
//
// Window boundaries are UTC rather than the enterprise's local time, deliberately:
// an enterprise has members in several places and no single local midnight, so a
// per-tenant boundary would be a value nobody agreed on. The caller picks since
// from the tier's declared window (entitlements.Window.Since); the zero time, for
// a trial, counts every retained row. The scan is a key range over
// (EnterpriseId, CreatedAt DESC) and stays bounded, because the ceiling is checked
// before every formation, so the sum cannot run far past it.
//
// The same statement also answers the two overage questions the ceiling needs
// (add-marketplace-overage-metering, design D1): the enterprise's stored overage
// multiple, and whether it holds an active subscription on one of
// consumptionProducts, the product codes that bill overage. They ride this read
// rather than the credential because both must take effect on the next formation:
// a raised cap, or a cancelled subscription, cannot wait for a token to rotate.
// Both are point lookups beside a read that is already paid for, so formation
// latency does not change. An empty consumptionProducts makes nobody billable.
func (s *Store) FormationWindowUsage(ctx context.Context, entID string, since time.Time, withOutput bool, consumptionProducts []string) (FormationWindow, error) {
	if consumptionProducts == nil {
		consumptionProducts = []string{}
	}
	// Two literal statements rather than one assembled string: the tenancy guard
	// verifies every statement's enterprise clamp, and its binding, from the literal
	// text at the statement.
	stmt := spanner.Statement{
		SQL: `SELECT (SELECT COALESCE(SUM(COALESCE(Units, 1)), 0) FROM AgentFormationUsage
		              WHERE EnterpriseId = @ent AND CreatedAt >= @since AND NOT Byo), 0,
		             (SELECT OverageMultipleHalves FROM Enterprises WHERE EnterpriseId = @ent),
		             EXISTS(SELECT 1 FROM BillingSubscriptions@{FORCE_INDEX=BillingSubscriptionsByEnterprise,spanner_emulator.disable_query_null_filtered_index_check=true}
		                    WHERE EnterpriseId = @ent AND State = 'active'
		                      AND ProductRef IN UNNEST(@consumption))`,
		Params: map[string]any{"ent": entID, "since": since, "consumption": consumptionProducts},
	}
	if withOutput {
		stmt = spanner.Statement{
			SQL: `SELECT (SELECT COALESCE(SUM(COALESCE(Units, 1)), 0) FROM AgentFormationUsage
			              WHERE EnterpriseId = @ent AND CreatedAt >= @since AND NOT Byo),
			             (SELECT COALESCE(SUM(OutputTokens), 0) FROM AgentFormationTokens
			              WHERE EnterpriseId = @ent AND CreatedAt >= @since AND NOT Byo),
			             (SELECT OverageMultipleHalves FROM Enterprises WHERE EnterpriseId = @ent),
			             EXISTS(SELECT 1 FROM BillingSubscriptions@{FORCE_INDEX=BillingSubscriptionsByEnterprise,spanner_emulator.disable_query_null_filtered_index_check=true}
			                    WHERE EnterpriseId = @ent AND State = 'active'
			                      AND ProductRef IN UNNEST(@consumption))`,
			Params: map[string]any{"ent": entID, "since": since, "consumption": consumptionProducts},
		}
	}
	iter := s.cp.Single().Query(ctx, stmt)
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		return FormationWindow{}, err
	}
	var (
		out      FormationWindow
		multiple spanner.NullInt64
	)
	if err := row.Columns(&out.Units, &out.Output, &multiple, &out.Billable); err != nil {
		return FormationWindow{}, err
	}
	out.OverageMultipleHalves, out.OverageMultipleSet = multiple.Int64, multiple.Valid
	return out, nil
}

// FormationWindow is one read of an enterprise's formation window and its overage
// standing.
type FormationWindow struct {
	// Units is the formation units consumed in the window, and Output the output
	// tokens its formations reported (0 when the read skipped the output sum).
	Units, Output int64
	// OverageMultipleHalves is the enterprise's stored overage multiple, in halves,
	// valid only when OverageMultipleSet. An enterprise that never set one has the
	// default, which the caller supplies (see MultipleHalves).
	OverageMultipleHalves int64
	OverageMultipleSet    bool
	// Billable reports an active subscription on a consumption product. The caller
	// still gates it on the tier: only Pro, Scale and Team ever enter the band.
	Billable bool
}

// MultipleHalves returns the stored overage multiple, or def when none is stored.
func (w FormationWindow) MultipleHalves(def int64) int64 {
	if w.OverageMultipleSet {
		return w.OverageMultipleHalves
	}
	return def
}

// BYOFormationsSince counts the enterprise's formations on its own model since the
// given instant, for the billing state (add-byo-formation-model, design D9). A
// separate read rather than a column on FormationWindowUsage, because that read is
// on every formation's path and this one is only on the billing page's.
func (s *Store) BYOFormationsSince(ctx context.Context, entID string, since time.Time) (int64, error) {
	iter := s.cp.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT COUNT(*) FROM AgentFormationUsage
		      WHERE EnterpriseId = @ent AND CreatedAt >= @since AND Byo`,
		Params: map[string]any{"ent": entID, "since": since},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		return 0, err
	}
	var n int64
	if err := row.Columns(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// FormationUnitsBetween returns the formation units the enterprise consumed with a
// meter row committed in [from, to): one closed hour for the usage reporter, or the
// month to date when it has no previous hour to start from
// (add-marketplace-overage-metering, design D4).
//
// CreatedAt is a commit timestamp, so once to has passed, every row of the range is
// already committed and a read after it is complete: a formation in flight across
// the boundary lands in the range it commits in, never in both. The read is strong
// for the same reason the ceiling's is.
func (s *Store) FormationUnitsBetween(ctx context.Context, entID string, from, to time.Time) (int64, error) {
	iter := s.cp.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT COALESCE(SUM(COALESCE(Units, 1)), 0) FROM AgentFormationUsage
		      WHERE EnterpriseId = @ent AND CreatedAt >= @from AND CreatedAt < @to AND NOT Byo`,
		Params: map[string]any{"ent": entID, "from": from, "to": to},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		return 0, err
	}
	var units int64
	if err := row.Columns(&units); err != nil {
		return 0, err
	}
	return units, nil
}
