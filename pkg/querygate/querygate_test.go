package querygate

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/internal/spannertest"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/google/uuid"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type memStore struct {
	mu     sync.Mutex
	totals map[string]int64
	fail   bool
	adds   int
}

func (m *memStore) Add(_ context.Context, ent string, day time.Time, delta int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.adds++
	if m.fail {
		return 0, errors.New("control plane unreachable")
	}
	k := ent + "/" + day.Format("2006-01-02")
	m.totals[k] += delta
	return m.totals[k], nil
}

func caller(tier entitlements.Tier, ent string) context.Context {
	ctx := authctx.With(context.Background(), &authctx.Identity{EnterpriseID: ent, Tier: string(tier)})
	st, _ := entitlements.NewState(tier, time.Time{})
	return entitlements.With(ctx, &st)
}

// A fixed clock that the test advances, so the token bucket sees no real time pass.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// 50 queries in one instant from a Free enterprise: the burst of 20 is admitted,
// the rest refused with QUERY_RATE_LIMITED and a retry delay; a refused query
// spends no daily allowance.
func TestRateLimitsFreeBursts(t *testing.T) {
	clk := &clock{t: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC)}
	st := &memStore{totals: map[string]int64{}}
	g := New(st, clk.now)
	ctx := caller(entitlements.TierFree, "ent-rate")

	admitted, refused := 0, 0
	for i := 0; i < 50; i++ {
		err := g.Admit(ctx, 1)
		if err == nil {
			admitted++
			continue
		}
		refused++
		s := status.Convert(err)
		if s.Code() != codes.ResourceExhausted {
			t.Fatalf("rate refusal code = %v", s.Code())
		}
		var info *errdetails.ErrorInfo
		var retry *errdetails.RetryInfo
		for _, d := range s.Details() {
			switch v := d.(type) {
			case *errdetails.ErrorInfo:
				info = v
			case *errdetails.RetryInfo:
				retry = v
			}
		}
		if info == nil || info.Reason != ReasonQueryRateLimited || info.Metadata[entitlements.MetadataTier] != "free" {
			t.Fatalf("rate refusal ErrorInfo = %+v", info)
		}
		if retry == nil || retry.GetRetryDelay().AsDuration() <= 0 {
			t.Fatalf("rate refusal carries no retry delay: %+v", retry)
		}
	}
	if admitted != 20 || refused != 30 {
		t.Fatalf("admitted %d refused %d, want the burst of 20 admitted and 30 refused", admitted, refused)
	}
	g.Flush(context.Background())
	if got := st.totals["ent-rate/2026-09-29"]; got != 20 {
		t.Fatalf("daily count = %d, want 20 (refused queries spend nothing)", got)
	}
	// A second later, the sustained rate of 5 has refilled 5 tokens.
	clk.add(time.Second)
	for i := 0; i < 5; i++ {
		if err := g.Admit(ctx, 1); err != nil {
			t.Fatalf("after a second, query %d refused: %v", i, err)
		}
	}
}

// A paid tier's limits are unlimited, so it never touches a bucket or a count.
func TestPaidTierIsNotLimited(t *testing.T) {
	st := &memStore{totals: map[string]int64{}}
	g := New(st, nil)
	ctx := caller(entitlements.TierPro, "ent-pro")
	for i := 0; i < 500; i++ {
		if err := g.Admit(ctx, 1); err != nil {
			t.Fatalf("pro query %d refused: %v", i, err)
		}
	}
	if len(g.buckets) != 0 || len(g.counts) != 0 {
		t.Fatalf("a pro caller created %d bucket(s) and %d count(s), want none", len(g.buckets), len(g.counts))
	}
	g.Flush(context.Background())
	if st.adds != 0 {
		t.Fatalf("a pro caller caused %d store write(s)", st.adds)
	}
}

// The trial's limits are report-only: over them it is admitted (and logged).
func TestTrialLimitsAreReportOnly(t *testing.T) {
	clk := &clock{t: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC)}
	st := &memStore{totals: map[string]int64{"ent-trial/2026-09-29": 20000}}
	g := New(st, clk.now)
	ctx := caller(entitlements.TierTrial, "ent-trial")
	_ = g.Admit(ctx, 1)
	g.Flush(context.Background())
	for i := 0; i < 100; i++ {
		if err := g.Admit(ctx, 1); err != nil {
			t.Fatalf("trial query %d refused while the limits are report-only: %v", i, err)
		}
	}
}

