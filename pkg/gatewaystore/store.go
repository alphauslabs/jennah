package gatewaystore

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

// Store implements Backend over Cloud Spanner.
type Store struct {
	client           *spanner.Client
	clock            func() time.Time
	readMaxStaleness time.Duration
}

var _ Backend = (*Store)(nil)

// readMode selects strong vs bounded-staleness reads for Spanner queries.
type readMode int

const (
	readStrong readMode = iota
	readWeak
)

// New constructs a Cloud Spanner gatewaystore Backend.
func New(client *spanner.Client) *Store {
	return &Store{
		client: client,
		clock:  func() time.Time { return time.Now().UTC() },
	}
}

// SetClock overrides the wall clock (used by tests).
func (s *Store) SetClock(fn func() time.Time) {
	if fn != nil {
		s.clock = fn
	}
}

// SetReadMaxStaleness enables bounded-staleness reads for hot-path (*Hot)
// lookups and initial GetTokenByHash reads. A duration <= 0 forces strong
// reads. Management RPC methods always read strongly.
func (s *Store) SetReadMaxStaleness(d time.Duration) {
	if d < 0 {
		d = 0
	}
	s.readMaxStaleness = d
}

func (s *Store) readTxn(m readMode) *spanner.ReadOnlyTransaction {
	if m == readWeak && s.readMaxStaleness > 0 {
		return s.client.Single().WithTimestampBound(spanner.MaxStaleness(s.readMaxStaleness))
	}
	return s.client.Single()
}

func (s *Store) now() time.Time {
	return s.clock().UTC().Truncate(time.Microsecond)
}

// ListPolicies returns all policies for enterpriseID ordered by priority ASC,
// policy_id ASC using a strong read.
func (s *Store) ListPolicies(ctx context.Context, enterpriseID string) ([]Policy, error) {
	return s.listPolicies(ctx, s.readTxn(readStrong), enterpriseID)
}

// ListPoliciesHot returns all policies for enterpriseID ordered by priority
// ASC, policy_id ASC, using bounded staleness when configured.
func (s *Store) ListPoliciesHot(ctx context.Context, enterpriseID string) ([]Policy, error) {
	return s.listPolicies(ctx, s.readTxn(readWeak), enterpriseID)
}

func (s *Store) listPolicies(ctx context.Context, ro *spanner.ReadOnlyTransaction, enterpriseID string) ([]Policy, error) {
	stmt := spanner.Statement{
		SQL: `SELECT PolicyId, Priority, Enabled, Effect, Description,
		             Roles, KeyIds, Models, McpTools, Paths,
		             RequireApproval, Approvers, ApprovalQuorum, ApprovalTtlSeconds,
		             CaptureDataset, CaptureBodies,
		             CreatedBy, CreatedAt, UpdatedAt
		      FROM GatewayPolicies
		      WHERE EnterpriseId = @ent
		      ORDER BY Priority ASC, PolicyId ASC`,
		Params: map[string]any{"ent": enterpriseID},
	}
	iter := ro.Query(ctx, stmt)
	defer iter.Stop()

	var out []Policy
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("gatewaystore: list policies: %w", err)
		}
		var (
			p                             Policy
			priority                      int64
			effect                        string
			desc, captureDS, createdBy    spanner.NullString
			roles, keys, models, mcp, pth []string
			quorum                        spanner.NullString
			ttlSeconds                    spanner.NullInt64
		)
		if err := row.Columns(
			&p.PolicyID, &priority, &p.Enabled, &effect, &desc,
			&roles, &keys, &models, &mcp, &pth,
			&p.RequireApproval, &p.Approval.Approvers, &quorum, &ttlSeconds,
			&captureDS, &p.CaptureBodies,
			&createdBy, &p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("gatewaystore: scan policy: %w", err)
		}
		p.EnterpriseID = enterpriseID
		p.Priority = int32(priority)
		p.Effect = Effect(effect)
		p.Description = desc.StringVal
		p.Roles = nonNilStrings(roles)
		p.KeyIDs = nonNilStrings(keys)
		p.Models = nonNilStrings(models)
		p.MCPTools = nonNilStrings(mcp)
		p.Paths = nonNilStrings(pth)
		p.Approval.Quorum = quorum.StringVal
		p.Approval.TTL = time.Duration(ttlSeconds.Int64) * time.Second
		p.CaptureDataset = captureDS.StringVal
		p.CreatedBy = createdBy.StringVal
		out = append(out, p)
	}
	return out, nil
}

// UpsertPolicy creates or replaces one policy for p.EnterpriseID.
func (s *Store) UpsertPolicy(ctx context.Context, p Policy) (Policy, error) {
	p, err := NormalizePolicy(p)
	if err != nil {
		return Policy{}, err
	}
	now := s.now()

	var saved Policy
	_, err = s.client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		createdAt := now
		createdBy := p.CreatedBy
		row, err := tx.ReadRow(ctx, "GatewayPolicies", spanner.Key{p.EnterpriseID, p.PolicyID}, []string{"CreatedAt", "CreatedBy"})
		if err == nil {
			var prevCreatedBy spanner.NullString
			if scanErr := row.Columns(&createdAt, &prevCreatedBy); scanErr == nil {
				if createdBy == "" {
					createdBy = prevCreatedBy.StringVal
				}
			}
		} else if spanner.ErrCode(err) != codes.NotFound {
			return err
		}

		p.CreatedAt = createdAt.UTC()
		p.UpdatedAt = now
		p.CreatedBy = createdBy
		saved = p

		return tx.BufferWrite([]*spanner.Mutation{
			spanner.InsertOrUpdateMap("GatewayPolicies", map[string]any{
				"EnterpriseId":       p.EnterpriseID,
				"PolicyId":           p.PolicyID,
				"Priority":           int64(p.Priority),
				"Enabled":            p.Enabled,
				"Effect":             string(p.Effect),
				"Description":        nullString(p.Description),
				"Roles":              p.Roles,
				"KeyIds":             p.KeyIDs,
				"Models":             p.Models,
				"McpTools":           p.MCPTools,
				"Paths":              p.Paths,
				"RequireApproval":    p.RequireApproval,
				"Approvers":          p.Approval.Approvers,
				"ApprovalQuorum":     nullString(p.Approval.Quorum),
				"ApprovalTtlSeconds": nullPositiveInt64(int64(p.Approval.TTL / time.Second)),
				"CaptureDataset":     nullString(p.CaptureDataset),
				"CaptureBodies":      p.CaptureBodies,
				"CreatedBy":          nullString(p.CreatedBy),
				"CreatedAt":          p.CreatedAt,
				"UpdatedAt":          p.UpdatedAt,
			}),
		})
	})
	if err != nil {
		return Policy{}, fmt.Errorf("gatewaystore: upsert policy: %w", err)
	}
	return saved, nil
}

// DeletePolicy deletes one policy and returns true when a row was removed.
func (s *Store) DeletePolicy(ctx context.Context, enterpriseID, policyID string) (bool, error) {
	var deleted bool
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		_, err := tx.ReadRow(ctx, "GatewayPolicies", spanner.Key{enterpriseID, policyID}, []string{"PolicyId"})
		if spanner.ErrCode(err) == codes.NotFound {
			deleted = false
			return nil
		}
		if err != nil {
			return err
		}
		deleted = true
		return tx.BufferWrite([]*spanner.Mutation{
			spanner.Delete("GatewayPolicies", spanner.Key{enterpriseID, policyID}),
		})
	})
	if err != nil {
		return false, fmt.Errorf("gatewaystore: delete policy: %w", err)
	}
	return deleted, nil
}

// ListBudgets returns all budgets for enterpriseID together with their current
// UTC window consumption as of now from a single strong snapshot.
func (s *Store) ListBudgets(ctx context.Context, enterpriseID string, now time.Time) ([]BudgetWithUsage, error) {
	if now.IsZero() {
		now = s.now()
	}

	ro := s.client.ReadOnlyTransaction()
	defer ro.Close()

	budgets, err := s.listBudgetDefs(ctx, ro, enterpriseID)
	if err != nil {
		return nil, err
	}
	if len(budgets) == 0 {
		return nil, nil
	}

	usages, err := s.listBudgetUsage(ctx, ro, enterpriseID, now)
	if err != nil {
		return nil, err
	}
	type usageKey struct {
		scopeKind BudgetScope
		scopeID   string
		period    BudgetPeriod
	}
	usageMap := make(map[usageKey]BudgetUsage, len(usages))
	for _, u := range usages {
		usageMap[usageKey{u.ScopeKind, u.ScopeID, u.Period}] = u
	}

	out := make([]BudgetWithUsage, 0, len(budgets))
	for _, b := range budgets {
		u, ok := usageMap[usageKey{b.ScopeKind, b.ScopeID, b.Period}]
		if !ok {
			u = BudgetUsage{
				EnterpriseID: enterpriseID,
				ScopeKind:    b.ScopeKind,
				ScopeID:      b.ScopeID,
				Period:       b.Period,
				WindowStart:  WindowStart(now, b.Period),
			}
		}
		out = append(out, BudgetWithUsage{Budget: b, Usage: u})
	}
	return out, nil
}

// ListBudgetDefs returns all budget definitions for enterpriseID without
// reading usage counters.
func (s *Store) ListBudgetDefs(ctx context.Context, enterpriseID string) ([]Budget, error) {
	return s.listBudgetDefs(ctx, s.readTxn(readStrong), enterpriseID)
}

// ListBudgetDefsHot returns all budget definitions for enterpriseID using
// bounded staleness when configured.
func (s *Store) ListBudgetDefsHot(ctx context.Context, enterpriseID string) ([]Budget, error) {
	return s.listBudgetDefs(ctx, s.readTxn(readWeak), enterpriseID)
}

func (s *Store) listBudgetDefs(ctx context.Context, ro *spanner.ReadOnlyTransaction, enterpriseID string) ([]Budget, error) {
	stmt := spanner.Statement{
		SQL: `SELECT BudgetId, ScopeKind, ScopeId, Period, MaxTokens, MaxUsdMicros,
		             Enabled, CreatedAt, UpdatedAt
		      FROM GatewayBudgets
		      WHERE EnterpriseId = @ent
		      ORDER BY ScopeKind ASC, ScopeId ASC, Period ASC, BudgetId ASC`,
		Params: map[string]any{"ent": enterpriseID},
	}
	iter := ro.Query(ctx, stmt)
	defer iter.Stop()

	var budgets []Budget
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("gatewaystore: list budgets: %w", err)
		}
		var (
			b                    Budget
			scopeKind, period    string
			maxTokens, maxMicros spanner.NullInt64
		)
		if err := row.Columns(
			&b.BudgetID, &scopeKind, &b.ScopeID, &period,
			&maxTokens, &maxMicros, &b.Enabled, &b.CreatedAt, &b.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("gatewaystore: scan budget: %w", err)
		}
		b.EnterpriseID = enterpriseID
		b.ScopeKind = BudgetScope(scopeKind)
		b.Period = BudgetPeriod(period)
		if maxTokens.Valid {
			b.MaxTokens = maxTokens.Int64
		}
		if maxMicros.Valid {
			b.MaxUSDMicros = maxMicros.Int64
		}
		budgets = append(budgets, b)
	}
	return budgets, nil
}

