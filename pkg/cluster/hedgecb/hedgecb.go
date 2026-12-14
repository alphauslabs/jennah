// Package hedgecb adapts flowerinthenight/hedge-cb (AWS ClockBound 3.0 +
// PostgreSQL / Aurora DSQL fleet orchestration) to the backend-neutral
// pkg/cluster.Mesh interface.
package hedgecb

import (
	"context"
	"database/sql"
	"log"
	"time"

	"github.com/alphauslabs/jennah/pkg/cluster"
	hedge "github.com/flowerinthenight/hedge-cb"
	spindle "github.com/flowerinthenight/spindle-cb"
)

// Config configures an AWS / PostgreSQL (or Aurora DSQL) hedge-cb cluster mesh.
type Config struct {
	DB                *sql.DB
	HostPort          string
	GrpcHostPort      string
	LockTable         string
	LockName          string
	LeaseSeconds      int64
	GroupSyncInterval time.Duration
	EnsureTable       bool
	BroadcastPoolSize int
	BroadcastTimeout  time.Duration
	Clock             spindle.Clock
	Logger            *log.Logger
	LeaderData        any
	LeaderHandler     cluster.MsgHandler
	LeaderCallback    cluster.LeaderCallback
	BroadcastData     any
	BroadcastHandler  cluster.MsgHandler
}

type mesh struct {
	op *hedge.Op
}

// New constructs a cluster.Mesh backed by flowerinthenight/hedge-cb.
func New(cfg Config) cluster.Mesh {
	leaseSecs := cfg.LeaseSeconds
	if leaseSecs <= 0 {
		leaseSecs = cluster.DefaultLeaseSeconds
	}
	syncInterval := cfg.GroupSyncInterval
	if syncInterval <= 0 {
		syncInterval = cluster.DefaultGroupSyncInterval
	}
	opts := []hedge.Option{
		hedge.WithDuration(leaseSecs),
		hedge.WithGroupSyncInterval(syncInterval),
		hedge.WithEnsureTable(cfg.EnsureTable),
	}
	if cfg.GrpcHostPort != "" {
		opts = append(opts, hedge.WithGrpcHostPort(cfg.GrpcHostPort))
	}
	if cfg.BroadcastPoolSize > 0 {
		opts = append(opts, hedge.WithBroadcastPoolSize(cfg.BroadcastPoolSize))
	}
	if cfg.BroadcastTimeout > 0 {
		opts = append(opts, hedge.WithBroadcastTimeout(cfg.BroadcastTimeout))
	}
	if cfg.Clock != nil {
		opts = append(opts, hedge.WithClock(cfg.Clock))
	}
	if cfg.Logger != nil {
		opts = append(opts, hedge.WithLogger(cfg.Logger))
	}
	if cfg.LeaderHandler != nil {
		opts = append(opts, hedge.WithLeaderHandler(cfg.LeaderData, hedge.FnMsgHandler(cfg.LeaderHandler)))
	}
	if cfg.LeaderCallback != nil {
		cb := cfg.LeaderCallback
		opts = append(opts, hedge.WithLeaderCallback(cfg.LeaderData, func(ctx context.Context, st hedge.LeaderState) {
			cb(ctx, cluster.LeaderState{
				Data:   st.Data,
				Leader: st.Leader,
				Token:  st.Token,
			})
		}))
	}
	if cfg.BroadcastHandler != nil {
		opts = append(opts, hedge.WithBroadcastHandler(cfg.BroadcastData, hedge.FnMsgHandler(cfg.BroadcastHandler)))
	}
	op := hedge.New(cfg.DB, cfg.HostPort, cfg.LockTable, cfg.LockName, opts...)
	return &mesh{op: op}
}

func (m *mesh) Run(ctx context.Context, done ...chan error) error {
	return m.op.Run(ctx, done...)
}

func (m *mesh) SendToLeader(ctx context.Context, msg []byte) ([]byte, error) {
	return hedge.SendToLeader(ctx, m.op, msg)
}

func (m *mesh) Broadcast(ctx context.Context, msg []byte, args ...cluster.BroadcastArgs) []cluster.BroadcastOutput {
	var hargs []hedge.BroadcastArgs
	if len(args) > 0 {
		hargs = []hedge.BroadcastArgs{{
			SkipSelf:   args[0].SkipSelf,
			OnlySendTo: args[0].OnlySendTo,
		}}
	}
	outs := m.op.Broadcast(ctx, msg, hargs...)
	res := make([]cluster.BroadcastOutput, len(outs))
	for i, o := range outs {
		res[i] = cluster.BroadcastOutput{
			ID:    o.Id,
			Reply: o.Reply,
			Error: o.Error,
		}
	}
	return res
}

func (m *mesh) HasLock() (bool, uint64) { return m.op.HasLock() }

func (m *mesh) Members() []string { return m.op.Members() }

func (m *mesh) HostPort() string { return m.op.HostPort() }
