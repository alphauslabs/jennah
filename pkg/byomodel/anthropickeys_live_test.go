package byomodel

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"google.golang.org/api/impersonate"
	"google.golang.org/api/option"
)

// TestLiveAnthropicKeys runs key custody against the REAL Secret Manager API, the
// one thing the in-memory fake cannot vouch for: how the API names what it
// returns, and whether the serving identity's grants allow every operation.
//
// Skipped unless JENNAH_LIVE_SECRET_PROJECT names the secret project. Set
// JENNAH_LIVE_IMPERSONATE to a service account to run as it (the serving
// identity), rather than as the ambient credentials.
//
// It uses an enterprise id of its own, so it creates, rotates and deletes one
// test secret. It sweeps only when that secret is the only key secret in the
// project, because the sweep is project-wide and must never meet a customer's
// key with a listing that does not name it.
func TestLiveAnthropicKeys(t *testing.T) {
	project := os.Getenv("JENNAH_LIVE_SECRET_PROJECT")
	if project == "" {
		t.Skip("JENNAH_LIVE_SECRET_PROJECT not set; skipping the live Secret Manager test")
	}
	ctx := context.Background()
	var opts []option.ClientOption
	if sa := os.Getenv("JENNAH_LIVE_IMPERSONATE"); sa != "" {
		ts, err := impersonate.CredentialsTokenSource(ctx, impersonate.CredentialsConfig{
			TargetPrincipal: sa,
			Scopes:          []string{"https://www.googleapis.com/auth/cloud-platform"},
		})
		if err != nil {
			t.Fatalf("impersonate %s: %v", sa, err)
		}
		opts = append(opts, option.WithTokenSource(ts))
	}
	c, err := secretmanager.NewClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	k := &AnthropicKeys{project: project, store: smStore{c}}

	ent := "live-test-" + time.Now().UTC().Format("20060102T150405")
	secret := k.SecretName(ent)
	t.Cleanup(func() {
		if err := k.Delete(context.Background(), ent); err != nil {
			t.Errorf("cleanup: delete %s: %v", secret, err)
		}
	})

	v1, err := k.Add(ctx, ent, "sk-ant-live-test-one")
	if err != nil {
		t.Fatalf("Add (creates the secret): %v", err)
	}
	if v1 != secret+"/versions/1" {
		t.Fatalf("Add returned %q, want %q: the API's name was not made canonical", v1, secret+"/versions/1")
	}
	if got, err := k.Access(ctx, ent, v1); err != nil || got != "sk-ant-live-test-one" {
		t.Fatalf("Access(%s) = %q, %v", v1, got, err)
	}
	v2, err := k.Add(ctx, ent, "sk-ant-live-test-two")
	if err != nil {
		t.Fatalf("second Add (secret exists): %v", err)
	}
	if err := k.DestroyExcept(ctx, ent, v2); err != nil {
		t.Fatalf("DestroyExcept: %v", err)
	}
	if _, err := k.Access(ctx, ent, v1); err == nil {
		t.Errorf("%s is still readable after it was destroyed", v1)
	}
	if got, err := k.Access(ctx, ent, v2); err != nil || got != "sk-ant-live-test-two" {
		t.Fatalf("the kept version: Access(%s) = %q, %v", v2, got, err)
	}

	secrets, err := k.store.listSecrets(ctx, project, AnthropicSecretPrefix)
	if err != nil {
		t.Fatalf("listSecrets: %v", err)
	}
	found, others := false, 0
	for _, s := range secrets {
		if k.canonical(s.Name) == secret {
			found = true
		} else {
			others++
		}
	}
	if !found {
		t.Fatalf("the listing does not show %s: %v", secret, secrets)
	}
	if others > 0 {
		t.Logf("%d other key secret(s) in %s; not sweeping", others, project)
	} else {
		// Past the grace, with the row naming v2: nothing in use may be touched.
		res, err := k.Sweep(ctx, map[string]string{ent: v2}, time.Now().Add(2*SweepGrace))
		if err != nil || res != (KeySweep{}) {
			t.Fatalf("Sweep = %+v, %v; it removed a key the row names", res, err)
		}
		if _, err := k.Access(ctx, ent, v2); err != nil {
			t.Fatalf("after the sweep the named key is unreadable: %v", err)
		}
	}

	if err := k.Delete(ctx, ent); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := k.Delete(ctx, ent); err != nil {
		t.Errorf("second Delete (already gone): %v", err)
	}
	if _, err := k.Access(ctx, ent, v2); err == nil || !strings.Contains(err.Error(), "NotFound") && !strings.Contains(err.Error(), "not found") {
		t.Logf("access after delete: %v", err)
	}
}
