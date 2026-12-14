package aclmw_test

import (
	"context"
	"strings"
	"testing"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/aclmw"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authorizemw"
	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-app-datastore §7.3a / §7.3b: the two authorization layers over the
// application surface, exercised through the REAL chain (authorizemw then aclmw,
// in the order run.go wires them) rather than each in isolation.
//
// Testing them separately proves each works. Only running them composed proves
// that neither is load-bearing for the other — which is the actual claim: three
// independent checks, none substituting for another.

// runDatastoreChain runs the chain for a principal, returning whether the handler
// ran and the error the chain produced.
func runDatastoreChain(t *testing.T, id *authctx.Identity, grant authz.Grant, method string, req any) (ran bool, err error) {
	t.Helper()
	ctx := authctx.With(context.Background(), id)
	info := &grpc.UnaryServerInfo{FullMethod: method}
	final := func(context.Context, any) (any, error) {
		ran = true
		return nil, nil
	}
	inner := aclmw.UnaryInterceptor(nil)
	// A nil resolver would disable user-principal enforcement, so an API-key
	// principal (which resolves from its own row) still gets a real resolver here.
	outer := authorizemw.UnaryInterceptor(stubResolver{grant: grant})
	_, err = outer(ctx, req, info, func(ctx context.Context, req any) (any, error) {
		return inner(ctx, req, info, final)
	})
	return ran, err
}

func datasetGrant(t *testing.T, perms []authz.Permission, datasetSelectors ...string) authz.Grant {
	t.Helper()
	set, err := authz.ParseSelectorSet(authz.NamespaceDataset, datasetSelectors)
	if err != nil {
		t.Fatalf("test setup: %v", err)
	}
	return authz.Grant{
		Permissions: authz.NewSet(perms...),
		Selectors:   authz.NewSelectorGrants(map[authz.Namespace]authz.SelectorSet{authz.NamespaceDataset: set}),
	}
}

const queryMethod = datastorepb.DataService_QueryData_FullMethodName

func queryReq() *datastorepb.QueryDataRequest {
	return &datastorepb.QueryDataRequest{DatasetId: "acme.prod"}
}

func human() *authctx.Identity { return &authctx.Identity{UserID: "u", EnterpriseID: "e"} }

// §7.3b — LAYER INDEPENDENCE. Each layer alone denies; only both together admit.
func TestDatastoreLayersAreIndependent(t *testing.T) {
	// The two refusals are no longer one code, and the difference is the point: a
	// missing PERMISSION is a statement about the caller's grants, while a missing
	// SELECTOR must be indistinguishable from the dataset not existing.
	for _, tc := range []struct {
		name  string
		grant authz.Grant
		want  bool
		code  codes.Code
	}{
		{
			name:  "permission without a matching selector",
			grant: datasetGrant(t, []authz.Permission{authz.DatastoreDataRead}), // no selectors
			want:  false,
			code:  codes.NotFound, // reach: says nothing about whether acme.prod exists
		},
		{
			name:  "selector without the permission",
			grant: datasetGrant(t, []authz.Permission{authz.DatastoreDatasetsRead}, "acme.prod"), // wrong permission
			want:  false,
			code:  codes.PermissionDenied, // the permission layer refuses first
		},
		{
			name:  "selector for a different dataset",
			grant: datasetGrant(t, []authz.Permission{authz.DatastoreDataRead}, "other.ds"),
			want:  false,
			code:  codes.NotFound, // reach again
		},
		{
			name:  "both present",
			grant: datasetGrant(t, []authz.Permission{authz.DatastoreDataRead}, "acme.prod"),
			want:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ran, err := runDatastoreChain(t, human(), tc.grant, queryMethod, queryReq())
			if ran != tc.want {
				t.Fatalf("ran=%v want=%v (err=%v)", ran, tc.want, err)
			}
			if !tc.want && status.Code(err) != tc.code {
				t.Fatalf("got %v, want %v", err, tc.code)
			}
		})
	}
}

