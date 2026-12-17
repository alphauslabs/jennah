package subcmds

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/compute/metadata"
	"github.com/golang/glog"
)

func waitForMetaServer(ctx context.Context) error {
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

	return fmt.Errorf("waitForMetaServer: timeout")
}

func getInternalIP(ctx context.Context) (string, error) {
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

// getRegion returns the GCE region (e.g. "us-central1"), derived from the
// instance zone.
func getRegion(ctx context.Context) (string, error) {
	if !metadata.OnGCE() {
		return "", fmt.Errorf("getRegion: not on GCE")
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
