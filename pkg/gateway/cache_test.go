package gateway

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/token"
	"google.golang.org/grpc/metadata"
)

func TestDecoupledConfigAndUsageCache(t *testing.T) {
	now := time.Date(2026, 12, 20, 23, 59, 59, 0, time.UTC)
	var mu sync.Mutex
	curNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	setNow := func(next time.Time) {
		mu.Lock()
		now = next
		mu.Unlock()
	}

	st := newMemGatewayStore()
	st.policies["ent-1"] = []gatewaystore.Policy{{
		EnterpriseID: "ent-1",
		PolicyID:     "allow-all",
		Priority:     1,
		Enabled:      true,
		Effect:       gatewaystore.EffectAllow,
		Models:       []string{"*"},
	}}
	st.budgets["ent-1"] = []gatewaystore.BudgetWithUsage{{
		Budget: gatewaystore.Budget{
			EnterpriseID: "ent-1",
			BudgetID:     "b-daily",
			ScopeKind:    gatewaystore.ScopeEnterprise,
			Period:       gatewaystore.PeriodDaily,
			MaxTokens:    10000,
			Enabled:      true,
		},
	}}

	keys := &fakeKeys{byHash: map[string]*authstore.ResolvedAPIKey{
		token.HashAPIKey("jennah_sk_cache"): {
			KeyID:           "key-1",
			EnterpriseID:    "ent-1",
			CreatedByUserID: "u-1",
			Tier:            entitlements.TierPro,
		},
	}}

	srv, err := NewServer(Config{
		Policy:         PolicySet{DefaultEffect: EffectAllow},
		Keys:           keys,
		Roles:          keys,
		Store:          st,
		PolicyCacheTTL: 5 * time.Second,
		ConfigCacheTTL: 60 * time.Second,
		Now:            curNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	check := func() {
		t.Helper()
		req := makeCheckReq("POST", "/v1/chat/completions",
			map[string]string{"authorization": "Bearer jennah_sk_cache"},
			`{"model":"gpt-4o-mini","messages":[]}`)
		resp, err := srv.Check(context.Background(), req)
		if err != nil || !admitted(resp) {
			t.Fatalf("Check = (%v, %v), want allow", resp, err)
		}
	}

	check()
	if st.listCalls != 1 || st.budgetDefCalls != 1 || st.budgetUsageCalls != 1 {
		t.Fatalf("after first check: list=%d defs=%d usage=%d, want 1/1/1", st.listCalls, st.budgetDefCalls, st.budgetUsageCalls)
	}

	// Usage invalidation must NOT evict policies or budget definitions.
	srv.InvalidateEnterpriseUsage("ent-1")
	check()
	if st.listCalls != 1 || st.budgetDefCalls != 1 || st.budgetUsageCalls != 2 {
		t.Fatalf("after usage invalidation: list=%d defs=%d usage=%d, want 1/1/2", st.listCalls, st.budgetDefCalls, st.budgetUsageCalls)
	}

	// UTC day rollover forces a usage reload even within PolicyCacheTTL.
	setNow(time.Date(2026, 12, 21, 0, 0, 1, 0, time.UTC))
	check()
	if st.listCalls != 1 || st.budgetDefCalls != 1 || st.budgetUsageCalls != 3 {
		t.Fatalf("after UTC day rollover: list=%d defs=%d usage=%d, want 1/1/3", st.listCalls, st.budgetDefCalls, st.budgetUsageCalls)
	}

	// Config invalidation evicts policies and budget definitions only.
	srv.InvalidateEnterpriseConfig("ent-1")
	check()
	if st.listCalls != 2 || st.budgetDefCalls != 2 || st.budgetUsageCalls != 3 {
		t.Fatalf("after config invalidation: list=%d defs=%d usage=%d, want 2/2/3", st.listCalls, st.budgetDefCalls, st.budgetUsageCalls)
	}
}

func TestZeroEnabledBudgetsSkipsUsageReads(t *testing.T) {
	st := newMemGatewayStore()
	st.policies["ent-no-bgt"] = []gatewaystore.Policy{{
		EnterpriseID: "ent-no-bgt",
		PolicyID:     "allow-all",
		Priority:     1,
		Enabled:      true,
		Effect:       gatewaystore.EffectAllow,
		Models:       []string{"*"},
	}}
	// Disabled budget must not trigger a usage query.
	st.budgets["ent-no-bgt"] = []gatewaystore.BudgetWithUsage{{
		Budget: gatewaystore.Budget{
			EnterpriseID: "ent-no-bgt",
			BudgetID:     "b-disabled",
			ScopeKind:    gatewaystore.ScopeEnterprise,
			Period:       gatewaystore.PeriodDaily,
			MaxTokens:    100,
			Enabled:      false,
		},
	}}
	keys := &fakeKeys{byHash: map[string]*authstore.ResolvedAPIKey{
		token.HashAPIKey("jennah_sk_nobgt"): {
			KeyID:           "key-1",
			EnterpriseID:    "ent-no-bgt",
			CreatedByUserID: "u-1",
			Tier:            entitlements.TierPro,
		},
	}}
	srv, err := NewServer(Config{
		Policy: PolicySet{DefaultEffect: EffectAllow},
		Keys:   keys,
		Roles:  keys,
		Store:  st,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	for range 3 {
		req := makeCheckReq("POST", "/v1/chat/completions",
			map[string]string{"authorization": "Bearer jennah_sk_nobgt"},
			`{"model":"gpt-4o-mini","messages":[]}`)
		resp, err := srv.Check(context.Background(), req)
		if err != nil || !admitted(resp) {
			t.Fatalf("Check = (%v, %v), want allow", resp, err)
		}
	}
	if st.budgetUsageCalls != 0 {
		t.Fatalf("budgetUsageCalls = %d, want 0 when no budgets are enabled", st.budgetUsageCalls)
	}
}

func TestConfigCacheSingleflightAndInvalidationRace(t *testing.T) {
	t.Run("coalesces concurrent misses", func(t *testing.T) {
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		st := newMemGatewayStore()
		var once sync.Once
		st.onListPolicies = func() {
			once.Do(func() {
				entered <- struct{}{}
				<-release
			})
		}
		srv, err := NewServer(Config{
			Policy:         PolicySet{DefaultEffect: EffectAllow},
			Store:          st,
			ConfigCacheTTL: time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				if _, err := srv.loadEnterpriseConfig(context.Background(), "ent-sf"); err != nil {
					t.Errorf("loadEnterpriseConfig: %v", err)
				}
			})
		}
		<-entered
		time.Sleep(10 * time.Millisecond)
		close(release)
		wg.Wait()

		if st.listCalls != 1 {
			t.Fatalf("concurrent misses issued %d ListPolicies calls, want 1", st.listCalls)
		}
	})

	t.Run("invalidation during load does not cache stale entry", func(t *testing.T) {
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		st := newMemGatewayStore()
		var once sync.Once
		st.onListPolicies = func() {
			once.Do(func() {
				entered <- struct{}{}
				<-release
			})
		}
		srv, err := NewServer(Config{
			Policy:         PolicySet{DefaultEffect: EffectAllow},
			Store:          st,
			ConfigCacheTTL: time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()

		done := make(chan error, 1)
		go func() {
			_, err := srv.loadEnterpriseConfig(context.Background(), "ent-sf")
			done <- err
		}()
		<-entered
		srv.InvalidateEnterpriseConfig("ent-sf")
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("first loadEnterpriseConfig: %v", err)
		}

		// The stale in-flight result must not have been stored in configCache.
		if _, err := srv.loadEnterpriseConfig(context.Background(), "ent-sf"); err != nil {
			t.Fatalf("second loadEnterpriseConfig: %v", err)
		}
		if st.listCalls != 2 {
			t.Fatalf("after invalidation-during-load, listCalls = %d, want 2", st.listCalls)
		}
	})
}

func TestPriceSourceSingleflightAndInvalidationRace(t *testing.T) {
	t.Run("coalesces concurrent misses", func(t *testing.T) {
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		st := newMemGatewayStore()
		var once sync.Once
		st.onListPrices = func() {
			once.Do(func() {
				entered <- struct{}{}
				<-release
			})
		}
		ps := NewPriceSource(PriceSourceConfig{Store: st, CacheTTL: time.Minute})

		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				if _, err := ps.For(context.Background(), "ent-p"); err != nil {
					t.Errorf("For: %v", err)
				}
			})
		}
		<-entered
		time.Sleep(10 * time.Millisecond)
		close(release)
		wg.Wait()

		if st.priceCalls != 1 {
			t.Fatalf("concurrent price misses issued %d calls, want 1", st.priceCalls)
		}
	})

	t.Run("invalidation during load does not cache stale prices", func(t *testing.T) {
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		st := newMemGatewayStore()
		var once sync.Once
		st.onListPrices = func() {
			once.Do(func() {
				entered <- struct{}{}
				<-release
			})
		}
		ps := NewPriceSource(PriceSourceConfig{Store: st, CacheTTL: time.Minute})

		done := make(chan error, 1)
		go func() {
			_, err := ps.For(context.Background(), "ent-p")
			done <- err
		}()
		<-entered
		ps.Invalidate("ent-p")
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("first For: %v", err)
		}
		if _, err := ps.For(context.Background(), "ent-p"); err != nil {
			t.Fatalf("second For: %v", err)
		}
		if st.priceCalls != 2 {
			t.Fatalf("after invalidation-during-load, priceCalls = %d, want 2", st.priceCalls)
		}
	})
}

