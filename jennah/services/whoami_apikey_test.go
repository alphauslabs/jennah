package services

import (
	"context"
	"testing"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authorizemw"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/google/uuid"
)

// keyCtx is an API-key caller, as authmw resolves one: the key's creator as the
// user, the key's id, and the key's own scopes.
func keyCtx(keyID, enterpriseID string, scopes ...string) context.Context {
	return authctx.With(context.Background(), &authctx.Identity{
		UserID: "u-creator", EnterpriseID: enterpriseID, Tier: "trial",
		ViaAPIKey: true, APIKeyID: keyID, Scopes: scopes,
	})
}

func TestWhoAmI_UserTokenHasNoAPIKey(t *testing.T) {
	s := &service{appdata: &app.Data{}}
	resp, err := s.WhoAmI(ctxAs("user-9", "ent-1", "x@y.com"), &authpb.WhoAmIRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetApiKey() != nil {
		t.Fatalf("a user token must report no api key, got %v", resp.GetApiKey())
	}
}

func TestWhoAmI_KeyWithoutStoreIsUnknownNotAFailure(t *testing.T) {
	s := &service{appdata: &app.Data{}}
	resp, err := s.WhoAmI(keyCtx("k-1", "ent-1"), &authpb.WhoAmIRequest{})
	if err != nil || resp.GetApiKey() != nil {
		t.Fatalf("want success with no api key, got %v, %v", resp.GetApiKey(), err)
	}
}

func TestWhoAmI_ReportsCallingKey_E2E(t *testing.T) {
	ctx := context.Background()
	s := newAuthService(t, ctx)
	st := s.appdata.AuthStore
	ent := "ent-" + uuid.NewString()
	mw := authorizemw.UnaryInterceptor(st)
	whoami := func(ctx context.Context) (*authpb.WhoAmIResponse, error) {
		return callVia(t, mw, ctx, authpb.AuthService_WhoAmI_FullMethodName, &authpb.WhoAmIRequest{}, s.WhoAmI)
	}
	mint := func(label string, expires *time.Time, scopes ...string) *authstore.APIKey {
		k, err := st.CreateAPIKey(ctx, authstore.CreateAPIKeyInput{
			EnterpriseID: ent, CreatedByUserID: "u-creator", Label: label, Last4: "ab12",
			KeyHash: "hash-" + uuid.NewString(), ExpiresAt: expires, Scopes: scopes,
			DatasetSelectors: []string{"guardrail.msp_a.123456789012.inbox"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return k
	}

	t.Run("a narrow key with an expiry", func(t *testing.T) {
		exp := time.Date(2027, 11, 11, 0, 0, 0, 0, time.UTC)
		k := mint("writer", &exp, "datastore.data:write")
		resp, err := whoami(keyCtx(k.KeyID, ent, "datastore.data:write"))
		if err != nil {
			t.Fatalf("a key whose only scope is datastore.data:write must be able to describe itself: %v", err)
		}
		got := resp.GetApiKey()
		if got.GetKeyId() != k.KeyID || got.GetLabel() != "writer" || got.GetLast4() != "ab12" {
			t.Fatalf("api key: %+v", got)
		}
		if !got.GetExpiresAt().AsTime().Equal(exp) {
			t.Fatalf("expires_at: want %v, got %v", exp, got.GetExpiresAt().AsTime())
		}
		if len(got.GetDatasetSelectors()) != 1 || len(got.GetScopes()) != 1 {
			t.Fatalf("a key sees its own scopes and selectors: %+v", got)
		}
	})

	t.Run("a key that never expires", func(t *testing.T) {
		k := mint("reader", nil, "datastore.data:read")
		resp, err := whoami(keyCtx(k.KeyID, ent, "datastore.data:read"))
		if err != nil {
			t.Fatal(err)
		}
		if resp.GetApiKey() == nil || resp.GetApiKey().GetExpiresAt() != nil {
			t.Fatalf("want the key with no expiry, got %+v", resp.GetApiKey())
		}
	})

	t.Run("an unreadable key is omitted, not a failure", func(t *testing.T) {
		resp, err := whoami(keyCtx("no-such-key-"+uuid.NewString(), ent, "datastore.data:read"))
		if err != nil || resp.GetApiKey() != nil {
			t.Fatalf("want success with no api key, got %v, %v", resp.GetApiKey(), err)
		}
	})
}