// ListBudgetUsage returns current UTC daily and monthly budget usage rows for
// enterpriseID as of now.
func (s *Store) ListBudgetUsage(ctx context.Context, enterpriseID string, now time.Time) ([]BudgetUsage, error) {
	if now.IsZero() {
		now = s.now()
	}
	return s.listBudgetUsage(ctx, s.readTxn(readStrong), enterpriseID, now)
}

// ListBudgetUsageHot returns current UTC daily and monthly budget usage rows
// for enterpriseID as of now using bounded staleness when configured.
func (s *Store) ListBudgetUsageHot(ctx context.Context, enterpriseID string, now time.Time) ([]BudgetUsage, error) {
	if now.IsZero() {
		now = s.now()
	}
	return s.listBudgetUsage(ctx, s.readTxn(readWeak), enterpriseID, now)
}

func (s *Store) listBudgetUsage(ctx context.Context, ro *spanner.ReadOnlyTransaction, enterpriseID string, now time.Time) ([]BudgetUsage, error) {
	dailyStart := WindowStart(now, PeriodDaily)
	monthlyStart := WindowStart(now, PeriodMonthly)

	usageStmt := spanner.Statement{
		SQL: `SELECT ScopeKind, ScopeId, Period, WindowStart,
		             InputTokens, OutputTokens, CachedTokens, CacheWriteTokens, TotalTokens,
		             UsdMicros, RequestCount, UpdatedAt
		      FROM GatewayBudgetUsage
		      WHERE EnterpriseId = @ent
		        AND ((Period = 'daily' AND WindowStart = @daily)
		          OR (Period = 'monthly' AND WindowStart = @monthly))`,
		Params: map[string]any{
			"ent":     enterpriseID,
			"daily":   dailyStart,
			"monthly": monthlyStart,
		},
	}
	uiter := ro.Query(ctx, usageStmt)
	defer uiter.Stop()

	var out []BudgetUsage
	for {
		row, err := uiter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("gatewaystore: list budget usage: %w", err)
		}
		var (
			u                 BudgetUsage
			scopeKind, period string
			cacheWrite        spanner.NullInt64
		)
		if err := row.Columns(
			&scopeKind, &u.ScopeID, &period, &u.WindowStart,
			&u.InputTokens, &u.OutputTokens, &u.CachedTokens, &cacheWrite, &u.TotalTokens,
			&u.USDMicros, &u.RequestCount, &u.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("gatewaystore: scan budget usage: %w", err)
		}
		u.CacheWriteTokens = cacheWrite.Int64
		u.EnterpriseID = enterpriseID
		u.ScopeKind = BudgetScope(scopeKind)
		u.Period = BudgetPeriod(period)
		out = append(out, u)
	}
	return out, nil
}

// UpsertBudget creates or replaces one budget, returning ErrBudgetConflict if a
// different budget_id already owns (enterprise_id, scope_kind, scope_id, period).
func (s *Store) UpsertBudget(ctx context.Context, b Budget) (Budget, error) {
	if err := ValidateBudget(b); err != nil {
		return Budget{}, err
	}
	now := s.now()

	var saved Budget
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		// Check whether a different budget_id already owns this target+period.
		dupStmt := spanner.Statement{
			SQL: `SELECT BudgetId FROM GatewayBudgets
			      WHERE EnterpriseId = @ent AND ScopeKind = @sk AND ScopeId = @sid AND Period = @p`,
			Params: map[string]any{
				"ent": b.EnterpriseID,
				"sk":  string(b.ScopeKind),
				"sid": b.ScopeID,
				"p":   string(b.Period),
			},
		}
		iter := tx.Query(ctx, dupStmt)
		for {
			row, err := iter.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				iter.Stop()
				return err
			}
			var existingID string
			if err := row.Columns(&existingID); err != nil {
				iter.Stop()
				return err
			}
			if existingID != b.BudgetID {
				iter.Stop()
				return ErrBudgetConflict
			}
		}
		iter.Stop()

		createdAt := now
		row, err := tx.ReadRow(ctx, "GatewayBudgets", spanner.Key{b.EnterpriseID, b.BudgetID}, []string{"CreatedAt"})
		if err == nil {
			_ = row.Columns(&createdAt)
		} else if spanner.ErrCode(err) != codes.NotFound {
			return err
		}

		b.CreatedAt = createdAt.UTC()
		b.UpdatedAt = now
		saved = b

		return tx.BufferWrite([]*spanner.Mutation{
			spanner.InsertOrUpdateMap("GatewayBudgets", map[string]any{
				"EnterpriseId": b.EnterpriseID,
				"BudgetId":     b.BudgetID,
				"ScopeKind":    string(b.ScopeKind),
				"ScopeId":      b.ScopeID,
				"Period":       string(b.Period),
				"MaxTokens":    nullPositiveInt64(b.MaxTokens),
				"MaxUsdMicros": nullPositiveInt64(b.MaxUSDMicros),
				"Enabled":      b.Enabled,
				"CreatedAt":    b.CreatedAt,
				"UpdatedAt":    b.UpdatedAt,
			}),
		})
	})
	if err != nil {
		if err == ErrBudgetConflict {
			return Budget{}, ErrBudgetConflict
		}
		if spanner.ErrCode(err) == codes.AlreadyExists {
			return Budget{}, ErrBudgetConflict
		}
		return Budget{}, fmt.Errorf("gatewaystore: upsert budget: %w", err)
	}
	return saved, nil
}

// DeleteBudget deletes one budget by budget_id.
func (s *Store) DeleteBudget(ctx context.Context, enterpriseID, budgetID string) (bool, error) {
	var deleted bool
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		_, err := tx.ReadRow(ctx, "GatewayBudgets", spanner.Key{enterpriseID, budgetID}, []string{"BudgetId"})
		if spanner.ErrCode(err) == codes.NotFound {
			deleted = false
			return nil
		}
		if err != nil {
			return err
		}
		deleted = true
		return tx.BufferWrite([]*spanner.Mutation{
			spanner.Delete("GatewayBudgets", spanner.Key{enterpriseID, budgetID}),
		})
	})
	if err != nil {
		return false, fmt.Errorf("gatewaystore: delete budget: %w", err)
	}
	return deleted, nil
}

// RecordEvent persists ev and, when inserted and incrementBudgets is true,
// atomically increments matching UTC daily and monthly budget usage counters.
func (s *Store) RecordEvent(ctx context.Context, ev Event, incrementBudgets bool) (bool, error) {
	if strings.TrimSpace(ev.EnterpriseID) == "" || strings.TrimSpace(ev.EventID) == "" {
		return false, fmt.Errorf("%w: enterprise_id and event_id are required", ErrInvalidRule)
	}
	now := s.now()
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = now
	} else {
		ev.OccurredAt = ev.OccurredAt.UTC().Truncate(time.Microsecond)
	}
	if ev.ExpiresAt.IsZero() {
		ev.ExpiresAt = ev.OccurredAt.Add(time.Duration(DefaultEventRetentionDays) * 24 * time.Hour)
	} else {
		ev.ExpiresAt = ev.ExpiresAt.UTC().Truncate(time.Microsecond)
	}
	if ev.PricingStatus == "" {
		ev.PricingStatus = PricingNotApplicable
	}

	var inserted bool
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		if ev.TraceID != "" && ev.SpanID != "" {
			dedupStmt := spanner.Statement{
				SQL: `SELECT EventId FROM GatewayEvents@{FORCE_INDEX=GatewayEventsByTraceSpan, spanner_emulator.disable_query_null_filtered_index_check=true}
				      WHERE EnterpriseId = @ent
				        AND TraceId IS NOT NULL AND TraceId = @tid
				        AND SpanId IS NOT NULL AND SpanId = @sid
				      LIMIT 1`,
				Params: map[string]any{
					"ent": ev.EnterpriseID,
					"tid": ev.TraceID,
					"sid": ev.SpanID,
				},
			}
			iter := tx.Query(ctx, dedupStmt)
			_, err := iter.Next()
			iter.Stop()
			if err == nil {
				inserted = false
				return nil
			}
			if err != iterator.Done {
				return err
			}
		}

		// Also avoid duplicating identical primary key retries.
		_, pkErr := tx.ReadRow(ctx, "GatewayEvents", spanner.Key{ev.EnterpriseID, ev.OccurredAt, ev.EventID}, []string{"EventId"})
		if pkErr == nil {
			inserted = false
			return nil
		}
		if spanner.ErrCode(pkErr) != codes.NotFound {
			return pkErr
		}

		var muts []*spanner.Mutation
		muts = append(muts, spanner.InsertMap("GatewayEvents", map[string]any{
			"EnterpriseId":     ev.EnterpriseID,
			"OccurredAt":       ev.OccurredAt,
			"EventId":          ev.EventID,
			"TraceId":          nullString(ev.TraceID),
			"SpanId":           nullString(ev.SpanID),
			"ActorId":          nullString(ev.ActorID),
			"AuthType":         nullString(ev.AuthType),
			"KeyId":            nullString(ev.KeyID),
			"Role":             nullString(ev.Role),
			"Method":           nullString(ev.Method),
			"Path":             nullString(ev.Path),
			"Model":            nullString(ev.Model),
			"McpMethod":        nullString(ev.MCPMethod),
			"McpTool":          nullString(ev.MCPTool),
			"PolicyId":         nullString(ev.PolicyID),
			"Outcome":          string(ev.Outcome),
			"Reason":           nullString(ev.Reason),
			"HttpStatus":       int64(ev.HTTPStatus),
			"LatencyMs":        int64(ev.LatencyMS),
			"InputTokens":      ev.InputTokens,
			"OutputTokens":     ev.OutputTokens,
			"CachedTokens":     ev.CachedTokens,
			"CacheWriteTokens": ev.CacheWriteTokens,
			"UsdMicros":        ev.USDMicros,
			"PricingStatus":    string(ev.PricingStatus),
			"CaptureDataset":   nullString(ev.CaptureDataset),
			"GatewayTokenId":   nullString(ev.GatewayTokenID),
			"ExpiresAt":        ev.ExpiresAt,
		}))

		if incrementBudgets {
			budgetMuts, err := budgetUsageMutations(ctx, tx, ev, now)
			if err != nil {
				return err
			}
			muts = append(muts, budgetMuts...)
		}
		if !isAdmissionOnlyAllow(ev) {
			dailyMut, err := dailyUsageMutation(ctx, tx, ev, now, false)
			if err != nil {
				return err
			}
			muts = append(muts, dailyMut)
			if ev.KeyID == "" && ev.ActorID != "" {
				actorMut, err := dailyActorUsageMutation(ctx, tx, ev, now, false)
				if err != nil {
					return err
				}
				muts = append(muts, actorMut)
			}
		}

		inserted = true
		return tx.BufferWrite(muts)
	})
	if err != nil {
		return false, fmt.Errorf("gatewaystore: record event: %w", err)
	}
	return inserted, nil
}

