package postgres

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/jackc/pgx/v5"
)

const (
	insertGatewayEventSQL = `INSERT INTO gateway_events (
			enterprise_id, event_id, occurred_at, trace_id, span_id,
			actor_id, auth_type, key_id, role, method, path, model,
			mcp_method, mcp_tool, policy_id, outcome, reason,
			http_status, latency_ms, input_tokens, output_tokens, cached_tokens, cache_write_tokens,
			usd_micros, pricing_status, capture_dataset, gateway_token_id, expires_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9, $10, $11, $12,
			$13, $14, $15, $16, $17,
			$18, $19, $20, $21, $22, $23,
			$24, $25, $26, $27, $28
		)
		ON CONFLICT DO NOTHING`

	upsertBudgetUsageSQL = `INSERT INTO gateway_budget_usage (
				enterprise_id, scope_kind, scope_id, period, window_start,
				input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens,
				usd_micros, request_count, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
			ON CONFLICT (enterprise_id, scope_kind, scope_id, period, window_start)
			DO UPDATE SET
				input_tokens       = gateway_budget_usage.input_tokens       + EXCLUDED.input_tokens,
				output_tokens      = gateway_budget_usage.output_tokens      + EXCLUDED.output_tokens,
				cached_tokens      = gateway_budget_usage.cached_tokens      + EXCLUDED.cached_tokens,
				cache_write_tokens = gateway_budget_usage.cache_write_tokens + EXCLUDED.cache_write_tokens,
				total_tokens       = gateway_budget_usage.total_tokens       + EXCLUDED.total_tokens,
				usd_micros         = gateway_budget_usage.usd_micros         + EXCLUDED.usd_micros,
				request_count      = gateway_budget_usage.request_count      + EXCLUDED.request_count,
				updated_at         = EXCLUDED.updated_at`

	upsertDailyUsageSQL = `INSERT INTO gateway_usage_daily (
			enterprise_id, day, model, key_id,
			total_requests, allowed_requests, denied_requests, error_requests, unpriced_requests,
			input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		ON CONFLICT (enterprise_id, day, model, key_id)
		DO UPDATE SET
			total_requests     = gateway_usage_daily.total_requests     + EXCLUDED.total_requests,
			allowed_requests   = gateway_usage_daily.allowed_requests   + EXCLUDED.allowed_requests,
			denied_requests    = gateway_usage_daily.denied_requests    + EXCLUDED.denied_requests,
			error_requests     = gateway_usage_daily.error_requests     + EXCLUDED.error_requests,
			unpriced_requests  = gateway_usage_daily.unpriced_requests  + EXCLUDED.unpriced_requests,
			input_tokens       = gateway_usage_daily.input_tokens       + EXCLUDED.input_tokens,
			output_tokens      = gateway_usage_daily.output_tokens      + EXCLUDED.output_tokens,
			cached_tokens      = gateway_usage_daily.cached_tokens      + EXCLUDED.cached_tokens,
			cache_write_tokens = gateway_usage_daily.cache_write_tokens + EXCLUDED.cache_write_tokens,
			total_tokens       = gateway_usage_daily.total_tokens       + EXCLUDED.total_tokens,
			usd_micros         = gateway_usage_daily.usd_micros         + EXCLUDED.usd_micros,
			updated_at         = EXCLUDED.updated_at`

	upsertDailyActorUsageSQL = `INSERT INTO gateway_actor_usage_daily (
			enterprise_id, day, actor_id, auth_type,
			total_requests, allowed_requests, denied_requests, error_requests, unpriced_requests,
			input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		ON CONFLICT (enterprise_id, day, actor_id, auth_type)
		DO UPDATE SET
			total_requests     = gateway_actor_usage_daily.total_requests     + EXCLUDED.total_requests,
			allowed_requests   = gateway_actor_usage_daily.allowed_requests   + EXCLUDED.allowed_requests,
			denied_requests    = gateway_actor_usage_daily.denied_requests    + EXCLUDED.denied_requests,
			error_requests     = gateway_actor_usage_daily.error_requests     + EXCLUDED.error_requests,
			unpriced_requests  = gateway_actor_usage_daily.unpriced_requests  + EXCLUDED.unpriced_requests,
			input_tokens       = gateway_actor_usage_daily.input_tokens       + EXCLUDED.input_tokens,
			output_tokens      = gateway_actor_usage_daily.output_tokens      + EXCLUDED.output_tokens,
			cached_tokens      = gateway_actor_usage_daily.cached_tokens      + EXCLUDED.cached_tokens,
			cache_write_tokens = gateway_actor_usage_daily.cache_write_tokens + EXCLUDED.cache_write_tokens,
			total_tokens       = gateway_actor_usage_daily.total_tokens       + EXCLUDED.total_tokens,
			usd_micros         = gateway_actor_usage_daily.usd_micros         + EXCLUDED.usd_micros,
			updated_at         = EXCLUDED.updated_at`
)

type budgetBucketKey struct {
	scopeKind gatewaystore.BudgetScope
	scopeID   string
	period    gatewaystore.BudgetPeriod
	window    time.Time
}

type budgetDelta struct {
	inTok         int64
	outTok        int64
	cachedTok     int64
	cacheWriteTok int64
	totalTok      int64
	usdMicros     int64
	reqCount      int64
}

type dailyRollupKey struct {
	day   time.Time
	model string
	keyID string
}

type dailyActorRollupKey struct {
	day      time.Time
	actorID  string
	authType string
}

type dailyDelta struct {
	total    int64
	allowed  int64
	denied   int64
	errReq   int64
	unpriced int64
	inTok    int64
	outTok   int64
	cTok     int64
	cwTok    int64
	totalTok int64
	usd      int64
}

func accumulateBudgetDelta(m map[budgetBucketKey]budgetDelta, ev gatewaystore.Event) {
	dailyWin := gatewaystore.WindowStart(ev.OccurredAt, gatewaystore.PeriodDaily)
	monthlyWin := gatewaystore.WindowStart(ev.OccurredAt, gatewaystore.PeriodMonthly)
	add := func(bk budgetBucketKey) {
		d := m[bk]
		d.inTok += ev.InputTokens
		d.outTok += ev.OutputTokens
		d.cachedTok += ev.CachedTokens
		d.cacheWriteTok += ev.CacheWriteTokens
		d.totalTok += ev.InputTokens + ev.OutputTokens
		d.usdMicros += ev.USDMicros
		d.reqCount++
		m[bk] = d
	}
	add(budgetBucketKey{gatewaystore.ScopeEnterprise, "", gatewaystore.PeriodDaily, dailyWin})
	add(budgetBucketKey{gatewaystore.ScopeEnterprise, "", gatewaystore.PeriodMonthly, monthlyWin})
	if ev.KeyID != "" {
		add(budgetBucketKey{gatewaystore.ScopeAPIKey, ev.KeyID, gatewaystore.PeriodDaily, dailyWin})
		add(budgetBucketKey{gatewaystore.ScopeAPIKey, ev.KeyID, gatewaystore.PeriodMonthly, monthlyWin})
	}
}

func addEventToDailyDelta(d *dailyDelta, ev gatewaystore.Event, forceAllow bool) {
	d.total++
	if forceAllow {
		d.allowed++
	} else {
		switch ev.Outcome {
		case gatewaystore.OutcomeAllow:
			d.allowed++
		case gatewaystore.OutcomeDeny:
			d.denied++
		case gatewaystore.OutcomeError:
			d.errReq++
		}
	}
	if ev.PricingStatus == gatewaystore.PricingUnpriced {
		d.unpriced++
	}
	d.inTok += ev.InputTokens
	d.outTok += ev.OutputTokens
	d.cTok += ev.CachedTokens
	d.cwTok += ev.CacheWriteTokens
	d.totalTok += ev.InputTokens + ev.OutputTokens
	d.usd += ev.USDMicros
}

func accumulateDailyDelta(m map[dailyRollupKey]dailyDelta, ev gatewaystore.Event, forceAllow bool) {
	k := dailyRollupKey{
		day:   gatewaystore.WindowStart(ev.OccurredAt, gatewaystore.PeriodDaily),
		model: ev.Model,
		keyID: ev.KeyID,
	}
	d := m[k]
	addEventToDailyDelta(&d, ev, forceAllow)
	m[k] = d
}

func accumulateActorDelta(m map[dailyActorRollupKey]dailyDelta, ev gatewaystore.Event, forceAllow bool) {
	k := dailyActorRollupKey{
		day:      gatewaystore.WindowStart(ev.OccurredAt, gatewaystore.PeriodDaily),
		actorID:  ev.ActorID,
		authType: ev.AuthType,
	}
	d := m[k]
	addEventToDailyDelta(&d, ev, forceAllow)
	m[k] = d
}

// RecordEvent persists ev and, when inserted and incrementBudgets is true,
// atomically increments matching UTC daily and monthly budget usage counters
// inside the same transaction.
func (s *Store) RecordEvent(ctx context.Context, ev gatewaystore.Event, incrementBudgets bool) (bool, error) {
	inserted, err := s.RecordEventsBatch(ctx, []gatewaystore.BatchEvent{{Event: ev, IncrementBudgets: incrementBudgets}})
	if err != nil {
		return false, err
	}
	if len(inserted) == 0 {
		return false, nil
	}
	return inserted[0], nil
}