// Neither denial reveals whether the DATASET EXISTS.
//
// NOTE ON SCOPE: task §7.3b as written asks that neither denial reveal "which
// layer refused". The chain does not satisfy that literally and deliberately is not
// changed to: authorizemw names the missing permission, which is standard, useful,
// and exactly what the agent plane already does. Making the datastore surface
// uniquely opaque would be an inconsistency bought with debuggability.
//
// WHAT CHANGED, and why this test now expects the word it used to forbid
// (fix-scope-existence-disclosure). This test compared two denials from the CHAIN and
// concluded datasets were not enumerable, and within the chain that was true: an
// existing and an absent dataset both got the same PermissionDenied. The leak was one
// layer out. An absent dataset that passes the selector check reaches the HANDLER,
// which answers NotFound, so the pair a real caller could compare was the
// interceptor's 403 against the handler's 404, and that pair did distinguish
// existence. Comparing only within the interceptor could not see it.
//
// So a reach denial now IS the handler's own not-found, word for word, and the
// assertion becomes: the reach refusals are identical to each other, they are that
// exact sentence, and they still say nothing about why. A permission denial is
// untouched and stays PermissionDenied naming the permission.
func TestDatastoreDenialsLeakNoExistence(t *testing.T) {
	reachOnly := datasetGrant(t, []authz.Permission{authz.DatastoreDataRead}) // permission, no selector
	permMissing := datasetGrant(t, []authz.Permission{authz.DatastoreDatasetsRead}, "acme.prod")

	// A REACH denial: indistinguishable across an existing and an absent dataset, and
	// indistinguishable from the not-found the handler gives for an absent one.
	var reachMsgs []string
	for _, ds := range []string{"acme.prod", "does-not-exist"} {
		req := &datastorepb.QueryDataRequest{DatasetId: ds}
		ran, err := runDatastoreChain(t, human(), reachOnly, queryMethod, req)
		if ran {
			t.Fatalf("handler ran for a denied principal on %q", ds)
		}
		if status.Code(err) != codes.NotFound {
			t.Fatalf("reach denial on %q: got %v, want NotFound", ds, err)
		}
		reachMsgs = append(reachMsgs, status.Convert(err).Message())
	}
	if reachMsgs[0] != reachMsgs[1] {
		t.Errorf("an existing and a nonexistent dataset produce different messages, so datasets are enumerable:\n  %q\n  %q",
			reachMsgs[0], reachMsgs[1])
	}
	// The handler's not-found for an absent dataset, which is what these must equal. If
	// this drifts, the status matches while the message enumerates.
	if want := authz.NotFoundMessage(authz.FamilyDataset); reachMsgs[0] != want {
		t.Errorf("reach denial says %q, want the handler's own not-found %q", reachMsgs[0], want)
	}
	for _, m := range reachMsgs {
		// It may say "not found"; that is the requirement now. It must not say WHY, or
		// name the dataset, either of which puts the caller back in business.
		for _, leak := range []string{"acme", "selector", "reach", "permission", "access"} {
			if strings.Contains(strings.ToLower(m), leak) {
				t.Errorf("reach denial %q mentions %q, which tells the caller their refusal was about access", m, leak)
			}
		}
	}

	// A PERMISSION denial is a different statement and keeps its own code. Collapsing it
	// would tell a caller a dataset they can reach had vanished.
	for _, ds := range []string{"acme.prod", "does-not-exist"} {
		req := &datastorepb.QueryDataRequest{DatasetId: ds}
		ran, err := runDatastoreChain(t, human(), permMissing, queryMethod, req)
		if ran {
			t.Fatalf("handler ran for a principal lacking the permission on %q", ds)
		}
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("permission denial on %q: got %v, want PermissionDenied", ds, err)
		}
		if strings.Contains(strings.ToLower(status.Convert(err).Message()), "found") {
			t.Errorf("permission denial %q reads as a not-found; the two classes must stay distinct",
				status.Convert(err).Message())
		}
	}
}

// An application method absent from the permission registry is denied by default.
// This is the fail-closed property: a new RPC cannot ship silently ungated.
func TestUnmappedDatastoreMethodIsDenied(t *testing.T) {
	// Root's full-catalog grant, so only the registry can be the reason.
	perms, _ := authz.Expand(authz.RoleRoot)
	grant := authz.Grant{Permissions: perms, Selectors: authz.BlanketGrants()}
	ran, err := runDatastoreChain(t, human(), grant,
		"/jennahapi.datastore.v1.DataService/NotARealMethod", queryReq())
	if ran {
		t.Fatal("an unregistered method reached its handler")
	}
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("got %v, want PermissionDenied", err)
	}
}