// RecordBudgetUsage increments matching UTC daily and monthly enterprise (and
// API-key, when ev.KeyID is non-empty) GatewayBudgetUsage buckets without
// inserting a GatewayEvents row.
func (s *Store) RecordBudgetUsage(ctx context.Context, ev Event) error {
	if strings.TrimSpace(ev.EnterpriseID) == "" {
		return fmt.Errorf("%w: enterprise_id is required", ErrInvalidRule)
	}
	now := s.now()
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = now
	} else {
		ev.OccurredAt = ev.OccurredAt.UTC().Truncate(time.Microsecond)
	}
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		muts, err := budgetUsageMutations(ctx, tx, ev, now)
		if err != nil {
			return err
		}
		dailyMut, err := dailyUsageMutation(ctx, tx, ev, now, true)
		if err != nil {
			return err
		}
		muts = append(muts, dailyMut)
		if ev.KeyID == "" && ev.ActorID != "" {
			actorMut, err := dailyActorUsageMutation(ctx, tx, ev, now, true)
			if err != nil {
				return err
			}
			muts = append(muts, actorMut)
		}
		return tx.BufferWrite(muts)
	})
	if err != nil {
		return fmt.Errorf("gatewaystore: record budget usage: %w", err)
	}
	return nil
}

func budgetUsageMutations(ctx context.Context, tx *spanner.ReadWriteTransaction, ev Event, now time.Time) ([]*spanner.Mutation, error) {
	type bucket struct {
		scopeKind BudgetScope
		scopeID   string
		period    BudgetPeriod
		window    time.Time
	}
	buckets := []bucket{
		{ScopeEnterprise, "", PeriodDaily, WindowStart(ev.OccurredAt, PeriodDaily)},
		{ScopeEnterprise, "", PeriodMonthly, WindowStart(ev.OccurredAt, PeriodMonthly)},
	}
	if ev.KeyID != "" {
		buckets = append(buckets,
			bucket{ScopeAPIKey, ev.KeyID, PeriodDaily, WindowStart(ev.OccurredAt, PeriodDaily)},
			bucket{ScopeAPIKey, ev.KeyID, PeriodMonthly, WindowStart(ev.OccurredAt, PeriodMonthly)},
		)
	}
	totalTok := ev.InputTokens + ev.OutputTokens
	muts := make([]*spanner.Mutation, 0, len(buckets))
	for _, bk := range buckets {
		var curIn, curOut, curCached, curTotal, curMicros, curReqs int64
		var curCacheWrite spanner.NullInt64
		row, err := tx.ReadRow(ctx, "GatewayBudgetUsage",
			spanner.Key{ev.EnterpriseID, string(bk.scopeKind), bk.scopeID, string(bk.period), bk.window},
			[]string{"InputTokens", "OutputTokens", "CachedTokens", "CacheWriteTokens", "TotalTokens", "UsdMicros", "RequestCount"},
		)
		if err == nil {
			if scanErr := row.Columns(&curIn, &curOut, &curCached, &curCacheWrite, &curTotal, &curMicros, &curReqs); scanErr != nil {
				return nil, scanErr
			}
		} else if spanner.ErrCode(err) != codes.NotFound {
			return nil, err
		}
		muts = append(muts, spanner.InsertOrUpdateMap("GatewayBudgetUsage", map[string]any{
			"EnterpriseId":     ev.EnterpriseID,
			"ScopeKind":        string(bk.scopeKind),
			"ScopeId":          bk.scopeID,
			"Period":           string(bk.period),
			"WindowStart":      bk.window,
			"InputTokens":      curIn + ev.InputTokens,
			"OutputTokens":     curOut + ev.OutputTokens,
			"CachedTokens":     curCached + ev.CachedTokens,
			"CacheWriteTokens": curCacheWrite.Int64 + ev.CacheWriteTokens,
			"TotalTokens":      curTotal + totalTok,
			"UsdMicros":        curMicros + ev.USDMicros,
			"RequestCount":     curReqs + 1,
			"UpdatedAt":        now,
		}))
	}
	return muts, nil
}

// ListEvents returns newest-first gateway audit events matching filter using a
// strong read.
func (s *Store) ListEvents(ctx context.Context, enterpriseID string, filter EventFilter) (EventPage, error) {
	return s.listEvents(ctx, s.readTxn(readStrong), enterpriseID, filter)
}

// ListEventsHot returns newest-first gateway audit events matching filter,
// using bounded staleness when configured.
func (s *Store) ListEventsHot(ctx context.Context, enterpriseID string, filter EventFilter) (EventPage, error) {
	return s.listEvents(ctx, s.readTxn(readWeak), enterpriseID, filter)
}

func (s *Store) listEvents(ctx context.Context, ro *spanner.ReadOnlyTransaction, enterpriseID string, filter EventFilter) (EventPage, error) {
	pageSize := NormalizePageSize(filter.PageSize)
	curTS, curID, err := DecodeEventCursor(filter.PageToken)
	if err != nil {
		return EventPage{}, err
	}

	params := map[string]any{
		"ent":              enterpriseID,
		"outcome":          string(filter.Outcome),
		"model":            filter.Model,
		"mcp_tool":         filter.MCPTool,
		"key_id":           filter.KeyID,
		"actor_id":         filter.ActorID,
		"gateway_token_id": filter.GatewayTokenID,
		"since":            nullTime(filter.Since),
		"until":            nullTime(filter.Until),
		"cursor_ts":        nullTime(curTS),
		"cursor_id":        curID,
		"limit":            int64(pageSize + 1),
	}

	stmt := spanner.Statement{
		SQL: `SELECT EventId, OccurredAt, TraceId, SpanId, ActorId, AuthType, KeyId, Role,
		             Method, Path, Model, McpMethod, McpTool, PolicyId, Outcome, Reason,
		             HttpStatus, LatencyMs, InputTokens, OutputTokens, CachedTokens, CacheWriteTokens,
		             UsdMicros, PricingStatus, CaptureDataset, GatewayTokenId, ExpiresAt
		      FROM GatewayEvents
		      WHERE EnterpriseId = @ent
		        AND (@outcome = '' OR Outcome = @outcome)
		        AND (@model = '' OR Model = @model)
		        AND (@mcp_tool = '' OR McpTool = @mcp_tool)
		        AND (@key_id = '' OR KeyId = @key_id)
		        AND (@actor_id = '' OR ActorId = @actor_id)
		        AND (@gateway_token_id = '' OR GatewayTokenId = @gateway_token_id)
		        AND (@since IS NULL OR OccurredAt >= @since)
		        AND (@until IS NULL OR OccurredAt < @until)
		        AND (@cursor_ts IS NULL OR OccurredAt < @cursor_ts OR (OccurredAt = @cursor_ts AND EventId < @cursor_id))
		      ORDER BY OccurredAt DESC, EventId DESC
		      LIMIT @limit`,
		Params: params,
	}

	iter := ro.Query(ctx, stmt)
	defer iter.Stop()

	var events []Event
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return EventPage{}, fmt.Errorf("gatewaystore: list events: %w", err)
		}
		var (
			ev                           Event
			traceID, spanID, actorID     spanner.NullString
			authType, keyID, role        spanner.NullString
			method, path, model          spanner.NullString
			mcpMethod, mcpTool, policyID spanner.NullString
			reason, captureDS, gwTokenID spanner.NullString
			outcome, pricingStatus       string
			httpStatus, latencyMS        int64
			cacheWrite                   spanner.NullInt64
		)
		if err := row.Columns(
			&ev.EventID, &ev.OccurredAt, &traceID, &spanID, &actorID, &authType, &keyID, &role,
			&method, &path, &model, &mcpMethod, &mcpTool, &policyID, &outcome, &reason,
			&httpStatus, &latencyMS, &ev.InputTokens, &ev.OutputTokens, &ev.CachedTokens, &cacheWrite,
			&ev.USDMicros, &pricingStatus, &captureDS, &gwTokenID, &ev.ExpiresAt,
		); err != nil {
			return EventPage{}, fmt.Errorf("gatewaystore: scan event: %w", err)
		}
		ev.CacheWriteTokens = cacheWrite.Int64
		ev.EnterpriseID = enterpriseID
		ev.TraceID = traceID.StringVal
		ev.SpanID = spanID.StringVal
		ev.ActorID = actorID.StringVal
		ev.AuthType = authType.StringVal
		ev.KeyID = keyID.StringVal
		ev.Role = role.StringVal
		ev.Method = method.StringVal
		ev.Path = path.StringVal
		ev.Model = model.StringVal
		ev.MCPMethod = mcpMethod.StringVal
		ev.MCPTool = mcpTool.StringVal
		ev.PolicyID = policyID.StringVal
		ev.Outcome = Outcome(outcome)
		ev.Reason = reason.StringVal
		ev.HTTPStatus = int32(httpStatus)
		ev.LatencyMS = int32(latencyMS)
		ev.PricingStatus = PricingStatus(pricingStatus)
		ev.CaptureDataset = captureDS.StringVal
		ev.GatewayTokenID = gwTokenID.StringVal
		events = append(events, ev)
	}

	var nextToken string
	if len(events) > pageSize {
		events = events[:pageSize]
		last := events[len(events)-1]
		nextToken = EncodeEventCursor(last.OccurredAt, last.EventID)
	}
	return EventPage{Events: events, NextPageToken: nextToken}, nil
}

// GetUsage aggregates request, token, and USD micro totals across [since, until)
// using a strong read.
func (s *Store) GetUsage(ctx context.Context, enterpriseID string, since, until time.Time) (UsageSummary, error) {
	return s.getUsage(ctx, s.readTxn(readStrong), enterpriseID, since, until)
}

// GetUsageHot aggregates request, token, and USD micro totals across
// [since, until), using bounded staleness when configured.
func (s *Store) GetUsageHot(ctx context.Context, enterpriseID string, since, until time.Time) (UsageSummary, error) {
	return s.getUsage(ctx, s.readTxn(readWeak), enterpriseID, since, until)
}

