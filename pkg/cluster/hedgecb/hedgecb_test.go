package hedgecb

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/internal/pgtest"
	"github.com/alphauslabs/jennah/pkg/cluster"
	pgstorage "github.com/alphauslabs/jennah/pkg/storage/postgres"
	spindle "github.com/flowerinthenight/spindle-cb"
)

type testClock struct{}

func (testClock) Now() (spindle.ClockReading, error) {
	now := time.Now().UTC()
	return spindle.ClockReading{
		Earliest: now.Add(-time.Millisecond),
		Latest:   now.Add(time.Millisecond),
		Status:   spindle.ClockStatusSynchronized,
	}, nil
}

func (testClock) Close() {}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestHedgeCBPostgresCluster(t *testing.T) {
	pool := pgtest.Open(t)
	bundle, err := pgstorage.OpenWithPool(pool, pgstorage.Options{})
	if err != nil {
		t.Fatalf("OpenWithPool: %v", err)
	}
	t.Cleanup(func() { _ = bundle.CloseBundle() })
	if bundle.SQLDB == nil {
		t.Fatal("storage/postgres bundle.SQLDB is nil")
	}

	tableName := fmt.Sprintf("jennah_hedgecb_test_%d", time.Now().UnixNano()%1000000000)
	t.Cleanup(func() {
		_, _ = bundle.SQLDB.Exec(fmt.Sprintf("DROP TABLE IF EXISTS %s", tableName))
	})

	addr1 := fmt.Sprintf("127.0.0.1:%d", freeTCPPort(t))
	grpc1 := fmt.Sprintf("127.0.0.1:%d", freeTCPPort(t))
	addr2 := fmt.Sprintf("127.0.0.1:%d", freeTCPPort(t))
	grpc2 := fmt.Sprintf("127.0.0.1:%d", freeTCPPort(t))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var ldr1, ldr2 atomic.Bool
	var bc1, bc2 atomic.Int32

	m1 := New(Config{
		DB:                bundle.SQLDB,
		HostPort:          addr1,
		GrpcHostPort:      grpc1,
		LockTable:         tableName,
		LockName:          "jennah-test-lock",
		LeaseSeconds:      5,
		GroupSyncInterval: 2 * time.Second,
		EnsureTable:       true,
		Clock:             testClock{},
		Logger:            log.New(io.Discard, "", 0),
		LeaderCallback: func(_ context.Context, st cluster.LeaderState) {
			ldr1.Store(st.Leader)
		},
		LeaderHandler: func(_ any, msg []byte) ([]byte, error) {
			return append([]byte("n1:"), msg...), nil
		},
		BroadcastHandler: func(_ any, msg []byte) ([]byte, error) {
			bc1.Add(1)
			return append([]byte("bc1:"), msg...), nil
		},
	})

	done1 := make(chan error, 1)
	go func() { _ = m1.Run(ctx, done1) }()

	// Wait for node 1 to acquire leadership.
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if ok, _ := m1.HasLock(); ok && ldr1.Load() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if ok, _ := m1.HasLock(); !ok {
		t.Fatal("node 1 did not acquire hedge-cb leader lock")
	}

	// Start node 2 as follower sharing the same lock table and lock name.
	m2 := New(Config{
		DB:                bundle.SQLDB,
		HostPort:          addr2,
		GrpcHostPort:      grpc2,
		LockTable:         tableName,
		LockName:          "jennah-test-lock",
		LeaseSeconds:      5,
		GroupSyncInterval: 2 * time.Second,
		EnsureTable:       false,
		Clock:             testClock{},
		Logger:            log.New(io.Discard, "", 0),
		LeaderCallback: func(_ context.Context, st cluster.LeaderState) {
			ldr2.Store(st.Leader)
		},
		LeaderHandler: func(_ any, msg []byte) ([]byte, error) {
			return append([]byte("n2:"), msg...), nil
		},
		BroadcastHandler: func(_ any, msg []byte) ([]byte, error) {
			bc2.Add(1)
			return append([]byte("bc2:"), msg...), nil
		},
	})

	done2 := make(chan error, 1)
	go func() { _ = m2.Run(ctx, done2) }()

	// Wait until follower can reach leader via SendToLeader and membership syncs.
	var reply []byte
	var sendErr error
	deadline = time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		reply, sendErr = m2.SendToLeader(ctx, []byte("ping"))
		if sendErr == nil && len(m1.Members()) >= 2 {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if sendErr != nil {
		t.Fatalf("follower SendToLeader failed: %v", sendErr)
	}
	if string(reply) != "n1:ping" {
		t.Fatalf("follower SendToLeader reply = %q, want n1:ping", reply)
	}
	if ldr2.Load() {
		t.Fatal("both nodes reported leader simultaneously")
	}

	// Leader broadcast with SkipSelf reaches node 2.
	outs := m1.Broadcast(ctx, []byte("invalidate"), cluster.BroadcastArgs{SkipSelf: true})
	var delivered bool
	for _, o := range outs {
		if o.ID == addr2 && o.Error == nil && string(o.Reply) == "bc2:invalidate" {
			delivered = true
		}
	}
	if !delivered {
		t.Fatalf("leader broadcast(SkipSelf) did not reach node 2 (%s): outs=%+v", addr2, outs)
	}
	if bc1.Load() != 0 || bc2.Load() == 0 {
		t.Fatalf("unexpected broadcast counts: bc1=%d bc2=%d", bc1.Load(), bc2.Load())
	}

	cancel()
	for _, ch := range []chan error{done1, done2} {
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatal("hedge-cb mesh did not shut down within timeout")
		}
	}
}