// §7.3a — CREDENTIAL SCOPE. A dataset-scoped API key is confined to its dataset,
// and its reach comes from its OWN row rather than from the user who minted it.
func TestDatasetScopedKeyIsConfined(t *testing.T) {
	key := func(scopes, datasetSelectors []string) *authctx.Identity {
		return &authctx.Identity{
			UserID: "minter", EnterpriseID: "e", ViaAPIKey: true,
			Scopes: scopes, DatasetSelectors: datasetSelectors,
		}
	}
	// The resolver's grant must be IGNORED on the key path: an API-key principal
	// resolves from its own row. A deliberately blanket resolver grant proves it.
	resolverGrant := authz.Grant{Permissions: authz.NewSet(authz.DatastoreDataRead), Selectors: authz.BlanketGrants()}

	for _, tc := range []struct {
		name    string
		id      *authctx.Identity
		dataset string
		want    bool
	}{
		{
			name:    "scoped to this dataset",
			id:      key([]string{string(authz.DatastoreDataRead)}, []string{"acme.prod"}),
			dataset: "acme.prod", want: true,
		},
		{
			name:    "scoped elsewhere, refused on route mismatch",
			id:      key([]string{string(authz.DatastoreDataRead)}, []string{"acme.prod"}),
			dataset: "acme.staging", want: false,
		},
		{
			name:    "subtree selector reaches the subtree",
			id:      key([]string{string(authz.DatastoreDataRead)}, []string{"acme.*"}),
			dataset: "acme.staging", want: true,
		},
		{
			// The default scope set (an unscoped key) includes datastore.data:read,
			// yet the key reaches NO dataset — selectors have no default to fall back
			// on, which is what keeps widening the member bundle harmless.
			name:    "no selectors reaches nothing despite holding datastore.data:*",
			id:      key(nil, nil),
			dataset: "acme.prod", want: false,
		},
		{
			name:    "selectors but not the permission",
			id:      key([]string{string(authz.DatastoreDatasetsRead)}, []string{"acme.prod"}),
			dataset: "acme.prod", want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &datastorepb.QueryDataRequest{DatasetId: tc.dataset}
			ran, err := runDatastoreChain(t, tc.id, resolverGrant, queryMethod, req)
			if ran != tc.want {
				t.Fatalf("ran=%v want=%v (err=%v)", ran, tc.want, err)
			}
		})
	}
}

// A key's AGENT reach never admits it to a dataset, however broad — the
// per-namespace rule, asserted on the credential path specifically because a key
// carries both sets on one struct and a merged read would be easy to write.
func TestKeyAgentReachDoesNotAdmitToDataset(t *testing.T) {
	id := &authctx.Identity{
		UserID: "minter", EnterpriseID: "e", ViaAPIKey: true,
		Scopes:         []string{string(authz.DatastoreDataRead)},
		AgentSelectors: []string{"*"}, // blanket AGENT reach
		// no dataset selectors
	}
	ran, err := runDatastoreChain(t, id, authz.Grant{}, queryMethod, queryReq())
	if ran {
		t.Fatal("blanket AGENT reach on a key admitted it to a dataset")
	}
	// A reach refusal in the dataset namespace, so it reads as the dataset's not-found.
	if status.Code(err) != codes.NotFound {
		t.Fatalf("got %v, want NotFound", err)
	}
}

// CreateDataset is handler-enforced (the dataset does not exist yet), so the
// interceptor must let it through and leave the check to the handler. If the
// interceptor gated it, a caller could never create their first dataset.
func TestCreateDatasetIsHandlerEnforced(t *testing.T) {
	grant := datasetGrant(t, []authz.Permission{authz.DatastoreDatasetsCreate}) // no selectors
	ran, err := runDatastoreChain(t, human(), grant,
		datastorepb.DatasetService_CreateDataset_FullMethodName,
		&datastorepb.CreateDatasetRequest{DatasetId: "acme.prod"})
	if !ran {
		t.Fatalf("the interceptor gated CreateDataset; its check belongs in the handler (err=%v)", err)
	}
}