func (s *Store) getUsage(ctx context.Context, ro *spanner.ReadOnlyTransaction, enterpriseID string, since, until time.Time) (UsageSummary, error) {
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

	out := UsageSummary{Since: since, Until: until}

	stmt := spanner.Statement{
		SQL: `SELECT Outcome, Model, McpTool, KeyId, ActorId, AuthType, GatewayTokenId, InputTokens, OutputTokens, CachedTokens, CacheWriteTokens, UsdMicros, PricingStatus
		      FROM GatewayEvents
		      WHERE EnterpriseId = @ent
		        AND OccurredAt >= @since
		        AND OccurredAt < @until
		        AND NOT (Outcome = 'allow' AND STARTS_WITH(IFNULL(Reason, ''), @admission))`,
		Params: map[string]any{
			"ent":       enterpriseID,
			"since":     since,
			"until":     until,
			"admission": AdmissionReasonPrefix,
		},
	}
	iter := ro.Query(ctx, stmt)
	defer iter.Stop()

	byModel := map[string]*ModelUsage{}
	byKey := map[string]*KeyUsage{}
	byActor := map[actorUsageKey]*ActorUsage{}
	var byGateway GatewayUsageAccumulator

	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return UsageSummary{}, fmt.Errorf("gatewaystore: get usage: %w", err)
		}
		var (
			outcome, pricingStatus                       string
			model, mcpTool, keyID, actorID, authType, gw spanner.NullString
			inTok, outTok, cTok                          int64
			cwTok                                        spanner.NullInt64
			usdMicros                                    int64
		)
		if err := row.Columns(&outcome, &model, &mcpTool, &keyID, &actorID, &authType, &gw, &inTok, &outTok, &cTok, &cwTok, &usdMicros, &pricingStatus); err != nil {
			return UsageSummary{}, fmt.Errorf("gatewaystore: scan usage row: %w", err)
		}
		out.TotalRequests++
		switch Outcome(outcome) {
		case OutcomeAllow:
			out.AllowedRequests++
		case OutcomeDeny:
			out.DeniedRequests++
		case OutcomeError:
			out.ErrorRequests++
		}
		out.InputTokens += inTok
		out.OutputTokens += outTok
		out.CachedTokens += cTok
		out.CacheWriteTokens += cwTok.Int64
		out.TotalTokens += inTok + outTok
		out.USDMicros += usdMicros
		if PricingStatus(pricingStatus) == PricingUnpriced {
			out.UnpricedRequests++
		}
		byGateway.Add(
			gw.StringVal,
			Outcome(outcome),
			model.StringVal,
			mcpTool.StringVal,
			keyID.StringVal,
			actorID.StringVal,
			authType.StringVal,
			inTok,
			outTok,
			cTok,
			cwTok.Int64,
			usdMicros,
			PricingStatus(pricingStatus),
		)

		if m := model.StringVal; m != "" {
			mu := byModel[m]
			if mu == nil {
				mu = &ModelUsage{Model: m}
				byModel[m] = mu
			}
			mu.RequestCount++
			mu.InputTokens += inTok
			mu.OutputTokens += outTok
			mu.CachedTokens += cTok
			mu.CacheWriteTokens += cwTok.Int64
			mu.USDMicros += usdMicros
			if PricingStatus(pricingStatus) == PricingUnpriced {
				mu.HasUnpriced = true
			}
		}

		if k := keyID.StringVal; k != "" {
			ku := byKey[k]
			if ku == nil {
				ku = &KeyUsage{KeyID: k}
				byKey[k] = ku
			}
			ku.RequestCount++
			ku.InputTokens += inTok
			ku.OutputTokens += outTok
			ku.CachedTokens += cTok
			ku.CacheWriteTokens += cwTok.Int64
			ku.TotalTokens += inTok + outTok
			ku.USDMicros += usdMicros
			if PricingStatus(pricingStatus) == PricingUnpriced {
				ku.UnpricedRequests++
				ku.HasUnpriced = true
			}
		} else if a := actorID.StringVal; a != "" {
			ak := actorUsageKey{actorID: a, authType: authType.StringVal}
			au := byActor[ak]
			if au == nil {
				au = &ActorUsage{ActorID: ak.actorID, AuthType: ak.authType}
				byActor[ak] = au
			}
			au.RequestCount++
			au.InputTokens += inTok
			au.OutputTokens += outTok
			au.CachedTokens += cTok
			au.CacheWriteTokens += cwTok.Int64
			au.TotalTokens += inTok + outTok
			au.USDMicros += usdMicros
			if PricingStatus(pricingStatus) == PricingUnpriced {
				au.UnpricedRequests++
				au.HasUnpriced = true
			}
		}
	}

	out.ByModel = sortedModelUsage(byModel)
	out.ByKey = sortedKeyUsage(byKey)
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

func addEventToDailyRow(r *dailyUsageRow, ev Event, forceAllow bool) {
	r.total++
	if forceAllow {
		r.allowed++
	} else {
		switch ev.Outcome {
		case OutcomeAllow:
			r.allowed++
		case OutcomeDeny:
			r.denied++
		case OutcomeError:
			r.errReq++
		}
	}
	if ev.PricingStatus == PricingUnpriced {
		r.unpriced++
	}
	r.inTok += ev.InputTokens
	r.outTok += ev.OutputTokens
	r.cTok += ev.CachedTokens
	r.cwTok += ev.CacheWriteTokens
	r.totalTok += ev.InputTokens + ev.OutputTokens
	r.usd += ev.USDMicros
}

func dailyUsageMutation(ctx context.Context, tx *spanner.ReadWriteTransaction, ev Event, now time.Time, forceAllow bool) (*spanner.Mutation, error) {
	day := WindowStart(ev.OccurredAt, PeriodDaily)
	var cur dailyUsageRow
	var curCW spanner.NullInt64
	row, err := tx.ReadRow(ctx, "GatewayUsageDaily",
		spanner.Key{ev.EnterpriseID, day, ev.Model, ev.KeyID},
		[]string{
			"TotalRequests", "AllowedRequests", "DeniedRequests", "ErrorRequests", "UnpricedRequests",
			"InputTokens", "OutputTokens", "CachedTokens", "CacheWriteTokens", "TotalTokens", "UsdMicros",
		},
	)
	if err == nil {
		if scanErr := row.Columns(
			&cur.total, &cur.allowed, &cur.denied, &cur.errReq, &cur.unpriced,
			&cur.inTok, &cur.outTok, &cur.cTok, &curCW, &cur.totalTok, &cur.usd,
		); scanErr != nil {
			return nil, scanErr
		}
		cur.cwTok = curCW.Int64
	} else if spanner.ErrCode(err) != codes.NotFound {
		return nil, err
	}
	addEventToDailyRow(&cur, ev, forceAllow)
	return spanner.InsertOrUpdateMap("GatewayUsageDaily", map[string]any{
		"EnterpriseId":     ev.EnterpriseID,
		"Day":              day,
		"Model":            ev.Model,
		"KeyId":            ev.KeyID,
		"TotalRequests":    cur.total,
		"AllowedRequests":  cur.allowed,
		"DeniedRequests":   cur.denied,
		"ErrorRequests":    cur.errReq,
		"UnpricedRequests": cur.unpriced,
		"InputTokens":      cur.inTok,
		"OutputTokens":     cur.outTok,
		"CachedTokens":     cur.cTok,
		"CacheWriteTokens": cur.cwTok,
		"TotalTokens":      cur.totalTok,
		"UsdMicros":        cur.usd,
		"UpdatedAt":        now,
	}), nil
}

func dailyActorUsageMutation(ctx context.Context, tx *spanner.ReadWriteTransaction, ev Event, now time.Time, forceAllow bool) (*spanner.Mutation, error) {
	day := WindowStart(ev.OccurredAt, PeriodDaily)
	var cur dailyUsageRow
	row, err := tx.ReadRow(ctx, "GatewayActorUsageDaily",
		spanner.Key{ev.EnterpriseID, day, ev.ActorID, ev.AuthType},
		[]string{
			"TotalRequests", "AllowedRequests", "DeniedRequests", "ErrorRequests", "UnpricedRequests",
			"InputTokens", "OutputTokens", "CachedTokens", "CacheWriteTokens", "TotalTokens", "UsdMicros",
		},
	)
	if err == nil {
		if scanErr := row.Columns(
			&cur.total, &cur.allowed, &cur.denied, &cur.errReq, &cur.unpriced,
			&cur.inTok, &cur.outTok, &cur.cTok, &cur.cwTok, &cur.totalTok, &cur.usd,
		); scanErr != nil {
			return nil, scanErr
		}
	} else if spanner.ErrCode(err) != codes.NotFound {
		return nil, err
	}
	addEventToDailyRow(&cur, ev, forceAllow)
	return spanner.InsertOrUpdateMap("GatewayActorUsageDaily", map[string]any{
		"EnterpriseId":     ev.EnterpriseID,
		"Day":              day,
		"ActorId":          ev.ActorID,
		"AuthType":         ev.AuthType,
		"TotalRequests":    cur.total,
		"AllowedRequests":  cur.allowed,
		"DeniedRequests":   cur.denied,
		"ErrorRequests":    cur.errReq,
		"UnpricedRequests": cur.unpriced,
		"InputTokens":      cur.inTok,
		"OutputTokens":     cur.outTok,
		"CachedTokens":     cur.cTok,
		"CacheWriteTokens": cur.cwTok,
		"TotalTokens":      cur.totalTok,
		"UsdMicros":        cur.usd,
		"UpdatedAt":        now,
	}), nil
}

// GetUsageAllTime aggregates every row for enterpriseID from GatewayUsageDaily
// and GatewayActorUsageDaily using one strong single-statement snapshot.
func (s *Store) GetUsageAllTime(ctx context.Context, enterpriseID string) (UsageSummary, error) {
	return s.getUsageFromDaily(ctx, s.readTxn(readStrong), enterpriseID, time.Time{}, time.Time{}, true)
}

// GetUsageAllTimeHot aggregates every row for enterpriseID from
// GatewayUsageDaily and GatewayActorUsageDaily using one single-statement
// snapshot with bounded staleness when configured.
func (s *Store) GetUsageAllTimeHot(ctx context.Context, enterpriseID string) (UsageSummary, error) {
	return s.getUsageFromDaily(ctx, s.readTxn(readWeak), enterpriseID, time.Time{}, time.Time{}, true)
}

// GetUsageDailyRange aggregates UTC day rows in [since, until) from
// GatewayUsageDaily and GatewayActorUsageDaily using one strong single-statement
// snapshot. When until is zero, it defaults to tomorrow UTC midnight so today's
// in-progress UTC day is included.
func (s *Store) GetUsageDailyRange(ctx context.Context, enterpriseID string, since, until time.Time) (UsageSummary, error) {
	return s.getUsageFromDaily(ctx, s.readTxn(readStrong), enterpriseID, since, until, false)
}

// GetUsageDailyRangeHot aggregates UTC day rows in [since, until) from
// GatewayUsageDaily and GatewayActorUsageDaily using bounded staleness when
// configured.
func (s *Store) GetUsageDailyRangeHot(ctx context.Context, enterpriseID string, since, until time.Time) (UsageSummary, error) {
	return s.getUsageFromDaily(ctx, s.readTxn(readWeak), enterpriseID, since, until, false)
}

