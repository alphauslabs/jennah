package cluster

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseBackend(t *testing.T) {
	cases := map[string]Backend{
		"none":       BackendNone,
		"standalone": BackendNone,
		"hedge":      BackendHedge,
		"hedge-v3":   BackendHedge,
		"hedge-cb":   BackendHedgeCB,
		"hedge_cb":   BackendHedgeCB,
		"hedgecb":    BackendHedgeCB,
	}
	for raw, want := range cases {
		got, err := ParseBackend(raw)
		if err != nil || got != want {
			t.Errorf("ParseBackend(%q) = (%q, %v), want (%q, nil)", raw, got, err, want)
		}
	}
	if _, err := ParseBackend("consul"); err == nil {
		t.Fatal("ParseBackend(consul) = nil, want error")
	}
}

func TestStandaloneMesh(t *testing.T) {
	var leaderFlag atomic.Bool
	var bcCount atomic.Int32

	m := NewStandalone(StandaloneConfig{
		HostPort: "127.0.0.1:9081",
		LeaderCallback: func(_ context.Context, st LeaderState) {
			leaderFlag.Store(st.Leader)
		},
		LeaderHandler: func(_ any, msg []byte) ([]byte, error) {
			return append([]byte("pong:"), msg...), nil
		},
		BroadcastHandler: func(_ any, msg []byte) ([]byte, error) {
			bcCount.Add(1)
			return append([]byte("bc:"), msg...), nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _ = m.Run(ctx, done) }()

	deadline := time.Now().Add(2 * time.Second)
	for !leaderFlag.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !leaderFlag.Load() {
		t.Fatal("standalone mesh did not elect self leader")
	}
	if ok, tok := m.HasLock(); !ok || tok != 1 {
		t.Fatalf("HasLock = (%v, %d), want (true, 1)", ok, tok)
	}

	reply, err := m.SendToLeader(ctx, []byte("ping"))
	if err != nil || string(reply) != "pong:ping" {
		t.Fatalf("SendToLeader = (%q, %v), want (pong:ping, nil)", reply, err)
	}

	// SkipSelf sends nothing on a single-node mesh.
	if outs := m.Broadcast(ctx, []byte("x"), BroadcastArgs{SkipSelf: true}); len(outs) != 0 {
		t.Fatalf("Broadcast(SkipSelf) returned %d outputs, want 0", len(outs))
	}

	outs := m.Broadcast(ctx, []byte("hello"))
	if len(outs) != 1 || outs[0].Error != nil || string(outs[0].Reply) != "bc:hello" || outs[0].ID != "127.0.0.1:9081" {
		t.Fatalf("Broadcast = %+v", outs)
	}
	if bcCount.Load() != 1 {
		t.Fatalf("bcCount = %d, want 1", bcCount.Load())
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run done err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit after cancel")
	}
	if leaderFlag.Load() {
		t.Fatal("standalone mesh did not step down on cancel")
	}
}
