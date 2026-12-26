package gateway

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang/glog"
	"github.com/hashicorp/golang-lru/simplelru"
)

const (
	defaultTelemetryGapWindow   = 5 * time.Minute
	defaultTelemetryGapMinCalls = 20
	telemetryGapSlotCount       = 10
)

// TelemetryGapConfig configures rolling OTLP telemetry-gap detection.
type TelemetryGapConfig struct {
	// Window is the rolling duration over which allowed LLM calls are compared
	// against ingested OTLP LLM spans. Defaults to 5m.
	Window time.Duration
	// MinCalls is the minimum allowed LLM calls within Window before a gap alert
	// can fire or fail-closed denial can trigger. Defaults to 20.
	MinCalls int
	// Action is TelemetryGapActionWarn (default) or TelemetryGapActionDeny.
	Action TelemetryGapAction
	// WarnInterval rate-limits structured gap warning logs per (enterpriseID,
	// gatewayTokenID). Defaults to min(Window/5, 1m).
	WarnInterval time.Duration
	// MaxEntries bounds the in-memory LRU cache of tracked gateway keys.
	// Defaults to defaultEnterpriseCacheSize.
	MaxEntries int
	// OnGapWarning optionally receives each rate-limited gap warning event.
	OnGapWarning func(TelemetryGapEvent)
	// Now returns the current time. Defaults to time.Now.
	Now func() time.Time
}

// TelemetryGapSnapshot captures rolling window telemetry counts for one
// (enterpriseID, gatewayTokenID) pair on the local node.
type TelemetryGapSnapshot struct {
	EnterpriseID      string
	GatewayTokenID    string
	Window            time.Duration
	AllowedLLMCalls   int64
	IngestedLLMSpans  int64
	DuplicateLLMSpans int64
	OTLPPersistErrors int64
	InGap             bool
}

// TelemetryGapEvent describes a rate-limited telemetry-gap warning emitted by
// TelemetryGapTracker.
type TelemetryGapEvent struct {
	Timestamp time.Time
	TelemetryGapSnapshot
}

type telemetryGapKey struct {
	enterpriseID   string
	gatewayTokenID string
}

type telemetryGapSlot struct {
	bucket      int64
	allowed     int64
	ingested    int64
	duplicates  int64
	persistErrs int64
}

type telemetryGapEntry struct {
	slots    [telemetryGapSlotCount]telemetryGapSlot
	lastWarn time.Time
}

// TelemetryGapTracker compares node-local allowed ext_authz LLM calls against
// newly ingested OTLP LLM spans, duplicate retries, and persistence errors per
// (enterpriseID, gatewayTokenID) within a bounded LRU rolling window.
type TelemetryGapTracker struct {
	cfg     TelemetryGapConfig
	slotDur time.Duration

	mu      sync.Mutex
	entries *simplelru.LRU // telemetryGapKey -> *telemetryGapEntry

	gapAlerts      atomic.Int64
	persistErrors  atomic.Int64
	deniedRequests atomic.Int64
}

// NewTelemetryGapTracker constructs a TelemetryGapTracker from cfg.
func NewTelemetryGapTracker(cfg TelemetryGapConfig) *TelemetryGapTracker {
	if cfg.Window <= 0 {
		cfg.Window = defaultTelemetryGapWindow
	}
	if cfg.MinCalls <= 0 {
		cfg.MinCalls = defaultTelemetryGapMinCalls
	}
	if cfg.Action == "" {
		cfg.Action = TelemetryGapActionWarn
	}
	if cfg.WarnInterval <= 0 {
		cfg.WarnInterval = min(cfg.Window/5, time.Minute)
		if cfg.WarnInterval <= 0 {
			cfg.WarnInterval = time.Millisecond
		}
	}
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = defaultEnterpriseCacheSize
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	slotDur := cfg.Window / telemetryGapSlotCount
	if slotDur <= 0 {
		slotDur = time.Millisecond
	}
	lru, err := simplelru.NewLRU(cfg.MaxEntries, nil)
	if err != nil {
		panic("gateway: telemetry gap LRU: " + err.Error())
	}
	return &TelemetryGapTracker{
		cfg:     cfg,
		slotDur: slotDur,
		entries: lru,
	}
}

