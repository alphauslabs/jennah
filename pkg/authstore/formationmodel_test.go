package authstore_test

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/google/uuid"
)

// --- Emulator-backed (skipped without SPANNER_EMULATOR_HOST and TEST_SPANNER_DB) ---

var externalIDRule = regexp.MustCompile(`^[A-Z2-7]{52}$`)

func TestEmulatorPrepareFormationModelIsIdempotent(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	entA, entB := uuid.NewString(), uuid.NewString()

	first, err := st.PrepareFormationModel(ctx, entA, authstore.FormationProviderBedrock, nil)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if !externalIDRule.MatchString(first.ExternalID) {
		t.Errorf("external id %q is not 32 random bytes in base32", first.ExternalID)
	}
	again, err := st.PrepareFormationModel(ctx, entA, authstore.FormationProviderBedrock, nil)
	if err != nil {
		t.Fatalf("prepare again: %v", err)
	}
	if again.ExternalID != first.ExternalID {
		t.Errorf("a repeated prepare changed the external id: %q -> %q", first.ExternalID, again.ExternalID)
	}
	other, _ := st.PrepareFormationModel(ctx, entB, authstore.FormationProviderBedrock, nil)
	if other.ExternalID == first.ExternalID {
		t.Error("two enterprises received the same external id")
	}

	// Vertex: the service account is created once, and a second prepare does not
	// call the provisioner again.
	calls := 0
	sa := func(context.Context) (string, error) { calls++; return "jbyo-abc@p.iam.gserviceaccount.com", nil }
	v1, err := st.PrepareFormationModel(ctx, entA, authstore.FormationProviderVertex, sa)
	if err != nil {
		t.Fatalf("prepare vertex: %v", err)
	}
	v2, _ := st.PrepareFormationModel(ctx, entA, authstore.FormationProviderVertex, sa)
	if v1.ServiceAccountEmail != "jbyo-abc@p.iam.gserviceaccount.com" || v2.ServiceAccountEmail != v1.ServiceAccountEmail || calls != 1 {
		t.Errorf("vertex prepare: %+v %+v calls=%d", v1, v2, calls)
	}
	if _, err := st.PrepareFormationModel(ctx, entB, authstore.FormationProviderVertex, func(context.Context) (string, error) {
		return "", errors.New("iam refused")
	}); err == nil {
		t.Error("a failed service-account creation stored setup")
	}
	if _, ok, _ := st.FormationModelSetup(ctx, entB, authstore.FormationProviderVertex); ok {
		t.Error("setup row written although the account was not created")
	}
}

func bedrockModel(ent string) authstore.FormationModel {
	return authstore.FormationModel{EnterpriseID: ent, Provider: authstore.FormationProviderBedrock,
		RoleARN: "arn:aws:iam::123456789012:role/jennah", AWSRegion: "ap-southeast-5",
		Model: "global.anthropic.claude-sonnet-5-5", MaxOutputTokens: 32000}
}

func TestEmulatorSetReplaceRemoveAreAudited(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	ent := uuid.NewString()

	if _, err := st.SetFormationModel(ctx, bedrockModel(ent), "admin-1"); !errors.Is(err, authstore.ErrFormationModelNotPrepared) {
		t.Fatalf("set before prepare: err = %v, want ErrFormationModelNotPrepared", err)
	}
	for _, p := range []string{authstore.FormationProviderBedrock, authstore.FormationProviderVertex} {
		if _, err := st.PrepareFormationModel(ctx, ent, p, func(context.Context) (string, error) { return "sa@p.iam.gserviceaccount.com", nil }); err != nil {
			t.Fatal(err)
		}
	}

	set1, err := st.SetFormationModel(ctx, authstore.FormationModel{EnterpriseID: ent, Provider: authstore.FormationProviderVertex,
		VertexProject: "acme-ml", VertexLocation: "us-central1", Model: "gemini-3.8-flash", ThinkingLevel: "high"}, "admin-1")
	if err != nil {
		t.Fatalf("set vertex: %v", err)
	}
	// Replace with a bedrock model: still exactly one model.
	set2, err := st.SetFormationModel(ctx, bedrockModel(ent), "admin-2")
	if err != nil {
		t.Fatalf("set bedrock: %v", err)
	}
	if set2.Version <= set1.Version {
		t.Errorf("versions %d then %d", set1.Version, set2.Version)
	}
	got, ok, err := st.FormationModel(ctx, ent)
	if err != nil || !ok {
		t.Fatalf("read: ok=%v err=%v", ok, err)
	}
	setup, _, _ := st.FormationModelSetup(ctx, ent, authstore.FormationProviderBedrock)
	if got.Provider != authstore.FormationProviderBedrock || got.VertexProject != "" || got.Version != set2.Version ||
		got.UpdatedBy != "admin-2" || got.ExternalID == "" || got.ExternalID != setup.ExternalID {
		t.Errorf("read back %+v", got)
	}

	removed, err := st.RemoveFormationModel(ctx, ent, "admin-1")
	if err != nil || !removed {
		t.Fatalf("remove: removed=%v err=%v", removed, err)
	}
	if again, _ := st.RemoveFormationModel(ctx, ent, "admin-1"); again {
		t.Error("removing nothing reported a removal")
	}
	if _, ok, _ := st.FormationModel(ctx, ent); ok {
		t.Error("model still present after remove")
	}

	// A version is never reused after a remove.
	set3, err := st.SetFormationModel(ctx, bedrockModel(ent), "admin-1")
	if err != nil {
		t.Fatal(err)
	}
	if set3.Version <= set2.Version {
		t.Errorf("version %d reused after remove (previous %d)", set3.Version, set2.Version)
	}

	changes, err := st.FormationModelChanges(ctx, ent, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ action, user, provider string }{
		{"set", "admin-1", "bedrock"}, {"remove", "admin-1", "bedrock"}, {"set", "admin-2", "bedrock"}, {"set", "admin-1", "vertex"},
	}
	if len(changes) != len(want) {
		t.Fatalf("changes = %d, want %d: %+v", len(changes), len(want), changes)
	}
	for i, w := range want {
		c := changes[i]
		if c.Action != w.action || c.UserID != w.user || c.Model.Provider != w.provider || c.ChangedAt.IsZero() {
			t.Errorf("change %d = %+v, want %+v", i, c, w)
		}
	}
}