// RecordEventsBatch persists events inside one transaction per enterprise,
// pre-aggregating daily and budget rollup deltas in memory and upserting rollup
// rows in deterministic sorted key order to reduce lock contention and avoid
// deadlocks.
func (s *Store) RecordEventsBatch(ctx context.Context, events []gatewaystore.BatchEvent) ([]bool, error) {
	if len(events) == 0 {
		return nil, nil
	}
	now := s.now()
	norm := make([]gatewaystore.BatchEvent, len(events))
	entOrder := make([]string, 0, 1)
	entGroups := make(map[string][]int)
	for i, item := range events {
		ev := item.Event
		if strings.TrimSpace(ev.EnterpriseID) == "" || strings.TrimSpace(ev.EventID) == "" {
			return nil, fmt.Errorf("%w: enterprise_id and event_id are required", gatewaystore.ErrInvalidRule)
		}
		if ev.OccurredAt.IsZero() {
			ev.OccurredAt = now
		} else {
			ev.OccurredAt = ev.OccurredAt.UTC().Truncate(time.Microsecond)
		}
		if ev.ExpiresAt.IsZero() {
			ev.ExpiresAt = ev.OccurredAt.Add(time.Duration(gatewaystore.DefaultEventRetentionDays) * 24 * time.Hour)
		} else {
			ev.ExpiresAt = ev.ExpiresAt.UTC().Truncate(time.Microsecond)
		}
		if ev.PricingStatus == "" {
			ev.PricingStatus = gatewaystore.PricingNotApplicable
		}
		norm[i] = gatewaystore.BatchEvent{Event: ev, IncrementBudgets: item.IncrementBudgets}
		if _, seen := entGroups[ev.EnterpriseID]; !seen {
			entOrder = append(entOrder, ev.EnterpriseID)
		}
		entGroups[ev.EnterpriseID] = append(entGroups[ev.EnterpriseID], i)
	}

	inserted := make([]bool, len(events))
	for _, entID := range entOrder {
		idxs := entGroups[entID]
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return nil, fmt.Errorf("gatewaystore/postgres: begin record event: %w", err)
		}
		budgetDeltas := make(map[budgetBucketKey]budgetDelta)
		dailyDeltas := make(map[dailyRollupKey]dailyDelta)
		actorDeltas := make(map[dailyActorRollupKey]dailyDelta)
		entInserted := make([]bool, len(idxs))
		hasInserted := false

		for ci, origIdx := range idxs {
			item := norm[origIdx]
			ev := item.Event
			tag, err := tx.Exec(ctx, insertGatewayEventSQL,
				ev.EnterpriseID, ev.EventID, ev.OccurredAt, ev.TraceID, ev.SpanID,
				ev.ActorID, ev.AuthType, ev.KeyID, ev.Role, ev.Method, ev.Path, ev.Model,
				ev.MCPMethod, ev.MCPTool, ev.PolicyID, string(ev.Outcome), ev.Reason,
				ev.HTTPStatus, ev.LatencyMS, ev.InputTokens, ev.OutputTokens, ev.CachedTokens, ev.CacheWriteTokens,
				ev.USDMicros, string(ev.PricingStatus), ev.CaptureDataset, ev.GatewayTokenID, ev.ExpiresAt,
			)
			if err != nil {
				_ = tx.Rollback(ctx)
				return nil, fmt.Errorf("gatewaystore/postgres: insert event: %w", err)
			}
			if tag.RowsAffected() == 0 {
				continue
			}
			entInserted[ci] = true
			hasInserted = true
			if item.IncrementBudgets {
				accumulateBudgetDelta(budgetDeltas, ev)
			}
			if !gatewaystore.IsAdmissionOnlyAllow(ev) {
				accumulateDailyDelta(dailyDeltas, ev, false)
				if ev.KeyID == "" && ev.ActorID != "" {
					accumulateActorDelta(actorDeltas, ev, false)
				}
			}
		}

		if hasInserted {
			if err := applyRollupDeltasTx(ctx, tx, entID, now, budgetDeltas, dailyDeltas, actorDeltas); err != nil {
				_ = tx.Rollback(ctx)
				return nil, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			_ = tx.Rollback(ctx)
			return nil, fmt.Errorf("gatewaystore/postgres: commit record event: %w", err)
		}
		for ci, origIdx := range idxs {
			inserted[origIdx] = entInserted[ci]
		}
	}
	return inserted, nil
}

// RecordBudgetUsage increments matching UTC daily and monthly enterprise (and
// API-key, when ev.KeyID is non-empty) budget usage buckets without inserting a
// gateway_events row.
func (s *Store) RecordBudgetUsage(ctx context.Context, ev gatewaystore.Event) error {
	return s.RecordBudgetUsageBatch(ctx, []gatewaystore.Event{ev})
}

// RecordBudgetUsageBatch increments matching budget, daily, and actor rollup
// buckets for events inside one transaction per enterprise.
func (s *Store) RecordBudgetUsageBatch(ctx context.Context, events []gatewaystore.Event) error {
	if len(events) == 0 {
		return nil
	}
	now := s.now()
	norm := make([]gatewaystore.Event, len(events))
	entOrder := make([]string, 0, 1)
	entGroups := make(map[string][]int)
	for i, ev := range events {
		if strings.TrimSpace(ev.EnterpriseID) == "" {
			return fmt.Errorf("%w: enterprise_id is required", gatewaystore.ErrInvalidRule)
		}
		if ev.OccurredAt.IsZero() {
			ev.OccurredAt = now
		} else {
			ev.OccurredAt = ev.OccurredAt.UTC().Truncate(time.Microsecond)
		}
		norm[i] = ev
		if _, seen := entGroups[ev.EnterpriseID]; !seen {
			entOrder = append(entOrder, ev.EnterpriseID)
		}
		entGroups[ev.EnterpriseID] = append(entGroups[ev.EnterpriseID], i)
	}

	for _, entID := range entOrder {
		idxs := entGroups[entID]
		budgetDeltas := make(map[budgetBucketKey]budgetDelta)
		dailyDeltas := make(map[dailyRollupKey]dailyDelta)
		actorDeltas := make(map[dailyActorRollupKey]dailyDelta)
		for _, idx := range idxs {
			ev := norm[idx]
			accumulateBudgetDelta(budgetDeltas, ev)
			accumulateDailyDelta(dailyDeltas, ev, true)
			if ev.KeyID == "" && ev.ActorID != "" {
				accumulateActorDelta(actorDeltas, ev, true)
			}
		}
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("gatewaystore/postgres: begin record budget usage: %w", err)
		}
		if err := applyRollupDeltasTx(ctx, tx, entID, now, budgetDeltas, dailyDeltas, actorDeltas); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("gatewaystore/postgres: commit record budget usage: %w", err)
		}
	}
	return nil
}

func applyRollupDeltasTx(
	ctx context.Context,
	tx pgx.Tx,
	entID string,
	now time.Time,
	budgetDeltas map[budgetBucketKey]budgetDelta,
	dailyDeltas map[dailyRollupKey]dailyDelta,
	actorDeltas map[dailyActorRollupKey]dailyDelta,
) error {
	if len(budgetDeltas) > 0 {
		keys := make([]budgetBucketKey, 0, len(budgetDeltas))
		for k := range budgetDeltas {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].scopeKind != keys[j].scopeKind {
				return keys[i].scopeKind < keys[j].scopeKind
			}
			if keys[i].scopeID != keys[j].scopeID {
				return keys[i].scopeID < keys[j].scopeID
			}
			if keys[i].period != keys[j].period {
				return keys[i].period < keys[j].period
			}
			return keys[i].window.Before(keys[j].window)
		})
		for _, bk := range keys {
			d := budgetDeltas[bk]
			if _, err := tx.Exec(ctx, upsertBudgetUsageSQL,
				entID, string(bk.scopeKind), bk.scopeID, string(bk.period), bk.window,
				d.inTok, d.outTok, d.cachedTok, d.cacheWriteTok, d.totalTok,
				d.usdMicros, d.reqCount, now,
			); err != nil {
				return fmt.Errorf("gatewaystore/postgres: increment budget usage: %w", err)
			}
		}
	}

	if len(dailyDeltas) > 0 {
		keys := make([]dailyRollupKey, 0, len(dailyDeltas))
		for k := range dailyDeltas {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if !keys[i].day.Equal(keys[j].day) {
				return keys[i].day.Before(keys[j].day)
			}
			if keys[i].model != keys[j].model {
				return keys[i].model < keys[j].model
			}
			return keys[i].keyID < keys[j].keyID
		})
		for _, dk := range keys {
			d := dailyDeltas[dk]
			if _, err := tx.Exec(ctx, upsertDailyUsageSQL,
				entID, dk.day, dk.model, dk.keyID,
				d.total, d.allowed, d.denied, d.errReq, d.unpriced,
				d.inTok, d.outTok, d.cTok, d.cwTok, d.totalTok, d.usd, now,
			); err != nil {
				return fmt.Errorf("gatewaystore/postgres: increment daily usage: %w", err)
			}
		}
	}

	if len(actorDeltas) > 0 {
		keys := make([]dailyActorRollupKey, 0, len(actorDeltas))
		for k := range actorDeltas {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if !keys[i].day.Equal(keys[j].day) {
				return keys[i].day.Before(keys[j].day)
			}
			if keys[i].actorID != keys[j].actorID {
				return keys[i].actorID < keys[j].actorID
			}
			return keys[i].authType < keys[j].authType
		})
		for _, ak := range keys {
			d := actorDeltas[ak]
			if _, err := tx.Exec(ctx, upsertDailyActorUsageSQL,
				entID, ak.day, ak.actorID, ak.authType,
				d.total, d.allowed, d.denied, d.errReq, d.unpriced,
				d.inTok, d.outTok, d.cTok, d.cwTok, d.totalTok, d.usd, now,
			); err != nil {
				return fmt.Errorf("gatewaystore/postgres: increment daily actor usage: %w", err)
			}
		}
	}
	return nil
}

