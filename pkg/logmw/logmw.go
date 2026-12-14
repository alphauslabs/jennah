// Package logmw is the request-logging middleware: a unary interceptor that
// times each gRPC call end-to-end and logs its full method, latency, and
// resulting status code. It sits at the head of the interceptor chain so the
// measured latency covers the whole RPC — auth and entitlement middleware plus
// the handler — mirroring the per-call latency the authstore layer already logs
// for Spanner ([spanner] ...).
package logmw

import (
	"context"
	"time"

	"github.com/golang/glog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// UnaryInterceptor returns a unary interceptor that logs one line per RPC:
//
//	[grpc] <FullMethod>: latency=<d> code=<code>
//
// Install it first in grpc.ChainUnaryInterceptor so its timer brackets every
// other interceptor and the handler.
//
// quiet names methods whose SUCCESSFUL calls are not worth a log line — the load
// balancer's health probe, which arrives every few seconds per prober, on every
// instance, forever. Left logging, it is the highest-volume method on the server
// by a wide margin and buries everything else.
//
// A quiet method is silenced only while it SUCCEEDS. A non-OK result logs exactly
// as any other RPC would, because a health probe that starts failing — returning
// NOT_SERVING, or being rejected by an interceptor because someone removed its
// allowlist entry — is precisely the event worth seeing, and it is the one a
// blanket filter would hide. Suppressing the boring case is a volume decision;
// suppressing the interesting one would be a monitoring gap.
//
// A nil or empty map logs everything, which is what any caller that does not
// serve infrastructure methods should pass.
func UnaryInterceptor(quiet map[string]bool) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		hushed := quiet[info.FullMethod]
		if !hushed {
			glog.Infof(">>> [%s]", info.FullMethod)
		}
		start := time.Now()
		resp, err := handler(ctx, req)
		if !hushed || status.Code(err) != codes.OK {
			glog.Infof("<<< [%s] latency=%v code=%v", info.FullMethod, time.Since(start), status.Code(err))
		}
		return resp, err
	}
}
