package gateway

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/golang/glog"
	"github.com/hashicorp/golang-lru/simplelru"
)

const usageBroadcastTimeout = 5 * time.Second

// UsageBroadcasterConfig configures high-water peer usage invalidation broadcasts.
type UsageBroadcasterConfig struct {
	// HighWaterRatio is the utilization threshold in (0, 1] at or above which
	// peer "usage" invalidations are published. Out-of-range values default to 0.8.
	HighWaterRatio float64
	// Debounce coalesces repeated high-water broadcasts per enterprise. Values
	// <= 0 default to 300ms.
	Debounce time.Duration
	// MaxEntries bounds the per-enterprise LRU state cache. Values <= 0 default
	// to defaultEnterpriseCacheSize.
	MaxEntries int
	// Evaluate computes the enterprise's current maximum budget utilization ratio
	// and reports whether at least one enabled budget exists.
	Evaluate func(ctx context.Context, enterpriseID string) (maxRatio float64, hasEnabled bool, err error)
	// Publish emits a peer "usage" invalidation broadcast for enterpriseID.
	Publish func(ctx context.Context, enterpriseID string)
	// Now returns the current time. Defaults to time.Now.
	Now func() time.Time
}

type usageBroadcastState struct {
	lastSent     time.Time
	wasExhausted bool
	timerPending bool
	timer        *time.Timer
}

// UsageBroadcaster evaluates enterprise budget utilization after OTLP usage
// updates and publishes debounced peer "usage" invalidations when utilization
// reaches HighWaterRatio, with a one-time immediate bypass when transitioning
// from below 100% to exhausted (>= 100%).
type UsageBroadcaster struct {
	cfg UsageBroadcasterConfig

	mu     sync.Mutex
	states *simplelru.LRU // enterpriseID -> *usageBroadcastState
	closed bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewUsageBroadcaster constructs a UsageBroadcaster from cfg.
func NewUsageBroadcaster(cfg UsageBroadcasterConfig) *UsageBroadcaster {
	if math.IsNaN(cfg.HighWaterRatio) || math.IsInf(cfg.HighWaterRatio, 0) ||
		cfg.HighWaterRatio <= 0 || cfg.HighWaterRatio > 1 {
		cfg.HighWaterRatio = defaultBudgetHighWaterRatio
	}
	if cfg.Debounce <= 0 {
		cfg.Debounce = defaultBudgetInvalidationDebounce
	}
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = defaultEnterpriseCacheSize
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	lru, err := simplelru.NewLRU(cfg.MaxEntries, func(_, value any) {
		st := value.(*usageBroadcastState)
		if st.timer != nil {
			st.timer.Stop()
			st.timer = nil
			st.timerPending = false
		}
	})
	if err != nil {
		panic("gateway: usage broadcaster LRU: " + err.Error())
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &UsageBroadcaster{
		cfg:    cfg,
		states: lru,
		ctx:    ctx,
		cancel: cancel,
	}
}

// Close stops pending debounce timers and waits for in-flight evaluation and
// publish calls to finish. Safe to call multiple times.
func (b *UsageBroadcaster) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	b.cancel()
	for _, key := range b.states.Keys() {
		if v, ok := b.states.Peek(key); ok {
			st := v.(*usageBroadcastState)
			if st.timer != nil {
				st.timer.Stop()
				st.timer = nil
				st.timerPending = false
			}
		}
	}
	b.mu.Unlock()
	b.wg.Wait()
}

// OnUsageUpdated evaluates enterpriseID's budget utilization asynchronously
// and broadcasts a coalesced "usage" invalidation if it is at or above
// HighWaterRatio.
func (b *UsageBroadcaster) OnUsageUpdated(enterpriseID string) {
	if b == nil || enterpriseID == "" || b.cfg.Evaluate == nil || b.cfg.Publish == nil {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.wg.Add(1)
	b.mu.Unlock()

	go func() {
		defer b.wg.Done()
		evalCtx, cancel := context.WithTimeout(b.ctx, usageBroadcastTimeout)
		maxRatio, hasEnabled, err := b.cfg.Evaluate(evalCtx, enterpriseID)
		cancel()
		if err != nil {
			if b.ctx.Err() == nil {
				glog.Warningf("gateway usage broadcaster: evaluate utilization failed for enterprise %s: %v", enterpriseID, err)
			}
			return
		}
		if !hasEnabled {
			b.Notify(enterpriseID, 0)
			return
		}
		b.Notify(enterpriseID, maxRatio)
	}()
}

// Notify applies a newly observed maximum budget utilization ratio for
// enterpriseID and emits an immediate or debounced peer invalidation broadcast
// according to HighWaterRatio and Debounce.
func (b *UsageBroadcaster) Notify(enterpriseID string, maxRatio float64) {
	if b == nil || enterpriseID == "" || b.cfg.Publish == nil {
		return
	}
	now := b.cfg.Now()

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	if maxRatio < b.cfg.HighWaterRatio {
		if v, ok := b.states.Get(enterpriseID); ok {
			st := v.(*usageBroadcastState)
			st.wasExhausted = false
		}
		b.mu.Unlock()
		return
	}

	var st *usageBroadcastState
	if v, ok := b.states.Get(enterpriseID); ok {
		st = v.(*usageBroadcastState)
	} else {
		st = &usageBroadcastState{}
		b.states.Add(enterpriseID, st)
	}

	exhausted := maxRatio >= 1.0
	bypassExhausted := exhausted && !st.wasExhausted
	st.wasExhausted = exhausted

	if bypassExhausted || st.lastSent.IsZero() || now.Sub(st.lastSent) >= b.cfg.Debounce {
		st.lastSent = now
		if st.timer != nil {
			st.timer.Stop()
			st.timer = nil
			st.timerPending = false
		}
		b.wg.Add(1)
		b.mu.Unlock()
		b.publishAsync(enterpriseID)
		return
	}

	if !st.timerPending {
		wait := b.cfg.Debounce - now.Sub(st.lastSent)
		st.timerPending = true
		st.timer = time.AfterFunc(wait, func() {
			b.fireTrailing(enterpriseID)
		})
	}
	b.mu.Unlock()
}

func (b *UsageBroadcaster) fireTrailing(enterpriseID string) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	v, ok := b.states.Get(enterpriseID)
	if !ok {
		b.mu.Unlock()
		return
	}
	st := v.(*usageBroadcastState)
	if !st.timerPending {
		b.mu.Unlock()
		return
	}
	st.timerPending = false
	st.timer = nil
	st.lastSent = b.cfg.Now()
	b.wg.Add(1)
	b.mu.Unlock()

	b.publishAsync(enterpriseID)
}

func (b *UsageBroadcaster) publishAsync(enterpriseID string) {
	go func() {
		defer b.wg.Done()
		if b.ctx.Err() != nil {
			return
		}
		pubCtx, cancel := context.WithTimeout(b.ctx, usageBroadcastTimeout)
		defer cancel()
		b.cfg.Publish(pubCtx, enterpriseID)
	}()
}