type blockingTokenStore struct {
	mu      sync.Mutex
	calls   atomic.Int64
	tok     gatewaystore.GatewayToken
	onFetch func()
}

func (b *blockingTokenStore) GetTokenByHash(_ context.Context, _ string) (gatewaystore.GatewayToken, error) {
	b.calls.Add(1)
	if b.onFetch != nil {
		b.onFetch()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tok, nil
}

func (b *blockingTokenStore) TouchToken(_ context.Context, _, _ string, _ time.Time) error {
	return nil
}

func TestGatewayAuthSingleflight(t *testing.T) {
	raw, hash, _, err := token.GenerateGatewayToken()
	if err != nil {
		t.Fatal(err)
	}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(HeaderGatewaySecret, raw))

	t.Run("coalesces concurrent misses", func(t *testing.T) {
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var once sync.Once
		store := &blockingTokenStore{
			tok: gatewaystore.GatewayToken{EnterpriseID: "ent-1", TokenID: "tok-1", TokenHash: hash},
			onFetch: func() {
				once.Do(func() {
					entered <- struct{}{}
					<-release
				})
			},
		}
		auth := NewGatewayAuthenticator(GatewayAuthConfig{
			RequireAuth:   true,
			Tokens:        store,
			TokenCacheTTL: time.Minute,
		})

		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				if _, err := auth.Authenticate(ctx); err != nil {
					t.Errorf("Authenticate: %v", err)
				}
			})
		}
		<-entered
		time.Sleep(10 * time.Millisecond)
		close(release)
		wg.Wait()

		if n := store.calls.Load(); n != 1 {
			t.Fatalf("concurrent token misses issued %d calls, want 1", n)
		}
	})

	t.Run("invalidation during load does not cache stale token", func(t *testing.T) {
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var once sync.Once
		store := &blockingTokenStore{
			tok: gatewaystore.GatewayToken{EnterpriseID: "ent-1", TokenID: "tok-1", TokenHash: hash},
			onFetch: func() {
				once.Do(func() {
					entered <- struct{}{}
					<-release
				})
			},
		}
		auth := NewGatewayAuthenticator(GatewayAuthConfig{
			RequireAuth:   true,
			Tokens:        store,
			TokenCacheTTL: time.Minute,
		})

		done := make(chan error, 1)
		go func() {
			_, err := auth.Authenticate(ctx)
			done <- err
		}()
		<-entered
		auth.InvalidateToken("ent-1", "tok-1")
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("first Authenticate: %v", err)
		}
		if _, err := auth.Authenticate(ctx); err != nil {
			t.Fatalf("second Authenticate: %v", err)
		}
		if n := store.calls.Load(); n != 2 {
			t.Fatalf("after invalidation-during-load, calls = %d, want 2", n)
		}
	})
}