// Internal (formation recall) work is never limited, and nothing outside the
// package can produce the mark.
func TestInternalIsExempt(t *testing.T) {
	st := &memStore{totals: map[string]int64{}}
	clk := &clock{t: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC)}
	g := New(st, clk.now)
	ctx := caller(entitlements.TierFree, "ent-int")
	for i := 0; i < 20; i++ {
		_ = g.Admit(ctx, 1)
	}
	if err := g.Admit(ctx, 1); err == nil {
		t.Fatal("precondition: the bucket must be empty")
	}
	if err := g.Admit(Internal(ctx), 1); err != nil {
		t.Fatalf("internal work was limited: %v", err)
	}
	if IsInternal(ctx) {
		t.Fatal("a caller context must not read as internal")
	}
	type fakeKey struct{}
	if IsInternal(context.WithValue(ctx, fakeKey{}, true)) {
		t.Fatal("a look-alike key must not read as internal")
	}
}

// A day's allowance resets at UTC midnight.
func TestDailyCeilingResetsAtUTCMidnight(t *testing.T) {
	clk := &clock{t: time.Date(2026, 9, 29, 23, 59, 0, 0, time.UTC)}
	st := &memStore{totals: map[string]int64{"ent-day/2026-09-29": 1000}}
	g := New(st, clk.now)
	ctx := caller(entitlements.TierFree, "ent-day")
	_ = g.Admit(ctx, 1)
	g.Flush(context.Background())
	err := g.Admit(ctx, 1)
	if s := status.Convert(err); s.Code() != codes.ResourceExhausted || !strings.Contains(s.Message(), "resets at the next UTC midnight") {
		t.Fatalf("at the ceiling = %v, want the daily refusal", err)
	}
	clk.add(2 * time.Minute)
	if err := g.Admit(ctx, 1); err != nil {
		t.Fatalf("after UTC midnight: %v", err)
	}
}

// While flushes fail, a node limits on its own count: it admits at most one
// ceiling's worth, never unboundedly.
func TestFailedFlushesLimitOnTheLocalCount(t *testing.T) {
	clk := &clock{t: time.Date(2026, 9, 29, 12, 0, 0, 0, time.UTC)}
	st := &memStore{totals: map[string]int64{}, fail: true}
	g := New(st, clk.now)
	ctx := caller(entitlements.TierFree, "ent-fail")
	admitted := 0
	for i := 0; i < 1200; i++ {
		clk.add(time.Second) // keep the bucket full, so only the daily count decides
		for j := 0; j < 1; j++ {
			if g.Admit(ctx, 1) == nil {
				admitted++
			}
		}
		if i%5 == 0 {
			g.Flush(context.Background())
		}
	}
	if admitted != 1000 {
		t.Fatalf("with every flush failing, the node admitted %d, want exactly its own ceiling of 1000", admitted)
	}
}

// Emulator: two gates (two nodes) over the one real table refuse once the
// combined count reaches the ceiling, within the per-node overshoot, and the
// table's DDL applies twice without change.
func TestEmulatorTwoNodesShareTheDailyCount(t *testing.T) {
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping emulator test")
	}
	db := os.Getenv("TEST_SPANNER_DB")
	if db == "" {
		t.Skip("TEST_SPANNER_DB not set; skipping emulator test")
	}
	ctx := context.Background()
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if err := spannertest.ApplyDDL(ctx, admin, db, ControlPlaneDDL); err != nil {
		t.Fatalf("apply DDL: %v", err)
	}
	// Sent again directly, not through spannertest: that a second migrate is a
	// no-op is part of what this checks.
	op, err := admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: db, Statements: ControlPlaneDDL})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("apply DDL (second pass): %v", err)
	}
	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()

	clk := &clock{t: time.Now().UTC()}
	store := SpannerStore{Client: sc}
	a, b := New(store, clk.now), New(store, clk.now)
	ent := "ent-" + uuid.NewString()[:8]
	ctx2 := caller(entitlements.TierFree, ent)

	admitted := 0
	for round := 0; round < 400 && admitted < 1200; round++ {
		clk.add(time.Second)
		for _, g := range []*Gate{a, b} {
			for i := 0; i < 5; i++ {
				if g.Admit(ctx2, 1) == nil {
					admitted++
				}
			}
			g.Flush(ctx)
		}
	}
	if admitted < 1000 || admitted > 1000+2*45 {
		t.Fatalf("two nodes admitted %d, want the shared ceiling of 1000 within 45 per node", admitted)
	}
	total, err := store.Add(ctx, ent, clk.now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != int64(admitted) {
		t.Fatalf("stored total %d, admitted %d: every admitted query must be counted once", total, admitted)
	}
	// Both nodes now refuse.
	for _, g := range []*Gate{a, b} {
		if err := g.Admit(ctx2, 1); status.Code(err) != codes.ResourceExhausted {
			t.Fatalf("a node admitted past the shared ceiling: %v", err)
		}
	}
}

