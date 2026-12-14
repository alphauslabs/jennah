package authorizemw

// Authorization of the memory-vocabulary surface (add-memory-ontology).
//
// TestManagementGatedMethodsRefuseAPIKeys already sweeps every management-gated
// method, so it covers the two writes here automatically. These tests are the
// NAMED versions of the same guarantees, and they earn their place by failing for
// a different reason: the sweep would keep passing if someone re-registered
// DeclareMemoryVocabulary under a non-management permission, because the method
// would simply drop out of the set being swept. These assert the class itself.

import (
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc/codes"
)

// Declaring and removing must be management-class at BOTH levels. The permission
// being management-class is what bars a key; the registry mapping is what makes
// these methods use it.
func TestVocabularyWritesAreManagementClass(t *testing.T) {
	for _, method := range []string{
		agentpb.MemoryService_DeclareMemoryVocabulary_FullMethodName,
		agentpb.MemoryService_RemoveMemoryVocabulary_FullMethodName,
	} {
		perm, gated := authz.RequiredPermission(method)
		if !gated {
			t.Errorf("%s is not registry-gated; authorizemw fails closed, so it is denied for everyone", method)
			continue
		}
		if perm != authz.AgentVocabularyManage {
			t.Errorf("%s is gated on %q, want %q", method, perm, authz.AgentVocabularyManage)
		}
		if !authz.IsManagement(perm) {
			t.Errorf("%s is gated on %q, which is NOT management-class: an agent-authenticated key could "+
				"then retune the classification of its own memory", method, perm)
		}
	}
}

// An API-key principal cannot declare or remove at either level, including one
// whose stored scope names the permission outright. The level is carried in the
// request body rather than the method, so refusing the method refuses both levels.
func TestVocabularyWritesRefuseAPIKeyPrincipal(t *testing.T) {
	for _, method := range []string{
		agentpb.MemoryService_DeclareMemoryVocabulary_FullMethodName,
		agentpb.MemoryService_RemoveMemoryVocabulary_FullMethodName,
	} {
		for _, id := range []*authctx.Identity{
			// Unscoped: resolves to the member default, which holds no
			// management-class permission.
			{UserID: "u", EnterpriseID: "e", ViaAPIKey: true},
			// Scope names the permission outright. Key creation rejects this, but
			// the stored set is filtered again at resolution so the guarantee does
			// not depend on how the row came to exist.
			{UserID: "u", EnterpriseID: "e", ViaAPIKey: true,
				Scopes: []string{string(authz.AgentVocabularyManage)}},
		} {
			// nil resolver: a key principal never consults it.
			ran, err := invoke(t, nil, id, method)
			if ran {
				t.Errorf("%s reached the handler for an API-key caller with scopes=%v", method, id.Scopes)
				continue
			}
			if code(err) != codes.PermissionDenied {
				t.Errorf("%s for an API-key caller with scopes=%v: got %v, want PermissionDenied",
					method, id.Scopes, err)
			}
		}
	}
}

// Reading is NOT management-class: learning what classifies a scope's memory is a
// different act from changing it. A caller holding ONLY settings.enterprise:read
// reaches the handler.
func TestVocabularyReadNeedsOnlyEnterpriseRead(t *testing.T) {
	method := agentpb.MemoryService_GetMemoryVocabulary_FullMethodName

	perm, gated := authz.RequiredPermission(method)
	if !gated {
		t.Fatalf("%s is not registry-gated", method)
	}
	if perm != authz.AgentVocabularyRead {
		t.Errorf("%s is gated on %q, want %q", method, perm, authz.AgentVocabularyRead)
	}
	if authz.IsManagement(perm) {
		t.Errorf("%s is gated on management-class %q, so no API key could ever read the vocabulary "+
			"governing its own memory", method, perm)
	}

	r := fakeResolver{perms: authz.NewSet(authz.AgentVocabularyRead)}
	id := &authctx.Identity{UserID: "u", EnterpriseID: "e"}
	ran, err := invoke(t, r, id, method)
	if err != nil || !ran {
		t.Fatalf("a caller holding only settings.enterprise:read could not read the vocabulary: ran=%v err=%v", ran, err)
	}

	// And the read permission alone does NOT buy the writes, so the read being
	// weaker did not widen anything.
	for _, w := range []string{
		agentpb.MemoryService_DeclareMemoryVocabulary_FullMethodName,
		agentpb.MemoryService_RemoveMemoryVocabulary_FullMethodName,
	} {
		ran, err := invoke(t, r, id, w)
		if ran {
			t.Errorf("%s reached the handler for a caller holding only settings.enterprise:read", w)
			continue
		}
		if code(err) != codes.PermissionDenied {
			t.Errorf("%s with only the read permission: got %v, want PermissionDenied", w, err)
		}
	}
}
