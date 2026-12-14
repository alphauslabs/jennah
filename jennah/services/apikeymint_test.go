package services

import (
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-app-datastore §5.11 — the convenience key from CreateDataset is an ORDINARY
// key, minted by the same path as any other.
//
// These test mintAPIKey's VALIDATION half, which is what carries the guarantees and
// which runs entirely before anything is written. The store half needs a live
// backend and is covered by ds-smoke.
//
// The reason to test the shared path rather than each caller: a second minting
// implementation is how a credential eventually escapes a check the first applies.
// If mintAPIKey is the only path, proving it here proves it for both surfaces.

// A key cannot carry a scope its minter does not hold.
func TestMintRejectsScopeEscalation(t *testing.T) {
	// Caller holds only data:read.
	ctx := ctxWithGrants(t, []authz.Permission{authz.DatastoreDataRead}, nil, []string{"acme.prod"})
	if _, err := validateKeyScopes(ctx, []string{string(authz.DatastoreDataWrite)}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("granting an unheld scope: got %v, want PermissionDenied", err)
	}
	if _, err := validateKeyScopes(ctx, []string{string(authz.DatastoreDataRead)}); err != nil {
		t.Fatalf("granting a held scope was refused: %v", err)
	}
}

// A key can never hold a management-class permission, so it can never widen
// anyone's reach — including its own successor's.
func TestMintBarsManagementScopes(t *testing.T) {
	// A root, holding literally everything, still cannot put a management-class
	// permission on a key.
	perms, _ := authz.Expand(authz.RoleRoot)
	ctx := authz.WithSelectors(authz.WithPermissions(t.Context(), perms), authz.BlanketGrants())
	for _, p := range []authz.Permission{authz.DatastoreAccessManage, authz.AgentAccessManage, authz.IAMApiKeysCreate} {
		if !authz.IsManagement(p) {
			t.Fatalf("%q is not management-class; this test is checking the wrong thing", p)
		}
		if _, err := validateKeyScopes(ctx, []string{string(p)}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("management-class scope %q on a key: got %v, want InvalidArgument", p, err)
		}
	}
	// datastore.schema:manage IS grantable — it is data-plane class precisely so a
	// machine principal can declare its own tables.
	if _, err := validateKeyScopes(ctx, []string{string(authz.DatastoreSchemaManage)}); err != nil {
		t.Errorf("datastore.schema:manage was refused on a key; a service building an app must be able to declare tables: %v", err)
	}
}

// billing.usage:read is grantable to an explicitly scoped key by a caller who holds
// it (add-formation-token-usage-cli), and not by a member, who does not.
func TestMintAcceptsUsageRead(t *testing.T) {
	perms, _ := authz.Expand(authz.RoleAdmin)
	ctx := authz.WithSelectors(authz.WithPermissions(t.Context(), perms), authz.BlanketGrants())
	if _, err := validateKeyScopes(ctx, []string{string(authz.BillingUsageRead)}); err != nil {
		t.Errorf("billing.usage:read was refused on a key minted by an admin: %v", err)
	}
	member, _ := authz.Expand(authz.RoleMember)
	mctx := authz.WithPermissions(t.Context(), member)
	if _, err := validateKeyScopes(mctx, []string{string(authz.BillingUsageRead)}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("a member granted billing.usage:read to a key: got %v, want PermissionDenied", err)
	}
}

// The dataset selector on a convenience key is still anti-escalation checked. A
// caller who does not already reach the dataset cannot obtain a key for it —
// which is why CreateDataset's own reach check being redundant here is the point.
func TestMintChecksDatasetSelectorContainment(t *testing.T) {
	// Reaches analytics.* only.
	scoped := ctxWithGrants(t, []authz.Permission{authz.DatastoreDataRead}, nil, []string{"analytics.*"})
	if _, err := checkGrantableSelectors(scoped, authz.NamespaceDataset, []string{"analytics.q3"}); err != nil {
		t.Fatalf("a key inside the caller's own subtree was refused: %v", err)
	}
	for _, outside := range []string{"finance.ledger", "analyticsx.prod", "*"} {
		if _, err := checkGrantableSelectors(scoped, authz.NamespaceDataset, []string{outside}); status.Code(err) != codes.PermissionDenied {
			t.Errorf("a key for %q, outside the caller's reach: got %v, want PermissionDenied", outside, err)
		}
	}
}

// An expiry in the past is refused. Checked because the convenience path does not
// accept an expiry at all, so the shared validation is the only thing standing
// between a caller-supplied one and the store.
func TestMintRejectsPastExpiry(t *testing.T) {
	past := time.Now().Add(-time.Hour)
	req := keyRequest{Label: "x", ExpiresAt: &past}
	if req.ExpiresAt.After(time.Now()) {
		t.Fatal("test setup: the expiry is not in the past")
	}
	// mintAPIKey checks this first, before touching appdata, so a nil store is safe.
	if _, _, err := mintAPIKey(t.Context(), nil, nil, req); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a past expiry: got %v, want InvalidArgument", err)
	}
}

