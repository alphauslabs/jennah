package gateway

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestUsageBroadcaster(t *testing.T) {
	t.Run("zero broadcasts below high-water threshold", func(t *testing.T) {
		var count atomic.Int64
		b := NewUsageBroadcaster(UsageBroadcasterConfig{
			HighWaterRatio: 0.8,
			Debounce:       50 * time.Millisecond,
			Publish: func(_ context.Context, _ string) {
				count.Add(1)
			},
		})
		defer b.Close()

		for range 10 {
			b.Notify("ent-low", 0.5)
			b.Notify("ent-low", 0.79)
		}
		time.Sleep(80 * time.Millisecond)
		if got := count.Load(); got != 0 {
			t.Fatalf("got %d broadcasts below threshold, want 0", got)
		}
	})

	t.Run("coalesces rapid bursts at high-water", func(t *testing.T) {
		var count atomic.Int64
		b := NewUsageBroadcaster(UsageBroadcasterConfig{
			HighWaterRatio: 0.8,
			Debounce:       60 * time.Millisecond,
			Publish: func(_ context.Context, entID string) {
				if entID != "ent-burst" {
					t.Errorf("unexpected entID %q", entID)
				}
				count.Add(1)
			},
		})
		defer b.Close()

		for range 20 {
			b.Notify("ent-burst", 0.85)
		}
		// Wait for trailing coalesced broadcast to fire.
		time.Sleep(150 * time.Millisecond)
		if got := count.Load(); got != 2 {
			t.Fatalf("got %d broadcasts for burst (want 2: leading + 1 trailing)", got)
		}
	})

	t.Run("immediate one-time bypass on exhaustion transition", func(t *testing.T) {
		var mu sync.Mutex
		var calls []time.Time
		now := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
		b := NewUsageBroadcaster(UsageBroadcasterConfig{
			HighWaterRatio: 0.8,
			Debounce:       200 * time.Millisecond,
			Now:            func() time.Time { return now },
			Publish: func(_ context.Context, _ string) {
				mu.Lock()
				calls = append(calls, time.Now())
				mu.Unlock()
			},
		})
		defer b.Close()

		// Leading high-water broadcast at 85%.
		b.Notify("ent-exh", 0.85)
		// Wait briefly for async publish goroutine.
		time.Sleep(25 * time.Millisecond)

		// Exhaustion transition inside debounce window bypasses debounce immediately once.
		b.Notify("ent-exh", 1.0)
		// Repeated exhausted notifications inside the same window must NOT bypass again.
		b.Notify("ent-exh", 1.05)
		b.Notify("ent-exh", 1.2)
		time.Sleep(35 * time.Millisecond)

		mu.Lock()
		got := len(calls)
		mu.Unlock()
		if got != 2 {
			t.Fatalf("got %d immediate broadcasts (want 2: 0.85 leading + 1.0 bypass)", got)
		}

		// After dropping below threshold and crossing 1.0 again, bypass works again.
		b.Notify("ent-exh", 0.5)
		b.Notify("ent-exh", 1.0)
		time.Sleep(35 * time.Millisecond)

		mu.Lock()
		got = len(calls)
		mu.Unlock()
		if got != 3 {
			t.Fatalf("got %d broadcasts after re-arming exhaustion bypass, want 3", got)
		}
	})

	t.Run("Close cancels pending timer cleanly", func(t *testing.T) {
		var count atomic.Int64
		leading := make(chan struct{}, 1)
		b := NewUsageBroadcaster(UsageBroadcasterConfig{
			HighWaterRatio: 0.8,
			Debounce:       100 * time.Millisecond,
			Publish: func(_ context.Context, _ string) {
				if count.Add(1) == 1 {
					leading <- struct{}{}
				}
			},
		})
		b.Notify("ent-close", 0.85)
		<-leading
		b.Notify("ent-close", 0.90)
		b.Close()
		b.Close() // idempotent
		time.Sleep(150 * time.Millisecond)
		if got := count.Load(); got != 1 {
			t.Fatalf("got %d broadcasts after Close, want 1 (leading only)", got)
		}
	})
}
