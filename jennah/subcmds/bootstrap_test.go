package subcmds

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/internal/pgtest"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	jstorage "github.com/alphauslabs/jennah/pkg/storage"
	pgstorage "github.com/alphauslabs/jennah/pkg/storage/postgres"
	"github.com/alphauslabs/jennah/pkg/token"
)

func TestResolveBootstrapScopes(t *testing.T) {
	def, err := resolveBootstrapScopes(nil)
	if err != nil {
		t.Fatalf("resolveBootstrapScopes(nil): %v", err)
	}
	if len(def) == 0 {
		t.Fatal("expected non-empty default bootstrap scopes")
	}
	set := authz.PermissionSetFromStrings(def)
	for _, want := range []authz.Permission{
		authz.AgentAgentsCreate,
		authz.DatastoreDatasetsCreate,
		authz.DatastoreSchemaManage,
		authz.ApprovalRequestsCreate,
	} {
		if !set.Has(want) {
			t.Errorf("default bootstrap scopes missing %q", want)
		}
	}
	for _, s := range def {
		if authz.IsManagement(authz.Permission(s)) {
			t.Errorf("default bootstrap scopes must not include management permission %q", s)
		}
	}

	explicit, err := resolveBootstrapScopes([]string{
		" " + string(authz.AgentAgentsRead) + " ",
		string(authz.AgentMemoryRead),
		string(authz.AgentAgentsRead),
	})
	if err != nil {
		t.Fatalf("resolveBootstrapScopes(explicit): %v", err)
	}
	if len(explicit) != 2 || explicit[0] != string(authz.AgentAgentsRead) || explicit[1] != string(authz.AgentMemoryRead) {
		t.Fatalf("explicit scopes = %v, want deduped 2 entries", explicit)
	}

	if _, err := resolveBootstrapScopes([]string{"not.a:permission"}); err == nil {
		t.Fatal("expected error for unknown permission")
	}
	if _, err := resolveBootstrapScopes([]string{string(authz.IAMApiKeysCreate)}); err == nil {
		t.Fatal("expected error for management-class permission")
	}
}

func TestWriteBootstrapResult(t *testing.T) {
	res := &bootstrapResult{
		UserID:       "usr-1",
		EnterpriseID: "ent-1",
		Email:        "dev@localhost",
		IsNewUser:    true,
		KeyID:        "key-1",
		Last4:        "abcd",
		APIKey:       "jennah_sk_testsecretabcd",
	}

	var rawBuf bytes.Buffer
	if err := writeBootstrapResult(&rawBuf, res, true); err != nil {
		t.Fatalf("writeBootstrapResult(raw): %v", err)
	}
	if rawBuf.String() != "jennah_sk_testsecretabcd\n" {
		t.Fatalf("raw output = %q, want single key line", rawBuf.String())
	}

	var humanBuf bytes.Buffer
	if err := writeBootstrapResult(&humanBuf, res, false); err != nil {
		t.Fatalf("writeBootstrapResult(human): %v", err)
	}
	out := humanBuf.String()
	for _, want := range []string{"created new account and enterprise", "dev@localhost", "ent-1", "jennah_sk_testsecretabcd", "jnh whoami"} {
		if !strings.Contains(out, want) {
			t.Errorf("human output missing %q:\n%s", want, out)
		}
	}
}

func TestBootstrapAccountAndKey_Postgres(t *testing.T) {
	pool := pgtest.Open(t)
	ctx := context.Background()

	bundle, err := pgstorage.OpenWithPool(pool, pgstorage.Options{CommitKeyRetentionDays: 7})
	if err != nil {
		t.Fatalf("OpenWithPool: %v", err)
	}
	if err := bundle.Migrate(ctx, jstorage.MigrateOptions{ControlPlaneOnly: true, EmbeddingDimensions: 4}); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	if _, err := bootstrapAccountAndKey(ctx, bundle.Auth, bootstrapOptions{Email: "   "}); err == nil {
		t.Fatal("expected error for empty email")
	}
	if _, err := bootstrapAccountAndKey(ctx, bundle.Auth, bootstrapOptions{Email: "dev@localhost", ExpiresIn: -time.Minute}); err == nil {
		t.Fatal("expected error for negative expires-in")
	}

	first, err := bootstrapAccountAndKey(ctx, bundle.Auth, bootstrapOptions{
		Email:          "Dev@Localhost",
		DisplayName:    "Local Admin",
		EnterpriseName: "Local Dev",
		Label:          "local-cli",
	})
	if err != nil {
		t.Fatalf("first bootstrapAccountAndKey: %v", err)
	}
	if !first.IsNewUser {
		t.Fatal("expected first run IsNewUser = true")
	}
	if first.Email != "dev@localhost" {
		t.Fatalf("Email = %q, want normalized dev@localhost", first.Email)
	}
	if !strings.HasPrefix(first.APIKey, token.APIKeyPrefix) {
		t.Fatalf("APIKey = %q, want prefix %q", first.APIKey, token.APIKeyPrefix)
	}

	role, err := bundle.Auth.RoleFor(ctx, first.UserID, first.EnterpriseID)
	if err != nil {
		t.Fatalf("RoleFor: %v", err)
	}
	if role != authstore.RoleRoot {
		t.Fatalf("RoleFor = %q, want %q", role, authstore.RoleRoot)
	}

	resolved, err := bundle.Auth.ResolveAPIKey(ctx, token.HashAPIKey(first.APIKey), time.Now())
	if err != nil {
		t.Fatalf("ResolveAPIKey: %v", err)
	}
	if resolved.EnterpriseID != first.EnterpriseID || resolved.CreatedByUserID != first.UserID {
		t.Fatalf("resolved key mismatch: %+v", resolved)
	}
	for name, sels := range map[string][]string{
		"agent":   resolved.AgentSelectors,
		"dataset": resolved.DatasetSelectors,
		"subject": resolved.SubjectSelectors,
	} {
		if len(sels) != 1 || sels[0] != string(authz.BlanketSelector) {
			t.Errorf("expected blanket selector for namespace %q, got %v", name, sels)
		}
	}
	perms := authz.PermissionSetFromStrings(resolved.Scopes)
	if !perms.Has(authz.AgentAgentsCreate) || !perms.Has(authz.DatastoreSchemaManage) {
		t.Fatalf("expected agent and datastore schema permissions on bootstrapped key, got %v", resolved.Scopes)
	}

	// Re-running with the same email reuses the account and enterprise and mints a fresh key.
	second, err := bootstrapAccountAndKey(ctx, bundle.Auth, bootstrapOptions{
		Email:     "dev@localhost",
		Label:     "local-ci",
		ExpiresIn: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("second bootstrapAccountAndKey: %v", err)
	}
	if second.IsNewUser {
		t.Fatal("expected second run IsNewUser = false")
	}
	if second.UserID != first.UserID || second.EnterpriseID != first.EnterpriseID {
		t.Fatalf("expected reused account/enterprise (%s, %s), got (%s, %s)",
			first.UserID, first.EnterpriseID, second.UserID, second.EnterpriseID)
	}
	if second.APIKey == first.APIKey || second.KeyID == first.KeyID {
		t.Fatal("expected distinct API key on second bootstrap run")
	}
	if second.ExpiresAt == nil || !second.ExpiresAt.After(time.Now().Add(23*time.Hour)) {
		t.Fatalf("expected ExpiresAt ~24h from now, got %v", second.ExpiresAt)
	}
}