func (s *Store) getUsageFromDaily(ctx context.Context, ro *spanner.ReadOnlyTransaction, enterpriseID string, since, until time.Time, allTime bool) (UsageSummary, error) {
	now := s.now().UTC()
	out := UsageSummary{Until: now}
	params := map[string]any{"ent": enterpriseID}
	var sqlText string
	if allTime {
		sqlText = `SELECT 0 AS Kind, Day, Model, KeyId, '' AS ActorId, '' AS AuthType,
		             TotalRequests, AllowedRequests, DeniedRequests, ErrorRequests, UnpricedRequests,
		             InputTokens, OutputTokens, CachedTokens, CacheWriteTokens, TotalTokens, UsdMicros
		      FROM GatewayUsageDaily
		      WHERE EnterpriseId = @ent
		      UNION ALL
		      SELECT 1 AS Kind, Day, '' AS Model, '' AS KeyId, ActorId, AuthType,
		             TotalRequests, AllowedRequests, DeniedRequests, ErrorRequests, UnpricedRequests,
		             InputTokens, OutputTokens, CachedTokens, CacheWriteTokens, TotalTokens, UsdMicros
		      FROM GatewayActorUsageDaily
		      WHERE EnterpriseId = @ent`
	} else {
		if since.IsZero() {
			return UsageSummary{}, fmt.Errorf("%w: since is required for daily range usage", ErrInvalidRule)
		}
		sinceDay := WindowStart(since, PeriodDaily)
		var untilDay time.Time
		if until.IsZero() {
			untilDay = WindowStart(now, PeriodDaily).AddDate(0, 0, 1)
			out.Until = now
		} else {
			untilDay = WindowStart(until, PeriodDaily)
			out.Until = untilDay
		}
		if !sinceDay.Before(untilDay) {
			return UsageSummary{}, fmt.Errorf("%w: since must be before until", ErrInvalidRule)
		}
		out.Since = sinceDay
		params["since"] = sinceDay
		params["until"] = untilDay
		sqlText = `SELECT 0 AS Kind, Day, Model, KeyId, '' AS ActorId, '' AS AuthType,
		             TotalRequests, AllowedRequests, DeniedRequests, ErrorRequests, UnpricedRequests,
		             InputTokens, OutputTokens, CachedTokens, CacheWriteTokens, TotalTokens, UsdMicros
		      FROM GatewayUsageDaily
		      WHERE EnterpriseId = @ent AND Day >= @since AND Day < @until
		      UNION ALL
		      SELECT 1 AS Kind, Day, '' AS Model, '' AS KeyId, ActorId, AuthType,
		             TotalRequests, AllowedRequests, DeniedRequests, ErrorRequests, UnpricedRequests,
		             InputTokens, OutputTokens, CachedTokens, CacheWriteTokens, TotalTokens, UsdMicros
		      FROM GatewayActorUsageDaily
		      WHERE EnterpriseId = @ent AND Day >= @since AND Day < @until`
	}
	stmt := spanner.Statement{SQL: sqlText, Params: params}
	iter := ro.Query(ctx, stmt)
	defer iter.Stop()

	byModel := map[string]*ModelUsage{}
	byKey := map[string]*KeyUsage{}
	byActor := map[actorUsageKey]*ActorUsage{}

	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return UsageSummary{}, fmt.Errorf("gatewaystore: get usage daily: %w", err)
		}
		var (
			kind                            int64
			day                             time.Time
			model, keyID, actorID, authType string
			r                               dailyUsageRow
			cwTok                           spanner.NullInt64
		)
		if err := row.Columns(
			&kind, &day, &model, &keyID, &actorID, &authType,
			&r.total, &r.allowed, &r.denied, &r.errReq, &r.unpriced,
			&r.inTok, &r.outTok, &r.cTok, &cwTok, &r.totalTok, &r.usd,
		); err != nil {
			return UsageSummary{}, fmt.Errorf("gatewaystore: scan daily usage row: %w", err)
		}
		r.cwTok = cwTok.Int64
		if kind == 1 {
			ak := actorUsageKey{actorID: actorID, authType: authType}
			au := byActor[ak]
			if au == nil {
				au = &ActorUsage{ActorID: ak.actorID, AuthType: ak.authType}
				byActor[ak] = au
			}
			au.RequestCount += r.total
			au.InputTokens += r.inTok
			au.OutputTokens += r.outTok
			au.CachedTokens += r.cTok
			au.CacheWriteTokens += r.cwTok
			au.TotalTokens += r.totalTok
			au.USDMicros += r.usd
			au.UnpricedRequests += r.unpriced
			if r.unpriced > 0 {
				au.HasUnpriced = true
			}
			continue
		}

		day = day.UTC()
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
				mu = &ModelUsage{Model: model}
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
				ku = &KeyUsage{KeyID: keyID}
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

	out.ByModel = sortedModelUsage(byModel)
	out.ByKey = sortedKeyUsage(byKey)
	out.ByActor = sortedActorUsage(byActor)
	return out, nil
}

// GetEarliestUsageMonth returns the earliest recorded UTC rollup month
// ("YYYY-MM") across GatewayUsageDaily and GatewayActorUsageDaily using a
// strong read, or "" when no rows exist.
func (s *Store) GetEarliestUsageMonth(ctx context.Context, enterpriseID string) (string, error) {
	return s.getEarliestUsageMonth(ctx, s.readTxn(readStrong), enterpriseID)
}

// GetEarliestUsageMonthHot returns the earliest recorded UTC rollup month
// ("YYYY-MM") across GatewayUsageDaily and GatewayActorUsageDaily using bounded
// staleness when configured, or "" when no rows exist.
func (s *Store) GetEarliestUsageMonthHot(ctx context.Context, enterpriseID string) (string, error) {
	return s.getEarliestUsageMonth(ctx, s.readTxn(readWeak), enterpriseID)
}

func (s *Store) getEarliestUsageMonth(ctx context.Context, ro *spanner.ReadOnlyTransaction, enterpriseID string) (string, error) {
	stmt := spanner.Statement{
		SQL: `SELECT MIN(Day) FROM (
		        SELECT MIN(Day) AS Day FROM GatewayUsageDaily WHERE EnterpriseId = @ent
		        UNION ALL
		        SELECT MIN(Day) AS Day FROM GatewayActorUsageDaily WHERE EnterpriseId = @ent
		      )`,
		Params: map[string]any{"ent": enterpriseID},
	}
	iter := ro.Query(ctx, stmt)
	defer iter.Stop()
	row, err := iter.Next()
	if err == iterator.Done {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("gatewaystore: get earliest usage month: %w", err)
	}
	var minDay spanner.NullTime
	if err := row.Columns(&minDay); err != nil {
		return "", fmt.Errorf("gatewaystore: scan earliest usage month: %w", err)
	}
	if !minDay.Valid {
		return "", nil
	}
	return minDay.Time.UTC().Format("2006-01"), nil
}

// GetUsageSeries aggregates GatewayUsageDaily and/or GatewayActorUsageDaily
// rows into contiguous zero-filled UTC daily or monthly buckets using strong reads.
func (s *Store) GetUsageSeries(ctx context.Context, enterpriseID string, q UsageSeriesQuery) (UsageSeries, error) {
	return s.getUsageSeries(ctx, s.readTxn(readStrong), enterpriseID, q)
}

// GetUsageSeriesHot aggregates GatewayUsageDaily and/or GatewayActorUsageDaily
// rows into contiguous zero-filled UTC daily or monthly buckets, using bounded
// staleness when configured.
func (s *Store) GetUsageSeriesHot(ctx context.Context, enterpriseID string, q UsageSeriesQuery) (UsageSeries, error) {
	return s.getUsageSeries(ctx, s.readTxn(readWeak), enterpriseID, q)
}

func (s *Store) getUsageSeries(ctx context.Context, ro *spanner.ReadOnlyTransaction, enterpriseID string, q UsageSeriesQuery) (UsageSeries, error) {
	nq, err := NormalizeUsageSeriesQuery(q, s.now())
	if err != nil {
		return UsageSeries{}, err
	}
	params := map[string]any{
		"ent":   enterpriseID,
		"since": nq.Since,
		"until": nq.Until,
	}
	var sqlText string
	switch {
	case len(nq.ActorIDs) == 0:
		conds := []string{"EnterpriseId = @ent", "Day >= @since", "Day < @until"}
		if nq.Model != "" {
			conds = append(conds, "Model = @model")
			params["model"] = nq.Model
		}
		if len(nq.KeyIDs) > 0 {
			conds = append(conds, "KeyId IN UNNEST(@keyIDs)")
			params["keyIDs"] = nq.KeyIDs
		}
		sqlText = `SELECT Day, TotalRequests, AllowedRequests, DeniedRequests, ErrorRequests,
		                  UnpricedRequests, InputTokens, OutputTokens, CachedTokens, CacheWriteTokens, TotalTokens, UsdMicros
		           FROM GatewayUsageDaily
		           WHERE ` + strings.Join(conds, " AND ")
	case len(nq.KeyIDs) == 0:
		params["actorIDs"] = nq.ActorIDs
		sqlText = `SELECT Day, TotalRequests, AllowedRequests, DeniedRequests, ErrorRequests,
		                  UnpricedRequests, InputTokens, OutputTokens, CachedTokens, CacheWriteTokens, TotalTokens, UsdMicros
		           FROM GatewayActorUsageDaily
		           WHERE EnterpriseId = @ent AND Day >= @since AND Day < @until
		             AND LOWER(ActorId) IN UNNEST(@actorIDs)`
	default:
		params["keyIDs"] = nq.KeyIDs
		params["actorIDs"] = nq.ActorIDs
		sqlText = `SELECT Day, TotalRequests, AllowedRequests, DeniedRequests, ErrorRequests,
		                  UnpricedRequests, InputTokens, OutputTokens, CachedTokens, CacheWriteTokens, TotalTokens, UsdMicros
		           FROM GatewayUsageDaily
		           WHERE EnterpriseId = @ent AND Day >= @since AND Day < @until
		             AND KeyId IN UNNEST(@keyIDs)
		           UNION ALL
		           SELECT Day, TotalRequests, AllowedRequests, DeniedRequests, ErrorRequests,
		                  UnpricedRequests, InputTokens, OutputTokens, CachedTokens, CacheWriteTokens, TotalTokens, UsdMicros
		           FROM GatewayActorUsageDaily
		           WHERE EnterpriseId = @ent AND Day >= @since AND Day < @until
		             AND LOWER(ActorId) IN UNNEST(@actorIDs)`
	}
	stmt := spanner.Statement{SQL: sqlText, Params: params}
	iter := ro.Query(ctx, stmt)
	defer iter.Stop()

	period := PeriodDaily
	if nq.Granularity == GranularityMonthly {
		period = PeriodMonthly
	}
	byBucket := map[time.Time]UsageBucket{}
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return UsageSeries{}, fmt.Errorf("gatewaystore: get usage series: %w", err)
		}
		var (
			day   time.Time
			r     dailyUsageRow
			cwTok spanner.NullInt64
		)
		if err := row.Columns(
			&day,
			&r.total, &r.allowed, &r.denied, &r.errReq, &r.unpriced,
			&r.inTok, &r.outTok, &r.cTok, &cwTok, &r.totalTok, &r.usd,
		); err != nil {
			return UsageSeries{}, fmt.Errorf("gatewaystore: scan usage series row: %w", err)
		}
		r.cwTok = cwTok.Int64
		key := WindowStart(day.UTC(), period)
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
	return BuildUsageSeries(nq, byBucket), nil
}

