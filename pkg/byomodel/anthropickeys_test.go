package byomodel

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSecrets is an in-memory Secret Manager.
type fakeSecrets struct {
	mu       sync.Mutex
	now      time.Time
	secrets  map[string]time.Time      // secret name -> create time
	versions map[string][]*fakeVersion // secret name -> versions in order
	accessed []string                  // every version name read
	failNext map[string]error          // operation -> one error to return
	// number, when set, is the project number every returned name carries in
	// place of the project id, as the real API answers. Lookups accept either.
	number string
}

// key normalizes a name to the id form the fake stores under.
func (f *fakeSecrets) key(name string) string {
	if f.number != "" {
		return strings.Replace(name, "projects/"+f.number+"/", "projects/jennah-byo/", 1)
	}
	return name
}

// out renders a stored name the way the real API returns it.
func (f *fakeSecrets) out(name string) string {
	if f.number != "" {
		return strings.Replace(name, "projects/jennah-byo/", "projects/"+f.number+"/", 1)
	}
	return name
}

type fakeVersion struct {
	name      string
	data      []byte
	destroyed bool
	created   time.Time
}

func newFakeSecrets() *fakeSecrets {
	return &fakeSecrets{
		now:      time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC),
		secrets:  map[string]time.Time{},
		versions: map[string][]*fakeVersion{},
		failNext: map[string]error{},
	}
}

func (f *fakeSecrets) fail(op string) error {
	if err, ok := f.failNext[op]; ok {
		delete(f.failNext, op)
		return err
	}
	return nil
}

func (f *fakeSecrets) createSecret(_ context.Context, project, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("create"); err != nil {
		return err
	}
	name := "projects/" + project + "/secrets/" + id
	if _, ok := f.secrets[name]; ok {
		return errAlreadyExists
	}
	f.secrets[name] = f.now
	return nil
}

func (f *fakeSecrets) addVersion(_ context.Context, secret string, data []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("add"); err != nil {
		return "", err
	}
	secret = f.key(secret)
	if _, ok := f.secrets[secret]; !ok {
		return "", errNotFound
	}
	v := &fakeVersion{name: fmt.Sprintf("%s/versions/%d", secret, len(f.versions[secret])+1), data: data, created: f.now}
	f.versions[secret] = append(f.versions[secret], v)
	return f.out(v.name), nil
}

var fakeVersionRe = regexp.MustCompile(`^(.*)/versions/(.*)$`)

func (f *fakeSecrets) access(_ context.Context, name string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.accessed = append(f.accessed, name)
	if err := f.fail("access"); err != nil {
		return nil, err
	}
	name = f.key(name)
	m := fakeVersionRe.FindStringSubmatch(name)
	if m == nil {
		return nil, errNotFound
	}
	vs := f.versions[m[1]]
	if m[2] == "latest" {
		// Resolved like the real service, so a test can tell if custody ever asks.
		for i := len(vs) - 1; i >= 0; i-- {
			if !vs[i].destroyed {
				return vs[i].data, nil
			}
		}
		return nil, errNotFound
	}
	for _, v := range vs {
		if v.name == name && !v.destroyed {
			return v.data, nil
		}
	}
	return nil, errNotFound
}

func (f *fakeSecrets) listVersions(_ context.Context, secret string) ([]SecretVersion, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("list"); err != nil {
		return nil, err
	}
	secret = f.key(secret)
	if _, ok := f.secrets[secret]; !ok {
		return nil, errNotFound
	}
	var out []SecretVersion
	for _, v := range f.versions[secret] {
		if !v.destroyed {
			out = append(out, SecretVersion{Name: f.out(v.name), Enabled: true, CreateTime: v.created})
		}
	}
	return out, nil
}

func (f *fakeSecrets) destroyVersion(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("destroy"); err != nil {
		return err
	}
	name = f.key(name)
	m := fakeVersionRe.FindStringSubmatch(name)
	if m == nil {
		return errNotFound
	}
	for _, v := range f.versions[m[1]] {
		if v.name == name {
			v.destroyed = true
			return nil
		}
	}
	return errNotFound
}

func (f *fakeSecrets) deleteSecret(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("delete"); err != nil {
		return err
	}
	name = f.key(name)
	if _, ok := f.secrets[name]; !ok {
		return errNotFound
	}
	delete(f.secrets, name)
	delete(f.versions, name)
	return nil
}