// Emulator: the write gate's table exists after migrate and counts separately from
// the query table (add-free-cost-bounds task 2.2).
func TestEmulatorWriteCountsAreSeparate(t *testing.T) {
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping emulator test")
	}
	db := os.Getenv("TEST_SPANNER_DB")
	if db == "" {
		t.Skip("TEST_SPANNER_DB not set; skipping emulator test")
	}
	ctx := context.Background()
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if err := spannertest.ApplyDDL(ctx, admin, db, ControlPlaneDDL); err != nil {
		t.Fatalf("apply DDL: %v", err)
	}
	// Sent again directly, not through spannertest: that a second migrate is a
	// no-op is part of what this checks.
	op, err := admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: db, Statements: ControlPlaneDDL})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("apply DDL (second pass): %v", err)
	}
	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()

	ent := "ent-" + uuid.NewString()[:8]
	day := time.Now().UTC()
	writes := SpannerStore{Client: sc, Table: WriteCountsTable}
	queries := SpannerStore{Client: sc}
	if got, err := writes.Add(ctx, ent, day, 60); err != nil || got != 60 {
		t.Fatalf("write count add = %d, %v; want 60", got, err)
	}
	if got, err := queries.Add(ctx, ent, day, 0); err != nil || got != 0 {
		t.Fatalf("query count after a write add = %d, %v; want 0 (separate tables)", got, err)
	}
}

func writeCaller(ent string) context.Context { return caller(entitlements.TierFree, ent) }

// A write whose items would pass the day's allowance is refused whole, names the
// count it would reach, and spends nothing; one that fits is admitted and counted
// by item (add-free-cost-bounds task 2.3).
func TestWeightedAdmissionFitsWhole(t *testing.T) {
	clk := &clock{t: time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)}
	st := &memStore{totals: map[string]int64{}}
	g := NewGate(WriteSpec, st, clk.now)
	ctx := writeCaller("ent-weight")

	for i := 0; i < 19; i++ { // 19 x 50 = 950, spaced past the rate limit
		clk.add(time.Second)
		if err := g.Admit(ctx, 50); err != nil {
			t.Fatalf("write %d refused: %v", i+1, err)
		}
	}
	clk.add(time.Second)
	err := g.Admit(ctx, 60)
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("950 + 60 = %v, want ResourceExhausted", err)
	}
	msg := status.Convert(err).Message()
	if !strings.Contains(msg, "1000") || !strings.Contains(msg, "1010") || !strings.Contains(msg, "UTC midnight") {
		t.Fatalf("refusal %q must state the allowance, the count it would reach, and the reset", msg)
	}
	clk.add(time.Second)
	if err := g.Admit(ctx, 50); err != nil {
		t.Fatalf("950 + 50 refused after a refused 60: %v (a refusal must spend nothing)", err)
	}
	clk.add(time.Second)
	if err := g.Admit(ctx, 1); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("1001st item = %v, want refused", err)
	}
	g.Flush(context.Background())
	if got := st.totals["ent-weight/2026-10-02"]; got != 1000 {
		t.Fatalf("stored count = %d, want exactly the 1000 admitted items", got)
	}
}