func TestDatasetCapturerUsesCatalogCache(t *testing.T) {
	tbl := &dsstore.Table{LogicalName: CaptureTableName, Status: dsstore.SchemaReady}
	ev := gatewaystore.Event{EnterpriseID: "ent-1", EventID: "ev-1", CaptureDataset: "gw-ds", OccurredAt: time.Now().UTC()}

	t.Run("warm cache hit skips ListTablesStrong", func(t *testing.T) {
		ds := &fakeCaptureDS{
			placements:   map[string]*dsstore.Placement{"ent-1/gw-ds": {Database: "db1", CreatedAt: time.Now().UTC()}},
			cachedTables: map[string][]*dsstore.Table{"ent-1/gw-ds": {tbl}},
			fromCache:    true,
		}
		NewDatasetCapturer(ds, nil).Capture(context.Background(), ev, false, "", "")
		if ds.listCached != 1 || ds.listStrongCalls != 0 || len(ds.committed) != 1 {
			t.Fatalf("got listCached=%d listStrong=%d committed=%d, want 1/0/1", ds.listCached, ds.listStrongCalls, len(ds.committed))
		}
	})

	t.Run("cached catalog miss confirms once with ListTablesStrong", func(t *testing.T) {
		ds := &fakeCaptureDS{
			placements:   map[string]*dsstore.Placement{"ent-1/gw-ds": {Database: "db1", CreatedAt: time.Now().UTC()}},
			cachedTables: map[string][]*dsstore.Table{"ent-1/gw-ds": {}},
			tables:       map[string]*dsstore.Table{"ent-1/gw-ds/" + CaptureTableName: tbl},
			fromCache:    true,
		}
		NewDatasetCapturer(ds, nil).Capture(context.Background(), ev, false, "", "")
		if ds.listCached != 1 || ds.listStrongCalls != 1 || len(ds.committed) != 1 {
			t.Fatalf("got listCached=%d listStrong=%d committed=%d, want 1/1/1", ds.listCached, ds.listStrongCalls, len(ds.committed))
		}
	})

	t.Run("not-ready table is skipped", func(t *testing.T) {
		ds := &fakeCaptureDS{
			placements:   map[string]*dsstore.Placement{"ent-1/gw-ds": {Database: "db1", CreatedAt: time.Now().UTC()}},
			cachedTables: map[string][]*dsstore.Table{"ent-1/gw-ds": {{LogicalName: CaptureTableName, Status: "CREATING"}}},
			fromCache:    true,
		}
		NewDatasetCapturer(ds, nil).Capture(context.Background(), ev, false, "", "")
		if len(ds.committed) != 0 {
			t.Fatalf("expected 0 committed rows for non-ready table, got %d", len(ds.committed))
		}
	})
}