func (f *fakeSecrets) listSecrets(_ context.Context, project, prefix string) ([]Secret, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.fail("listSecrets"); err != nil {
		return nil, err
	}
	var out []Secret
	for name, ct := range f.secrets {
		if strings.HasPrefix(name, "projects/"+project+"/secrets/"+prefix) {
			out = append(out, Secret{Name: f.out(name), CreateTime: ct})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// live is the versions of secret that are not destroyed.
func (f *fakeSecrets) live(secret string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, v := range f.versions[secret] {
		if !v.destroyed {
			out = append(out, v.name)
		}
	}
	return out
}

func (f *fakeSecrets) exists(secret string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.secrets[secret]
	return ok
}

func newTestKeys() (*AnthropicKeys, *fakeSecrets) {
	f := newFakeSecrets()
	return &AnthropicKeys{project: "jennah-byo", store: f}, f
}

func TestAnthropicSecretID(t *testing.T) {
	id := AnthropicSecretID("c1644951-0000-4000-8000-000000000001")
	// Pinned: the name is how a row, the deletion cleanup and the sweep find the
	// same secret, so it must never drift.
	if id != "jbyo-anthropic-"+ServiceAccountID("c1644951-0000-4000-8000-000000000001")[len("jbyo-"):] {
		t.Errorf("id %q does not derive from the same hash as the service account", id)
	}
	if len(id) != len(AnthropicSecretPrefix)+24 || !regexp.MustCompile(`^[a-z0-9-]+$`).MatchString(id) {
		t.Errorf("id %q is not the prefix and 24 hex digits", id)
	}
	if AnthropicSecretID("a") == AnthropicSecretID("b") {
		t.Errorf("two enterprises share a secret")
	}
	if AnthropicSecretID("a") != AnthropicSecretID("a") {
		t.Errorf("derivation is not stable")
	}
}

func TestAnthropicKeysAddCreatesOnceAndPinsVersions(t *testing.T) {
	k, f := newTestKeys()
	ctx := context.Background()
	v1, err := k.Add(ctx, "ent-a", "sk-ant-first")
	if err != nil {
		t.Fatal(err)
	}
	// The secret already exists on the second add: that is not an error.
	v2, err := k.Add(ctx, "ent-a", "sk-ant-second")
	if err != nil {
		t.Fatalf("second add: %v", err)
	}
	if v1 != k.SecretName("ent-a")+"/versions/1" || v2 != k.SecretName("ent-a")+"/versions/2" {
		t.Errorf("versions %q, %q; want numbered full names", v1, v2)
	}
	for name, want := range map[string]string{v1: "sk-ant-first", v2: "sk-ant-second"} {
		if got, err := k.Access(ctx, "ent-a", name); err != nil || got != want {
			t.Errorf("Access(%s) = %q, %v; want %q", name, got, err, want)
		}
	}
	if n := len(f.secrets); n != 1 {
		t.Errorf("%d secrets for one enterprise, want 1", n)
	}
}

func TestAnthropicKeysAccessNeverResolvesAnAlias(t *testing.T) {
	k, f := newTestKeys()
	ctx := context.Background()
	v1, _ := k.Add(ctx, "ent-a", "sk-ant-a")
	other, _ := k.Add(ctx, "ent-b", "sk-ant-b")
	for name, version := range map[string]string{
		"latest":                 k.SecretName("ent-a") + "/versions/latest",
		"zero":                   k.SecretName("ent-a") + "/versions/0",
		"another enterprise":     other,
		"another project":        strings.Replace(v1, "jennah-byo", "other-project", 1),
		"another secret":         "projects/jennah-byo/secrets/jennah-db-password/versions/1",
		"secret without version": k.SecretName("ent-a"),
		"empty":                  "",
	} {
		if _, err := k.Access(ctx, "ent-a", version); err == nil {
			t.Errorf("%s: Access(%q) succeeded; want a refusal", name, version)
		}
	}
	// None of the refusals reached the store.
	if len(f.accessed) != 0 {
		t.Errorf("refused names were read from the store: %v", f.accessed)
	}
}

func TestAnthropicKeysDestroyExcept(t *testing.T) {
	k, f := newTestKeys()
	ctx := context.Background()
	v1, _ := k.Add(ctx, "ent-a", "one")
	v2, _ := k.Add(ctx, "ent-a", "two")
	v3, _ := k.Add(ctx, "ent-a", "three")
	if err := k.DestroyExcept(ctx, "ent-a", v2); err != nil {
		t.Fatal(err)
	}
	if got := f.live(k.SecretName("ent-a")); len(got) != 1 || got[0] != v2 {
		t.Errorf("live versions %v, want only %s", got, v2)
	}
	if _, err := k.Access(ctx, "ent-a", v1); err == nil {
		t.Errorf("destroyed %s still readable", v1)
	}
	if _, err := k.Access(ctx, "ent-a", v3); err == nil {
		t.Errorf("destroyed %s still readable", v3)
	}
	// Repeating it, and running it for an enterprise with no secret, are no-ops.
	if err := k.DestroyExcept(ctx, "ent-a", v2); err != nil {
		t.Errorf("repeat: %v", err)
	}
	if err := k.DestroyExcept(ctx, "ent-none", ""); err != nil {
		t.Errorf("no secret: %v", err)
	}
}

func TestAnthropicKeysDeleteIsIdempotent(t *testing.T) {
	k, f := newTestKeys()
	ctx := context.Background()
	k.Add(ctx, "ent-a", "key")
	if err := k.Delete(ctx, "ent-a"); err != nil {
		t.Fatal(err)
	}
	if f.exists(k.SecretName("ent-a")) {
		t.Errorf("secret still exists after delete")
	}
	if err := k.Delete(ctx, "ent-a"); err != nil {
		t.Errorf("second delete: %v; not found is already deleted", err)
	}
	if err := k.Delete(ctx, "ent-never"); err != nil {
		t.Errorf("delete of a secret never created: %v", err)
	}
	if err := k.DeleteSecret(ctx, "projects/jennah-byo/secrets/jennah-db-password"); err == nil {
		t.Errorf("DeleteSecret accepted a secret that is not a key secret")
	}
}

func TestAnthropicKeysSurfaceStoreFailures(t *testing.T) {
	k, f := newTestKeys()
	ctx := context.Background()
	f.failNext["create"] = errors.New("permission denied on projects/jennah-byo")
	if _, err := k.Add(ctx, "ent-a", "sk-ant-SECRETVALUE"); err == nil || strings.Contains(err.Error(), "SECRETVALUE") {
		t.Errorf("create failure: %v", err)
	}
	f.failNext["add"] = errors.New("unavailable")
	if _, err := k.Add(ctx, "ent-a", "sk-ant-SECRETVALUE"); err == nil || strings.Contains(err.Error(), "SECRETVALUE") {
		t.Errorf("add failure: %v", err)
	}
	f.failNext["delete"] = errors.New("unavailable")
	if err := k.Delete(ctx, "ent-a"); err == nil {
		t.Errorf("delete failure swallowed")
	}
}

// TestAnthropicKeySweep: each case the sweep exists for is a crash between a
// commit and its cleanup, and the sweep never touches a version a row names.
func TestAnthropicKeySweep(t *testing.T) {
	ctx := context.Background()
	k, f := newTestKeys()
	later := f.now.Add(SweepGrace + time.Minute)

	// Enterprise A: a rotation committed v2 and crashed before destroying v1.
	a1, _ := k.Add(ctx, "ent-a", "a-one")
	a2, _ := k.Add(ctx, "ent-a", "a-two")
	// Enterprise B: a remove committed and crashed before deleting the secret.
	k.Add(ctx, "ent-b", "b-one")
	// Enterprise C: deleted with its secret left behind (its row is not listed).
	k.Add(ctx, "ent-c", "c-one")
	// Enterprise D: healthy, one key, named.
	d1, _ := k.Add(ctx, "ent-d", "d-one")
	// A secret outside the prefix in the same project is never listed or touched.
	f.secrets["projects/jennah-byo/secrets/other-secret"] = f.now

	named := map[string]string{"ent-a": a2, "ent-d": d1}

	// Inside the grace period nothing is removed: a set may be between adding its
	// version and committing its row.
	res, err := k.Sweep(ctx, named, f.now.Add(time.Minute))
	if err != nil || res != (KeySweep{}) {
		t.Fatalf("sweep inside the grace: %+v, %v; want nothing removed", res, err)
	}

	res, err = k.Sweep(ctx, named, later)
	if err != nil {
		t.Fatal(err)
	}
	if res.DestroyedVersions != 1 || res.DeletedSecrets != 2 {
		t.Errorf("sweep = %+v, want 1 version destroyed and 2 secrets deleted", res)
	}
	if live := f.live(k.SecretName("ent-a")); len(live) != 1 || live[0] != a2 {
		t.Errorf("ent-a live %v, want only the named %s (and %s destroyed)", live, a2, a1)
	}
	for _, ent := range []string{"ent-b", "ent-c"} {
		if f.exists(k.SecretName(ent)) {
			t.Errorf("%s: unnamed secret survived the sweep", ent)
		}
	}
	if live := f.live(k.SecretName("ent-d")); len(live) != 1 || live[0] != d1 {
		t.Errorf("ent-d live %v; the sweep touched a named version", live)
	}
	if !f.exists("projects/jennah-byo/secrets/other-secret") {
		t.Error("the sweep deleted a secret outside its prefix")
	}

	// A second sweep finds nothing.
	if res, err := k.Sweep(ctx, named, later); err != nil || res != (KeySweep{}) {
		t.Errorf("second sweep: %+v, %v", res, err)
	}
}

// TestAnthropicKeySweepKeepsGoingPastAFailure: one secret that cannot be deleted
// does not stop the rest, and is reported.
func TestAnthropicKeySweepKeepsGoingPastAFailure(t *testing.T) {
	ctx := context.Background()
	k, f := newTestKeys()
	k.Add(ctx, "ent-a", "a")
	k.Add(ctx, "ent-b", "b")
	f.failNext["delete"] = errors.New("unavailable")
	res, err := k.Sweep(ctx, nil, f.now.Add(2*SweepGrace))
	if err == nil {
		t.Error("a failed delete was not reported")
	}
	if res.DeletedSecrets != 1 {
		t.Errorf("deleted %d, want the other secret deleted", res.DeletedSecrets)
	}
}

// TestAnthropicKeysWithProjectNumberNames runs custody against a store that, like
// the real Secret Manager API, answers with the project NUMBER in every name. A
// pinned version must still be the enterprise's own and readable, and the sweep
// must still recognize a named version as in use.
func TestAnthropicKeysWithProjectNumberNames(t *testing.T) {
	ctx := context.Background()
	k, f := newTestKeys()
	f.number = "951417466307"

	v1, err := k.Add(ctx, "ent-a", "a-one")
	if err != nil {
		t.Fatal(err)
	}
	if v1 != k.SecretName("ent-a")+"/versions/1" {
		t.Fatalf("Add returned %q; want the configured project's form, not the number the API answered with", v1)
	}
	if got, err := k.Access(ctx, "ent-a", v1); err != nil || got != "a-one" {
		t.Fatalf("Access(%s) = %q, %v", v1, got, err)
	}
	v2, _ := k.Add(ctx, "ent-a", "a-two")
	if err := k.DestroyExcept(ctx, "ent-a", v2); err != nil {
		t.Fatal(err)
	}
	if live := f.live(k.SecretName("ent-a")); len(live) != 1 {
		t.Fatalf("DestroyExcept left %v", live)
	}
	if _, err := k.Access(ctx, "ent-a", v2); err != nil {
		t.Fatalf("DestroyExcept destroyed the kept version: %v", err)
	}

	// The sweep, past the grace, with the row naming v2: nothing in use is touched,
	// and an unnamed enterprise's secret is still found and deleted.
	k.Add(ctx, "ent-b", "b-one")
	res, err := k.Sweep(ctx, map[string]string{"ent-a": v2}, f.now.Add(2*SweepGrace))
	if err != nil || res.DestroyedVersions != 0 || res.DeletedSecrets != 1 {
		t.Fatalf("sweep = %+v, %v; want only ent-b's secret deleted", res, err)
	}
	if got, err := k.Access(ctx, "ent-a", v2); err != nil || got != "a-two" {
		t.Fatalf("after the sweep Access(%s) = %q, %v", v2, got, err)
	}
	if f.exists(k.SecretName("ent-b")) {
		t.Error("the unnamed secret survived the sweep")
	}
}
