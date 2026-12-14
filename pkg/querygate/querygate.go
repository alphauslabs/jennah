// Package querygate is the query admission gate (add-free-tier, design D6b). It
// bounds a tier's memory and data queries two ways, both keyed by enterprise:
//
//   - A token bucket per enterprise on each serving node, for bursts. Deliberately
//     per node: coordinating it would put a shared write on every query, and the
//     daily count is what bounds cost.
//   - A daily count per enterprise shared across the fleet. Each node keeps the
//     fleet total it last read plus a local delta, and a flusher applies the delta to
//     one control-plane row per (enterprise, UTC day) every few seconds. Admission
//     reads only memory, so an admitted query never waits on the database.
//
// Both limits resolve from the caller's entitlements and decide through the
// report-only machinery (entitlements.EnforcedFor), so they refuse only for a tier
// enforced from introduction (Free) until they are flipped.
//
// A formation's own recall is exempt: the formation marks the context it hands
// cognition with Internal, whose key is an unexported type no request can set.
//
// The same mechanism bounds memory WRITES (add-free-cost-bounds, design D3): a
// Gate is built from a Spec naming its limits, its entitlement fields and its
// refusal wording, and admits a request of a given WEIGHT (one query, or the items
// one write carries). QuerySpec and WriteSpec are the two instances; each counts
// into its own table, so the two allowances never share a row.
package querygate