type hotMemGatewayStore struct {
	*memGatewayStore
	mu               sync.Mutex
	hotUsageCalls    int
	strongUsageCalls int
}

func (h *hotMemGatewayStore) ListPoliciesHot(ctx context.Context, enterpriseID string) ([]gatewaystore.Policy, error) {
	return h.ListPolicies(ctx, enterpriseID)
}

func (h *hotMemGatewayStore) ListBudgetDefsHot(ctx context.Context, enterpriseID string) ([]gatewaystore.Budget, error) {
	return h.ListBudgetDefs(ctx, enterpriseID)
}

func (h *hotMemGatewayStore) ListBudgetUsageHot(ctx context.Context, enterpriseID string, now time.Time) ([]gatewaystore.BudgetUsage, error) {
	h.mu.Lock()
	h.hotUsageCalls++
	h.mu.Unlock()
	return h.memGatewayStore.ListBudgetUsage(ctx, enterpriseID, now)
}

func (h *hotMemGatewayStore) ListBudgetUsage(ctx context.Context, enterpriseID string, now time.Time) ([]gatewaystore.BudgetUsage, error) {
	h.mu.Lock()
	h.strongUsageCalls++
	h.mu.Unlock()
	return h.memGatewayStore.ListBudgetUsage(ctx, enterpriseID, now)
}

func (h *hotMemGatewayStore) counts() (hot, strong int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.hotUsageCalls, h.strongUsageCalls
}

