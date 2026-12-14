// Package cluster defines the backend-neutral fleet orchestration interface
// used by Jennah for leader election, membership tracking, leader-routed RPCs,
// and peer broadcasts across deployment clouds:
//
//   - "hedge":    Cloud Spanner-backed hedge/v3 on GCP (GKE / MIGs).
//   - "hedge-cb": PostgreSQL / Aurora DSQL + AWS ClockBound 3.0 hedge-cb on AWS (EC2 ASG / EKS).
//   - "none":     Single-node standalone mode for local Docker Compose and tests.
package cluster

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Backend identifies a cluster orchestration implementation.
type Backend string

const (
	// BackendNone runs standalone single-node mode (immediately leader, no peer mesh).
	BackendNone Backend = "none"
	// BackendHedge uses flowerinthenight/hedge/v3 (Cloud Spanner lock table) on GCP.
	BackendHedge Backend = "hedge"
	// BackendHedgeCB uses flowerinthenight/hedge-cb (PostgreSQL / Aurora DSQL + ClockBound 3.0) on AWS.
	BackendHedgeCB Backend = "hedge-cb"
)

// Default cluster orchestration tunables.
const (
	DefaultLeaseSeconds      int64         = 10
	MinLeaseSeconds          int64         = 5
	DefaultGroupSyncInterval time.Duration = 10 * time.Second
	MinGroupSyncInterval     time.Duration = 2 * time.Second
	DefaultSpannerLockTable                = "JennahLock"
	DefaultPostgresLockTable               = "jennah_lock"
)

// ParseBackend validates and normalizes a cluster backend string.
func ParseBackend(raw string) (Backend, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(BackendNone), "standalone", "off", "disabled":
		return BackendNone, nil
	case string(BackendHedge), "hedge-v3":
		return BackendHedge, nil
	case string(BackendHedgeCB), "hedge_cb", "hedgecb":
		return BackendHedgeCB, nil
	default:
		return "", fmt.Errorf("unknown cluster backend %q (supported: %q, %q, %q)", raw, BackendHedge, BackendHedgeCB, BackendNone)
	}
}

// LeaderState reports leader election transitions and monotonic fencing tokens.
type LeaderState struct {
	Data   any
	Leader bool
	Token  int64
}

// LeaderCallback is invoked when the local node acquires or loses leadership.
type LeaderCallback func(ctx context.Context, state LeaderState)

// MsgHandler processes a unary leader-routed or broadcast payload and returns
// an optional reply.
type MsgHandler func(data any, msg []byte) ([]byte, error)

// BroadcastArgs configures peer selection for Mesh.Broadcast.
type BroadcastArgs struct {
	SkipSelf   bool
	OnlySendTo []string
}

// BroadcastOutput reports the reply or error returned by one peer in a broadcast.
type BroadcastOutput struct {
	ID    string
	Reply []byte
	Error error
}

// HeartbeatPayload is the JSON wire payload broadcast by the leader to signal
// liveness to followers (compatible with hedge/v3 KeyValue).
type HeartbeatPayload struct {
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	Timestamp time.Time `json:"timestamp"`
}

// Mesh is the fleet orchestration contract implemented by hedge/v3 (GCP),
// hedge-cb (AWS), and standalone mode.
type Mesh interface {
	// Run starts leader election, membership sync, and message listeners until
	// ctx is canceled. If done channels are provided, the final error is sent to
	// each before returning.
	Run(ctx context.Context, done ...chan error) error
	// SendToLeader delivers msg to the current cluster leader and returns its reply.
	SendToLeader(ctx context.Context, msg []byte) ([]byte, error)
	// Broadcast delivers msg to cluster members according to optional args.
	Broadcast(ctx context.Context, msg []byte, args ...BroadcastArgs) []BroadcastOutput
	// HasLock reports whether this node currently holds the leader lease and its
	// fencing token.
	HasLock() (bool, uint64)
	// Members returns the known cluster member addresses.
	Members() []string
	// HostPort returns this node's advertised cluster host:port.
	HostPort() string
}