// ReconcileUsageDays idempotently recomputes [SinceDay, UntilDay] UTC days from
// GatewayEvents and replaces mismatched GatewayUsageDaily rows.
func (s *Store) ReconcileUsageDays(ctx context.Context, opts ReconcileUsageOptions) (ReconcileUsageResult, error) {
	sinceDay, untilDay, err := NormalizeReconcileDays(opts.SinceDay, opts.UntilDay)
	if err != nil {
		return ReconcileUsageResult{}, err
	}
	res := ReconcileUsageResult{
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
			return ReconcileUsageResult{}, err
		}
	}
	res.Enterprises = len(ents)
	now := s.now()

	for _, ent := range ents {
		wantByDay, haveByDay, wantActorByDay, haveActorByDay, err := s.scanUsageRange(ctx, ent, sinceDay, untilDay)
		if err != nil {
			return ReconcileUsageResult{}, err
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
					return ReconcileUsageResult{}, err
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

func diffUsageDay(ent string, day time.Time, want map[dailyUsageKey]*dailyUsageRow, have map[dailyUsageKey]dailyUsageRow) (ReconcileUsageDayDiff, bool) {
	diff := ReconcileUsageDayDiff{EnterpriseID: ent, Day: day}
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
	ro := s.client.ReadOnlyTransaction().WithBeginTransactionOption(spanner.InlinedBeginTransaction)
	defer ro.Close()

	wantByDay := map[time.Time]map[dailyUsageKey]*dailyUsageRow{}
	wantActorByDay := map[time.Time]map[actorUsageKey]*dailyUsageRow{}
	evStmt := spanner.Statement{
		SQL: `SELECT OccurredAt, Outcome, Model, KeyId, ActorId, AuthType, InputTokens, OutputTokens, CachedTokens, CacheWriteTokens, UsdMicros, PricingStatus
		      FROM GatewayEvents
		      WHERE EnterpriseId = @ent
		        AND OccurredAt >= @since
		        AND OccurredAt < @until
		        AND NOT (Outcome = 'allow' AND STARTS_WITH(IFNULL(Reason, ''), @admission))`,
		Params: map[string]any{
			"ent":       ent,
			"since":     sinceDay,
			"until":     untilDay.AddDate(0, 0, 1),
			"admission": AdmissionReasonPrefix,
		},
	}
	evIter := ro.Query(ctx, evStmt)
	for {
		row, err := evIter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			evIter.Stop()
			return nil, nil, nil, nil, fmt.Errorf("gatewaystore: scan events for reconcile %s: %w", ent, err)
		}
		var (
			occurredAt                      time.Time
			outcome, pricingStatus          string
			model, keyID, actorID, authType spanner.NullString
			cwTok                           spanner.NullInt64
			ev                              Event
		)
		if err := row.Columns(&occurredAt, &outcome, &model, &keyID, &actorID, &authType, &ev.InputTokens, &ev.OutputTokens, &ev.CachedTokens, &cwTok, &ev.USDMicros, &pricingStatus); err != nil {
			evIter.Stop()
			return nil, nil, nil, nil, fmt.Errorf("gatewaystore: scan event row for reconcile %s: %w", ent, err)
		}
		ev.CacheWriteTokens = cwTok.Int64
		ev.Outcome = Outcome(outcome)
		ev.PricingStatus = PricingStatus(pricingStatus)
		day := WindowStart(occurredAt, PeriodDaily)
		dayMap := wantByDay[day]
		if dayMap == nil {
			dayMap = map[dailyUsageKey]*dailyUsageRow{}
			wantByDay[day] = dayMap
		}
		k := dailyUsageKey{model: model.StringVal, keyID: keyID.StringVal}
		acc := dayMap[k]
		if acc == nil {
			acc = &dailyUsageRow{}
			dayMap[k] = acc
		}
		addEventToDailyRow(acc, ev, false)

		if keyID.StringVal == "" && actorID.StringVal != "" {
			aDayMap := wantActorByDay[day]
			if aDayMap == nil {
				aDayMap = map[actorUsageKey]*dailyUsageRow{}
				wantActorByDay[day] = aDayMap
			}
			ak := actorUsageKey{actorID: actorID.StringVal, authType: authType.StringVal}
			aAcc := aDayMap[ak]
			if aAcc == nil {
				aAcc = &dailyUsageRow{}
				aDayMap[ak] = aAcc
			}
			addEventToDailyRow(aAcc, ev, false)
		}
	}
	evIter.Stop()

	haveByDay := map[time.Time]map[dailyUsageKey]dailyUsageRow{}
	duStmt := spanner.Statement{
		SQL: `SELECT Day, Model, KeyId, TotalRequests, AllowedRequests, DeniedRequests, ErrorRequests,
		             UnpricedRequests, InputTokens, OutputTokens, CachedTokens, CacheWriteTokens, TotalTokens, UsdMicros
		      FROM GatewayUsageDaily
		      WHERE EnterpriseId = @ent AND Day >= @since AND Day <= @until`,
		Params: map[string]any{
			"ent":   ent,
			"since": sinceDay,
			"until": untilDay,
		},
	}
	duIter := ro.Query(ctx, duStmt)
	for {
		row, err := duIter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			duIter.Stop()
			return nil, nil, nil, nil, fmt.Errorf("gatewaystore: scan daily usage for reconcile %s: %w", ent, err)
		}
		var (
			dayCol time.Time
			k      dailyUsageKey
			r      dailyUsageRow
			cwTok  spanner.NullInt64
		)
		if err := row.Columns(
			&dayCol, &k.model, &k.keyID,
			&r.total, &r.allowed, &r.denied, &r.errReq, &r.unpriced,
			&r.inTok, &r.outTok, &r.cTok, &cwTok, &r.totalTok, &r.usd,
		); err != nil {
			duIter.Stop()
			return nil, nil, nil, nil, fmt.Errorf("gatewaystore: scan daily usage row for reconcile %s: %w", ent, err)
		}
		r.cwTok = cwTok.Int64
		day := WindowStart(dayCol, PeriodDaily)
		dayMap := haveByDay[day]
		if dayMap == nil {
			dayMap = map[dailyUsageKey]dailyUsageRow{}
			haveByDay[day] = dayMap
		}
		dayMap[k] = r
	}
	duIter.Stop()

	haveActorByDay := map[time.Time]map[actorUsageKey]dailyUsageRow{}
	auStmt := spanner.Statement{
		SQL: `SELECT Day, ActorId, AuthType, TotalRequests, AllowedRequests, DeniedRequests, ErrorRequests,
		             UnpricedRequests, InputTokens, OutputTokens, CachedTokens, CacheWriteTokens, TotalTokens, UsdMicros
		      FROM GatewayActorUsageDaily
		      WHERE EnterpriseId = @ent AND Day >= @since AND Day <= @until`,
		Params: map[string]any{
			"ent":   ent,
			"since": sinceDay,
			"until": untilDay,
		},
	}
	auIter := ro.Query(ctx, auStmt)
	for {
		row, err := auIter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			auIter.Stop()
			return nil, nil, nil, nil, fmt.Errorf("gatewaystore: scan actor daily usage for reconcile %s: %w", ent, err)
		}
		var (
			dayCol time.Time
			ak     actorUsageKey
			r      dailyUsageRow
		)
		if err := row.Columns(
			&dayCol, &ak.actorID, &ak.authType,
			&r.total, &r.allowed, &r.denied, &r.errReq, &r.unpriced,
			&r.inTok, &r.outTok, &r.cTok, &r.cwTok, &r.totalTok, &r.usd,
		); err != nil {
			auIter.Stop()
			return nil, nil, nil, nil, fmt.Errorf("gatewaystore: scan actor daily usage row for reconcile %s: %w", ent, err)
		}
		day := WindowStart(dayCol, PeriodDaily)
		dayMap := haveActorByDay[day]
		if dayMap == nil {
			dayMap = map[actorUsageKey]dailyUsageRow{}
			haveActorByDay[day] = dayMap
		}
		dayMap[ak] = r
	}
	auIter.Stop()

	return wantByDay, haveByDay, wantActorByDay, haveActorByDay, nil
}

func (s *Store) listUsageEnterprises(ctx context.Context, sinceDay, untilDay time.Time) ([]string, error) {
	seen := map[string]struct{}{}
	evStmt := spanner.Statement{
		SQL: `SELECT DISTINCT EnterpriseId FROM GatewayEvents
		      WHERE OccurredAt >= @since AND OccurredAt < @until`,
		Params: map[string]any{
			"since": sinceDay,
			"until": untilDay.AddDate(0, 0, 1),
		},
	}
	evIter := s.client.Single().Query(ctx, evStmt)
	for {
		row, err := evIter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			evIter.Stop()
			return nil, fmt.Errorf("gatewaystore: list event enterprises: %w", err)
		}
		var ent string
		if err := row.Columns(&ent); err != nil {
			evIter.Stop()
			return nil, err
		}
		if ent != "" {
			seen[ent] = struct{}{}
		}
	}
	evIter.Stop()

	duStmt := spanner.Statement{
		SQL: `SELECT DISTINCT EnterpriseId FROM GatewayUsageDaily
		      WHERE Day >= @since AND Day <= @until`,
		Params: map[string]any{
			"since": sinceDay,
			"until": untilDay,
		},
	}
	duIter := s.client.Single().Query(ctx, duStmt)
	for {
		row, err := duIter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			duIter.Stop()
			return nil, fmt.Errorf("gatewaystore: list daily usage enterprises: %w", err)
		}
		var ent string
		if err := row.Columns(&ent); err != nil {
			duIter.Stop()
			return nil, err
		}
		if ent != "" {
			seen[ent] = struct{}{}
		}
	}
	duIter.Stop()

	auStmt := spanner.Statement{
		SQL: `SELECT DISTINCT EnterpriseId FROM GatewayActorUsageDaily
		      WHERE Day >= @since AND Day <= @until`,
		Params: map[string]any{
			"since": sinceDay,
			"until": untilDay,
		},
	}
	auIter := s.client.Single().Query(ctx, auStmt)
	for {
		row, err := auIter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			auIter.Stop()
			return nil, fmt.Errorf("gatewaystore: list actor daily usage enterprises: %w", err)
		}
		var ent string
		if err := row.Columns(&ent); err != nil {
			auIter.Stop()
			return nil, err
		}
		if ent != "" {
			seen[ent] = struct{}{}
		}
	}
	auIter.Stop()

	ents := make([]string, 0, len(seen))
	for ent := range seen {
		ents = append(ents, ent)
	}
	sort.Strings(ents)
	return ents, nil
}

