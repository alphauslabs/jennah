package fleet

import (
	"context"
	"encoding/json"
	"os"
	"time"

	"github.com/alphauslabs/jennah/internal"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/cluster"
	"github.com/golang/glog"
)

func Do(ctx context.Context, appdata *app.Data, done chan error) {
	hbTicker := time.NewTicker(1 * time.Hour)
	ldrTicker := time.NewTicker(time.Minute * 5)
	hbEnsure1st := make(chan struct{}, 1)
	hbEnsure1st <- struct{}{}
	var n uint64

	for {
		n++
		var isHeartbeat bool
		select {
		case <-ctx.Done():
			hbTicker.Stop()
			ldrTicker.Stop()
			done <- nil
			return
		case <-hbEnsure1st:
			isHeartbeat = true
		case <-hbTicker.C:
			isHeartbeat = true
		case <-ldrTicker.C:
			if appdata.IsLeader.Load() == 0 || appdata.Cluster == nil {
				continue // leader's job only
			}

			hn, _ := os.Hostname()
			b, _ := json.Marshal(internal.NewEvent(
				cluster.HeartbeatPayload{Key: "host", Value: hn, Timestamp: time.Now().UTC()},
				"jennah",
				CtrlBroadcastLeaderLiveness,
			))

			// Broadcast leader liveness.
			glog.Infof("[hb] broadcast leader liveness: %v", hn)
			appdata.Cluster.Broadcast(ctx, b)
		}

		if !isHeartbeat {
			continue
		}
	}
}
