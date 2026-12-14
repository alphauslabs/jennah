// Package hedge adapts flowerinthenight/hedge/v3 (Cloud Spanner-backed fleet
// orchestration for GCP) to the backend-neutral pkg/cluster.Mesh interface.
package hedge

import (
	"context"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/cluster"
	hedgev3 "github.com/flowerinthenight/hedge/v3"
)

// Config configures a GCP / Cloud Spanner hedge/v3 cluster mesh.
type Config struct {
	Client            *spanner.Client
	HostPort          string
	LockTable         string
	LockName          string
	GroupSyncInterval time.Duration
	LeaderData        any
	LeaderHandler     cluster.MsgHandler
	LeaderCallback    cluster.LeaderCallback
	BroadcastData     any
	BroadcastHandler  cluster.MsgHandler
}

type mesh struct {
	op *hedgev3.Op
}

// New constructs a cluster.Mesh backed by flowerinthenight/hedge/v3.
func New(cfg Config) cluster.Mesh {
	syncInterval := cfg.GroupSyncInterval
	if syncInterval <= 0 {
		syncInterval = cluster.DefaultGroupSyncInterval
	}
	opts := []hedgev3.Option{
		hedgev3.WithGroupSyncInterval(syncInterval),
	}
	if cfg.LeaderHandler != nil {
		opts = append(opts, hedgev3.WithLeaderHandler(cfg.LeaderData, hedgev3.FnMsgHandler(cfg.LeaderHandler)))
	}
	if cfg.LeaderCallback != nil {
		cb := cfg.LeaderCallback
		opts = append(opts, hedgev3.WithLeaderCallback(cfg.LeaderData, func(ctx context.Context, st hedgev3.LeaderState) {
			cb(ctx, cluster.LeaderState{
				Data:   st.Data,
				Leader: st.Leader,
				Token:  st.Token,
			})
		}))
	}
	if cfg.BroadcastHandler != nil {
		opts = append(opts, hedgev3.WithBroadcastHandler(cfg.BroadcastData, hedgev3.FnMsgHandler(cfg.BroadcastHandler)))
	}
	op := hedgev3.New(
		cfg.Client,
		cfg.HostPort,
		cfg.LockTable,
		cfg.LockName,
		"", // storage disabled
		opts...,
	)
	return &mesh{op: op}
}

func (m *mesh) Run(ctx context.Context, done ...chan error) error {
	return m.op.Run(ctx, done...)
}

func (m *mesh) SendToLeader(ctx context.Context, msg []byte) ([]byte, error) {
	return hedgev3.SendToLeader(ctx, m.op, msg)
}

func (m *mesh) Broadcast(ctx context.Context, msg []byte, args ...cluster.BroadcastArgs) []cluster.BroadcastOutput {
	var hargs []hedgev3.BroadcastArgs
	if len(args) > 0 {
		hargs = []hedgev3.BroadcastArgs{{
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