func (s *Store) reconcileUsageDay(ctx context.Context, ent string, day, now time.Time) (ReconcileUsageDayDiff, bool, error) {
	var (
		diff    ReconcileUsageDayDiff
		changed bool
	)
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		diff = ReconcileUsageDayDiff{EnterpriseID: ent, Day: day}
		changed = false

		want := map[dailyUsageKey]*dailyUsageRow{}
		wantActor := map[actorUsageKey]*dailyUsageRow{}
		evStmt := spanner.Statement{
			SQL: `SELECT Outcome, Model, KeyId, ActorId, AuthType, InputTokens, OutputTokens, CachedTokens, CacheWriteTokens, UsdMicros, PricingStatus
			      FROM GatewayEvents
			      WHERE EnterpriseId = @ent
			        AND OccurredAt >= @since
			        AND OccurredAt < @until
			        AND NOT (Outcome = 'allow' AND STARTS_WITH(IFNULL(Reason, ''), @admission))`,
			Params: map[string]any{
				"ent":       ent,
				"since":     day,
				"until":     day.AddDate(0, 0, 1),
				"admission": AdmissionReasonPrefix,
			},
		}
		evIter := tx.Query(ctx, evStmt)
		for {
			row, err := evIter.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				evIter.Stop()
				return err
			}
			var (
				outcome, pricingStatus          string
				model, keyID, actorID, authType spanner.NullString
				cwTok                           spanner.NullInt64
				ev                              Event
			)
			if err := row.Columns(&outcome, &model, &keyID, &actorID, &authType, &ev.InputTokens, &ev.OutputTokens, &ev.CachedTokens, &cwTok, &ev.USDMicros, &pricingStatus); err != nil {
				evIter.Stop()
				return err
			}
			ev.CacheWriteTokens = cwTok.Int64
			ev.Outcome = Outcome(outcome)
			ev.PricingStatus = PricingStatus(pricingStatus)
			k := dailyUsageKey{model: model.StringVal, keyID: keyID.StringVal}
			acc := want[k]
			if acc == nil {
				acc = &dailyUsageRow{}
				want[k] = acc
			}
			addEventToDailyRow(acc, ev, false)
			if keyID.StringVal == "" && actorID.StringVal != "" {
				ak := actorUsageKey{actorID: actorID.StringVal, authType: authType.StringVal}
				aAcc := wantActor[ak]
				if aAcc == nil {
					aAcc = &dailyUsageRow{}
					wantActor[ak] = aAcc
				}
				addEventToDailyRow(aAcc, ev, false)
			}
		}
		evIter.Stop()

		have := map[dailyUsageKey]dailyUsageRow{}
		duStmt := spanner.Statement{
			SQL: `SELECT Model, KeyId, TotalRequests, AllowedRequests, DeniedRequests, ErrorRequests,
			             UnpricedRequests, InputTokens, OutputTokens, CachedTokens, CacheWriteTokens, TotalTokens, UsdMicros
			      FROM GatewayUsageDaily
			      WHERE EnterpriseId = @ent AND Day = @day`,
			Params: map[string]any{
				"ent": ent,
				"day": day,
			},
		}
		duIter := tx.Query(ctx, duStmt)
		for {
			row, err := duIter.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				duIter.Stop()
				return err
			}
			var (
				k     dailyUsageKey
				r     dailyUsageRow
				cwTok spanner.NullInt64
			)
			if err := row.Columns(
				&k.model, &k.keyID,
				&r.total, &r.allowed, &r.denied, &r.errReq, &r.unpriced,
				&r.inTok, &r.outTok, &r.cTok, &cwTok, &r.totalTok, &r.usd,
			); err != nil {
				duIter.Stop()
				return err
			}
			r.cwTok = cwTok.Int64
			have[k] = r
		}
		duIter.Stop()

		haveActor := map[actorUsageKey]dailyUsageRow{}
		auStmt := spanner.Statement{
			SQL: `SELECT ActorId, AuthType, TotalRequests, AllowedRequests, DeniedRequests, ErrorRequests,
			             UnpricedRequests, InputTokens, OutputTokens, CachedTokens, CacheWriteTokens, TotalTokens, UsdMicros
			      FROM GatewayActorUsageDaily
			      WHERE EnterpriseId = @ent AND Day = @day`,
			Params: map[string]any{
				"ent": ent,
				"day": day,
			},
		}
		auIter := tx.Query(ctx, auStmt)
		for {
			row, err := auIter.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				auIter.Stop()
				return err
			}
			var (
				ak actorUsageKey
				r  dailyUsageRow
			)
			if err := row.Columns(
				&ak.actorID, &ak.authType,
				&r.total, &r.allowed, &r.denied, &r.errReq, &r.unpriced,
				&r.inTok, &r.outTok, &r.cTok, &r.cwTok, &r.totalTok, &r.usd,
			); err != nil {
				auIter.Stop()
				return err
			}
			haveActor[ak] = r
		}
		auIter.Stop()

		var muts []*spanner.Mutation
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
				muts = append(muts, spanner.Delete("GatewayUsageDaily", spanner.Key{ent, day, k.model, k.keyID}))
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
				muts = append(muts, spanner.InsertOrUpdateMap("GatewayUsageDaily", map[string]any{
					"EnterpriseId":     ent,
					"Day":              day,
					"Model":            k.model,
					"KeyId":            k.keyID,
					"TotalRequests":    w.total,
					"AllowedRequests":  w.allowed,
					"DeniedRequests":   w.denied,
					"ErrorRequests":    w.errReq,
					"UnpricedRequests": w.unpriced,
					"InputTokens":      w.inTok,
					"OutputTokens":     w.outTok,
					"CachedTokens":     w.cTok,
					"CacheWriteTokens": w.cwTok,
					"TotalTokens":      w.totalTok,
					"UsdMicros":        w.usd,
					"UpdatedAt":        now,
				}))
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
			muts = append(muts, spanner.InsertOrUpdateMap("GatewayUsageDaily", map[string]any{
				"EnterpriseId":     ent,
				"Day":              day,
				"Model":            k.model,
				"KeyId":            k.keyID,
				"TotalRequests":    w.total,
				"AllowedRequests":  w.allowed,
				"DeniedRequests":   w.denied,
				"ErrorRequests":    w.errReq,
				"UnpricedRequests": w.unpriced,
				"InputTokens":      w.inTok,
				"OutputTokens":     w.outTok,
				"CachedTokens":     w.cTok,
				"CacheWriteTokens": w.cwTok,
				"TotalTokens":      w.totalTok,
				"UsdMicros":        w.usd,
				"UpdatedAt":        now,
			}))
		}

		for ak, cur := range haveActor {
			w, ok := wantActor[ak]
			if !ok {
				changed = true
				diff.ActorRowsDeleted++
				muts = append(muts, spanner.Delete("GatewayActorUsageDaily", spanner.Key{ent, day, ak.actorID, ak.authType}))
				continue
			}
			if cur != *w {
				changed = true
				diff.ActorRowsUpserted++
				muts = append(muts, spanner.InsertOrUpdateMap("GatewayActorUsageDaily", map[string]any{
					"EnterpriseId":     ent,
					"Day":              day,
					"ActorId":          ak.actorID,
					"AuthType":         ak.authType,
					"TotalRequests":    w.total,
					"AllowedRequests":  w.allowed,
					"DeniedRequests":   w.denied,
					"ErrorRequests":    w.errReq,
					"UnpricedRequests": w.unpriced,
					"InputTokens":      w.inTok,
					"OutputTokens":     w.outTok,
					"CachedTokens":     w.cTok,
					"CacheWriteTokens": w.cwTok,
					"TotalTokens":      w.totalTok,
					"UsdMicros":        w.usd,
					"UpdatedAt":        now,
				}))
			}
		}
		for ak, w := range wantActor {
			if _, ok := haveActor[ak]; ok {
				continue
			}
			changed = true
			diff.ActorRowsUpserted++
			muts = append(muts, spanner.InsertOrUpdateMap("GatewayActorUsageDaily", map[string]any{
				"EnterpriseId":     ent,
				"Day":              day,
				"ActorId":          ak.actorID,
				"AuthType":         ak.authType,
				"TotalRequests":    w.total,
				"AllowedRequests":  w.allowed,
				"DeniedRequests":   w.denied,
				"ErrorRequests":    w.errReq,
				"UnpricedRequests": w.unpriced,
				"InputTokens":      w.inTok,
				"OutputTokens":     w.outTok,
				"CachedTokens":     w.cTok,
				"CacheWriteTokens": w.cwTok,
				"TotalTokens":      w.totalTok,
				"UsdMicros":        w.usd,
				"UpdatedAt":        now,
			}))
		}
		if len(muts) == 0 {
			return nil
		}
		return tx.BufferWrite(muts)
	})
	if err != nil {
		return ReconcileUsageDayDiff{}, false, fmt.Errorf("gatewaystore: reconcile usage %s %s: %w", ent, day.Format("2006-01-02"), err)
	}
	return diff, changed, nil
}

// SweepExpiredEvents is a no-op on Cloud Spanner because GatewayEvents uses a
// native ROW DELETION POLICY on ExpiresAt.
func (s *Store) SweepExpiredEvents(context.Context, time.Time) (int64, error) {
	return 0, nil
}

// CreateToken inserts a new enterprise-scoped remote gateway token.
func (s *Store) CreateToken(ctx context.Context, tok GatewayToken) (GatewayToken, error) {
	if err := ValidateToken(tok); err != nil {
		return GatewayToken{}, err
	}
	now := s.now()
	if tok.CreatedAt.IsZero() {
		tok.CreatedAt = now
	} else {
		tok.CreatedAt = tok.CreatedAt.UTC().Truncate(time.Microsecond)
	}
	tok.TokenID = strings.TrimSpace(tok.TokenID)
	tok.Name = strings.TrimSpace(tok.Name)
	tok.TokenHash = strings.TrimSpace(tok.TokenHash)
	tok.Last4 = strings.TrimSpace(tok.Last4)
	tok.Kind = NormalizeTokenKind(tok.Kind)
	tok.CreatedBy = strings.TrimSpace(tok.CreatedBy)

	mut := spanner.InsertMap("GatewayTokens", map[string]any{
		"EnterpriseId": tok.EnterpriseID,
		"TokenId":      tok.TokenID,
		"Name":         tok.Name,
		"TokenHash":    tok.TokenHash,
		"Last4":        tok.Last4,
		"Kind":         tok.Kind,
		"CreatedBy":    nullString(tok.CreatedBy),
		"CreatedAt":    tok.CreatedAt,
		"LastUsedAt":   nullTime(tok.LastUsedAt),
		"RevokedAt":    nullTime(tok.RevokedAt),
	})
	if _, err := s.client.Apply(ctx, []*spanner.Mutation{mut}); err != nil {
		return GatewayToken{}, fmt.Errorf("gatewaystore: create token: %w", err)
	}
	return tok, nil
}

