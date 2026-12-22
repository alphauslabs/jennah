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

// RecordEvent persists ev and, when inserted and incrementBudgets is true,
// atomically increments matching UTC daily and monthly budget usage counters
// inside the same transaction.
func (s *Store) RecordEvent(ctx context.Context, ev gatewaystore.Event, incrementBudgets bool) (bool, error) {
	if strings.TrimSpace(ev.EnterpriseID) == "" || strings.TrimSpace(ev.EventID) == "" {
		return false, fmt.Errorf("%w: enterprise_id and event_id are required", gatewaystore.ErrInvalidRule)
	}
	now := s.now()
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

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("gatewaystore/postgres: begin record event: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx,
		`INSERT INTO gateway_events (
			enterprise_id, event_id, occurred_at, trace_id, span_id,
			actor_id, auth_type, key_id, role, method, path, model,
			mcp_method, mcp_tool, policy_id, outcome, reason,
			http_status, latency_ms, input_tokens, output_tokens, cached_tokens,
			usd_micros, pricing_status, capture_dataset, gateway_token_id, expires_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9, $10, $11, $12,
			$13, $14, $15, $16, $17,
			$18, $19, $20, $21, $22,
			$23, $24, $25, $26, $27
		)
		ON CONFLICT DO NOTHING`,
		ev.EnterpriseID, ev.EventID, ev.OccurredAt, ev.TraceID, ev.SpanID,
		ev.ActorID, ev.AuthType, ev.KeyID, ev.Role, ev.Method, ev.Path, ev.Model,
		ev.MCPMethod, ev.MCPTool, ev.PolicyID, string(ev.Outcome), ev.Reason,
		ev.HTTPStatus, ev.LatencyMS, ev.InputTokens, ev.OutputTokens, ev.CachedTokens,
		ev.USDMicros, string(ev.PricingStatus), ev.CaptureDataset, ev.GatewayTokenID, ev.ExpiresAt,
	)
	if err != nil {
		return false, fmt.Errorf("gatewaystore/postgres: insert event: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}

	if incrementBudgets {
		if err := incrementBudgetUsageTx(ctx, tx, ev, now); err != nil {
			return false, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("gatewaystore/postgres: commit record event: %w", err)
	}
	return true, nil
}

// RecordBudgetUsage increments matching UTC daily and monthly enterprise (and
// API-key, when ev.KeyID is non-empty) budget usage buckets without inserting a
// gateway_events row.
func (s *Store) RecordBudgetUsage(ctx context.Context, ev gatewaystore.Event) error {
	if strings.TrimSpace(ev.EnterpriseID) == "" {
		return fmt.Errorf("%w: enterprise_id is required", gatewaystore.ErrInvalidRule)
	}
	now := s.now()
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = now
	} else {
		ev.OccurredAt = ev.OccurredAt.UTC().Truncate(time.Microsecond)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("gatewaystore/postgres: begin record budget usage: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := incrementBudgetUsageTx(ctx, tx, ev, now); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("gatewaystore/postgres: commit record budget usage: %w", err)
	}
	return nil
}

func incrementBudgetUsageTx(ctx context.Context, tx pgx.Tx, ev gatewaystore.Event, now time.Time) error {
	type bucket struct {
		scopeKind gatewaystore.BudgetScope
		scopeID   string
		period    gatewaystore.BudgetPeriod
		window    time.Time
	}
	buckets := []bucket{
		{gatewaystore.ScopeEnterprise, "", gatewaystore.PeriodDaily, gatewaystore.WindowStart(ev.OccurredAt, gatewaystore.PeriodDaily)},
		{gatewaystore.ScopeEnterprise, "", gatewaystore.PeriodMonthly, gatewaystore.WindowStart(ev.OccurredAt, gatewaystore.PeriodMonthly)},
	}
	if ev.KeyID != "" {
		buckets = append(buckets,
			bucket{gatewaystore.ScopeAPIKey, ev.KeyID, gatewaystore.PeriodDaily, gatewaystore.WindowStart(ev.OccurredAt, gatewaystore.PeriodDaily)},
			bucket{gatewaystore.ScopeAPIKey, ev.KeyID, gatewaystore.PeriodMonthly, gatewaystore.WindowStart(ev.OccurredAt, gatewaystore.PeriodMonthly)},
		)
	}
	totalTok := ev.InputTokens + ev.OutputTokens
	for _, bk := range buckets {
		if _, err := tx.Exec(ctx,
			`INSERT INTO gateway_budget_usage (
				enterprise_id, scope_kind, scope_id, period, window_start,
				input_tokens, output_tokens, cached_tokens, total_tokens,
				usd_micros, request_count, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			ON CONFLICT (enterprise_id, scope_kind, scope_id, period, window_start)
			DO UPDATE SET
				input_tokens  = gateway_budget_usage.input_tokens  + EXCLUDED.input_tokens,
				output_tokens = gateway_budget_usage.output_tokens + EXCLUDED.output_tokens,
				cached_tokens = gateway_budget_usage.cached_tokens + EXCLUDED.cached_tokens,
				total_tokens  = gateway_budget_usage.total_tokens  + EXCLUDED.total_tokens,
				usd_micros    = gateway_budget_usage.usd_micros    + EXCLUDED.usd_micros,
				request_count = gateway_budget_usage.request_count + EXCLUDED.request_count,
				updated_at    = EXCLUDED.updated_at`,
			ev.EnterpriseID, string(bk.scopeKind), bk.scopeID, string(bk.period), bk.window,
			ev.InputTokens, ev.OutputTokens, ev.CachedTokens, totalTok,
			ev.USDMicros, int64(1), now,
		); err != nil {
			return fmt.Errorf("gatewaystore/postgres: increment budget usage: %w", err)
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
		        http_status, latency_ms, input_tokens, output_tokens, cached_tokens,
		        usd_micros, pricing_status, capture_dataset, gateway_token_id, expires_at
		 FROM gateway_events
		 WHERE enterprise_id = $1
		   AND ($2 = '' OR outcome = $2)
		   AND ($3 = '' OR model = $3)
		   AND ($4 = '' OR mcp_tool = $4)
		   AND ($5 = '' OR key_id = $5)
		   AND ($6 = '' OR gateway_token_id = $6)
		   AND ($7::timestamptz IS NULL OR occurred_at >= $7)
		   AND ($8::timestamptz IS NULL OR occurred_at < $8)
		   AND ($9::timestamptz IS NULL OR occurred_at < $9 OR (occurred_at = $9 AND event_id < $10))
		 ORDER BY occurred_at DESC, event_id DESC
		 LIMIT $11`,
		enterpriseID, string(filter.Outcome), filter.Model, filter.MCPTool, filter.KeyID,
		filter.GatewayTokenID, sinceArg, untilArg, curTSArg, curID, pageSize+1,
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
			&ev.HTTPStatus, &ev.LatencyMS, &ev.InputTokens, &ev.OutputTokens, &ev.CachedTokens,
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
		`SELECT outcome, model, key_id, input_tokens, output_tokens, cached_tokens, usd_micros, pricing_status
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

	for rows.Next() {
		var (
			outcome, model, keyID, pricingStatus string
			inTok, outTok, cTok, usdMicros       int64
		)
		if err := rows.Scan(&outcome, &model, &keyID, &inTok, &outTok, &cTok, &usdMicros, &pricingStatus); err != nil {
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
		out.TotalTokens += inTok + outTok
		out.USDMicros += usdMicros
		if gatewaystore.PricingStatus(pricingStatus) == gatewaystore.PricingUnpriced {
			out.UnpricedRequests++
		}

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
			ku.TotalTokens += inTok + outTok
			ku.USDMicros += usdMicros
			if gatewaystore.PricingStatus(pricingStatus) == gatewaystore.PricingUnpriced {
				ku.HasUnpriced = true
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

	return out, nil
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
