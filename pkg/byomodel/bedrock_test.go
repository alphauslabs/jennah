package byomodel

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"
)

// fakeBroker stands in for the web-identity hop and counts it.
type fakeBroker struct{ calls int }

func (f *fakeBroker) Retrieve(context.Context) (aws.Credentials, error) {
	f.calls++
	return aws.Credentials{AccessKeyID: "BROKER", SecretAccessKey: "s", CanExpire: true, Expires: time.Now().Add(time.Hour)}, nil
}

// fakeSTS records every AssumeRole and checks it is signed with the broker's
// credentials, the way a real STS client would sign it.
type fakeSTS struct {
	mu      sync.Mutex
	signer  aws.CredentialsProvider
	calls   []*sts.AssumeRoleInput
	expires time.Duration
	err     error
}

func (f *fakeSTS) AssumeRole(ctx context.Context, in *sts.AssumeRoleInput, _ ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
	c, err := f.signer.Retrieve(ctx)
	if err != nil || c.AccessKeyID != "BROKER" {
		return nil, errors.New("fakeSTS: AssumeRole not signed by the broker")
	}
	f.mu.Lock()
	f.calls = append(f.calls, in)
	f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	return &sts.AssumeRoleOutput{Credentials: &ststypes.Credentials{
		AccessKeyId: aws.String("CUSTOMER-" + aws.ToString(in.RoleSessionName)), SecretAccessKey: aws.String("s"),
		SessionToken: aws.String("t"), Expiration: aws.Time(time.Now().Add(f.expires)),
	}}, nil
}

func newTestBroker(t *testing.T, f *fakeSTS, size int) (*BedrockBroker, *fakeBroker) {
	t.Helper()
	web := &fakeBroker{}
	b, err := newBedrockBroker(web, func(p aws.CredentialsProvider) stscreds.AssumeRoleAPIClient {
		f.signer = p
		return f
	}, size)
	if err != nil {
		t.Fatal(err)
	}
	return b, web
}

const (
	entA    = "11111111-1111-4111-8111-111111111111"
	entB    = "22222222-2222-4222-8222-222222222222"
	roleA   = "arn:aws:iam::123456789012:role/jennah-formation"
	extA    = "EXTIDAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	extB    = "EXTIDBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	roleARN = roleA
)

// TestBedrockBrokerCarriesTheEnterprise asserts the confused-deputy defence on
// every call: each AssumeRole names the calling enterprise's own external ID and
// session name, and two enterprises naming the same role send different ones.
func TestBedrockBrokerCarriesTheEnterprise(t *testing.T) {
	f := &fakeSTS{expires: time.Hour}
	b, web := newTestBroker(t, f, 8)
	ctx := context.Background()

	ca, err := b.Credentials(entA, roleARN, extA).Retrieve(ctx)
	if err != nil {
		t.Fatalf("A: %v", err)
	}
	if _, err := b.Credentials(entB, roleARN, extB).Retrieve(ctx); err != nil {
		t.Fatalf("B: %v", err)
	}
	if len(f.calls) != 2 {
		t.Fatalf("AssumeRole calls = %d, want 2", len(f.calls))
	}
	for i, want := range []struct{ ent, ext string }{{entA, extA}, {entB, extB}} {
		in := f.calls[i]
		if aws.ToString(in.ExternalId) != want.ext {
			t.Errorf("call %d external id %q, want %q", i, aws.ToString(in.ExternalId), want.ext)
		}
		if aws.ToString(in.RoleSessionName) != "jennah-"+want.ent {
			t.Errorf("call %d session name %q", i, aws.ToString(in.RoleSessionName))
		}
		if aws.ToString(in.RoleArn) != roleARN || aws.ToInt32(in.DurationSeconds) != 900 {
			t.Errorf("call %d role %q duration %d", i, aws.ToString(in.RoleArn), aws.ToInt32(in.DurationSeconds))
		}
	}
	if ca.AccessKeyID != "CUSTOMER-jennah-"+entA {
		t.Errorf("A received %q", ca.AccessKeyID)
	}
	// One web-identity hop serves every enterprise.
	if web.calls != 1 {
		t.Errorf("broker hops = %d, want 1", web.calls)
	}
}

// TestBedrockBrokerReusesCredentialsUntilNearExpiry: the role is assumed once and
// reused, and assumed again once the credentials are inside the refresh window.
func TestBedrockBrokerReusesCredentialsUntilNearExpiry(t *testing.T) {
	ctx := context.Background()
	f := &fakeSTS{expires: 15 * time.Minute}
	b, _ := newTestBroker(t, f, 8)
	p := b.Credentials(entA, roleARN, extA)
	for i := 0; i < 5; i++ {
		if _, err := p.Retrieve(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := b.Credentials(entA, roleARN, extA); got != p {
		t.Error("a second lookup built a new provider")
	}
	if len(f.calls) != 1 {
		t.Fatalf("AssumeRole calls = %d, want 1 while the credentials are fresh", len(f.calls))
	}

	// Credentials already inside the refresh window are replaced on the next use.
	f2 := &fakeSTS{expires: refreshWindow / 2}
	b2, _ := newTestBroker(t, f2, 8)
	p2 := b2.Credentials(entA, roleARN, extA)
	for i := 0; i < 3; i++ {
		if _, err := p2.Retrieve(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(f2.calls) != 3 {
		t.Errorf("AssumeRole calls = %d, want one per use for near-expired credentials", len(f2.calls))
	}

	// A changed role or external ID is a new entry, never a stale reuse.
	if b.Credentials(entA, roleARN+"2", extA) == p {
		t.Error("a changed role reused the old credentials")
	}
}

func TestBedrockBrokerCacheIsBounded(t *testing.T) {
	f := &fakeSTS{expires: time.Hour}
	b, _ := newTestBroker(t, f, 2)
	for _, e := range []string{"e1", "e2", "e3"} {
		b.Credentials(e, roleARN, "x")
	}
	if n := b.cache.Len(); n != 2 {
		t.Errorf("cache holds %d entries, want the bound 2", n)
	}
}

// TestBedrockBrokerClassifiesARefusal: a role that does not trust the platform
// with this external ID surfaces as the access step failing.
func TestBedrockBrokerClassifiesARefusal(t *testing.T) {
	f := &fakeSTS{err: &smithy.GenericAPIError{Code: "AccessDenied", Message: "not authorized to perform sts:AssumeRole"}}
	b, _ := newTestBroker(t, f, 8)
	_, err := b.Credentials(entA, roleARN, extA).Retrieve(context.Background())
	if !errors.Is(err, cognition.ErrModelAccessDenied) {
		t.Fatalf("err = %v, want ErrModelAccessDenied", err)
	}

	f.err = &smithy.GenericAPIError{Code: "Throttling", Message: "slow down", Fault: smithy.FaultServer}
	b2, _ := newTestBroker(t, f, 8)
	if _, err := b2.Credentials(entA, roleARN, extA).Retrieve(context.Background()); err == nil || errors.Is(err, cognition.ErrModelAccessDenied) {
		t.Errorf("a throttled STS call was classified as access denied: %v", err)
	}
}

func TestSessionNameFitsSTS(t *testing.T) {
	// STS caps a role-session name at 64 characters.
	if n := len(SessionName(entA)); n > 64 {
		t.Errorf("session name is %d characters", n)
	}
}