// ListTokens lists gateway tokens for enterpriseID newest first.
func (s *Store) ListTokens(ctx context.Context, enterpriseID string, includeRevoked bool) ([]GatewayToken, error) {
	stmt := spanner.Statement{
		SQL: `SELECT TokenId, Name, TokenHash, Last4, Kind, CreatedBy, CreatedAt, LastUsedAt, RevokedAt, LastSeenVersion
		      FROM GatewayTokens
		      WHERE EnterpriseId = @ent
		        AND (@include_revoked OR RevokedAt IS NULL)
		      ORDER BY CreatedAt DESC, TokenId ASC`,
		Params: map[string]any{
			"ent":             enterpriseID,
			"include_revoked": includeRevoked,
		},
	}
	iter := s.client.Single().Query(ctx, stmt)
	defer iter.Stop()

	var out []GatewayToken
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("gatewaystore: list tokens: %w", err)
		}
		var (
			tok                              GatewayToken
			kind, createdBy, lastSeenVersion spanner.NullString
			lastUsed, revoked                spanner.NullTime
		)
		if err := row.Columns(
			&tok.TokenID, &tok.Name, &tok.TokenHash, &tok.Last4,
			&kind, &createdBy, &tok.CreatedAt, &lastUsed, &revoked, &lastSeenVersion,
		); err != nil {
			return nil, fmt.Errorf("gatewaystore: scan token: %w", err)
		}
		tok.EnterpriseID = enterpriseID
		tok.Kind = NormalizeTokenKind(kind.StringVal)
		tok.CreatedBy = createdBy.StringVal
		tok.LastSeenVersion = lastSeenVersion.StringVal
		tok.CreatedAt = tok.CreatedAt.UTC()
		if lastUsed.Valid {
			tok.LastUsedAt = lastUsed.Time.UTC()
		}
		if revoked.Valid {
			tok.RevokedAt = revoked.Time.UTC()
		}
		out = append(out, tok)
	}
	return out, nil
}

// ListActiveTokenCountsHot returns active (non-revoked) gateway and OTLP sink
// token counts for enterpriseID using bounded staleness when configured.
func (s *Store) ListActiveTokenCountsHot(ctx context.Context, enterpriseID string) (gatewayCount, otlpCount int32, err error) {
	stmt := spanner.Statement{
		SQL: `SELECT COALESCE(Kind, ''), COUNT(*)
		      FROM GatewayTokens
		      WHERE EnterpriseId = @ent
		        AND RevokedAt IS NULL
		      GROUP BY COALESCE(Kind, '')`,
		Params: map[string]any{"ent": enterpriseID},
	}
	iter := s.readTxn(readWeak).Query(ctx, stmt)
	defer iter.Stop()
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return 0, 0, fmt.Errorf("gatewaystore: count active tokens by kind: %w", err)
		}
		var (
			kind string
			n    int64
		)
		if err := row.Columns(&kind, &n); err != nil {
			return 0, 0, fmt.Errorf("gatewaystore: scan active token count by kind: %w", err)
		}
		if NormalizeTokenKind(kind) == TokenKindOTLP {
			otlpCount += int32(n)
		} else {
			gatewayCount += int32(n)
		}
	}
	return gatewayCount, otlpCount, nil
}

// ListActiveTokenCountHot returns the number of active (non-revoked) gateway
// tokens for enterpriseID using bounded staleness when configured.
func (s *Store) ListActiveTokenCountHot(ctx context.Context, enterpriseID string) (int32, error) {
	stmt := spanner.Statement{
		SQL: `SELECT COUNT(*)
		      FROM GatewayTokens
		      WHERE EnterpriseId = @ent
		        AND RevokedAt IS NULL`,
		Params: map[string]any{"ent": enterpriseID},
	}
	iter := s.readTxn(readWeak).Query(ctx, stmt)
	defer iter.Stop()
	row, err := iter.Next()
	if err == iterator.Done {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("gatewaystore: count active tokens: %w", err)
	}
	var n int64
	if err := row.Columns(&n); err != nil {
		return 0, fmt.Errorf("gatewaystore: scan active token count: %w", err)
	}
	return int32(n), nil
}

// RevokeToken marks an active gateway token revoked. Returns false if missing
// or already revoked.
func (s *Store) RevokeToken(ctx context.Context, enterpriseID, tokenID string) (bool, error) {
	now := s.now()
	var revoked bool
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		row, err := tx.ReadRow(ctx, "GatewayTokens", spanner.Key{enterpriseID, tokenID}, []string{"RevokedAt"})
		if spanner.ErrCode(err) == codes.NotFound {
			revoked = false
			return nil
		}
		if err != nil {
			return err
		}
		var cur spanner.NullTime
		if err := row.Columns(&cur); err != nil {
			return err
		}
		if cur.Valid {
			revoked = false
			return nil
		}
		revoked = true
		return tx.BufferWrite([]*spanner.Mutation{
			spanner.UpdateMap("GatewayTokens", map[string]any{
				"EnterpriseId": enterpriseID,
				"TokenId":      tokenID,
				"RevokedAt":    now,
			}),
		})
	})
	if err != nil {
		return false, fmt.Errorf("gatewaystore: revoke token: %w", err)
	}
	return revoked, nil
}

// GetTokenByHash resolves a gateway token by its globally unique SHA-256 hash.
// When readMaxStaleness is configured, it performs a bounded-staleness read
// first and confirms ErrTokenNotFound strongly before returning not-found, so
// a newly created token is never falsely cached as refused.
func (s *Store) GetTokenByHash(ctx context.Context, tokenHash string) (GatewayToken, error) {
	tokenHash = strings.TrimSpace(tokenHash)
	if tokenHash == "" {
		return GatewayToken{}, ErrTokenNotFound
	}
	tok, err := s.getTokenByHash(ctx, readWeak, tokenHash)
	if err == ErrTokenNotFound && s.readMaxStaleness > 0 {
		return s.getTokenByHash(ctx, readStrong, tokenHash)
	}
	return tok, err
}

func (s *Store) getTokenByHash(ctx context.Context, m readMode, tokenHash string) (GatewayToken, error) {
	stmt := spanner.Statement{
		SQL: `SELECT EnterpriseId, TokenId, Name, TokenHash, Last4, Kind, CreatedBy, CreatedAt, LastUsedAt, RevokedAt
		      FROM GatewayTokens@{FORCE_INDEX=GatewayTokensByHash}
		      WHERE TokenHash = @hash
		      LIMIT 1`,
		Params: map[string]any{"hash": tokenHash},
	}
	iter := s.readTxn(m).Query(ctx, stmt)
	defer iter.Stop()

	row, err := iter.Next()
	if err == iterator.Done {
		return GatewayToken{}, ErrTokenNotFound
	}
	if err != nil {
		return GatewayToken{}, fmt.Errorf("gatewaystore: get token by hash: %w", err)
	}
	var (
		tok               GatewayToken
		kind, createdBy   spanner.NullString
		lastUsed, revoked spanner.NullTime
	)
	if err := row.Columns(
		&tok.EnterpriseID, &tok.TokenID, &tok.Name, &tok.TokenHash, &tok.Last4,
		&kind, &createdBy, &tok.CreatedAt, &lastUsed, &revoked,
	); err != nil {
		return GatewayToken{}, fmt.Errorf("gatewaystore: scan token by hash: %w", err)
	}
	tok.Kind = NormalizeTokenKind(kind.StringVal)
	tok.CreatedBy = createdBy.StringVal
	tok.CreatedAt = tok.CreatedAt.UTC()
	if lastUsed.Valid {
		tok.LastUsedAt = lastUsed.Time.UTC()
	}
	if revoked.Valid {
		tok.RevokedAt = revoked.Time.UTC()
	}
	return tok, nil
}

// TouchToken advances LastUsedAt for an enterprise's gateway token.
func (s *Store) TouchToken(ctx context.Context, enterpriseID, tokenID string, usedAt time.Time) error {
	if usedAt.IsZero() {
		usedAt = s.now()
	} else {
		usedAt = usedAt.UTC().Truncate(time.Microsecond)
	}
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		_, err := tx.ReadRow(ctx, "GatewayTokens", spanner.Key{enterpriseID, tokenID}, []string{"TokenId"})
		if spanner.ErrCode(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		return tx.BufferWrite([]*spanner.Mutation{
			spanner.UpdateMap("GatewayTokens", map[string]any{
				"EnterpriseId": enterpriseID,
				"TokenId":      tokenID,
				"LastUsedAt":   usedAt,
			}),
		})
	})
	if err != nil {
		return fmt.Errorf("gatewaystore: touch token: %w", err)
	}
	return nil
}

// SetTokenVersion updates LastSeenVersion for an enterprise's gateway token
// when version is non-empty and differs from the stored value.
func (s *Store) SetTokenVersion(ctx context.Context, enterpriseID, tokenID, version string) error {
	version = NormalizeGatewayVersion(version)
	if version == "" {
		return nil
	}
	_, err := s.client.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		row, err := tx.ReadRow(ctx, "GatewayTokens", spanner.Key{enterpriseID, tokenID}, []string{"LastSeenVersion"})
		if spanner.ErrCode(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		var cur spanner.NullString
		if err := row.Columns(&cur); err != nil {
			return err
		}
		if cur.Valid && cur.StringVal == version {
			return nil
		}
		return tx.BufferWrite([]*spanner.Mutation{
			spanner.UpdateMap("GatewayTokens", map[string]any{
				"EnterpriseId":    enterpriseID,
				"TokenId":         tokenID,
				"LastSeenVersion": version,
			}),
		})
	})
	if err != nil {
		return fmt.Errorf("gatewaystore: set token version: %w", err)
	}
	return nil
}

func sortedModelUsage(m map[string]*ModelUsage) []ModelUsage {
	out := make([]ModelUsage, 0, len(m))
	for _, v := range m {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].USDMicros != out[j].USDMicros {
			return out[i].USDMicros > out[j].USDMicros
		}
		if out[i].RequestCount != out[j].RequestCount {
			return out[i].RequestCount > out[j].RequestCount
		}
		return out[i].Model < out[j].Model
	})
	return out
}

func sortedKeyUsage(m map[string]*KeyUsage) []KeyUsage {
	out := make([]KeyUsage, 0, len(m))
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
		return out[i].KeyID < out[j].KeyID
	})
	return out
}

func sortedActorUsage(m map[actorUsageKey]*ActorUsage) []ActorUsage {
	out := make([]ActorUsage, 0, len(m))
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

func nullString(s string) spanner.NullString {
	if s == "" {
		return spanner.NullString{}
	}
	return spanner.NullString{StringVal: s, Valid: true}
}

func nullPositiveInt64(n int64) spanner.NullInt64 {
	if n <= 0 {
		return spanner.NullInt64{}
	}
	return spanner.NullInt64{Int64: n, Valid: true}
}

func nullTime(t time.Time) spanner.NullTime {
	if t.IsZero() {
		return spanner.NullTime{}
	}
	return spanner.NullTime{Time: t.UTC(), Valid: true}
}

func nonNilStrings(ss []string) []string {
	if ss == nil {
		return []string{}
	}
	return ss
}