func (t *TelemetryGapTracker) currentSlot(entry *telemetryGapEntry, now time.Time) *telemetryGapSlot {
	bucket := now.UnixNano() / t.slotDur.Nanoseconds()
	idx := int(((bucket % telemetryGapSlotCount) + telemetryGapSlotCount) % telemetryGapSlotCount)
	s := &entry.slots[idx]
	if s.bucket != bucket {
		*s = telemetryGapSlot{bucket: bucket}
	}
	return s
}

func (t *TelemetryGapTracker) entryLocked(key telemetryGapKey) *telemetryGapEntry {
	if v, ok := t.entries.Get(key); ok {
		return v.(*telemetryGapEntry)
	}
	entry := &telemetryGapEntry{}
	t.entries.Add(key, entry)
	return entry
}

func (t *TelemetryGapTracker) snapshotLocked(key telemetryGapKey, entry *telemetryGapEntry, now time.Time) TelemetryGapSnapshot {
	curBucket := now.UnixNano() / t.slotDur.Nanoseconds()
	minBucket := curBucket - (telemetryGapSlotCount - 1)
	snap := TelemetryGapSnapshot{
		EnterpriseID:   key.enterpriseID,
		GatewayTokenID: key.gatewayTokenID,
		Window:         t.cfg.Window,
	}
	for i := range entry.slots {
		s := &entry.slots[i]
		if s.bucket < minBucket || s.bucket > curBucket {
			continue
		}
		snap.AllowedLLMCalls += s.allowed
		snap.IngestedLLMSpans += s.ingested
		snap.DuplicateLLMSpans += s.duplicates
		snap.OTLPPersistErrors += s.persistErrs
	}
	snap.InGap = snap.AllowedLLMCalls >= int64(t.cfg.MinCalls) &&
		(snap.IngestedLLMSpans == 0 || snap.OTLPPersistErrors > 0)
	return snap
}

func (t *TelemetryGapTracker) maybeWarn(key telemetryGapKey, entry *telemetryGapEntry, now time.Time) *TelemetryGapEvent {
	snap := t.snapshotLocked(key, entry, now)
	if !snap.InGap {
		return nil
	}
	if !entry.lastWarn.IsZero() && now.Sub(entry.lastWarn) < t.cfg.WarnInterval {
		return nil
	}
	entry.lastWarn = now
	t.gapAlerts.Add(1)
	return &TelemetryGapEvent{
		Timestamp:            now,
		TelemetryGapSnapshot: snap,
	}
}

func (t *TelemetryGapTracker) emitWarning(ev *TelemetryGapEvent) {
	if ev == nil {
		return
	}
	glog.Warningf("gateway telemetry gap (node-local): ent=%s gateway_token=%q window=%s allowed_llm_calls=%d ingested_llm_spans=%d duplicate_llm_spans=%d otlp_persist_errors=%d",
		ev.EnterpriseID, ev.GatewayTokenID, ev.Window,
		ev.AllowedLLMCalls, ev.IngestedLLMSpans, ev.DuplicateLLMSpans, ev.OTLPPersistErrors)
	if t.cfg.OnGapWarning != nil {
		t.cfg.OnGapWarning(*ev)
	}
}

// RecordAllowedLLMCall records one allowed ext_authz LLM call for
// (enterpriseID, gatewayTokenID) and emits a rate-limited warning if a gap is
// active.
func (t *TelemetryGapTracker) RecordAllowedLLMCall(enterpriseID, gatewayTokenID string) {
	if t == nil || enterpriseID == "" {
		return
	}
	now := t.cfg.Now().UTC()
	key := telemetryGapKey{enterpriseID: enterpriseID, gatewayTokenID: gatewayTokenID}

	t.mu.Lock()
	entry := t.entryLocked(key)
	t.currentSlot(entry, now).allowed++
	ev := t.maybeWarn(key, entry, now)
	t.mu.Unlock()

	t.emitWarning(ev)
}

