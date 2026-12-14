package fleet

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/alphauslabs/jennah/internal"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/cluster"
	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/golang/glog"
)

var (
	CtrlPingPong = "CTRL_PING_PONG"

	fnLeader = map[string]func(*app.Data, *cloudevents.Event) ([]byte, error){
		CtrlPingPong: doLeaderPingPong,
	}
)

func LeaderHandler(d any, msg []byte) ([]byte, error) {
	appdata := d.(*app.Data)
	var e cloudevents.Event
	err := json.Unmarshal(msg, &e)
	if err != nil {
		glog.Errorf("Unmarshal failed: %v", err)
		return nil, err
	}

	if _, ok := fnLeader[e.Type()]; !ok {
		return nil, fmt.Errorf("failed: unsupported type: %v", e.Type())
	}

	return fnLeader[e.Type()](appdata, &e)
}

func LeaderCallback(ctx context.Context, state cluster.LeaderState) {
	appdata := state.Data.(*app.Data)
	glog.Infof("LeaderCallback: leader=%v token=%d", state.Leader, state.Token)
	if state.Leader {
		appdata.IsLeader.Store(1)
	} else {
		appdata.IsLeader.Store(0)
	}
}

func doLeaderPingPong(appdata *app.Data, e *cloudevents.Event) ([]byte, error) {
	switch {
	case string(e.Data()) != "PING":
		return nil, fmt.Errorf("invalid message")
	default:
		return []byte("PONG"), nil
	}
}

func EnsureLeaderActive(appdata *app.Data, ctx context.Context) (bool, error) {
	if appdata == nil || appdata.Cluster == nil {
		return false, fmt.Errorf("cluster mesh is not initialized")
	}
	msg := internal.NewEvent([]byte("PING"), "self", CtrlPingPong)
	b, _ := json.Marshal(msg)
	r, err := appdata.Cluster.SendToLeader(ctx, b)
	if err != nil {
		return false, err
	}

	switch {
	case string(r) == "PONG":
		return true, nil
	default:
		return false, nil
	}
}