// ListEvents returns newest-first gateway audit events matching filter.
func (s *Store) ListEvents(ctx context.Context, enterpriseID string, filter gatewaystore.EventFilter) (gatewaystore.EventPage, error) {
	pageSize := gatewaystore.NormalizePageSize(filter.PageSize)
	curTS, curID, err := gatewaystore.DecodeEventCursor(filter.PageToken)
	if err != nil {
		return gatewaystore.EventPage{}, err
	}

	var sinceArg, untilArg, curTSArg any
	if !filter.Since.IsZero() {
		sinceArg = filter.Since.UTC()
	}
	if !filter.Until.IsZero() {
		untilArg = filter.Until.UTC()
	}
	if !curTS.IsZero() {
		curTSArg = curTS.UTC()
	}

	rows, err := s.pool.Query(ctx,
		`SELECT event_id, occurred_at, trace_id, span_id, actor_id, auth_type, key_id, role,
		        method, path, model, mcp_method, mcp_tool, policy_id, outcome, reason,
		        http_status, latency_ms, input_tokens, output_tokens, cached_tokens, cache_write_tokens,
		        usd_micros, pricing_status, capture_dataset, gateway_token_id, expires_at
		 FROM gateway_events
		 WHERE enterprise_id = $1
		   AND ($2 = '' OR outcome = $2)
		   AND ($3 = '' OR model = $3)
		   AND ($4 = '' OR mcp_tool = $4)
		   AND ($5 = '' OR key_id = $5)
		   AND ($6 = '' OR actor_id = $6)
		   AND ($7 = '' OR gateway_token_id = $7)
		   AND ($8::timestamptz IS NULL OR occurred_at >= $8)
		   AND ($9::timestamptz IS NULL OR occurred_at < $9)
		   AND ($10::timestamptz IS NULL OR occurred_at < $10 OR (occurred_at = $10 AND event_id < $11))
		 ORDER BY occurred_at DESC, event_id DESC
		 LIMIT $12`,
		enterpriseID, string(filter.Outcome), filter.Model, filter.MCPTool, filter.KeyID,
		filter.ActorID, filter.GatewayTokenID, sinceArg, untilArg, curTSArg, curID, pageSize+1,
	)
	if err != nil {
		return gatewaystore.EventPage{}, fmt.Errorf("gatewaystore/postgres: list events: %w", err)
	}
	defer rows.Close()

	var events []gatewaystore.Event
	for rows.Next() {
		var (
			ev                     gatewaystore.Event
			outcome, pricingStatus string
		)
		if err := rows.Scan(
			&ev.EventID, &ev.OccurredAt, &ev.TraceID, &ev.SpanID, &ev.ActorID, &ev.AuthType, &ev.KeyID, &ev.Role,
			&ev.Method, &ev.Path, &ev.Model, &ev.MCPMethod, &ev.MCPTool, &ev.PolicyID, &outcome, &ev.Reason,
			&ev.HTTPStatus, &ev.LatencyMS, &ev.InputTokens, &ev.OutputTokens, &ev.CachedTokens, &ev.CacheWriteTokens,
			&ev.USDMicros, &pricingStatus, &ev.CaptureDataset, &ev.GatewayTokenID, &ev.ExpiresAt,
		); err != nil {
			return gatewaystore.EventPage{}, fmt.Errorf("gatewaystore/postgres: scan event: %w", err)
		}
		ev.EnterpriseID = enterpriseID
		ev.Outcome = gatewaystore.Outcome(outcome)
		ev.PricingStatus = gatewaystore.PricingStatus(pricingStatus)
		ev.OccurredAt = ev.OccurredAt.UTC()
		ev.ExpiresAt = ev.ExpiresAt.UTC()
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return gatewaystore.EventPage{}, fmt.Errorf("gatewaystore/postgres: list events rows: %w", err)
	}

	var nextToken string
	if len(events) > pageSize {
		events = events[:pageSize]
		last := events[len(events)-1]
		nextToken = gatewaystore.EncodeEventCursor(last.OccurredAt, last.EventID)
	}
	return gatewaystore.EventPage{Events: events, NextPageToken: nextToken}, nil
}

// GetUsage aggregates request, token, and USD micro totals across [since, until).
func (s *Store) GetUsage(ctx context.Context, enterpriseID string, since, until time.Time) (gatewaystore.UsageSummary, error) {
	if until.IsZero() {
		until = s.now()
	} else {
		until = until.UTC()
	}
	if since.IsZero() {
		since = until.Add(-24 * time.Hour)
	} else {
		since = since.UTC()
	}

	out := gatewaystore.UsageSummary{Since: since, Until: until}
	rows, err := s.pool.Query(ctx,
		`SELECT outcome, model, mcp_tool, key_id, actor_id, auth_type, gateway_token_id, input_tokens, output_tokens, cached_tokens, cache_write_tokens, usd_micros, pricing_status
		 FROM gateway_events
		 WHERE enterprise_id = $1
		   AND occurred_at >= $2
		   AND occurred_at < $3
		   AND NOT (outcome = 'allow' AND left(coalesce(reason, ''), length($4)) = $4)`,
		enterpriseID, since, until, gatewaystore.AdmissionReasonPrefix,
	)
	if err != nil {
		return gatewaystore.UsageSummary{}, fmt.Errorf("gatewaystore/postgres: get usage: %w", err)
	}
	defer rows.Close()

	byModel := map[string]*gatewaystore.ModelUsage{}
	byKey := map[string]*gatewaystore.KeyUsage{}
	byActor := map[actorUsageKey]*gatewaystore.ActorUsage{}
	var byGateway gatewaystore.GatewayUsageAccumulator

	for rows.Next() {
		var (
			outcome, model, mcpTool, keyID, actorID, authType, gwTok, pricingStatus string
			inTok, outTok, cTok, cwTok, usdMicros                                   int64
		)
		if err := rows.Scan(&outcome, &model, &mcpTool, &keyID, &actorID, &authType, &gwTok, &inTok, &outTok, &cTok, &cwTok, &usdMicros, &pricingStatus); err != nil {
			return gatewaystore.UsageSummary{}, fmt.Errorf("gatewaystore/postgres: scan usage row: %w", err)
		}
		out.TotalRequests++
		switch gatewaystore.Outcome(outcome) {
		case gatewaystore.OutcomeAllow:
			out.AllowedRequests++
		case gatewaystore.OutcomeDeny:
			out.DeniedRequests++
		case gatewaystore.OutcomeError:
			out.ErrorRequests++
		}
		out.InputTokens += inTok
		out.OutputTokens += outTok
		out.CachedTokens += cTok
		out.CacheWriteTokens += cwTok
		out.TotalTokens += inTok + outTok
		out.USDMicros += usdMicros
		if gatewaystore.PricingStatus(pricingStatus) == gatewaystore.PricingUnpriced {
			out.UnpricedRequests++
		}
		byGateway.Add(
			gwTok,
			gatewaystore.Outcome(outcome),
			model,
			mcpTool,
			keyID,
			actorID,
			authType,
			inTok,
			outTok,
			cTok,
			cwTok,
			usdMicros,
			gatewaystore.PricingStatus(pricingStatus),
		)

		if model != "" {
			mu := byModel[model]
			if mu == nil {
				mu = &gatewaystore.ModelUsage{Model: model}
				byModel[model] = mu
			}
			mu.RequestCount++
			mu.InputTokens += inTok
			mu.OutputTokens += outTok
			mu.CachedTokens += cTok
			mu.CacheWriteTokens += cwTok
			mu.USDMicros += usdMicros
			if gatewaystore.PricingStatus(pricingStatus) == gatewaystore.PricingUnpriced {
				mu.HasUnpriced = true
			}
		}

		if keyID != "" {
			ku := byKey[keyID]
			if ku == nil {
				ku = &gatewaystore.KeyUsage{KeyID: keyID}
				byKey[keyID] = ku
			}
			ku.RequestCount++
			ku.InputTokens += inTok
			ku.OutputTokens += outTok
			ku.CachedTokens += cTok
			ku.CacheWriteTokens += cwTok
			ku.TotalTokens += inTok + outTok
			ku.USDMicros += usdMicros
			if gatewaystore.PricingStatus(pricingStatus) == gatewaystore.PricingUnpriced {
				ku.UnpricedRequests++
				ku.HasUnpriced = true
			}
		} else if actorID != "" {
			ak := actorUsageKey{actorID: actorID, authType: authType}
			au := byActor[ak]
			if au == nil {
				au = &gatewaystore.ActorUsage{ActorID: ak.actorID, AuthType: ak.authType}
				byActor[ak] = au
			}
			au.RequestCount++
			au.InputTokens += inTok
			au.OutputTokens += outTok
			au.CachedTokens += cTok
			au.CacheWriteTokens += cwTok
			au.TotalTokens += inTok + outTok
			au.USDMicros += usdMicros
			if gatewaystore.PricingStatus(pricingStatus) == gatewaystore.PricingUnpriced {
				au.UnpricedRequests++
				au.HasUnpriced = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return gatewaystore.UsageSummary{}, fmt.Errorf("gatewaystore/postgres: get usage rows: %w", err)
	}

	out.ByModel = make([]gatewaystore.ModelUsage, 0, len(byModel))
	for _, v := range byModel {
		out.ByModel = append(out.ByModel, *v)
	}
	sort.Slice(out.ByModel, func(i, j int) bool {
		if out.ByModel[i].USDMicros != out.ByModel[j].USDMicros {
			return out.ByModel[i].USDMicros > out.ByModel[j].USDMicros
		}
		if out.ByModel[i].RequestCount != out.ByModel[j].RequestCount {
			return out.ByModel[i].RequestCount > out.ByModel[j].RequestCount
		}
		return out.ByModel[i].Model < out.ByModel[j].Model
	})

	out.ByKey = make([]gatewaystore.KeyUsage, 0, len(byKey))
	for _, v := range byKey {
		out.ByKey = append(out.ByKey, *v)
	}
	sort.Slice(out.ByKey, func(i, j int) bool {
		if out.ByKey[i].USDMicros != out.ByKey[j].USDMicros {
			return out.ByKey[i].USDMicros > out.ByKey[j].USDMicros
		}
		if out.ByKey[i].TotalTokens != out.ByKey[j].TotalTokens {
			return out.ByKey[i].TotalTokens > out.ByKey[j].TotalTokens
		}
		return out.ByKey[i].KeyID < out.ByKey[j].KeyID
	})

	out.ByActor = sortedActorUsage(byActor)
	out.ByGateway = byGateway.Sorted()
	return out, nil
}

type dailyUsageKey struct {
	model string
	keyID string
}

type actorUsageKey struct {
	actorID  string
	authType string
}

func sortedActorUsage(m map[actorUsageKey]*gatewaystore.ActorUsage) []gatewaystore.ActorUsage {
	out := make([]gatewaystore.ActorUsage, 0, len(m))
	for _, v := range m {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].USDMicros != out[j].USDMicros {
			return out[i].USDMicros > out[j].USDMicros
		}
		if out[i].TotalTokens != out[j].TotalTokens {
			return out[i].TotalTokens > out[j].TotalTokens
		}
		if out[i].ActorID != out[j].ActorID {
			return out[i].ActorID < out[j].ActorID
		}
		return out[i].AuthType < out[j].AuthType
	})
	return out
}

