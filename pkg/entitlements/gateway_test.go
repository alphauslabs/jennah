package entitlements

import (
	"testing"
	"time"
)

func TestGatewayStopped(t *testing.T) {
	// NewState resolves an ended trial against the real clock, so now is too.
	now := time.Now()
	days := func(n int) time.Time { return now.Add(-time.Duration(n) * 24 * time.Hour) }
	state := func(tier Tier, trialEndsAt time.Time) State {
		st, _ := NewState(tier, trialEndsAt)
		return st
	}
	for _, c := range []struct {
		name       string
		st         State
		graceStart time.Time
		stopped    bool
	}{
		{"trial before its end", state(TierTrial, now.Add(24*time.Hour)), time.Time{}, false},
		{"trial ended 10 days ago", state(TierTrial, days(10)), days(10), false},
		{"trial ended 15 days ago", state(TierTrial, days(15)), days(15), true},
		{"free after a trial that ended 10 days ago", state(TierFree, days(10)), days(10), false},
		{"free after a trial that ended 15 days ago", state(TierFree, days(15)), days(15), true},
		{"cancelled 10 days ago", state(TierCancelled, time.Time{}), days(10), false},
		{"cancelled 15 days ago", state(TierCancelled, time.Time{}), days(15), true},
		{"pro after losing it long ago", state(TierPro, time.Time{}), days(100), false},
		{"free with no date", state(TierFree, time.Time{}), time.Time{}, true},
		{"exactly 14 days", state(TierFree, time.Time{}), now.Add(-GatewayGrace), false},
	} {
		if got := GatewayStopped(c.st, c.graceStart, now); got != c.stopped {
			t.Errorf("%s: stopped = %v, want %v", c.name, got, c.stopped)
		}
	}
	if stop, ok := GatewayStopsAt(state(TierFree, time.Time{}), days(3)); !ok || !stop.Equal(days(3).Add(GatewayGrace)) {
		t.Errorf("GatewayStopsAt = (%v, %v), want the start plus 14 days", stop, ok)
	}
}
