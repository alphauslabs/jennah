package logmw_test

import (
	"context"
	"flag"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/pkg/logmw"
	"github.com/golang/glog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const healthCheck = "/grpc.health.v1.Health/Check"

// capture runs the interceptor for one call and returns everything it logged.
// glog is captured by pointing it at stderr and swapping the file underneath it,
// which is the only injection point the package offers.
func capture(t *testing.T, quiet map[string]bool, method string, handlerErr error) string {
	t.Helper()
	if err := flag.Set("logtostderr", "true"); err != nil {
		t.Fatalf("set logtostderr: %v", err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	orig := os.Stderr
	os.Stderr = w
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()

	ic := logmw.UnaryInterceptor(quiet)
	_, _ = ic(context.Background(), nil, &grpc.UnaryServerInfo{FullMethod: method},
		func(context.Context, any) (any, error) { return "ok", handlerErr })

	glog.Flush()
	w.Close()
	os.Stderr = orig
	return <-done
}

// The whole point of the quiet set: a healthy probe every few seconds on every
// instance must not produce log lines.
func TestQuietMethodLogsNothingWhenItSucceeds(t *testing.T) {
	if out := capture(t, map[string]bool{healthCheck: true}, healthCheck, nil); out != "" {
		t.Errorf("a succeeding quiet method logged %q; want nothing", out)
	}
}

// The half that makes suppression safe. A probe that starts failing is the event
// worth seeing, and a blanket filter is exactly what would hide it — so this is
// the assertion that must not be relaxed if the noise ever needs cutting further.
func TestQuietMethodStillLogsWhenItFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"unauthenticated", status.Error(codes.Unauthenticated, "missing authorization header")},
		{"unavailable", status.Error(codes.Unavailable, "not serving")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := capture(t, map[string]bool{healthCheck: true}, healthCheck, tc.err)
			if out == "" {
				t.Fatal("a failing quiet method logged nothing; a broken health probe would be invisible")
			}
			if !strings.Contains(out, healthCheck) {
				t.Errorf("log line does not name the method: %q", out)
			}
			if want := status.Code(tc.err).String(); !strings.Contains(out, want) {
				t.Errorf("log line does not carry code %s: %q", want, out)
			}
		})
	}
}

// Everything not in the set logs exactly as before, success included.
func TestNonQuietMethodAlwaysLogs(t *testing.T) {
	const m = "/jennahapi.agent.v1.MemoryService/CommitMemory"
	out := capture(t, map[string]bool{healthCheck: true}, m, nil)
	if !strings.Contains(out, ">>> ["+m+"]") {
		t.Errorf("missing entry line for a non-quiet method: %q", out)
	}
	if !strings.Contains(out, "<<< ["+m+"]") {
		t.Errorf("missing exit line for a non-quiet method: %q", out)
	}
}

// A caller that serves no infrastructure methods passes nothing and loses no logs.
func TestNilQuietSetLogsEverything(t *testing.T) {
	if out := capture(t, nil, healthCheck, nil); out == "" {
		t.Error("nil quiet set suppressed a log line; it must silence nothing")
	}
}
