package internal

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/compute/metadata"
	cloudevents "github.com/cloudevents/sdk-go/v2"
	"github.com/golang/glog"
	"github.com/google/uuid"
)

func ChildCtx(p context.Context) context.Context {
	return context.WithValue(p, struct{}{}, nil)
}

func WaitForMetaServer(ctx context.Context) error {
	if !metadata.OnGCE() {
		return nil
	}

	for range 30 {
		token, _ := metadata.GetWithContext(ctx, "instance/service-accounts/default/token")
		switch {
		case strings.HasPrefix(token, "{"):
			glog.Infof("Got instance token, meta server is ready")
			return nil
		default:
			time.Sleep(time.Second * 1)
		}
	}

	return fmt.Errorf("WaitForMetaServer: timeout")
}

func GetInternalIp(ctx context.Context) (string, error) {
	if metadata.OnGCE() {
		ip, err := metadata.InternalIPWithContext(ctx)
		if err != nil {
			return "", fmt.Errorf("InternalIPWithContext failed: %w", err)
		}

		glog.Infof("Got internal IP from metadata: %v", ip)
		return ip, nil
	}

	ip, err := os.ReadFile("/etc/jennah/internal-ip")
	if err != nil {
		return "", fmt.Errorf("ReadFile failed: %w", err)
	}

	ipstr := strings.TrimSpace(string(ip))
	glog.Infof("Got internal IP from /etc/jennah/internal-ip: %v", ipstr)
	return ipstr, nil
}

// GetRegion returns the GCE region (e.g. "us-central1"), derived from the
// instance zone.
func GetRegion(ctx context.Context) (string, error) {
	if !metadata.OnGCE() {
		return "", fmt.Errorf("GetRegion: not on GCE")
	}

	zone, err := metadata.ZoneWithContext(ctx) // e.g. "us-central1-a"
	if err != nil {
		return "", fmt.Errorf("ZoneWithContext failed: %w", err)
	}

	region := zoneToRegion(zone)
	glog.Infof("Got region from metadata: %v (zone=%v)", region, zone)
	return region, nil
}

// zoneToRegion strips the trailing "-<letter>" zone suffix, e.g.
// "us-central1-a" -> "us-central1".
func zoneToRegion(zone string) string {
	if i := strings.LastIndex(zone, "-"); i >= 0 {
		return zone[:i]
	}
	return zone
}

// NewEvent returns a JSON (by default) standard cloudevent.
// Optional arguments:
// args[0] = source (string)
// args[1] = type (string)
// args[2] = contenttype (string), default: application/json
// See https://github.com/cloudevents/sdk-go for more details.
func NewEvent(data any, args ...string) cloudevents.Event {
	src := "jennah/internal"
	typ := "jennah.event.internal"
	ctt := cloudevents.ApplicationJSON
	switch {
	case len(args) >= 3:
		src = args[0]
		typ = args[1]
		ctt = args[2]
	case len(args) == 2:
		src = args[0]
		typ = args[1]
	case len(args) == 1:
		src = args[0]
	}

	event := cloudevents.NewEvent()
	event.SetID(uuid.New().String())
	event.SetSource(src)
	event.SetType(typ)
	event.SetData(ctt, data)
	return event
}