func TestHighWaterUsageForcesStrongReads(t *testing.T) {
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	base := newMemGatewayStore()
	st := &hotMemGatewayStore{memGatewayStore: base}
	st.budgets["ent-hw"] = []gatewaystore.BudgetWithUsage{{
		Budget: gatewaystore.Budget{
			EnterpriseID: "ent-hw",
			BudgetID:     "b-daily",
			ScopeKind:    gatewaystore.ScopeEnterprise,
			Period:       gatewaystore.PeriodDaily,
			MaxTokens:    1000,
			Enabled:      true,
		},
		Usage: gatewaystore.BudgetUsage{
			EnterpriseID: "ent-hw",
			ScopeKind:    gatewaystore.ScopeEnterprise,
			Period:       gatewaystore.PeriodDaily,
			TotalTokens:  500, // 50%, below 80% high-water
		},
	}}
	keys := &fakeKeys{byHash: map[string]*authstore.ResolvedAPIKey{
		token.HashAPIKey("jennah_sk_hw"): {
			KeyID:           "key-1",
			EnterpriseID:    "ent-hw",
			CreatedByUserID: "u-1",
			Tier:            entitlements.TierPro,
		},
	}}
	srv, err := NewServer(Config{
		Policy:               PolicySet{DefaultEffect: EffectAllow},
		Keys:                 keys,
		Roles:                keys,
		Store:                st,
		PolicyCacheTTL:       5 * time.Second,
		ConfigCacheTTL:       60 * time.Second,
		BudgetHighWaterRatio: 0.8,
		Now:                  func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	check := func() {
		t.Helper()
		req := makeCheckReq("POST", "/v1/chat/completions",
			map[string]string{"authorization": "Bearer jennah_sk_hw"},
			`{"model":"gpt-4o-mini","messages":[]}`)
		resp, err := srv.Check(context.Background(), req)
		if err != nil || !admitted(resp) {
			t.Fatalf("Check = (%v, %v), want allow", resp, err)
		}
	}

	// Below high-water uses ListBudgetUsageHot.
	check()
	if hot, strong := st.counts(); hot != 1 || strong != 0 {
		t.Fatalf("below high-water: got hot=%d strong=%d, want 1/0", hot, strong)
	}

	// InvalidateEnterpriseUsageStrong forces exactly one strong read even below threshold,
	// without evicting configCache.
	srv.InvalidateEnterpriseUsageStrong("ent-hw")
	check()
	if hot, strong := st.counts(); hot != 1 || strong != 1 {
		t.Fatalf("after strong invalidation: got hot=%d strong=%d, want 1/1", hot, strong)
	}
	if base.listCalls != 1 || base.budgetDefCalls != 1 {
		t.Fatalf("config cache should stay warm: list=%d defs=%d, want 1/1", base.listCalls, base.budgetDefCalls)
	}

	// Still below high-water after reload, so the next normal reload returns to hot read.
	srv.InvalidateEnterpriseUsage("ent-hw")
	check()
	if hot, strong := st.counts(); hot != 2 || strong != 1 {
		t.Fatalf("next reload below high-water: got hot=%d strong=%d, want 2/1", hot, strong)
	}

	// Raise usage to 80% (high-water) and reload once: marks enterprise high-water.
	base.budgets["ent-hw"][0].Usage.TotalTokens = 800
	srv.InvalidateEnterpriseUsage("ent-hw")
	check()
	if hot, strong := st.counts(); hot != 3 || strong != 1 {
		t.Fatalf("loading 80%% usage: got hot=%d strong=%d, want 3/1", hot, strong)
	}

	// Subsequent reload while at/above high-water must use strong ListBudgetUsage.
	srv.InvalidateEnterpriseUsage("ent-hw")
	check()
	if hot, strong := st.counts(); hot != 3 || strong != 2 {
		t.Fatalf("reload at high-water: got hot=%d strong=%d, want 3/2", hot, strong)
	}

	// Dropping below threshold (for example, after raising cap) returns to hot reads.
	base.budgets["ent-hw"][0].Budget.MaxTokens = 5000
	srv.InvalidateEnterpriseConfig("ent-hw")
	srv.InvalidateEnterpriseUsage("ent-hw")
	check()
	if hot, strong := st.counts(); hot != 3 || strong != 3 {
		t.Fatalf("reload right after cap raised (still high-water): got hot=%d strong=%d, want 3/3", hot, strong)
	}
	srv.InvalidateEnterpriseUsage("ent-hw")
	check()
	if hot, strong := st.counts(); hot != 4 || strong != 3 {
		t.Fatalf("reload after clearing high-water: got hot=%d strong=%d, want 4/3", hot, strong)
	}
}