type dailyUsageRow struct {
	total    int64
	allowed  int64
	denied   int64
	errReq   int64
	unpriced int64
	inTok    int64
	outTok   int64
	cTok     int64
	cwTok    int64
	totalTok int64
	usd      int64
}

func addEventToDailyRow(r *dailyUsageRow, ev gatewaystore.Event, forceAllow bool) {
	r.total++
	if forceAllow {
		r.allowed++
	} else {
		switch ev.Outcome {
		case gatewaystore.OutcomeAllow:
			r.allowed++
		case gatewaystore.OutcomeDeny:
			r.denied++
		case gatewaystore.OutcomeError:
			r.errReq++
		}
	}
	if ev.PricingStatus == gatewaystore.PricingUnpriced {
		r.unpriced++
	}
	r.inTok += ev.InputTokens
	r.outTok += ev.OutputTokens
	r.cTok += ev.CachedTokens
	r.cwTok += ev.CacheWriteTokens
	r.totalTok += ev.InputTokens + ev.OutputTokens
	r.usd += ev.USDMicros
}

// GetUsageAllTime aggregates every row for enterpriseID from gateway_usage_daily
// and gateway_actor_usage_daily inside a single read-only snapshot.
func (s *Store) GetUsageAllTime(ctx context.Context, enterpriseID string) (gatewaystore.UsageSummary, error) {
	return s.getUsageFromDaily(ctx, enterpriseID, time.Time{}, time.Time{}, true)
}

// GetUsageDailyRange aggregates UTC day rows in [since, until) from
// gateway_usage_daily and gateway_actor_usage_daily inside a single read-only
// snapshot. When until is zero, it defaults to tomorrow UTC midnight so today's
// in-progress UTC day is included.
func (s *Store) GetUsageDailyRange(ctx context.Context, enterpriseID string, since, until time.Time) (gatewaystore.UsageSummary, error) {
	return s.getUsageFromDaily(ctx, enterpriseID, since, until, false)
}

