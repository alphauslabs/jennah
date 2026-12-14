package byomodel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// AnthropicSecretPrefix starts the name of every secret that holds an enterprise's
// Claude API key. The serving identity's rights in the secret project are limited
// to secrets with this prefix by an IAM condition, and this package refuses any
// other name on its own as well, since the project may also hold the platform's
// secrets: the sweep lists by this prefix, and access, destroy and delete check
// it, so nothing else in that project is touched.
const AnthropicSecretPrefix = "jbyo-anthropic-"

// AnthropicSecretID derives the secret that holds an enterprise's Claude API key:
// the prefix and the first 24 hex digits of SHA-256 of the enterprise id, for
// ServiceAccountID's reasons (idempotent without a lookup table, and no enterprise
// id in a name visible to anyone who can list the project).
func AnthropicSecretID(enterpriseID string) string {
	sum := sha256.Sum256([]byte(enterpriseID))
	return AnthropicSecretPrefix + hex.EncodeToString(sum[:])[:24]
}

// versionNameRe is a NUMBERED secret version: `projects/P/secrets/S/versions/N`.
// An alias such as `latest` does not match, so an access by a stored name always
// reads the one version the row names.
var versionNameRe = regexp.MustCompile(`^(projects/[^/]+/secrets/([^/]+))/versions/([1-9][0-9]*)$`)

// SecretVersion is one version of a secret, as custody needs to see it.
type SecretVersion struct {
	Name       string // projects/P/secrets/S/versions/N
	Enabled    bool   // false for a disabled version; destroyed versions are not listed
	CreateTime time.Time
}

// Secret is one secret, as the sweep needs to see it.
type Secret struct {
	Name       string // projects/P/secrets/S
	CreateTime time.Time
}

// secretStore is the Secret Manager surface custody uses. An interface so tests
// cover every path without a GCP project.
type secretStore interface {
	// createSecret reports errAlreadyExists for a secret that exists.
	createSecret(ctx context.Context, project, secretID string) error
	addVersion(ctx context.Context, secretName string, data []byte) (string, error)
	access(ctx context.Context, versionName string) ([]byte, error)
	// listVersions lists the versions that are not destroyed.
	listVersions(ctx context.Context, secretName string) ([]SecretVersion, error)
	destroyVersion(ctx context.Context, versionName string) error
	// deleteSecret reports errNotFound for a secret that does not exist.
	deleteSecret(ctx context.Context, secretName string) error
	listSecrets(ctx context.Context, project, prefix string) ([]Secret, error)
}

var errNotFound = errors.New("byomodel: secret not found")

// AnthropicKeys holds enterprises' Claude API keys in Secret Manager
// (add-byo-anthropic-formation-model design D2): one secret per enterprise in the
// configured secret project, one version per key set, and only the version's name
// ever leaves this type toward the database.
//
// The key is in memory only while a set is probing it, and inside the client a
// model was built with. It is never logged: no error from this type quotes a
// payload, and Secret Manager's own errors carry resource names only.
type AnthropicKeys struct {
	project string
	store   secretStore
}

// NewAnthropicKeys builds custody over Secret Manager in project with the serving
// identity's credentials, whose rights there are limited by an IAM condition to
// `jbyo-anthropic-` secrets (design D7).
func NewAnthropicKeys(ctx context.Context, project string) (*AnthropicKeys, error) {
	if project == "" {
		return nil, fmt.Errorf("byomodel: an Anthropic secret project is required")
	}
	c, err := secretmanager.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("byomodel: Secret Manager client: %w", err)
	}
	return &AnthropicKeys{project: project, store: smStore{c}}, nil
}

// Project is the project the secrets live in.
func (k *AnthropicKeys) Project() string { return k.project }

// SecretName is the full resource name of the enterprise's secret.
func (k *AnthropicKeys) SecretName(enterpriseID string) string {
	return "projects/" + k.project + "/secrets/" + AnthropicSecretID(enterpriseID)
}

// Add stores key as a new version of the enterprise's secret, creating the secret
// on first use, and returns the version's full name, which is what the row pins.
func (k *AnthropicKeys) Add(ctx context.Context, enterpriseID, key string) (string, error) {
	id := AnthropicSecretID(enterpriseID)
	if err := k.store.createSecret(ctx, k.project, id); err != nil && !errors.Is(err, errAlreadyExists) {
		return "", fmt.Errorf("byomodel: create secret %s: %w", id, err)
	}
	name, err := k.store.addVersion(ctx, k.SecretName(enterpriseID), []byte(key))
	if err != nil {
		return "", fmt.Errorf("byomodel: add a version to secret %s: %w", id, err)
	}
	return k.canonical(name), nil
}

