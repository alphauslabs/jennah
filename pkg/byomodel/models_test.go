package byomodel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	ststypes "github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"
)

type nopConverse struct{ region string }

func (nopConverse) Converse(context.Context, *bedrockruntime.ConverseInput, ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseOutput, error) {
	return nil, errors.New("unused")
}

func testModels(t *testing.T, size int) (*Models, *int) {
	t.Helper()
	b, _ := newTestBroker(t, &fakeSTS{expires: time.Hour}, 8)
	m, err := NewModels(b, &VertexIdentities{}, testAnthropicKeys(), size)
	if err != nil {
		t.Fatal(err)
	}
	builds := 0
	m.newBedrock = func(region string, _ aws.CredentialsProvider) cognition.ConverseAPI {
		builds++
		return nopConverse{region}
	}
	m.newVertex = func(context.Context, string) (*http.Client, error) {
		builds++
		return http.DefaultClient, nil
	}
	return m, &builds
}

func bedrockTarget(ent string, version int64) Target {
	return Target{EnterpriseID: ent, Provider: cognition.ProviderBedrock, RoleARN: roleARN, ExternalID: extA, AWSRegion: "ap-southeast-5", Version: version}
}

func TestModelsCacheByEnterpriseAndVersion(t *testing.T) {
	m, builds := testModels(t, 8)
	ctx := context.Background()
	first, err := m.For(ctx, bedrockTarget(entA, 1))
	if err != nil {
		t.Fatal(err)
	}
	again, _ := m.For(ctx, bedrockTarget(entA, 1))
	if first != again || *builds != 1 {
		t.Errorf("same version rebuilt: builds=%d", *builds)
	}
	// A set bumps the version, and the next formation must not reach the model the
	// previous configuration built.
	next, _ := m.For(ctx, bedrockTarget(entA, 2))
	if next == first || *builds != 2 {
		t.Errorf("a new version reused the old model: builds=%d", *builds)
	}
	if _, ok := next.(*cognition.BedrockModel); !ok {
		t.Errorf("bedrock target built %T", next)
	}
	vx, _ := m.For(ctx, Target{EnterpriseID: entB, Provider: cognition.ProviderVertex, ServiceAccountEmail: "x@p.iam.gserviceaccount.com", Version: 1})
	if _, ok := vx.(*cognition.VertexModel); !ok {
		t.Errorf("vertex target built %T", vx)
	}
}

func TestModelsCacheIsBounded(t *testing.T) {
	m, builds := testModels(t, 2)
	ctx := context.Background()
	for _, e := range []string{"e1", "e2", "e3"} {
		if _, err := m.For(ctx, bedrockTarget(e, 1)); err != nil {
			t.Fatal(err)
		}
	}
	if n := m.cache.Len(); n != 2 {
		t.Errorf("cache holds %d models, want the bound 2", n)
	}
	// The evicted enterprise is rebuilt, not refused.
	if _, err := m.For(ctx, bedrockTarget("e1", 1)); err != nil || *builds != 4 {
		t.Errorf("evicted enterprise: err=%v builds=%d", err, *builds)
	}
}

func TestBuildDoesNotCache(t *testing.T) {
	m, _ := testModels(t, 8)
	if _, err := m.Build(context.Background(), bedrockTarget(entA, 0)); err != nil {
		t.Fatal(err)
	}
	if m.cache.Len() != 0 {
		t.Error("a probe build was cached")
	}
}