func (s *Store) getUsageFromDaily(ctx context.Context, enterpriseID string, since, until time.Time, allTime bool) (gatewaystore.UsageSummary, error) {
	now := s.now().UTC()
	out := gatewaystore.UsageSummary{Until: now}
	var sinceDay, untilDay time.Time
	if !allTime {
		if since.IsZero() {
			return gatewaystore.UsageSummary{}, fmt.Errorf("%w: since is required for daily range usage", gatewaystore.ErrInvalidRule)
		}
		sinceDay = gatewaystore.WindowStart(since, gatewaystore.PeriodDaily)
		if until.IsZero() {
			untilDay = gatewaystore.WindowStart(now, gatewaystore.PeriodDaily).AddDate(0, 0, 1)
			out.Until = now
		} else {
			untilDay = gatewaystore.WindowStart(until, gatewaystore.PeriodDaily)
			out.Until = untilDay
		}
		if !sinceDay.Before(untilDay) {
			return gatewaystore.UsageSummary{}, fmt.Errorf("%w: since must be before until", gatewaystore.ErrInvalidRule)
		}
		out.Since = sinceDay
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return gatewaystore.UsageSummary{}, fmt.Errorf("gatewaystore/postgres: begin get usage daily: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var rows pgx.Rows
	if allTime {
		rows, err = tx.Query(ctx,
			`SELECT day, model, key_id,
			        total_requests, allowed_requests, denied_requests, error_requests, unpriced_requests,
			        input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros
			 FROM gateway_usage_daily
			 WHERE enterprise_id = $1`,
			enterpriseID,
		)
	} else {
		rows, err = tx.Query(ctx,
			`SELECT day, model, key_id,
			        total_requests, allowed_requests, denied_requests, error_requests, unpriced_requests,
			        input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros
			 FROM gateway_usage_daily
			 WHERE enterprise_id = $1
			   AND day >= $2::date
			   AND day < $3::date`,
			enterpriseID, sinceDay, untilDay,
		)
	}
	if err != nil {
		return gatewaystore.UsageSummary{}, fmt.Errorf("gatewaystore/postgres: get usage daily: %w", err)
	}

	byModel := map[string]*gatewaystore.ModelUsage{}
	byKey := map[string]*gatewaystore.KeyUsage{}

	for rows.Next() {
		var (
			day          time.Time
			model, keyID string
			r            dailyUsageRow
		)
		if err := rows.Scan(
			&day, &model, &keyID,
			&r.total, &r.allowed, &r.denied, &r.errReq, &r.unpriced,
			&r.inTok, &r.outTok, &r.cTok, &r.cwTok, &r.totalTok, &r.usd,
		); err != nil {
			rows.Close()
			return gatewaystore.UsageSummary{}, fmt.Errorf("gatewaystore/postgres: scan daily usage row: %w", err)
		}
		day = gatewaystore.WindowStart(day, gatewaystore.PeriodDaily)
		if allTime && (out.Since.IsZero() || day.Before(out.Since)) {
			out.Since = day
		}
		out.TotalRequests += r.total
		out.AllowedRequests += r.allowed
		out.DeniedRequests += r.denied
		out.ErrorRequests += r.errReq
		out.UnpricedRequests += r.unpriced
		out.InputTokens += r.inTok
		out.OutputTokens += r.outTok
		out.CachedTokens += r.cTok
		out.CacheWriteTokens += r.cwTok
		out.TotalTokens += r.totalTok
		out.USDMicros += r.usd

		if model != "" {
			mu := byModel[model]
			if mu == nil {
				mu = &gatewaystore.ModelUsage{Model: model}
				byModel[model] = mu
			}
			mu.RequestCount += r.total
			mu.InputTokens += r.inTok
			mu.OutputTokens += r.outTok
			mu.CachedTokens += r.cTok
			mu.CacheWriteTokens += r.cwTok
			mu.USDMicros += r.usd
			if r.unpriced > 0 {
				mu.HasUnpriced = true
			}
		}

		if keyID != "" {
			ku := byKey[keyID]
			if ku == nil {
				ku = &gatewaystore.KeyUsage{KeyID: keyID}
				byKey[keyID] = ku
			}
			ku.RequestCount += r.total
			ku.InputTokens += r.inTok
			ku.OutputTokens += r.outTok
			ku.CachedTokens += r.cTok
			ku.CacheWriteTokens += r.cwTok
			ku.TotalTokens += r.totalTok
			ku.USDMicros += r.usd
			ku.UnpricedRequests += r.unpriced
			if r.unpriced > 0 {
				ku.HasUnpriced = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return gatewaystore.UsageSummary{}, fmt.Errorf("gatewaystore/postgres: get usage daily rows: %w", err)
	}
	rows.Close()

	var actorRows pgx.Rows
	if allTime {
		actorRows, err = tx.Query(ctx,
			`SELECT actor_id, auth_type,
			        total_requests, unpriced_requests,
			        input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros
			 FROM gateway_actor_usage_daily
			 WHERE enterprise_id = $1`,
			enterpriseID,
		)
	} else {
		actorRows, err = tx.Query(ctx,
			`SELECT actor_id, auth_type,
			        total_requests, unpriced_requests,
			        input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros
			 FROM gateway_actor_usage_daily
			 WHERE enterprise_id = $1
			   AND day >= $2::date
			   AND day < $3::date`,
			enterpriseID, sinceDay, untilDay,
		)
	}
	if err != nil {
		return gatewaystore.UsageSummary{}, fmt.Errorf("gatewaystore/postgres: get actor usage daily: %w", err)
	}
	defer actorRows.Close()

	byActor := map[actorUsageKey]*gatewaystore.ActorUsage{}
	for actorRows.Next() {
		var (
			ak                                              actorUsageKey
			total, unpriced, inTok, outTok, cTok, cwTok, tt int64
			usd                                             int64
		)
		if err := actorRows.Scan(&ak.actorID, &ak.authType, &total, &unpriced, &inTok, &outTok, &cTok, &cwTok, &tt, &usd); err != nil {
			return gatewaystore.UsageSummary{}, fmt.Errorf("gatewaystore/postgres: scan actor daily usage row: %w", err)
		}
		au := byActor[ak]
		if au == nil {
			au = &gatewaystore.ActorUsage{ActorID: ak.actorID, AuthType: ak.authType}
			byActor[ak] = au
		}
		au.RequestCount += total
		au.InputTokens += inTok
		au.OutputTokens += outTok
		au.CachedTokens += cTok
		au.CacheWriteTokens += cwTok
		au.TotalTokens += tt
		au.USDMicros += usd
		au.UnpricedRequests += unpriced
		if unpriced > 0 {
			au.HasUnpriced = true
		}
	}
	if err := actorRows.Err(); err != nil {
		return gatewaystore.UsageSummary{}, fmt.Errorf("gatewaystore/postgres: get actor usage daily rows: %w", err)
	}

	out.ByModel = make([]gatewaystore.ModelUsage, 0, len(byModel))
	for _, v := range byModel {
		out.ByModel = append(out.ByModel, *v)
	}
	sort.Slice(out.ByModel, func(i, j int) bool {
		if out.ByModel[i].USDMicros != out.ByModel[j].USDMicros {
			return out.ByModel[i].USDMicros > out.ByModel[j].USDMicros
		}
		if out.ByModel[i].RequestCount != out.ByModel[j].RequestCount {
			return out.ByModel[i].RequestCount > out.ByModel[j].RequestCount
		}
		return out.ByModel[i].Model < out.ByModel[j].Model
	})

	out.ByKey = make([]gatewaystore.KeyUsage, 0, len(byKey))
	for _, v := range byKey {
		out.ByKey = append(out.ByKey, *v)
	}
	sort.Slice(out.ByKey, func(i, j int) bool {
		if out.ByKey[i].USDMicros != out.ByKey[j].USDMicros {
			return out.ByKey[i].USDMicros > out.ByKey[j].USDMicros
		}
		if out.ByKey[i].TotalTokens != out.ByKey[j].TotalTokens {
			return out.ByKey[i].TotalTokens > out.ByKey[j].TotalTokens
		}
		return out.ByKey[i].KeyID < out.ByKey[j].KeyID
	})

	out.ByActor = sortedActorUsage(byActor)
	return out, nil
}

// GetEarliestUsageMonth returns the earliest recorded UTC rollup month
// ("YYYY-MM") across gateway_usage_daily and gateway_actor_usage_daily, or ""
// when no rows exist.
func (s *Store) GetEarliestUsageMonth(ctx context.Context, enterpriseID string) (string, error) {
	var minDay *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT MIN(day) FROM (
		   SELECT MIN(day) AS day FROM gateway_usage_daily WHERE enterprise_id = $1
		   UNION ALL
		   SELECT MIN(day) AS day FROM gateway_actor_usage_daily WHERE enterprise_id = $1
		 ) sub`,
		enterpriseID,
	).Scan(&minDay)
	if err != nil {
		return "", fmt.Errorf("gatewaystore/postgres: get earliest usage month: %w", err)
	}
	if minDay == nil {
		return "", nil
	}
	return minDay.UTC().Format("2006-01"), nil
}

// GetUsageSeries aggregates gateway_usage_daily and/or gateway_actor_usage_daily
// rows into contiguous zero-filled UTC daily or monthly buckets.
func (s *Store) GetUsageSeries(ctx context.Context, enterpriseID string, q gatewaystore.UsageSeriesQuery) (gatewaystore.UsageSeries, error) {
	nq, err := gatewaystore.NormalizeUsageSeriesQuery(q, s.now())
	if err != nil {
		return gatewaystore.UsageSeries{}, err
	}
	var rows pgx.Rows
	switch {
	case len(nq.ActorIDs) == 0:
		rows, err = s.pool.Query(ctx,
			`SELECT day,
			        total_requests, allowed_requests, denied_requests, error_requests, unpriced_requests,
			        input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros
			 FROM gateway_usage_daily
			 WHERE enterprise_id = $1
			   AND day >= $2::date
			   AND day < $3::date
			   AND ($4 = '' OR model = $4)
			   AND ($5::text[] IS NULL OR key_id = ANY($5::text[]))`,
			enterpriseID, nq.Since, nq.Until, nq.Model, nq.KeyIDs,
		)
	case len(nq.KeyIDs) == 0:
		rows, err = s.pool.Query(ctx,
			`SELECT day,
			        total_requests, allowed_requests, denied_requests, error_requests, unpriced_requests,
			        input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros
			 FROM gateway_actor_usage_daily
			 WHERE enterprise_id = $1
			   AND day >= $2::date
			   AND day < $3::date
			   AND LOWER(actor_id) = ANY($4::text[])`,
			enterpriseID, nq.Since, nq.Until, nq.ActorIDs,
		)
	default:
		rows, err = s.pool.Query(ctx,
			`SELECT day,
			        total_requests, allowed_requests, denied_requests, error_requests, unpriced_requests,
			        input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros
			 FROM gateway_usage_daily
			 WHERE enterprise_id = $1
			   AND day >= $2::date
			   AND day < $3::date
			   AND key_id = ANY($4::text[])
			 UNION ALL
			 SELECT day,
			        total_requests, allowed_requests, denied_requests, error_requests, unpriced_requests,
			        input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros
			 FROM gateway_actor_usage_daily
			 WHERE enterprise_id = $1
			   AND day >= $2::date
			   AND day < $3::date
			   AND LOWER(actor_id) = ANY($5::text[])`,
			enterpriseID, nq.Since, nq.Until, nq.KeyIDs, nq.ActorIDs,
		)
	}
	if err != nil {
		return gatewaystore.UsageSeries{}, fmt.Errorf("gatewaystore/postgres: get usage series: %w", err)
	}
	defer rows.Close()

	period := gatewaystore.PeriodDaily
	if nq.Granularity == gatewaystore.GranularityMonthly {
		period = gatewaystore.PeriodMonthly
	}
	byBucket := map[time.Time]gatewaystore.UsageBucket{}
	for rows.Next() {
		var (
			day time.Time
			r   dailyUsageRow
		)
		if err := rows.Scan(
			&day,
			&r.total, &r.allowed, &r.denied, &r.errReq, &r.unpriced,
			&r.inTok, &r.outTok, &r.cTok, &r.cwTok, &r.totalTok, &r.usd,
		); err != nil {
			return gatewaystore.UsageSeries{}, fmt.Errorf("gatewaystore/postgres: scan usage series row: %w", err)
		}
		key := gatewaystore.WindowStart(day, period)
		b := byBucket[key]
		b.TotalRequests += r.total
		b.AllowedRequests += r.allowed
		b.DeniedRequests += r.denied
		b.ErrorRequests += r.errReq
		b.UnpricedRequests += r.unpriced
		b.InputTokens += r.inTok
		b.OutputTokens += r.outTok
		b.CachedTokens += r.cTok
		b.CacheWriteTokens += r.cwTok
		b.TotalTokens += r.totalTok
		b.USDMicros += r.usd
		byBucket[key] = b
	}
	if err := rows.Err(); err != nil {
		return gatewaystore.UsageSeries{}, fmt.Errorf("gatewaystore/postgres: get usage series rows: %w", err)
	}
	return gatewaystore.BuildUsageSeries(nq, byBucket), nil
}

// ReconcileUsageDays idempotently recomputes [SinceDay, UntilDay] UTC days from
// gateway_events and replaces mismatched gateway_usage_daily rows.
func (s *Store) ReconcileUsageDays(ctx context.Context, opts gatewaystore.ReconcileUsageOptions) (gatewaystore.ReconcileUsageResult, error) {
	sinceDay, untilDay, err := gatewaystore.NormalizeReconcileDays(opts.SinceDay, opts.UntilDay)
	if err != nil {
		return gatewaystore.ReconcileUsageResult{}, err
	}
	res := gatewaystore.ReconcileUsageResult{
		SinceDay: sinceDay,
		UntilDay: untilDay,
		DryRun:   opts.DryRun,
	}

	var ents []string
	if id := strings.TrimSpace(opts.EnterpriseID); id != "" {
		ents = []string{id}
	} else {
		ents, err = s.listUsageEnterprises(ctx, sinceDay, untilDay)
		if err != nil {
			return gatewaystore.ReconcileUsageResult{}, err
		}
	}
	res.Enterprises = len(ents)
	now := s.now()

	for _, ent := range ents {
		wantByDay, haveByDay, wantActorByDay, haveActorByDay, err := s.scanUsageRange(ctx, ent, sinceDay, untilDay)
		if err != nil {
			return gatewaystore.ReconcileUsageResult{}, err
		}
		for day := sinceDay; !day.After(untilDay); day = day.AddDate(0, 0, 1) {
			res.DaysChecked++
			diff, usageChanged := diffUsageDay(ent, day, wantByDay[day], haveByDay[day])
			actorDel, actorUp, actorChanged := diffActorUsageDay(wantActorByDay[day], haveActorByDay[day])
			diff.ActorRowsDeleted = actorDel
			diff.ActorRowsUpserted = actorUp
			changed := usageChanged || actorChanged
			if !changed {
				continue
			}
			if !opts.DryRun {
				diff, changed, err = s.reconcileUsageDay(ctx, ent, day, now)
				if err != nil {
					return gatewaystore.ReconcileUsageResult{}, err
				}
				if !changed {
					continue
				}
			}
			res.DaysChanged++
			res.RowsDeleted += diff.RowsDeleted
			res.RowsUpserted += diff.RowsUpserted
			res.ActorRowsDeleted += diff.ActorRowsDeleted
			res.ActorRowsUpserted += diff.ActorRowsUpserted
			res.Diffs = append(res.Diffs, diff)
		}
	}
	return res, nil
}

func diffActorUsageDay(want map[actorUsageKey]*dailyUsageRow, have map[actorUsageKey]dailyUsageRow) (deleted, upserted int, changed bool) {
	for k, cur := range have {
		w, ok := want[k]
		if !ok {
			changed = true
			deleted++
			continue
		}
		if cur != *w {
			changed = true
			upserted++
		}
	}
	for k := range want {
		if _, ok := have[k]; ok {
			continue
		}
		changed = true
		upserted++
	}
	return deleted, upserted, changed
}

func diffUsageDay(ent string, day time.Time, want map[dailyUsageKey]*dailyUsageRow, have map[dailyUsageKey]dailyUsageRow) (gatewaystore.ReconcileUsageDayDiff, bool) {
	diff := gatewaystore.ReconcileUsageDayDiff{EnterpriseID: ent, Day: day}
	changed := false

	for k, cur := range have {
		w, ok := want[k]
		if !ok {
			changed = true
			diff.RowsDeleted++
			diff.DeltaTotalRequests -= cur.total
			diff.DeltaAllowed -= cur.allowed
			diff.DeltaDenied -= cur.denied
			diff.DeltaError -= cur.errReq
			diff.DeltaUnpriced -= cur.unpriced
			diff.DeltaInputTokens -= cur.inTok
			diff.DeltaOutputTokens -= cur.outTok
			diff.DeltaCachedTokens -= cur.cTok
			diff.DeltaCacheWriteTokens -= cur.cwTok
			diff.DeltaTotalTokens -= cur.totalTok
			diff.DeltaUSDMicros -= cur.usd
			continue
		}
		if cur != *w {
			changed = true
			diff.RowsUpserted++
			diff.DeltaTotalRequests += w.total - cur.total
			diff.DeltaAllowed += w.allowed - cur.allowed
			diff.DeltaDenied += w.denied - cur.denied
			diff.DeltaError += w.errReq - cur.errReq
			diff.DeltaUnpriced += w.unpriced - cur.unpriced
			diff.DeltaInputTokens += w.inTok - cur.inTok
			diff.DeltaOutputTokens += w.outTok - cur.outTok
			diff.DeltaCachedTokens += w.cTok - cur.cTok
			diff.DeltaCacheWriteTokens += w.cwTok - cur.cwTok
			diff.DeltaTotalTokens += w.totalTok - cur.totalTok
			diff.DeltaUSDMicros += w.usd - cur.usd
		}
	}
	for k, w := range want {
		if _, ok := have[k]; ok {
			continue
		}
		changed = true
		diff.RowsUpserted++
		diff.DeltaTotalRequests += w.total
		diff.DeltaAllowed += w.allowed
		diff.DeltaDenied += w.denied
		diff.DeltaError += w.errReq
		diff.DeltaUnpriced += w.unpriced
		diff.DeltaInputTokens += w.inTok
		diff.DeltaOutputTokens += w.outTok
		diff.DeltaCachedTokens += w.cTok
		diff.DeltaCacheWriteTokens += w.cwTok
		diff.DeltaTotalTokens += w.totalTok
		diff.DeltaUSDMicros += w.usd
	}
	return diff, changed
}

func (s *Store) scanUsageRange(ctx context.Context, ent string, sinceDay, untilDay time.Time) (
	map[time.Time]map[dailyUsageKey]*dailyUsageRow,
	map[time.Time]map[dailyUsageKey]dailyUsageRow,
	map[time.Time]map[actorUsageKey]*dailyUsageRow,
	map[time.Time]map[actorUsageKey]dailyUsageRow,
	error,
) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("gatewaystore/postgres: begin scan usage range: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	wantByDay := map[time.Time]map[dailyUsageKey]*dailyUsageRow{}
	wantActorByDay := map[time.Time]map[actorUsageKey]*dailyUsageRow{}
	evRows, err := tx.Query(ctx,
		`SELECT occurred_at, outcome, model, key_id, actor_id, auth_type, input_tokens, output_tokens, cached_tokens, cache_write_tokens, usd_micros, pricing_status
		 FROM gateway_events
		 WHERE enterprise_id = $1
		   AND occurred_at >= $2
		   AND occurred_at < $3
		   AND NOT (outcome = 'allow' AND left(coalesce(reason, ''), length($4)) = $4)`,
		ent, sinceDay, untilDay.AddDate(0, 0, 1), gatewaystore.AdmissionReasonPrefix,
	)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("gatewaystore/postgres: query events for reconcile: %w", err)
	}
	for evRows.Next() {
		var (
			occurredAt                                              time.Time
			outcome, model, keyID, actorID, authType, pricingStatus string
			ev                                                      gatewaystore.Event
		)
		if err := evRows.Scan(&occurredAt, &outcome, &model, &keyID, &actorID, &authType, &ev.InputTokens, &ev.OutputTokens, &ev.CachedTokens, &ev.CacheWriteTokens, &ev.USDMicros, &pricingStatus); err != nil {
			evRows.Close()
			return nil, nil, nil, nil, err
		}
		ev.Outcome = gatewaystore.Outcome(outcome)
		ev.PricingStatus = gatewaystore.PricingStatus(pricingStatus)
		day := gatewaystore.WindowStart(occurredAt, gatewaystore.PeriodDaily)
		dayMap := wantByDay[day]
		if dayMap == nil {
			dayMap = map[dailyUsageKey]*dailyUsageRow{}
			wantByDay[day] = dayMap
		}
		k := dailyUsageKey{model: model, keyID: keyID}
		acc := dayMap[k]
		if acc == nil {
			acc = &dailyUsageRow{}
			dayMap[k] = acc
		}
		addEventToDailyRow(acc, ev, false)
		if keyID == "" && actorID != "" {
			aDayMap := wantActorByDay[day]
			if aDayMap == nil {
				aDayMap = map[actorUsageKey]*dailyUsageRow{}
				wantActorByDay[day] = aDayMap
			}
			ak := actorUsageKey{actorID: actorID, authType: authType}
			aAcc := aDayMap[ak]
			if aAcc == nil {
				aAcc = &dailyUsageRow{}
				aDayMap[ak] = aAcc
			}
			addEventToDailyRow(aAcc, ev, false)
		}
	}
	if err := evRows.Err(); err != nil {
		evRows.Close()
		return nil, nil, nil, nil, err
	}
	evRows.Close()

	haveByDay := map[time.Time]map[dailyUsageKey]dailyUsageRow{}
	duRows, err := tx.Query(ctx,
		`SELECT day, model, key_id,
		        total_requests, allowed_requests, denied_requests, error_requests, unpriced_requests,
		        input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros
		 FROM gateway_usage_daily
		 WHERE enterprise_id = $1 AND day >= $2 AND day <= $3`,
		ent, sinceDay, untilDay,
	)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("gatewaystore/postgres: query daily usage for reconcile: %w", err)
	}
	for duRows.Next() {
		var (
			dayCol time.Time
			k      dailyUsageKey
			r      dailyUsageRow
		)
		if err := duRows.Scan(
			&dayCol, &k.model, &k.keyID,
			&r.total, &r.allowed, &r.denied, &r.errReq, &r.unpriced,
			&r.inTok, &r.outTok, &r.cTok, &r.cwTok, &r.totalTok, &r.usd,
		); err != nil {
			duRows.Close()
			return nil, nil, nil, nil, err
		}
		day := gatewaystore.WindowStart(dayCol, gatewaystore.PeriodDaily)
		dayMap := haveByDay[day]
		if dayMap == nil {
			dayMap = map[dailyUsageKey]dailyUsageRow{}
			haveByDay[day] = dayMap
		}
		dayMap[k] = r
	}
	if err := duRows.Err(); err != nil {
		duRows.Close()
		return nil, nil, nil, nil, err
	}
	duRows.Close()

	haveActorByDay := map[time.Time]map[actorUsageKey]dailyUsageRow{}
	auRows, err := tx.Query(ctx,
		`SELECT day, actor_id, auth_type,
		        total_requests, allowed_requests, denied_requests, error_requests, unpriced_requests,
		        input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros
		 FROM gateway_actor_usage_daily
		 WHERE enterprise_id = $1 AND day >= $2 AND day <= $3`,
		ent, sinceDay, untilDay,
	)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("gatewaystore/postgres: query actor daily usage for reconcile: %w", err)
	}
	for auRows.Next() {
		var (
			dayCol time.Time
			ak     actorUsageKey
			r      dailyUsageRow
		)
		if err := auRows.Scan(
			&dayCol, &ak.actorID, &ak.authType,
			&r.total, &r.allowed, &r.denied, &r.errReq, &r.unpriced,
			&r.inTok, &r.outTok, &r.cTok, &r.cwTok, &r.totalTok, &r.usd,
		); err != nil {
			auRows.Close()
			return nil, nil, nil, nil, err
		}
		day := gatewaystore.WindowStart(dayCol, gatewaystore.PeriodDaily)
		dayMap := haveActorByDay[day]
		if dayMap == nil {
			dayMap = map[actorUsageKey]dailyUsageRow{}
			haveActorByDay[day] = dayMap
		}
		dayMap[ak] = r
	}
	if err := auRows.Err(); err != nil {
		auRows.Close()
		return nil, nil, nil, nil, err
	}
	auRows.Close()

	return wantByDay, haveByDay, wantActorByDay, haveActorByDay, nil
}

func (s *Store) listUsageEnterprises(ctx context.Context, sinceDay, untilDay time.Time) ([]string, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT enterprise_id FROM (
			SELECT enterprise_id FROM gateway_events
			WHERE occurred_at >= $1 AND occurred_at < $2
			UNION
			SELECT enterprise_id FROM gateway_usage_daily
			WHERE day >= $3 AND day <= $4
			UNION
			SELECT enterprise_id FROM gateway_actor_usage_daily
			WHERE day >= $3 AND day <= $4
		 ) t
		 WHERE enterprise_id <> ''
		 ORDER BY enterprise_id ASC`,
		sinceDay, untilDay.AddDate(0, 0, 1), sinceDay, untilDay,
	)
	if err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: list usage enterprises: %w", err)
	}
	defer rows.Close()

	var ents []string
	for rows.Next() {
		var ent string
		if err := rows.Scan(&ent); err != nil {
			return nil, fmt.Errorf("gatewaystore/postgres: scan usage enterprise: %w", err)
		}
		ents = append(ents, ent)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: list usage enterprises rows: %w", err)
	}
	return ents, nil
}

func (s *Store) reconcileUsageDay(ctx context.Context, ent string, day, now time.Time) (gatewaystore.ReconcileUsageDayDiff, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return gatewaystore.ReconcileUsageDayDiff{}, false, fmt.Errorf("gatewaystore/postgres: begin reconcile usage: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	want := map[dailyUsageKey]*dailyUsageRow{}
	wantActor := map[actorUsageKey]*dailyUsageRow{}
	evRows, err := tx.Query(ctx,
		`SELECT outcome, model, key_id, actor_id, auth_type, input_tokens, output_tokens, cached_tokens, cache_write_tokens, usd_micros, pricing_status
		 FROM gateway_events
		 WHERE enterprise_id = $1
		   AND occurred_at >= $2
		   AND occurred_at < $3
		   AND NOT (outcome = 'allow' AND left(coalesce(reason, ''), length($4)) = $4)`,
		ent, day, day.AddDate(0, 0, 1), gatewaystore.AdmissionReasonPrefix,
	)
	if err != nil {
		return gatewaystore.ReconcileUsageDayDiff{}, false, fmt.Errorf("gatewaystore/postgres: query events for reconcile: %w", err)
	}
	for evRows.Next() {
		var (
			outcome, model, keyID, actorID, authType, pricingStatus string
			ev                                                      gatewaystore.Event
		)
		if err := evRows.Scan(&outcome, &model, &keyID, &actorID, &authType, &ev.InputTokens, &ev.OutputTokens, &ev.CachedTokens, &ev.CacheWriteTokens, &ev.USDMicros, &pricingStatus); err != nil {
			evRows.Close()
			return gatewaystore.ReconcileUsageDayDiff{}, false, err
		}
		ev.Outcome = gatewaystore.Outcome(outcome)
		ev.PricingStatus = gatewaystore.PricingStatus(pricingStatus)
		k := dailyUsageKey{model: model, keyID: keyID}
		acc := want[k]
		if acc == nil {
			acc = &dailyUsageRow{}
			want[k] = acc
		}
		addEventToDailyRow(acc, ev, false)
		if keyID == "" && actorID != "" {
			ak := actorUsageKey{actorID: actorID, authType: authType}
			aAcc := wantActor[ak]
			if aAcc == nil {
				aAcc = &dailyUsageRow{}
				wantActor[ak] = aAcc
			}
			addEventToDailyRow(aAcc, ev, false)
		}
	}
	if err := evRows.Err(); err != nil {
		evRows.Close()
		return gatewaystore.ReconcileUsageDayDiff{}, false, err
	}
	evRows.Close()

	have := map[dailyUsageKey]dailyUsageRow{}
	duRows, err := tx.Query(ctx,
		`SELECT model, key_id,
		        total_requests, allowed_requests, denied_requests, error_requests, unpriced_requests,
		        input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros
		 FROM gateway_usage_daily
		 WHERE enterprise_id = $1 AND day = $2`,
		ent, day,
	)
	if err != nil {
		return gatewaystore.ReconcileUsageDayDiff{}, false, fmt.Errorf("gatewaystore/postgres: query daily usage for reconcile: %w", err)
	}
	for duRows.Next() {
		var (
			k dailyUsageKey
			r dailyUsageRow
		)
		if err := duRows.Scan(
			&k.model, &k.keyID,
			&r.total, &r.allowed, &r.denied, &r.errReq, &r.unpriced,
			&r.inTok, &r.outTok, &r.cTok, &r.cwTok, &r.totalTok, &r.usd,
		); err != nil {
			duRows.Close()
			return gatewaystore.ReconcileUsageDayDiff{}, false, err
		}
		have[k] = r
	}
	if err := duRows.Err(); err != nil {
		duRows.Close()
		return gatewaystore.ReconcileUsageDayDiff{}, false, err
	}
	duRows.Close()

	haveActor := map[actorUsageKey]dailyUsageRow{}
	auRows, err := tx.Query(ctx,
		`SELECT actor_id, auth_type,
		        total_requests, allowed_requests, denied_requests, error_requests, unpriced_requests,
		        input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros
		 FROM gateway_actor_usage_daily
		 WHERE enterprise_id = $1 AND day = $2`,
		ent, day,
	)
	if err != nil {
		return gatewaystore.ReconcileUsageDayDiff{}, false, fmt.Errorf("gatewaystore/postgres: query actor daily usage for reconcile: %w", err)
	}
	for auRows.Next() {
		var (
			ak actorUsageKey
			r  dailyUsageRow
		)
		if err := auRows.Scan(
			&ak.actorID, &ak.authType,
			&r.total, &r.allowed, &r.denied, &r.errReq, &r.unpriced,
			&r.inTok, &r.outTok, &r.cTok, &r.cwTok, &r.totalTok, &r.usd,
		); err != nil {
			auRows.Close()
			return gatewaystore.ReconcileUsageDayDiff{}, false, err
		}
		haveActor[ak] = r
	}
	if err := auRows.Err(); err != nil {
		auRows.Close()
		return gatewaystore.ReconcileUsageDayDiff{}, false, err
	}
	auRows.Close()

	diff := gatewaystore.ReconcileUsageDayDiff{EnterpriseID: ent, Day: day}
	changed := false

	for k, cur := range have {
		w, ok := want[k]
		if !ok {
			changed = true
			diff.RowsDeleted++
			diff.DeltaTotalRequests -= cur.total
			diff.DeltaAllowed -= cur.allowed
			diff.DeltaDenied -= cur.denied
			diff.DeltaError -= cur.errReq
			diff.DeltaUnpriced -= cur.unpriced
			diff.DeltaInputTokens -= cur.inTok
			diff.DeltaOutputTokens -= cur.outTok
			diff.DeltaCachedTokens -= cur.cTok
			diff.DeltaCacheWriteTokens -= cur.cwTok
			diff.DeltaTotalTokens -= cur.totalTok
			diff.DeltaUSDMicros -= cur.usd
			if _, err := tx.Exec(ctx,
				`DELETE FROM gateway_usage_daily WHERE enterprise_id = $1 AND day = $2 AND model = $3 AND key_id = $4`,
				ent, day, k.model, k.keyID,
			); err != nil {
				return gatewaystore.ReconcileUsageDayDiff{}, false, err
			}
			continue
		}
		if cur != *w {
			changed = true
			diff.RowsUpserted++
			diff.DeltaTotalRequests += w.total - cur.total
			diff.DeltaAllowed += w.allowed - cur.allowed
			diff.DeltaDenied += w.denied - cur.denied
			diff.DeltaError += w.errReq - cur.errReq
			diff.DeltaUnpriced += w.unpriced - cur.unpriced
			diff.DeltaInputTokens += w.inTok - cur.inTok
			diff.DeltaOutputTokens += w.outTok - cur.outTok
			diff.DeltaCachedTokens += w.cTok - cur.cTok
			diff.DeltaCacheWriteTokens += w.cwTok - cur.cwTok
			diff.DeltaTotalTokens += w.totalTok - cur.totalTok
			diff.DeltaUSDMicros += w.usd - cur.usd
			if _, err := tx.Exec(ctx,
				`INSERT INTO gateway_usage_daily (
					enterprise_id, day, model, key_id,
					total_requests, allowed_requests, denied_requests, error_requests, unpriced_requests,
					input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros, updated_at
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
				ON CONFLICT (enterprise_id, day, model, key_id)
				DO UPDATE SET
					total_requests     = EXCLUDED.total_requests,
					allowed_requests   = EXCLUDED.allowed_requests,
					denied_requests    = EXCLUDED.denied_requests,
					error_requests     = EXCLUDED.error_requests,
					unpriced_requests  = EXCLUDED.unpriced_requests,
					input_tokens       = EXCLUDED.input_tokens,
					output_tokens      = EXCLUDED.output_tokens,
					cached_tokens      = EXCLUDED.cached_tokens,
					cache_write_tokens = EXCLUDED.cache_write_tokens,
					total_tokens       = EXCLUDED.total_tokens,
					usd_micros         = EXCLUDED.usd_micros,
					updated_at         = EXCLUDED.updated_at`,
				ent, day, k.model, k.keyID,
				w.total, w.allowed, w.denied, w.errReq, w.unpriced,
				w.inTok, w.outTok, w.cTok, w.cwTok, w.totalTok, w.usd, now,
			); err != nil {
				return gatewaystore.ReconcileUsageDayDiff{}, false, err
			}
		}
	}

	for k, w := range want {
		if _, ok := have[k]; ok {
			continue
		}
		changed = true
		diff.RowsUpserted++
		diff.DeltaTotalRequests += w.total
		diff.DeltaAllowed += w.allowed
		diff.DeltaDenied += w.denied
		diff.DeltaError += w.errReq
		diff.DeltaUnpriced += w.unpriced
		diff.DeltaInputTokens += w.inTok
		diff.DeltaOutputTokens += w.outTok
		diff.DeltaCachedTokens += w.cTok
		diff.DeltaCacheWriteTokens += w.cwTok
		diff.DeltaTotalTokens += w.totalTok
		diff.DeltaUSDMicros += w.usd
		if _, err := tx.Exec(ctx,
			`INSERT INTO gateway_usage_daily (
				enterprise_id, day, model, key_id,
				total_requests, allowed_requests, denied_requests, error_requests, unpriced_requests,
				input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
			ON CONFLICT (enterprise_id, day, model, key_id)
			DO UPDATE SET
				total_requests     = EXCLUDED.total_requests,
				allowed_requests   = EXCLUDED.allowed_requests,
				denied_requests    = EXCLUDED.denied_requests,
				error_requests     = EXCLUDED.error_requests,
				unpriced_requests  = EXCLUDED.unpriced_requests,
				input_tokens       = EXCLUDED.input_tokens,
				output_tokens      = EXCLUDED.output_tokens,
				cached_tokens      = EXCLUDED.cached_tokens,
				cache_write_tokens = EXCLUDED.cache_write_tokens,
				total_tokens       = EXCLUDED.total_tokens,
				usd_micros         = EXCLUDED.usd_micros,
				updated_at         = EXCLUDED.updated_at`,
			ent, day, k.model, k.keyID,
			w.total, w.allowed, w.denied, w.errReq, w.unpriced,
			w.inTok, w.outTok, w.cTok, w.cwTok, w.totalTok, w.usd, now,
		); err != nil {
			return gatewaystore.ReconcileUsageDayDiff{}, false, err
		}
	}

	for ak, cur := range haveActor {
		w, ok := wantActor[ak]
		if !ok {
			changed = true
			diff.ActorRowsDeleted++
			if _, err := tx.Exec(ctx,
				`DELETE FROM gateway_actor_usage_daily WHERE enterprise_id = $1 AND day = $2 AND actor_id = $3 AND auth_type = $4`,
				ent, day, ak.actorID, ak.authType,
			); err != nil {
				return gatewaystore.ReconcileUsageDayDiff{}, false, err
			}
			continue
		}
		if cur != *w {
			changed = true
			diff.ActorRowsUpserted++
			if _, err := tx.Exec(ctx,
				`INSERT INTO gateway_actor_usage_daily (
					enterprise_id, day, actor_id, auth_type,
					total_requests, allowed_requests, denied_requests, error_requests, unpriced_requests,
					input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros, updated_at
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
				ON CONFLICT (enterprise_id, day, actor_id, auth_type)
				DO UPDATE SET
					total_requests     = EXCLUDED.total_requests,
					allowed_requests   = EXCLUDED.allowed_requests,
					denied_requests    = EXCLUDED.denied_requests,
					error_requests     = EXCLUDED.error_requests,
					unpriced_requests  = EXCLUDED.unpriced_requests,
					input_tokens       = EXCLUDED.input_tokens,
					output_tokens      = EXCLUDED.output_tokens,
					cached_tokens      = EXCLUDED.cached_tokens,
					cache_write_tokens = EXCLUDED.cache_write_tokens,
					total_tokens       = EXCLUDED.total_tokens,
					usd_micros         = EXCLUDED.usd_micros,
					updated_at         = EXCLUDED.updated_at`,
				ent, day, ak.actorID, ak.authType,
				w.total, w.allowed, w.denied, w.errReq, w.unpriced,
				w.inTok, w.outTok, w.cTok, w.cwTok, w.totalTok, w.usd, now,
			); err != nil {
				return gatewaystore.ReconcileUsageDayDiff{}, false, err
			}
		}
	}
	for ak, w := range wantActor {
		if _, ok := haveActor[ak]; ok {
			continue
		}
		changed = true
		diff.ActorRowsUpserted++
		if _, err := tx.Exec(ctx,
			`INSERT INTO gateway_actor_usage_daily (
				enterprise_id, day, actor_id, auth_type,
				total_requests, allowed_requests, denied_requests, error_requests, unpriced_requests,
				input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens, usd_micros, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
			ON CONFLICT (enterprise_id, day, actor_id, auth_type)
			DO UPDATE SET
				total_requests     = EXCLUDED.total_requests,
				allowed_requests   = EXCLUDED.allowed_requests,
				denied_requests    = EXCLUDED.denied_requests,
				error_requests     = EXCLUDED.error_requests,
				unpriced_requests  = EXCLUDED.unpriced_requests,
				input_tokens       = EXCLUDED.input_tokens,
				output_tokens      = EXCLUDED.output_tokens,
				cached_tokens      = EXCLUDED.cached_tokens,
				cache_write_tokens = EXCLUDED.cache_write_tokens,
				total_tokens       = EXCLUDED.total_tokens,
				usd_micros         = EXCLUDED.usd_micros,
				updated_at         = EXCLUDED.updated_at`,
			ent, day, ak.actorID, ak.authType,
			w.total, w.allowed, w.denied, w.errReq, w.unpriced,
			w.inTok, w.outTok, w.cTok, w.cwTok, w.totalTok, w.usd, now,
		); err != nil {
			return gatewaystore.ReconcileUsageDayDiff{}, false, err
		}
	}

	if changed {
		if err := tx.Commit(ctx); err != nil {
			return gatewaystore.ReconcileUsageDayDiff{}, false, fmt.Errorf("gatewaystore/postgres: commit reconcile usage: %w", err)
		}
	}
	return diff, changed, nil
}

// SweepExpiredEvents removes expired gateway_events rows where expires_at <= now.
func (s *Store) SweepExpiredEvents(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = s.now()
	}
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM gateway_events WHERE expires_at <= $1`,
		now.UTC(),
	)
	if err != nil {
		return 0, fmt.Errorf("gatewaystore/postgres: sweep expired events: %w", err)
	}
	return tag.RowsAffected(), nil
}