// Weight 0 checks the rate only: it never spends or is refused by the daily count.
func TestWeightZeroIsRateOnly(t *testing.T) {
	clk := &clock{t: time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)}
	st := &memStore{totals: map[string]int64{}}
	g := New(st, clk.now)
	ctx := caller(entitlements.TierFree, "ent-inspect")
	for i := 0; i < 1000; i++ {
		clk.add(time.Second)
		if err := g.Admit(ctx, 1); err != nil {
			t.Fatalf("query %d refused: %v", i+1, err)
		}
	}
	clk.add(time.Second)
	if err := g.Admit(ctx, 1); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("1001st query = %v, want refused", err)
	}
	if err := g.Admit(ctx, 0); err != nil {
		t.Fatalf("an inspection read at the daily ceiling was refused: %v", err)
	}
}

// The write gate's rate refusal carries its own reason, not the query gate's.
func TestWriteRateRefusalReason(t *testing.T) {
	clk := &clock{t: time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)}
	g := NewGate(WriteSpec, &memStore{totals: map[string]int64{}}, clk.now)
	ctx := writeCaller("ent-wrate")
	refused := 0
	for i := 0; i < 30; i++ {
		err := g.Admit(ctx, 1)
		if err == nil {
			continue
		}
		refused++
		for _, d := range status.Convert(err).Details() {
			if info, ok := d.(*errdetails.ErrorInfo); ok && info.Reason != ReasonMemoryWriteRateLimited {
				t.Fatalf("reason = %q, want %q", info.Reason, ReasonMemoryWriteRateLimited)
			}
		}
	}
	if refused != 20 {
		t.Fatalf("30 writes in one instant: %d refused, want 20 past the burst of 10", refused)
	}
}

// The prod finding (add-free-cost-bounds rollout 7.4), reproduced: node A last read
// a partial total of 11 while node B took the day to 21. A heavy write reaching A
// after its view went stale re-reads the total and is refused, instead of being
// admitted against 11. A light write does not read; a fresh view does not re-read.
func TestHeavyWriteRereadsAStaleView(t *testing.T) {
	clk := &clock{t: time.Date(2026, 10, 4, 13, 2, 18, 0, time.UTC)}
	st := &memStore{totals: map[string]int64{}}
	a, b := NewGate(WriteSpec, st, clk.now), NewGate(WriteSpec, st, clk.now)
	ctx := writeCaller("ent-stale")

	for i := 0; i < 10; i++ {
		_ = a.Admit(ctx, 1)
	}
	_ = a.Admit(ctx, 1) // 11th: past A's burst, refused by the rate
	a.Flush(context.Background())
	for i := 0; i < 10; i++ {
		_ = b.Admit(ctx, 1)
	}
	b.Flush(context.Background())
	if got := st.totals["ent-stale/2026-10-04"]; got != 20 {
		t.Fatalf("precondition: stored total = %d, want 20", got)
	}

	// A light write on A decides from memory: no store read.
	clk.add(time.Minute)
	reads := st.adds
	if err := a.Admit(ctx, 9); err != nil {
		t.Fatalf("a 9-item write: %v", err)
	}
	if st.adds != reads {
		t.Fatalf("a 9-item write read the store (%d reads), want none", st.adds-reads)
	}
	a.Flush(context.Background()) // A now knows 29

	// B has not re-read since 20; a minute later a heavy write reaches it.
	clk.add(time.Minute)
	err := b.Admit(ctx, 980)
	if status.Code(err) != codes.ResourceExhausted || !strings.Contains(status.Convert(err).Message(), "1009 (29 used") {
		t.Fatalf("980 items on a stale node = %v, want refused against the re-read 29", err)
	}
	// The same node, now fresh, does not re-read for the next heavy write.
	reads = st.adds
	if err := b.Admit(ctx, 971); err != nil {
		t.Fatalf("971 items fitting the fresh total of 29: %v", err)
	}
	if st.adds != reads {
		t.Fatalf("a heavy write on a fresh view read the store again")
	}
}

// Queries never re-read: QuerySpec has no FreshAbove.
func TestQueriesNeverReread(t *testing.T) {
	clk := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	st := &memStore{totals: map[string]int64{}}
	g := New(st, clk.now)
	ctx := caller(entitlements.TierFree, "ent-q")
	_ = g.Admit(ctx, 1)
	g.Flush(context.Background())
	clk.add(time.Hour)
	reads := st.adds
	_ = g.Admit(ctx, 1)
	if st.adds != reads {
		t.Fatal("a query re-read the store")
	}
}
