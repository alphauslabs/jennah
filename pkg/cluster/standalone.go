package cluster

import (
	"context"
	"errors"
	"sync/atomic"
)

// StandaloneConfig configures a single-node standalone Mesh that requires no
// external distributed lock or ClockBound daemon.
type StandaloneConfig struct {
	HostPort         string
	LeaderData       any
	LeaderHandler    MsgHandler
	LeaderCallback   LeaderCallback
	BroadcastData    any
	BroadcastHandler MsgHandler
}

type standaloneMesh struct {
	cfg     StandaloneConfig
	running atomic.Bool
}

// NewStandalone returns a single-node Mesh that elects itself leader
// immediately and dispatches SendToLeader and Broadcast calls locally.
func NewStandalone(cfg StandaloneConfig) Mesh {
	if cfg.HostPort == "" {
		cfg.HostPort = "127.0.0.1:8081"
	}
	return &standaloneMesh{cfg: cfg}
}

func (m *standaloneMesh) Run(ctx context.Context, done ...chan error) error {
	m.running.Store(true)
	if m.cfg.LeaderCallback != nil {
		m.cfg.LeaderCallback(ctx, LeaderState{
			Data:   m.cfg.LeaderData,
			Leader: true,
			Token:  1,
		})
	}
	<-ctx.Done()
	m.running.Store(false)
	if m.cfg.LeaderCallback != nil {
		m.cfg.LeaderCallback(context.Background(), LeaderState{
			Data:   m.cfg.LeaderData,
			Leader: false,
			Token:  1,
		})
	}
	for _, ch := range done {
		if ch != nil {
			ch <- nil
		}
	}
	return nil
}

func (m *standaloneMesh) SendToLeader(_ context.Context, msg []byte) ([]byte, error) {
	if m.cfg.LeaderHandler == nil {
		return nil, errors.New("cluster: standalone mesh has no leader handler")
	}
	return m.cfg.LeaderHandler(m.cfg.LeaderData, msg)
}

func (m *standaloneMesh) Broadcast(_ context.Context, msg []byte, args ...BroadcastArgs) []BroadcastOutput {
	var a BroadcastArgs
	if len(args) > 0 {
		a = args[0]
	}
	if a.SkipSelf {
		return nil
	}
	if len(a.OnlySendTo) > 0 {
		matched := false
		for _, id := range a.OnlySendTo {
			if id == m.cfg.HostPort {
				matched = true
				break
			}
		}
		if !matched {
			return nil
		}
	}
	if m.cfg.BroadcastHandler == nil {
		return nil
	}
	reply, err := m.cfg.BroadcastHandler(m.cfg.BroadcastData, msg)
	return []BroadcastOutput{{ID: m.cfg.HostPort, Reply: reply, Error: err}}
}

func (m *standaloneMesh) HasLock() (bool, uint64) {
	if !m.running.Load() {
		return false, 0
	}
	return true, 1
}

func (m *standaloneMesh) Members() []string { return []string{m.cfg.HostPort} }

func (m *standaloneMesh) HostPort() string { return m.cfg.HostPort }