func TestUnconfiguredProviderIsRefused(t *testing.T) {
	m, err := NewModels(nil, nil, nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []cognition.Provider{cognition.ProviderBedrock, cognition.ProviderVertex} {
		if _, err := m.For(context.Background(), Target{EnterpriseID: entA, Provider: p, Version: 1}); !errors.Is(err, ErrProviderNotConfigured) {
			t.Errorf("%s: err = %v, want ErrProviderNotConfigured", p, err)
		}
	}
	var nilModels *Models
	if nilModels.Configured(cognition.ProviderBedrock) {
		t.Error("a nil cache claims a provider")
	}
}

// rolesAccount plays the customer's AWS account across a stack delete and
// recreate: each role generation's credentials work only while that generation is
// the live role, as AWS rejects a deleted role's sessions even when a role with
// the same ARN is created again.
type rolesAccount struct {
	live    int // current role generation; 0 means deleted
	assumed int // AssumeRole calls
	broker  aws.CredentialsProvider
}

func (a *rolesAccount) AssumeRole(ctx context.Context, in *sts.AssumeRoleInput, _ ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
	if _, err := a.broker.Retrieve(ctx); err != nil {
		return nil, err
	}
	a.assumed++
	if a.live == 0 {
		return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "role does not exist"}
	}
	return &sts.AssumeRoleOutput{Credentials: &ststypes.Credentials{
		AccessKeyId: aws.String(fmt.Sprintf("GEN-%d", a.live)), SecretAccessKey: aws.String("s"),
		SessionToken: aws.String("t"), Expiration: aws.Time(time.Now().Add(15 * time.Minute)),
	}}, nil
}

// bedrockSigning signs every call with the credentials it was built over, the
// way the real client does, and refuses credentials from a role generation that
// is no longer live.
type bedrockSigning struct {
	creds   aws.CredentialsProvider
	account *rolesAccount
}

func (b bedrockSigning) Converse(ctx context.Context, _ *bedrockruntime.ConverseInput, _ ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseOutput, error) {
	c, err := b.creds.Retrieve(ctx)
	if err != nil {
		return nil, err
	}
	if c.AccessKeyID != fmt.Sprintf("GEN-%d", b.account.live) {
		return nil, &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized"}
	}
	return &bedrockruntime.ConverseOutput{
		StopReason: brtypes.StopReasonEndTurn,
		Usage:      &brtypes.TokenUsage{InputTokens: aws.Int32(1), OutputTokens: aws.Int32(1)},
		Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
			Content: []brtypes.ContentBlock{&brtypes.ContentBlockMemberText{Value: `{"facts":[]}`}},
		}},
	}, nil
}

// TestDeletedAndRecreatedRoleRecoversAtOnce walks a customer deleting their
// CloudFormation stack and creating it again. While the role is gone, formation
// fails as the access step. Once it is back, the NEXT call works, rather than
// failing until the credentials cached for the deleted role expire.
func TestDeletedAndRecreatedRoleRecoversAtOnce(t *testing.T) {
	acct := &rolesAccount{live: 1}
	b, err := newBedrockBroker(&fakeBroker{}, func(p aws.CredentialsProvider) stscreds.AssumeRoleAPIClient {
		acct.broker = p
		return acct
	}, 8)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewModels(b, nil, nil, 8)
	if err != nil {
		t.Fatal(err)
	}
	m.newBedrock = func(_ string, creds aws.CredentialsProvider) cognition.ConverseAPI {
		return bedrockSigning{creds: creds, account: acct}
	}
	ctx := context.Background()
	model, err := m.For(ctx, bedrockTarget(entA, 1))
	if err != nil {
		t.Fatal(err)
	}
	ep := cognition.Endpoint{Provider: cognition.ProviderBedrock, AWSRegion: "ap-southeast-5", Model: "m"}
	call := func() error {
		_, err := model.Generate(ctx, ep, cognition.GenerateRequest{Prompt: "p", Schema: []byte(`{"type":"object","properties":{"facts":{"type":"array","items":{"type":"string"}}}}`)})
		return err
	}

	if err := call(); err != nil {
		t.Fatalf("live role: %v", err)
	}

	acct.live = 0 // the stack is deleted
	for i := 0; i < 2; i++ {
		if err := call(); !errors.Is(err, cognition.ErrModelAccessDenied) {
			t.Fatalf("deleted role, call %d: err = %v, want the access step", i, err)
		}
	}

	acct.live = 2 // the stack is created again: same ARN, a new role
	if err := call(); err != nil {
		t.Fatalf("recreated role: the next call failed (%v); stale credentials were reused", err)
	}
	if acct.assumed < 3 {
		t.Errorf("AssumeRole calls = %d; the cache was not dropped after the refusal", acct.assumed)
	}
}

