package authorizemw_test

// THE MANAGEMENT-CLASS EXCLUSION IS WHAT CLOSES THE ADMIN SURFACE TO API KEYS.
//
// This guard lives in an EXTERNAL test package so it can import jennah/subcmds and
// enumerate the methods the server actually registers — the same reason authz's
// coverage guard does. A hardcoded list of administrative RPCs would not notice the
// next one.
//
// It matters more than it used to. While the gRPC listener was unreachable from
// outside the VM, a key-authenticated caller could only arrive through the HTTP
// gateway. With the surface published (see the grpc-transport spec), routing no
// longer withholds anything: both front doors terminate on this interceptor chain,
// so whether a service credential can drive enterprise administration is decided
// here and nowhere else.

import (
	"context"
	"testing"

	"github.com/alphauslabs/jennah/jennah/subcmds"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authorizemw"
	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func runKey(t *testing.T, id *authctx.Identity, method string) (bool, error) {
	t.Helper()
	var ran bool
	ic := authorizemw.UnaryInterceptor(nil) // nil resolver: a key never consults it
	_, err := ic(authctx.With(context.Background(), id), nil,
		&grpc.UnaryServerInfo{FullMethod: method},
		func(context.Context, any) (any, error) { ran = true; return "ok", nil })
	return ran, err
}

// Every registered method gated on a management-class permission must refuse an
// API-key principal — including one whose stored scope names that very permission,
// which is the case creation-time validation alone would not cover.
func TestManagementGatedMethodsRefuseAPIKeys(t *testing.T) {
	descs := subcmds.ServiceDescs()
	if len(descs) == 0 {
		t.Fatal("no registered services to enumerate; this guard would pass vacuously")
	}
	var checked int
	for _, d := range descs {
		for _, m := range d.Methods {
			full := "/" + d.ServiceName + "/" + m.MethodName
			perm, gated := authz.RequiredPermission(full)
			if !gated || !authz.IsManagement(perm) {
				continue
			}
			checked++
			for _, id := range []*authctx.Identity{
				// An unscoped key: resolves to the member default, which holds no
				// management-class permission.
				{UserID: "u", EnterpriseID: "e", ViaAPIKey: true},
				// A key whose stored scope names the management permission outright.
				// mintAPIKey rejects this at creation; the row is filtered again at
				// resolution so the guarantee does not depend on how it was written.
				{UserID: "u", EnterpriseID: "e", ViaAPIKey: true, Scopes: []string{string(perm)}},
			} {
				ran, err := runKey(t, id, full)
				if ran {
					t.Errorf("%s (gated on management-class %q) reached the handler for an API-key caller "+
						"with scopes=%v", full, perm, id.Scopes)
					continue
				}
				if status.Code(err) != codes.PermissionDenied {
					t.Errorf("%s for an API-key caller with scopes=%v: got %v, want PermissionDenied",
						full, id.Scopes, err)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no management-gated method found among registered services; the catalog or the " +
			"registry changed shape and this guard is no longer checking anything")
	}
	t.Logf("verified %d management-gated method(s) refuse API-key callers", checked)
}

// The catalog classification the exclusion rests on. The api-keys spec names these
// eight by hand; if one is ever reclassified as data-plane it becomes carryable by
// a key, so the reclassification must be a deliberate edit here too.
func TestSpecNamedPermissionsAreManagementClass(t *testing.T) {
	for _, p := range []authz.Permission{
		authz.IAMApiKeysCreate,
		authz.IAMApiKeysRevoke,
		authz.IAMMembersInvite,
		authz.IAMMembersManage,
		authz.IAMRolesManage,
		authz.SettingsEnterpriseUpdate,
		authz.AgentAccessManage,
		authz.DatastoreAccessManage,
	} {
		if !authz.IsManagement(p) {
			t.Errorf("%q is not management-class; an API key could carry it, opening an "+
				"enterprise-administration operation to a service credential", p)
		}
	}
}
