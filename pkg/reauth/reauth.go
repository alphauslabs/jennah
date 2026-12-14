// Package reauth re-establishes a principal's authority for work the platform runs
// after the request that asked for it has gone (add-remote-mcp: a submitted
// formation runs on a goroutine, or on another node after recovery, long after its
// SubmitFormation returned).
//
// IT RUNS THE SERVER'S OWN INTERCEPTORS, not a reimplementation of them. The
// authority a deferred formation runs with must be exactly the authority an
// equivalent request would get now: the same entitlement state, the same
// permission check, the same selector reach. Re-deriving those here would be a
// second authorization path that could drift from the first, so Authority holds the
// interceptors the server chain is built from, minus the two that only make sense
// for a live request (request logging, and credential verification, which a
// deferred principal replaces with IdentityForPrincipal).
package reauth

import (
	"context"
	"errors"

	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authmw"
	"google.golang.org/grpc"
)

// Authority rebuilds request contexts for deferred work.
type Authority struct {
	principals   authmw.PrincipalResolver
	interceptors []grpc.UnaryServerInterceptor
}

// New returns an Authority resolving principals through r and authorizing through
// interceptors, applied in order. Pass the server chain's interceptors that follow
// credential verification, in the server's order.
func New(r authmw.PrincipalResolver, interceptors ...grpc.UnaryServerInterceptor) *Authority {
	return &Authority{principals: r, interceptors: interceptors}
}

// errNotReached marks a chain that returned without reaching its handler and
// without an error, which no interceptor in this server does; it is reported
// rather than read as success.
var errNotReached = errors.New("reauth: the authorization chain did not reach the handler")

// Establish returns ctx carrying the authority p has NOW for calling method with
// req, or the error the server chain would answer that call with: Unauthenticated
// for a revoked or expired key, PermissionDenied or NotFound for a permission or
// reach the principal no longer holds.
//
// req is the request the deferred work stands in for. The selector interceptor
// reads the scope from it, so it must name the scope the work will touch.
func (a *Authority) Establish(ctx context.Context, p authmw.Principal, method string, req any) (context.Context, error) {
	if a == nil {
		return nil, errors.New("reauth: no authority configured")
	}
	id, err := authmw.IdentityForPrincipal(ctx, a.principals, p)
	if err != nil {
		return nil, err
	}
	ctx = authctx.With(ctx, id)

	var out context.Context
	final := func(ctx context.Context, _ any) (any, error) {
		out = ctx
		return nil, nil
	}
	info := &grpc.UnaryServerInfo{FullMethod: method}
	handler := final
	for i := len(a.interceptors) - 1; i >= 0; i-- {
		next, ic := handler, a.interceptors[i]
		handler = func(ctx context.Context, req any) (any, error) {
			return ic(ctx, req, info, next)
		}
	}
	if _, err := handler(ctx, req); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errNotReached
	}
	return out, nil
}