// testAnthropicKeys is custody over an in-memory Secret Manager.
func testAnthropicKeys() *AnthropicKeys {
	k, _ := newTestKeys()
	return k
}

// recordingMessages is a MessagesAPI that records the key it was built with.
type recordingMessages struct{ key string }

func (recordingMessages) Stream(context.Context, anthropic.MessageNewParams) (*anthropic.Message, error) {
	return nil, errors.New("unused")
}

func anthropicModels(t *testing.T) (*Models, *fakeSecrets, *[]string) {
	t.Helper()
	keys, f := newTestKeys()
	m, err := NewModels(nil, nil, keys, 8)
	if err != nil {
		t.Fatal(err)
	}
	var built []string
	m.newAnthropic = func(key string) cognition.MessagesAPI {
		built = append(built, key)
		return recordingMessages{key}
	}
	return m, f, &built
}

func TestAnthropicConfiguredFollowsTheConfig(t *testing.T) {
	off, _ := NewModels(nil, nil, nil, 4)
	if off.Configured(cognition.ProviderAnthropic) || off.AnthropicKeys() != nil {
		t.Error("anthropic configured with no secret project")
	}
	if _, err := off.For(context.Background(), Target{EnterpriseID: entA, Provider: cognition.ProviderAnthropic, Version: 1}); !errors.Is(err, ErrProviderNotConfigured) {
		t.Errorf("err = %v, want ErrProviderNotConfigured", err)
	}
	on, _, _ := anthropicModels(t)
	if !on.Configured(cognition.ProviderAnthropic) || on.AnthropicKeys() == nil {
		t.Error("anthropic not configured with a secret project")
	}
}

func TestAnthropicModelReadsThePinnedVersionOncePerVersion(t *testing.T) {
	m, f, built := anthropicModels(t)
	ctx := context.Background()
	keys := m.AnthropicKeys()
	v1, _ := keys.Add(ctx, entA, "sk-ant-one")
	v2, _ := keys.Add(ctx, entA, "sk-ant-two")
	target := func(version int64, secretVersion string) Target {
		return Target{EnterpriseID: entA, Provider: cognition.ProviderAnthropic, AnthropicSecretVersion: secretVersion, Version: version}
	}

	first, err := m.For(ctx, target(1, v1))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := first.(*cognition.AnthropicModel); !ok {
		t.Fatalf("anthropic target built %T", first)
	}
	again, _ := m.For(ctx, target(1, v1))
	if again != first || len(f.accessed) != 1 {
		t.Errorf("same Version: reused=%v, secret reads=%d; want the cached model and one read", again == first, len(f.accessed))
	}
	// A set bumps Version and pins the new secret version; the next formation reads
	// it, and is built with the new key.
	next, _ := m.For(ctx, target(2, v2))
	if next == first || len(f.accessed) != 2 || f.accessed[1] != v2 {
		t.Errorf("new Version: reads %v, want a second read of %s", f.accessed, v2)
	}
	if want := []string{"sk-ant-one", "sk-ant-two"}; fmt.Sprint(*built) != fmt.Sprint(want) {
		t.Errorf("clients built with %v, want %v (the row's pinned version, never latest)", *built, want)
	}
}