// canonical rewrites a resource name the API returned into the form this type
// builds and the database stores: `projects/<configured project>/...`.
//
// THE API ANSWERS WITH THE PROJECT NUMBER (`projects/951417466307/secrets/...`)
// whatever form the request used. Left as returned, a pinned version would not
// match the enterprise's own secret name, so every read would be refused, and the
// sweep would find no listed version named by any row and destroy keys in use.
// Every name from the store passes through here before it is compared or stored.
func (k *AnthropicKeys) canonical(name string) string {
	if !strings.HasPrefix(name, "projects/") {
		return name
	}
	rest := name[len("projects/"):]
	i := strings.IndexByte(rest, '/')
	if i < 0 {
		return name
	}
	return "projects/" + k.project + rest[i:]
}

// listVersions is the store's listing with every name made canonical.
func (k *AnthropicKeys) listVersions(ctx context.Context, secretName string) ([]SecretVersion, error) {
	vs, err := k.store.listVersions(ctx, secretName)
	for i := range vs {
		vs[i].Name = k.canonical(vs[i].Name)
	}
	return vs, err
}

// Access reads the key at versionName, which must be a numbered version of the
// enterprise's OWN secret. A stored name that is an alias, or that names another
// enterprise's secret or another project, is refused without a read: a row is the
// only thing that names a version, and a row that names someone else's key must
// not be a way to call with it.
func (k *AnthropicKeys) Access(ctx context.Context, enterpriseID, versionName string) (string, error) {
	m := versionNameRe.FindStringSubmatch(versionName)
	if m == nil || m[1] != k.SecretName(enterpriseID) {
		return "", fmt.Errorf("byomodel: %q is not a numbered version of the enterprise's key secret", versionName)
	}
	b, err := k.store.access(ctx, versionName)
	if err != nil {
		return "", fmt.Errorf("byomodel: access %s: %w", versionName, err)
	}
	return string(b), nil
}

// DestroyExcept destroys every version of the enterprise's secret other than keep,
// which is what the row now names. A secret that does not exist has nothing to
// destroy.
func (k *AnthropicKeys) DestroyExcept(ctx context.Context, enterpriseID, keep string) error {
	versions, err := k.listVersions(ctx, k.SecretName(enterpriseID))
	if errors.Is(err, errNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("byomodel: list versions of %s: %w", AnthropicSecretID(enterpriseID), err)
	}
	var errs []error
	for _, v := range versions {
		if v.Name == keep {
			continue
		}
		if err := k.store.destroyVersion(ctx, v.Name); err != nil && !errors.Is(err, errNotFound) {
			errs = append(errs, fmt.Errorf("byomodel: destroy %s: %w", v.Name, err))
		}
	}
	return errors.Join(errs...)
}

// Delete deletes the enterprise's secret and every version in it. Idempotent: a
// secret that does not exist is already deleted.
func (k *AnthropicKeys) Delete(ctx context.Context, enterpriseID string) error {
	return k.DeleteSecret(ctx, k.SecretName(enterpriseID))
}

// DeleteSecret deletes a key secret by its resource name, idempotently. It refuses
// a name outside this project's key secrets.
func (k *AnthropicKeys) DeleteSecret(ctx context.Context, secretName string) error {
	if !strings.HasPrefix(secretName, "projects/"+k.project+"/secrets/"+AnthropicSecretPrefix) {
		return fmt.Errorf("byomodel: %q is not an Anthropic key secret", secretName)
	}
	if err := k.store.deleteSecret(ctx, secretName); err != nil && !errors.Is(err, errNotFound) {
		return fmt.Errorf("byomodel: delete %s: %w", secretName, err)
	}
	return nil
}

// smStore is secretStore over the Secret Manager API.
type smStore struct{ c *secretmanager.Client }

func classify(err error) error {
	switch status.Code(err) {
	case codes.AlreadyExists:
		return errAlreadyExists
	case codes.NotFound:
		return errNotFound
	}
	return err
}

func (s smStore) createSecret(ctx context.Context, project, secretID string) error {
	_, err := s.c.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{
		Parent:   "projects/" + project,
		SecretId: secretID,
		Secret: &secretmanagerpb.Secret{
			Replication: &secretmanagerpb.Replication{
				Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}},
			},
		},
	})
	return classify(err)
}

func (s smStore) addVersion(ctx context.Context, secretName string, data []byte) (string, error) {
	v, err := s.c.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{
		Parent:  secretName,
		Payload: &secretmanagerpb.SecretPayload{Data: data},
	})
	if err != nil {
		return "", classify(err)
	}
	return v.GetName(), nil
}

func (s smStore) access(ctx context.Context, versionName string) ([]byte, error) {
	r, err := s.c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: versionName})
	if err != nil {
		return nil, classify(err)
	}
	return r.GetPayload().GetData(), nil
}