import (
	"container/list"
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/golang/glog"
	"golang.org/x/time/rate"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

// ReasonQueryRateLimited is the ErrorInfo.Reason for a query refused by the rate
// limit. A daily refusal carries no reason of its own: it is a ceiling refusal,
// shaped like every other counted ceiling's.
const ReasonQueryRateLimited = "QUERY_RATE_LIMITED"

// ReasonMemoryWriteRateLimited is the ErrorInfo.Reason for a memory write refused
// by the write gate's rate limit.
const ReasonMemoryWriteRateLimited = "MEMORY_WRITE_RATE_LIMITED"

// Spec is what distinguishes one admission gate from another: the limits it
// decides through, the entitlement fields it reads, and how it words a refusal.
type Spec struct {
	// Name prefixes the gate's own log lines.
	Name string
	// RateLimit and DayLimit are the report-only switch entries the two checks
	// decide through.
	RateLimit, DayLimit entitlements.Limit
	// Limits reads the per-node rate and burst and the daily ceiling from the
	// caller's entitlements. A non-positive value (Unlimited) means unbounded.
	Limits func(e entitlements.Entitlements) (rate, burst, perDay int64)
	// RateReason and RateMessage word a rate refusal.
	RateReason, RateMessage string
	// DayMessage words a daily refusal. used is the count before this request and
	// reaching what this request would bring it to.
	DayMessage func(max, used, reaching int64) string
	// FreshAbove, when positive, is the weight above which a request is decided
	// against a fleet total read no longer than one flush interval earlier: a heavier
	// request on a node whose view is older first re-reads the total (one store read,
	// outside the gate's lock). Zero means never. A node refreshes its view only when
	// it flushes its OWN delta, so an idle node's view can be arbitrarily stale; for a
	// weight-1 query that costs at most one interval of its rate, but one heavy write
	// could carry a whole allowance past the ceiling (add-free-cost-bounds rollout 7.4:
	// a 980-item commit admitted at 21 used). With this, a node can admit past the
	// ceiling at most its burst plus one interval of its rate, each request no heavier
	// than FreshAbove.
	FreshAbove int64
}

// QuerySpec is the query gate (add-free-tier, design D6b). A query weighs 1, an
// inspection read 0 (rate only).
var QuerySpec = Spec{
	Name:      "querygate",
	RateLimit: entitlements.LimitQueryRate,
	DayLimit:  entitlements.LimitQueriesPerDay,
	Limits: func(e entitlements.Entitlements) (int64, int64, int64) {
		return e.QueryRatePerSecond, e.QueryBurst, e.MaxQueriesPerDay
	},
	RateReason:  ReasonQueryRateLimited,
	RateMessage: "Too many queries per second for your plan. Retry shortly.",
	DayMessage: func(max, used, _ int64) string {
		return fmt.Sprintf("Your plan allows %d memory and data queries per UTC day and you have used %d. The allowance resets at the next UTC midnight.",
			max, used)
	},
}

// WriteSpec is the memory write gate (add-free-cost-bounds, design D3). A write
// weighs the items it carries, and is admitted only if all of them fit.
var WriteSpec = Spec{
	Name:      "writegate",
	RateLimit: entitlements.LimitMemoryWriteRate,
	DayLimit:  entitlements.LimitMemoryWritesPerDay,
	Limits: func(e entitlements.Entitlements) (int64, int64, int64) {
		return e.MemoryWriteRatePerSecond, e.MemoryWriteBurst, e.MaxMemoryWritesPerDay
	},
	RateReason:  ReasonMemoryWriteRateLimited,
	RateMessage: "Too many memory writes per second for your plan. Retry shortly.",
	// The real code reviewer's largest commit was 9 items (rollout, pre-release
	// check), so ordinary writes are admitted from memory and only bulk writes pay
	// the read.
	FreshAbove: 10,
	DayMessage: func(max, used, reaching int64) string {
		return fmt.Sprintf("Your plan allows %d memory writes per UTC day and this request would bring you to %d (%d used so far). The allowance resets at the next UTC midnight.",
			max, reaching, used)
	},
}

const (
	// DefaultFlushInterval is how often a node applies its local deltas to the
	// shared daily count. It sets the overshoot bound: before every node sees the
	// total, each can admit at most one interval of its rate plus its burst.
	DefaultFlushInterval = 5 * time.Second
	// maxBuckets bounds the per-node token buckets; idle enterprises are evicted.
	maxBuckets = 10000
	// warnAfterFailures is how many consecutive failed flushes for one enterprise
	// are logged as a sustained failure. The gate needs no special mode for it:
	// while flushes fail, admission compares the last-read fleet total plus the
	// growing local delta against the ceiling, so each node admits at most one
	// ceiling's worth on its own.
	warnAfterFailures = 12
)

type internalKey struct{}

// Internal marks ctx as carrying platform-internal work (a formation's recall),
// which the gate does not limit. The key is unexported, so no request field,
// header, or other package can produce it.
func Internal(ctx context.Context) context.Context {
	return context.WithValue(ctx, internalKey{}, true)
}

// IsInternal reports whether ctx was marked by Internal.
func IsInternal(ctx context.Context) bool {
	v, _ := ctx.Value(internalKey{}).(bool)
	return v
}

// Store is the shared daily count. Add applies delta to the (enterprise, day) row
// and returns the row's total after the add; delta 0 only reads.
type Store interface {
	Add(ctx context.Context, enterpriseID string, day time.Time, delta int64) (int64, error)
}

type dayKey struct {
	ent string
	day string // UTC date, YYYY-MM-DD
}

type dayCount struct {
	day      time.Time // UTC midnight
	fleet    int64     // total last read from the store
	local    int64     // admitted here and not yet applied to the store
	loaded   bool
	loadedAt time.Time // when fleet was last read
	failures int
}

// Gate is the admission gate. The zero value is not usable; build it with New. A
// nil *Gate admits everything, which is what a deployment or test without a
// control plane gets.
type Gate struct {
	spec  Spec
	store Store
	now   func() time.Time
	// staleAfter is how old a node's view of the fleet total may be before a request
	// heavier than spec.FreshAbove re-reads it: the flush interval.
	staleAfter time.Duration

	mu      sync.Mutex
	buckets map[string]*list.Element // enterprise -> element holding *bucket
	lru     *list.List
	counts  map[dayKey]*dayCount
	wake    chan struct{}
}

type bucket struct {
	ent string
	lim *rate.Limiter
	rps int64
	brs int64
}

// New returns the query gate over store. now is the clock; nil means time.Now.
func New(store Store, now func() time.Time) *Gate {
	return NewGate(QuerySpec, store, now)
}

// NewGate returns a gate of the given spec over store. now is the clock; nil means
// time.Now.
func NewGate(spec Spec, store Store, now func() time.Time) *Gate {
	if now == nil {
		now = time.Now
	}
	return &Gate{
		spec:       spec,
		store:      store,
		now:        now,
		staleAfter: DefaultFlushInterval,
		buckets:    make(map[string]*list.Element),
		lru:        list.New(),
		counts:     make(map[dayKey]*dayCount),
		wake:       make(chan struct{}, 1),
	}
}

// Admit decides whether the caller on ctx may make one request of the given
// weight: the number of units it spends from the daily ceiling (1 for a query, the
// item count for a write). Weight 0 checks the rate only (inspection reads). A
// request is admitted only if its whole weight fits in what is left of the day. It
// returns nil to admit, or a ResourceExhausted status to refuse; a refusal consumes
// no allowance.
func (g *Gate) Admit(ctx context.Context, weight int64) error {
	if g == nil || IsInternal(ctx) {
		return nil
	}
	st, ok := entitlements.From(ctx)
	if !ok {
		return nil
	}
	id, ok := authctx.From(ctx)
	if !ok || id.EnterpriseID == "" {
		return nil
	}
	rps, burst, perDay := g.spec.Limits(st.Ent())
	limitedRate := rps > 0 && burst > 0
	limitedDay := weight > 0 && perDay > 0
	if !limitedRate && !limitedDay {
		return nil
	}
	now := g.now()
	if limitedDay && g.spec.FreshAbove > 0 && weight > g.spec.FreshAbove {
		g.refreshIfStale(ctx, id.EnterpriseID, now)
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	var res *rate.Reservation
	if limitedRate {
		b := g.bucketLocked(id.EnterpriseID, rps, burst)
		res = b.lim.ReserveN(now, 1)
		if delay := res.DelayFrom(now); !res.OK() || delay > 0 {
			enforced := entitlements.EnforcedFor(g.spec.RateLimit, st.Tier)
			action := "would-refuse"
			if enforced {
				action = "refused"
			}
			glog.Warningf("entitlements: limit=%s tier=%s ent=%s rate=%d burst=%d enforced=%v action=%s",
				g.spec.RateLimit, st.Tier, id.EnterpriseID, rps, burst, enforced, action)
			if enforced {
				res.CancelAt(now)
				return g.rateError(st.Tier, delay)
			}
		}
	}

	if limitedDay {
		dc := g.countLocked(id.EnterpriseID, now)
		used := dc.fleet + dc.local
		// Refused when the whole weight does not fit: used + weight > perDay, which is
		// CeilingExceeded's current >= max with current = used + weight - 1.
		if entitlements.CeilingExceeded(g.spec.DayLimit, st.Tier, used+weight-1, perDay) {
			if res != nil {
				res.CancelAt(now)
			}
			return status.Error(codes.ResourceExhausted, g.spec.DayMessage(perDay, used, used+weight))
		}
		dc.local += weight
		if !dc.loaded {
			g.signal()
		}
	}
	return nil
}

func (g *Gate) rateError(tier entitlements.Tier, delay time.Duration) error {
	if delay <= 0 {
		delay = time.Second
	}
	st := status.New(codes.ResourceExhausted, g.spec.RateMessage)
	withDetails, err := st.WithDetails(
		&errdetails.ErrorInfo{
			Reason:   g.spec.RateReason,
			Domain:   entitlements.Domain,
			Metadata: map[string]string{entitlements.MetadataTier: string(tier)},
		},
		&errdetails.RetryInfo{RetryDelay: durationpb.New(delay)},
	)
	if err != nil {
		return st.Err()
	}
	return withDetails.Err()
}

// bucketLocked returns ent's bucket, creating or resizing it, and marks it most
// recently used. g.mu must be held.
func (g *Gate) bucketLocked(ent string, rps, burst int64) *bucket {
	if el, ok := g.buckets[ent]; ok {
		g.lru.MoveToFront(el)
		b := el.Value.(*bucket)
		if b.rps != rps || b.brs != burst {
			b.lim.SetLimit(rate.Limit(rps))
			b.lim.SetBurst(int(burst))
			b.rps, b.brs = rps, burst
		}
		return b
	}
	b := &bucket{ent: ent, lim: rate.NewLimiter(rate.Limit(rps), int(burst)), rps: rps, brs: burst}
	g.buckets[ent] = g.lru.PushFront(b)
	for g.lru.Len() > maxBuckets {
		old := g.lru.Back()
		g.lru.Remove(old)
		delete(g.buckets, old.Value.(*bucket).ent)
	}
	return b
}

// countLocked returns ent's count for the UTC day containing now. g.mu must be held.
func (g *Gate) countLocked(ent string, now time.Time) *dayCount {
	day := utcDay(now)
	k := dayKey{ent: ent, day: day.Format("2006-01-02")}
	dc, ok := g.counts[k]
	if !ok {
		dc = &dayCount{day: day}
		g.counts[k] = dc
	}
	return dc
}

// refreshIfStale re-reads the enterprise's fleet total for today when this node's
// view is older than one flush interval (see Spec.FreshAbove). The read runs outside
// the gate's lock, so it delays only this request. A failed read is logged and the
// request is decided on the view the node has, as a failed flush is.
func (g *Gate) refreshIfStale(ctx context.Context, ent string, now time.Time) {
	g.mu.Lock()
	dc := g.countLocked(ent, now)
	stale := !dc.loaded || now.Sub(dc.loadedAt) > g.staleAfter
	day := dc.day
	g.mu.Unlock()
	if !stale {
		return
	}
	total, err := g.store.Add(ctx, ent, day, 0)
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil {
		glog.Warningf("%s: refresh before a heavy request failed ent=%s; deciding on this node's view: %v", g.spec.Name, ent, err)
		return
	}
	if total > dc.fleet {
		dc.fleet = total
	}
	dc.loaded = true
	dc.loadedAt = now
}

func utcDay(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func (g *Gate) signal() {
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

// Run flushes local deltas to the store every interval (and promptly after a cold
// enterprise's first query) until ctx is done.
func (g *Gate) Run(ctx context.Context, interval time.Duration) {
	if g == nil {
		return
	}
	if interval <= 0 {
		interval = DefaultFlushInterval
	}
	g.mu.Lock()
	g.staleAfter = interval
	g.mu.Unlock()
	glog.Infof("%s: flusher started interval=%v", g.spec.Name, interval)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			g.Flush(context.WithoutCancel(ctx))
			return
		case <-t.C:
		case <-g.wake:
		}
		g.Flush(ctx)
	}
}

// Flush applies every pending delta (and loads every cold count) once. Exposed for
// tests and for a final flush on shutdown.
func (g *Gate) Flush(ctx context.Context) {
	if g == nil {
		return
	}
	type job struct {
		k     dayKey
		day   time.Time
		delta int64
	}
	today := utcDay(g.now())
	g.mu.Lock()
	jobs := make([]job, 0, len(g.counts))
	for k, dc := range g.counts {
		if dc.local == 0 && dc.loaded {
			if dc.day.Before(today) {
				delete(g.counts, k)
			}
			continue
		}
		jobs = append(jobs, job{k: k, day: dc.day, delta: dc.local})
	}
	g.mu.Unlock()

	for _, j := range jobs {
		total, err := g.store.Add(ctx, j.k.ent, j.day, j.delta)
		g.mu.Lock()
		dc, ok := g.counts[j.k]
		if !ok {
			g.mu.Unlock()
			continue
		}
		if err != nil {
			dc.failures++
			if dc.failures == warnAfterFailures {
				glog.Warningf("%s: %d consecutive failed flushes ent=%s day=%s; limiting on this node's count alone: %v",
					g.spec.Name, dc.failures, j.k.ent, j.k.day, err)
			}
			g.mu.Unlock()
			continue
		}
		dc.failures = 0
		dc.loaded = true
		dc.loadedAt = g.now()
		if total > dc.fleet { // a heavy request's refresh may have read a later total
			dc.fleet = total
		}
		dc.local -= j.delta
		g.mu.Unlock()
	}
}