func TestAnthropicProbeBuildDoesNotTouchSecretManager(t *testing.T) {
	m, f, built := anthropicModels(t)
	model, err := m.Build(context.Background(), Target{EnterpriseID: entA, Provider: cognition.ProviderAnthropic, APIKey: "sk-ant-probe"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := model.(*cognition.AnthropicModel); !ok {
		t.Errorf("probe built %T", model)
	}
	if len(f.accessed) != 0 || len(f.secrets) != 0 {
		t.Errorf("probe build reached Secret Manager: reads %v, secrets %d", f.accessed, len(f.secrets))
	}
	if len(*built) != 1 || (*built)[0] != "sk-ant-probe" || m.cache.Len() != 0 {
		t.Errorf("probe built with %v, cached %d; want the plaintext key, uncached", *built, m.cache.Len())
	}
}

func TestAnthropicKeyReadFailureIsTheAccessStep(t *testing.T) {
	m, f, _ := anthropicModels(t)
	ctx := context.Background()
	v1, _ := m.AnthropicKeys().Add(ctx, entA, "sk-ant-one")
	f.failNext["access"] = errors.New("rpc error: code = Unavailable")
	_, err := m.For(ctx, Target{EnterpriseID: entA, Provider: cognition.ProviderAnthropic, AnthropicSecretVersion: v1, Version: 1})
	if !errors.Is(err, cognition.ErrModelAccessDenied) {
		t.Errorf("err = %v, want ErrModelAccessDenied", err)
	}
	// Not cached: the next formation tries the read again.
	if _, err := m.For(ctx, Target{EnterpriseID: entA, Provider: cognition.ProviderAnthropic, AnthropicSecretVersion: v1, Version: 1}); err != nil {
		t.Errorf("retry after a failed read: %v", err)
	}
	// Another enterprise's pinned version is refused without a read.
	before := len(f.accessed)
	if _, err := m.For(ctx, Target{EnterpriseID: entB, Provider: cognition.ProviderAnthropic, AnthropicSecretVersion: v1, Version: 1}); !errors.Is(err, cognition.ErrModelAccessDenied) {
		t.Errorf("enterprise B with A's version: err = %v, want ErrModelAccessDenied", err)
	}
	if len(f.accessed) != before {
		t.Errorf("enterprise B's build read A's secret")
	}
}

// TestReleaseAnthropicKeys covers the deletion cleanup's call for an enterprise
// with a stored key and without one, and a rotation's release of all but the
// pinned version.
func TestReleaseAnthropicKeys(t *testing.T) {
	m, f, _ := anthropicModels(t)
	ctx := context.Background()
	v1, _ := m.AddAnthropicKey(ctx, entA, "sk-ant-one")
	v2, _ := m.AddAnthropicKey(ctx, entA, "sk-ant-two")
	if err := m.ReleaseAnthropicKeys(ctx, entA, v2); err != nil {
		t.Fatal(err)
	}
	if live := f.live(m.AnthropicKeys().SecretName(entA)); len(live) != 1 || live[0] != v2 {
		t.Errorf("after a rotation live versions are %v, want only %s (not %s)", live, v2, v1)
	}
	if err := m.ReleaseAnthropicKeys(ctx, entA, ""); err != nil {
		t.Fatal(err)
	}
	if f.exists(m.AnthropicKeys().SecretName(entA)) {
		t.Error("secret survives the enterprise's cleanup")
	}
	// Without a key, and again after deletion: nothing to do, no error.
	if err := m.ReleaseAnthropicKeys(ctx, entB, ""); err != nil {
		t.Errorf("enterprise without a key: %v", err)
	}
	if err := m.ReleaseAnthropicKeys(ctx, entA, ""); err != nil {
		t.Errorf("repeat: %v", err)
	}
	// A deployment without the provider holds no keys.
	off, _ := NewModels(nil, nil, nil, 4)
	if err := off.ReleaseAnthropicKeys(ctx, entA, ""); err != nil {
		t.Errorf("unconfigured: %v", err)
	}
	if _, err := off.AddAnthropicKey(ctx, entA, "k"); !errors.Is(err, ErrProviderNotConfigured) {
		t.Errorf("unconfigured add: err = %v", err)
	}
}

func TestAmbientBedrockModels(t *testing.T) {
	ctx := context.Background()
	m, err := NewModels(nil, nil, nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	if m.Configured(cognition.ProviderBedrock) || m.BedrockAmbientEnabled() {
		t.Fatalf("bedrock should be disabled before SetBedrockAmbient(true)")
	}

	m.SetBedrockAmbient(true)
	if !m.Configured(cognition.ProviderBedrock) || !m.BedrockAmbientEnabled() {
		t.Fatalf("bedrock ambient should be enabled")
	}
	var gotRegion string
	m.newAmbientBedrock = func(_ context.Context, region string) (cognition.ConverseAPI, error) {
		gotRegion = region
		return nopConverse{region: region}, nil
	}

	// Empty RoleARN uses ambient AWS credentials.
	if _, err := m.Build(ctx, Target{
		EnterpriseID: entA,
		Provider:     cognition.ProviderBedrock,
		AWSRegion:    "us-west-2",
	}); err != nil {
		t.Fatalf("Build ambient bedrock: %v", err)
	}
	if gotRegion != "us-west-2" {
		t.Fatalf("ambient bedrock region = %q, want us-west-2", gotRegion)
	}

	// Non-empty RoleARN without a broker must fail closed.
	if _, err := m.Build(ctx, Target{
		EnterpriseID: entA,
		Provider:     cognition.ProviderBedrock,
		RoleARN:      "arn:aws:iam::123456789012:role/test",
		AWSRegion:    "us-west-2",
	}); !errors.Is(err, cognition.ErrModelAccessDenied) {
		t.Fatalf("cross-account role without broker: err = %v, want ErrModelAccessDenied", err)
	}
}

type fakeChatCompletionsAPI struct{}

func (fakeChatCompletionsAPI) Create(context.Context, []byte) (int, []byte, error) {
	return 200, []byte(`{"choices":[{"finish_reason":"stop","message":{"content":"{}"}}]}`), nil
}

func TestOpenAICompatibleModelsAndKeySealing(t *testing.T) {
	ctx := context.Background()
	sealKey := make([]byte, 32)
	for i := range sealKey {
		sealKey[i] = byte(i + 1)
	}
	m, err := NewModels(nil, nil, nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	if m.Configured(cognition.ProviderOpenAICompatible) {
		t.Fatal("openai_compat should be off by default")
	}

	m.SetOpenAICompatible(true, sealKey)
	if !m.Configured(cognition.ProviderOpenAICompatible) {
		t.Fatal("openai_compat should be enabled")
	}

	var gotBaseURL, gotKey string
	m.newOpenAI = func(baseURL, apiKey string) cognition.ChatCompletionsAPI {
		gotBaseURL, gotKey = baseURL, apiKey
		return fakeChatCompletionsAPI{}
	}

	ct, err := m.SealOpenAIKey(entA, "sk-openai-secret-9999")
	if err != nil {
		t.Fatalf("SealOpenAIKey: %v", err)
	}
	if _, err := m.Build(ctx, Target{
		EnterpriseID:        entA,
		Provider:            cognition.ProviderOpenAICompatible,
		OpenAIBaseURL:       "http://agentgateway:3000/v1",
		OpenAIKeyCiphertext: ct,
	}); err != nil {
		t.Fatalf("Build sealed openai_compat: %v", err)
	}
	if gotBaseURL != "http://agentgateway:3000/v1" || gotKey != "sk-openai-secret-9999" {
		t.Fatalf("newOpenAI got (%q, %q)", gotBaseURL, gotKey)
	}

	// Cross-enterprise ciphertext reuse must be rejected by AEAD AAD check.
	if _, err := m.Build(ctx, Target{
		EnterpriseID:        entB,
		Provider:            cognition.ProviderOpenAICompatible,
		OpenAIBaseURL:       "http://agentgateway:3000/v1",
		OpenAIKeyCiphertext: ct,
	}); !errors.Is(err, cognition.ErrModelAccessDenied) {
		t.Fatalf("cross-enterprise ciphertext reuse: err = %v, want ErrModelAccessDenied", err)
	}

	// Keyless endpoint succeeds even without a seal key.
	keyless, _ := NewModels(nil, nil, nil, 4)
	keyless.SetOpenAICompatible(true, nil)
	keyless.newOpenAI = func(baseURL, apiKey string) cognition.ChatCompletionsAPI {
		gotBaseURL, gotKey = baseURL, apiKey
		return fakeChatCompletionsAPI{}
	}
	if _, err := keyless.Build(ctx, Target{
		EnterpriseID:  entA,
		Provider:      cognition.ProviderOpenAICompatible,
		OpenAIBaseURL: "http://ollama:11434/v1",
	}); err != nil {
		t.Fatalf("Build keyless openai_compat: %v", err)
	}
	if gotBaseURL != "http://ollama:11434/v1" || gotKey != "" {
		t.Fatalf("keyless got (%q, %q)", gotBaseURL, gotKey)
	}
}