func (s smStore) listVersions(ctx context.Context, secretName string) ([]SecretVersion, error) {
	it := s.c.ListSecretVersions(ctx, &secretmanagerpb.ListSecretVersionsRequest{Parent: secretName})
	var out []SecretVersion
	for {
		v, err := it.Next()
		if err == iterator.Done {
			return out, nil
		}
		if err != nil {
			return nil, classify(err)
		}
		if v.GetState() == secretmanagerpb.SecretVersion_DESTROYED {
			continue
		}
		out = append(out, SecretVersion{
			Name:       v.GetName(),
			Enabled:    v.GetState() == secretmanagerpb.SecretVersion_ENABLED,
			CreateTime: v.GetCreateTime().AsTime(),
		})
	}
}

func (s smStore) destroyVersion(ctx context.Context, versionName string) error {
	_, err := s.c.DestroySecretVersion(ctx, &secretmanagerpb.DestroySecretVersionRequest{Name: versionName})
	return classify(err)
}

func (s smStore) deleteSecret(ctx context.Context, secretName string) error {
	return classify(s.c.DeleteSecret(ctx, &secretmanagerpb.DeleteSecretRequest{Name: secretName}))
}

func (s smStore) listSecrets(ctx context.Context, project, prefix string) ([]Secret, error) {
	it := s.c.ListSecrets(ctx, &secretmanagerpb.ListSecretsRequest{
		Parent: "projects/" + project,
		Filter: "name:" + prefix,
	})
	var out []Secret
	for {
		sec, err := it.Next()
		if err == iterator.Done {
			return out, nil
		}
		if err != nil {
			return nil, classify(err)
		}
		// The filter is a substring match; keep only names that START with it.
		if !strings.HasPrefix(sec.GetName()[strings.LastIndex(sec.GetName(), "/")+1:], prefix) {
			continue
		}
		out = append(out, Secret{Name: sec.GetName(), CreateTime: sec.GetCreateTime().AsTime()})
	}
}

// SweepGrace is how old a secret or version must be before the sweep may remove
// one that no row names. A set adds the version BEFORE it commits the row that
// names it, so for that moment a live key is unnamed; the grace is far longer than
// any set can take (a request is bounded well under it), so the sweep never races
// a set that is still running, and only ever removes what a set or remove that
// stopped left behind.
const SweepGrace = time.Hour

// KeySweep is what one sweep removed.
type KeySweep struct {
	DestroyedVersions int
	DeletedSecrets    int
}

// Sweep reconciles the stored keys against the rows that name them (design D3),
// on state alone, so it also cleans up after a binary that stopped between a
// commit and its cleanup:
//
//   - a version no row names (a rotation that stopped before destroying the old
//     key) is destroyed;
//   - a secret no row names (a remove or switch that stopped before deleting it, or
//     an enterprise deleted with its key left behind) is deleted.
//
// named maps each enterprise with a live anthropic model to the version its row
// pins. The caller must pass a COMPLETE listing: a version is destroyed because it
// is absent from named, so a partial one would destroy keys in use. A version that
// named contains is never touched.
func (k *AnthropicKeys) Sweep(ctx context.Context, named map[string]string, now time.Time) (KeySweep, error) {
	var out KeySweep
	inUse := map[string]bool{}       // version names
	secretInUse := map[string]bool{} // secret names
	for _, v := range named {
		if m := versionNameRe.FindStringSubmatch(v); m != nil {
			inUse[v] = true
			secretInUse[m[1]] = true
		}
	}
	secrets, err := k.store.listSecrets(ctx, k.project, AnthropicSecretPrefix)
	if err != nil {
		return out, fmt.Errorf("byomodel: list key secrets: %w", err)
	}
	for i := range secrets {
		secrets[i].Name = k.canonical(secrets[i].Name)
	}
	var errs []error
	for _, s := range secrets {
		if !secretInUse[s.Name] {
			if now.Sub(s.CreateTime) < SweepGrace {
				continue
			}
			if err := k.DeleteSecret(ctx, s.Name); err != nil {
				errs = append(errs, err)
				continue
			}
			out.DeletedSecrets++
			continue
		}
		versions, err := k.listVersions(ctx, s.Name)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("byomodel: list versions of %s: %w", s.Name, err))
			continue
		}
		for _, v := range versions {
			if inUse[v.Name] || now.Sub(v.CreateTime) < SweepGrace {
				continue
			}
			if err := k.store.destroyVersion(ctx, v.Name); err != nil && !errors.Is(err, errNotFound) {
				errs = append(errs, fmt.Errorf("byomodel: destroy %s: %w", v.Name, err))
				continue
			}
			out.DestroyedVersions++
		}
	}
	return out, errors.Join(errs...)
}