// TestEmulatorReadAfterSetOnAFreshClient: the formation path's read observes a set
// made through ANOTHER client, which is the cross-node case (design D6).
func TestEmulatorReadAfterSetOnAFreshClient(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	writer := newStore(t, ctx, db)
	ent := uuid.NewString()
	if _, err := writer.PrepareFormationModel(ctx, ent, authstore.FormationProviderBedrock, nil); err != nil {
		t.Fatal(err)
	}
	set, err := writer.SetFormationModel(ctx, bedrockModel(ent), "admin-1")
	if err != nil {
		t.Fatal(err)
	}
	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	reader := authstore.New(sc)
	got, ok, err := reader.FormationModel(ctx, ent)
	if err != nil || !ok || got.Version != set.Version {
		t.Fatalf("fresh client read: ok=%v version=%d err=%v, want version %d", ok, got.Version, err, set.Version)
	}
}

func anthropicModel(ent, secretVersion, hint string) authstore.FormationModel {
	return authstore.FormationModel{EnterpriseID: ent, Provider: authstore.FormationProviderAnthropic,
		Model: "claude-sonnet-5-5", InferenceGeo: "us", ThinkingLevel: "medium",
		AnthropicSecretVersion: secretVersion, AnthropicKeyHint: hint}
}

// TestEmulatorAnthropicSetNeedsNoPrepareAndAuditsTheHint covers an anthropic set
// with no prepared setup, its read on a fresh client (the cross-node case), a
// rotation, a switch away, and the audit: the hint and geography are recorded,
// and neither the key nor the secret version is.
func TestEmulatorAnthropicSetNeedsNoPrepareAndAuditsTheHint(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	// A real enterprise: the key listing counts only live enterprises' models.
	_, ent := signup(t, ctx, st, uniq("anthropic")+"@x.com")
	secret := "projects/jennah-byo/secrets/jbyo-anthropic-0123456789abcdef01234567"

	if _, err := st.SetFormationModel(ctx, anthropicModel(ent, "", "wxyz"), "admin-1"); err == nil {
		t.Fatal("an anthropic model with no secret version was stored")
	}
	set1, err := st.SetFormationModel(ctx, anthropicModel(ent, secret+"/versions/1", "wxyz"), "admin-1")
	if err != nil {
		t.Fatalf("set anthropic without prepare: %v", err)
	}

	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	reader := authstore.New(sc)
	got, ok, err := reader.FormationModel(ctx, ent)
	if err != nil || !ok {
		t.Fatalf("fresh client read: ok=%v err=%v", ok, err)
	}
	if got.Provider != authstore.FormationProviderAnthropic || got.Model != "claude-sonnet-5-5" || got.InferenceGeo != "us" ||
		got.AnthropicSecretVersion != secret+"/versions/1" || got.AnthropicKeyHint != "wxyz" || got.Version != set1.Version ||
		got.ExternalID != "" || got.ServiceAccountEmail != "" {
		t.Errorf("read back %+v", got)
	}
	keys, err := reader.AnthropicFormationKeys(ctx)
	if err != nil || keys[ent] != secret+"/versions/1" {
		t.Errorf("AnthropicFormationKeys = %v, %v", keys[ent], err)
	}

	// Rotation pins the new version.
	if _, err := st.SetFormationModel(ctx, anthropicModel(ent, secret+"/versions/2", "abcd"), "admin-2"); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := reader.FormationModel(ctx, ent); got.AnthropicSecretVersion != secret+"/versions/2" || got.AnthropicKeyHint != "abcd" {
		t.Errorf("after rotation %+v", got)
	}

	// Switching provider clears every anthropic column, even if the caller left them set.
	if _, err := st.PrepareFormationModel(ctx, ent, authstore.FormationProviderBedrock, nil); err != nil {
		t.Fatal(err)
	}
	br := bedrockModel(ent)
	br.AnthropicSecretVersion, br.AnthropicKeyHint, br.InferenceGeo = secret+"/versions/2", "abcd", "us"
	if _, err := st.SetFormationModel(ctx, br, "admin-1"); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := reader.FormationModel(ctx, ent); got.AnthropicSecretVersion != "" || got.AnthropicKeyHint != "" || got.InferenceGeo != "" {
		t.Errorf("bedrock model kept anthropic columns: %+v", got)
	}
	if keys, _ := reader.AnthropicFormationKeys(ctx); keys[ent] != "" {
		t.Errorf("a bedrock model is listed as holding a key: %q", keys[ent])
	}

	// Back to anthropic, then remove: the removal returns what it removed.
	if _, err := st.SetFormationModel(ctx, anthropicModel(ent, secret+"/versions/3", "efgh"), "admin-1"); err != nil {
		t.Fatal(err)
	}
	removed, ok, err := st.RemoveFormationModelReturning(ctx, ent, "admin-2")
	if err != nil || !ok || removed.Provider != authstore.FormationProviderAnthropic || removed.AnthropicSecretVersion != secret+"/versions/3" {
		t.Fatalf("remove returned %+v ok=%v err=%v", removed, ok, err)
	}

	changes, err := st.FormationModelChanges(ctx, ent, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ action, provider, hint, geo string }{
		{"remove", "anthropic", "efgh", "us"}, {"set", "anthropic", "efgh", "us"}, {"set", "bedrock", "", ""},
		{"set", "anthropic", "abcd", "us"}, {"set", "anthropic", "wxyz", "us"},
	}
	if len(changes) != len(want) {
		t.Fatalf("changes = %d, want %d: %+v", len(changes), len(want), changes)
	}
	for i, w := range want {
		c := changes[i]
		if c.Action != w.action || c.Model.Provider != w.provider || c.Model.AnthropicKeyHint != w.hint || c.Model.InferenceGeo != w.geo {
			t.Errorf("change %d = %+v, want %+v", i, c, w)
		}
		if c.Model.AnthropicSecretVersion != "" {
			t.Errorf("change %d records the secret version %q", i, c.Model.AnthropicSecretVersion)
		}
	}
	// Read the raw audit rows, every column, so a column added later that records
	// where the key lives is caught too.
	err = sc.Single().Query(ctx, spanner.Statement{
		SQL:    `SELECT * FROM FormationModelChanges WHERE EnterpriseId = @ent`,
		Params: map[string]any{"ent": ent},
	}).Do(func(r *spanner.Row) error {
		for i := 0; i < r.Size(); i++ {
			var v spanner.GenericColumnValue
			if err := r.Column(i, &v); err != nil {
				return err
			}
			if s := v.Value.GetStringValue(); strings.Contains(s, "/secrets/") {
				t.Errorf("audit column %s names the key's secret: %q", r.ColumnName(i), s)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestEmulatorAnthropicFormationKeysOmitDeletedEnterprises: enterprise deletion
// leaves the FormationModels row in place, and the key sweep must still see a
// deleted enterprise's key as named by nothing.
func TestEmulatorAnthropicFormationKeysOmitDeletedEnterprises(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	_, live := signup(t, ctx, st, uniq("live")+"@x.com")
	_, gone := signup(t, ctx, st, uniq("gone")+"@x.com")
	secret := "projects/jennah-byo/secrets/jbyo-anthropic-"
	for _, ent := range []string{live, gone} {
		if _, err := st.SetFormationModel(ctx, anthropicModel(ent, secret+ent[:8]+"/versions/1", "wxyz"), "admin-1"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.DeleteEnterprise(ctx, gone); err != nil {
		t.Fatal(err)
	}
	keys, err := st.AnthropicFormationKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if keys[live] != secret+live[:8]+"/versions/1" {
		t.Errorf("live enterprise's key = %q", keys[live])
	}
	if v, ok := keys[gone]; ok {
		t.Errorf("deleted enterprise's key %q is still listed as in use", v)
	}
}