// RecordIngestedLLMSpan records an OTLP LLM span observed for (enterpriseID,
// gatewayTokenID). Duplicate retries are tracked separately so they do not mask
// telemetry silence.
func (t *TelemetryGapTracker) RecordIngestedLLMSpan(enterpriseID, gatewayTokenID string, duplicate bool) {
	if t == nil || enterpriseID == "" {
		return
	}
	now := t.cfg.Now().UTC()
	key := telemetryGapKey{enterpriseID: enterpriseID, gatewayTokenID: gatewayTokenID}

	t.mu.Lock()
	entry := t.entryLocked(key)
	s := t.currentSlot(entry, now)
	if duplicate {
		s.duplicates++
	} else {
		s.ingested++
	}
	t.mu.Unlock()
}

// RecordOTLPPersistError records a pricing lookup, RecordEvent, or
// RecordBudgetUsage failure for an LLM span and emits a rate-limited warning if
// a gap is active.
func (t *TelemetryGapTracker) RecordOTLPPersistError(enterpriseID, gatewayTokenID string) {
	if t == nil || enterpriseID == "" {
		return
	}
	t.persistErrors.Add(1)
	now := t.cfg.Now().UTC()
	key := telemetryGapKey{enterpriseID: enterpriseID, gatewayTokenID: gatewayTokenID}

	t.mu.Lock()
	entry := t.entryLocked(key)
	t.currentSlot(entry, now).persistErrs++
	ev := t.maybeWarn(key, entry, now)
	t.mu.Unlock()

	t.emitWarning(ev)
}

// ShouldDenyLLM reports whether ext_authz must reject a new LLM request from
// (enterpriseID, gatewayTokenID) with HTTP 503 telemetry_unavailable. It always
// returns false in warn-only mode.
func (t *TelemetryGapTracker) ShouldDenyLLM(enterpriseID, gatewayTokenID string) bool {
	if t == nil || !t.cfg.Action.IsDeny() || enterpriseID == "" {
		return false
	}
	now := t.cfg.Now().UTC()
	key := telemetryGapKey{enterpriseID: enterpriseID, gatewayTokenID: gatewayTokenID}

	t.mu.Lock()
	v, ok := t.entries.Get(key)
	if !ok {
		t.mu.Unlock()
		return false
	}
	entry := v.(*telemetryGapEntry)
	snap := t.snapshotLocked(key, entry, now)
	deny := snap.AllowedLLMCalls >= int64(t.cfg.MinCalls) && snap.IngestedLLMSpans == 0
	var ev *TelemetryGapEvent
	if deny {
		t.deniedRequests.Add(1)
		ev = t.maybeWarn(key, entry, now)
	}
	t.mu.Unlock()

	t.emitWarning(ev)
	return deny
}

// Snapshot returns the current rolling-window counters for (enterpriseID,
// gatewayTokenID).
func (t *TelemetryGapTracker) Snapshot(enterpriseID, gatewayTokenID string) TelemetryGapSnapshot {
	if t == nil || enterpriseID == "" {
		return TelemetryGapSnapshot{}
	}
	now := t.cfg.Now().UTC()
	key := telemetryGapKey{enterpriseID: enterpriseID, gatewayTokenID: gatewayTokenID}

	t.mu.Lock()
	defer t.mu.Unlock()
	v, ok := t.entries.Get(key)
	if !ok {
		return TelemetryGapSnapshot{
			EnterpriseID:   enterpriseID,
			GatewayTokenID: gatewayTokenID,
			Window:         t.cfg.Window,
		}
	}
	return t.snapshotLocked(key, v.(*telemetryGapEntry), now)
}

// GapAlerts returns the total number of rate-limited gap warnings emitted.
func (t *TelemetryGapTracker) GapAlerts() int64 {
	if t == nil {
		return 0
	}
	return t.gapAlerts.Load()
}

// PersistErrors returns the total number of OTLP persistence errors observed.
func (t *TelemetryGapTracker) PersistErrors() int64 {
	if t == nil {
		return 0
	}
	return t.persistErrors.Load()
}

// DeniedRequests returns the total number of LLM requests refused under
// telemetryGapAction: "deny".
func (t *TelemetryGapTracker) DeniedRequests() int64 {
	if t == nil {
		return 0
	}
	return t.deniedRequests.Load()
}