// The convenience key's scopes DEFAULT to the member-equivalent set, which
// includes datastore.data:read/write but NOT datastore.schema:manage — so a key
// meant to declare tables has to name that permission explicitly.
func TestDefaultKeyScopesExcludeSchemaManage(t *testing.T) {
	def := authz.DefaultAPIKeyScopes()
	for _, want := range []authz.Permission{authz.DatastoreDataRead, authz.DatastoreDataWrite} {
		if !def.Has(want) {
			t.Errorf("the default key scope set omits %q, so a convenience key could not read or write its own dataset", want)
		}
	}
	if def.Has(authz.DatastoreSchemaManage) {
		t.Error("the default key scope set includes datastore.schema:manage; declaring tables must be an explicit grant")
	}
}

// A PLAIN MEMBER CANNOT MINT A KEY THROUGH CreateDataset.
//
// This was a real escalation. The method→permission registry gates CreateApiKey on
// iam.apikeys:create, which is management-class and deliberately absent from the
// member bundle. But CreateDataset is gated on datastore.datasets:create, which the
// member bundle HOLDS — so `create_api_key: true` obtained a credential without the
// permission that exists to restrict exactly that.
//
// Centralising the minting in mintAPIKey was not sufficient on its own: the
// authority to mint lived in a registry entry attached to one RPC, so the shared
// path inherited none of it. The check now lives WITH the minting, which is the only
// place a second caller cannot route around.
func TestMintRequiresApiKeysCreate(t *testing.T) {
	memberPerms, ok := authz.Expand(authz.RoleMember)
	if !ok {
		t.Fatal("member is not a built-in role")
	}
	// The premise: a member can create a dataset but must not be able to mint a key.
	if !memberPerms.Has(authz.DatastoreDatasetsCreate) {
		t.Fatal("member cannot create a dataset; this test's premise no longer holds")
	}
	if memberPerms.Has(authz.IAMApiKeysCreate) {
		t.Fatal("member holds iam.apikeys:create; the escalation this guards is no longer possible, but check why the bundle changed")
	}

	ctx := authz.WithSelectors(
		authz.WithPermissions(t.Context(), memberPerms),
		authz.NewSelectorGrants(map[authz.Namespace]authz.SelectorSet{
			// Reaching the dataset is not the issue — minting is.
			authz.NamespaceDataset: authz.NewSelectorSet("demo.notes"),
		}))
	_, _, err := mintAPIKey(ctx, nil, nil, keyRequest{Label: "x", DatasetSelectors: []string{"demo.notes"}})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a plain member minted a key: got %v, want PermissionDenied", err)
	}

	// The gate must not fire for a role that legitimately holds the permission.
	// Asserted on the permission set rather than by calling mintAPIKey: an admin
	// passes the gate and proceeds to the store, which a nil appdata cannot serve —
	// so calling it here would panic past the point under test rather than prove
	// anything about it.
	for _, role := range []string{authz.RoleAdmin, authz.RoleRoot} {
		perms, _ := authz.Expand(role)
		if !perms.Has(authz.IAMApiKeysCreate) {
			t.Errorf("%s does not hold %q, so the gate would refuse a legitimate minter",
				role, authz.IAMApiKeysCreate)
		}
	}
}
