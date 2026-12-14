package authstore_test

import (
	"context"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/token"
)

// ResolveAPIKeyByID (add-remote-mcp) answers for a key, found by id, exactly what
// ResolveAPIKey answers for the same key found by its secret: the key's current
// scopes and reach while it is live, and ErrAPIKeyInvalid once it is revoked or
// expired. A submitted formation re-establishes its submitter through it, so a key
// revoked after submitting stops the work it submitted.
func TestResolveAPIKeyByID(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	now := time.Now()

	acc, err := st.UpsertAccount(ctx, authstore.UpsertInput{Provider: "google", ProviderUID: uniq("sub-byid"), Email: "byid@b.com", EmailVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	entID, userID := acc.ActiveEnterpriseID, acc.UserID

	mint := func(expires *time.Time) *authstore.APIKey {
		t.Helper()
		k, err := st.CreateAPIKey(ctx, authstore.CreateAPIKeyInput{
			EnterpriseID: entID, CreatedByUserID: userID, Label: "byid", Last4: "abcd",
			KeyHash:        token.HashAPIKey(token.APIKeyPrefix + uniq("secret")),
			ExpiresAt:      expires,
			Scopes:         []string{"agent.memory:read", "agent.memory:write"},
			AgentSelectors: []string{"support.bot-01"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return k
	}

	live := mint(nil)
	rk, err := st.ResolveAPIKeyByID(ctx, live.KeyID, now)
	if err != nil {
		t.Fatalf("live key: %v", err)
	}
	if rk.EnterpriseID != entID || rk.CreatedByUserID != userID || rk.KeyID != live.KeyID || rk.Tier == "" {
		t.Errorf("live key resolved to %+v", rk)
	}
	if len(rk.AgentSelectors) != 1 || rk.AgentSelectors[0] != "support.bot-01" || len(rk.Scopes) != 2 {
		t.Errorf("live key carries scopes %v and selectors %v", rk.Scopes, rk.AgentSelectors)
	}

	if _, err := st.RevokeAPIKey(ctx, entID, live.KeyID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ResolveAPIKeyByID(ctx, live.KeyID, time.Now()); err != authstore.ErrAPIKeyInvalid {
		t.Errorf("revoked key: want ErrAPIKeyInvalid, got %v", err)
	}

	soon := now.Add(time.Hour)
	expiring := mint(&soon)
	if _, err := st.ResolveAPIKeyByID(ctx, expiring.KeyID, now); err != nil {
		t.Errorf("key before its expiry: %v", err)
	}
	if _, err := st.ResolveAPIKeyByID(ctx, expiring.KeyID, soon.Add(time.Second)); err != authstore.ErrAPIKeyInvalid {
		t.Errorf("expired key: want ErrAPIKeyInvalid, got %v", err)
	}

	if _, err := st.ResolveAPIKeyByID(ctx, uniq("no-such-key"), now); err != authstore.ErrAPIKeyInvalid {
		t.Errorf("unknown key id: want ErrAPIKeyInvalid, got %v", err)
	}
}
