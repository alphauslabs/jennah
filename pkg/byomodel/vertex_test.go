package byomodel

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/cognition"
	"golang.org/x/oauth2"
)

type fakeServiceAccounts struct {
	existing map[string]bool
	calls    []string
	err      error
}

func (f *fakeServiceAccounts) create(_ context.Context, project, accountID, _ string) (string, error) {
	f.calls = append(f.calls, project+"/"+accountID)
	if f.err != nil {
		return "", f.err
	}
	if f.existing[accountID] {
		return "", errAlreadyExists
	}
	f.existing[accountID] = true
	return ServiceAccountEmail(project, accountID), nil
}

// GCP's account-id rule.
var accountIDRule = regexp.MustCompile(`^[a-z][-a-z0-9]{4,28}[a-z0-9]$`)

func TestServiceAccountIDDerivation(t *testing.T) {
	a, b := ServiceAccountID(entA), ServiceAccountID(entB)
	if a == b {
		t.Fatal("two enterprises derived the same account")
	}
	if a != ServiceAccountID(entA) {
		t.Error("derivation is not stable")
	}
	for _, id := range []string{a, b} {
		if !accountIDRule.MatchString(id) || len(id) > 30 {
			t.Errorf("%q breaks GCP's account-id rule", id)
		}
	}
}

func TestEnsureCreatesOnceAndIsIdempotent(t *testing.T) {
	f := &fakeServiceAccounts{existing: map[string]bool{}}
	v := &VertexIdentities{project: "jennah-byo", sas: f}
	ctx := context.Background()
	first, err := v.Ensure(ctx, entA)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	again, err := v.Ensure(ctx, entA)
	if err != nil {
		t.Fatalf("already exists: %v", err)
	}
	want := ServiceAccountID(entA) + "@jennah-byo.iam.gserviceaccount.com"
	if first != want || again != want {
		t.Errorf("emails %q, %q, want %q", first, again, want)
	}
	other, _ := v.Ensure(ctx, entB)
	if other == first {
		t.Error("two enterprises share an account")
	}

	f.err = errors.New("permission denied on project")
	if _, err := v.Ensure(ctx, "33333333-3333-4333-8333-333333333333"); err == nil {
		t.Error("a create failure was swallowed")
	}
}

// TestImpersonationFailureIsAccessDenied: a token the platform cannot mint is the
// access step failing, and a call that never reached Vertex says so.
func TestImpersonationFailureIsAccessDenied(t *testing.T) {
	v := &VertexIdentities{tokenSource: func(context.Context, string) (oauth2.TokenSource, error) {
		return failingTokens{}, nil
	}}
	hc, err := v.HTTPClient(context.Background(), "jbyo-x@p.iam.gserviceaccount.com")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("a request reached the model without a token")
	}))
	defer srv.Close()
	_, err = hc.Get(srv.URL)
	if !errors.Is(err, cognition.ErrModelAccessDenied) {
		t.Fatalf("err = %v, want ErrModelAccessDenied", err)
	}

	// And the token, when mintable, is what goes on the wire.
	v.tokenSource = func(context.Context, string) (oauth2.TokenSource, error) {
		return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "sa-token", Expiry: time.Now().Add(time.Hour)}), nil
	}
	var got string
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Get("Authorization") }))
	defer ok.Close()
	hc, _ = v.HTTPClient(context.Background(), "jbyo-x@p.iam.gserviceaccount.com")
	if _, err := hc.Get(ok.URL); err != nil {
		t.Fatal(err)
	}
	if got != "Bearer sa-token" {
		t.Errorf("Authorization %q", got)
	}
}

type failingTokens struct{}

func (failingTokens) Token() (*oauth2.Token, error) {
	return nil, errors.New("iam.serviceAccounts.getAccessToken denied")
}
