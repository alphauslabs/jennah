package services

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/byomodel"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-byo-formation-model, task group 6: routing to an enterprise's own model, no
// fallback, the failure statuses, and metering. Emulator-backed like the other
// formation handler tests.

// fakeBYOSource stands in for byomodel.Models: it serves one scripted model as
// every enterprise's, and records whom it was asked to reach.
type fakeBYOSource struct {
	configured map[cognition.Provider]bool
	model      cognition.Model
	buildErr   error
	mu         sync.Mutex
	targets    []byomodel.Target
	// keys is the fake key custody: enterprise -> version name -> key, for the
	// versions not destroyed. addErr fails the next AddAnthropicKey.
	keys             map[string]map[string]string
	nextVer          int
	addErr           error
	sealErr          error
	releases         []string // "ent keep=..." per ReleaseAnthropicKeys call
	bedrockAmbient   bool
	bedrockPrincipal *string
}

func (f *fakeBYOSource) Configured(p cognition.Provider) bool { return f.configured[p] }

func (f *fakeBYOSource) For(_ context.Context, t byomodel.Target) (cognition.Model, error) {
	f.mu.Lock()
	f.targets = append(f.targets, t)
	f.mu.Unlock()
	if f.buildErr != nil {
		return nil, f.buildErr
	}
	return f.model, nil
}

func (f *fakeBYOSource) Build(ctx context.Context, t byomodel.Target) (cognition.Model, error) {
	return f.For(ctx, t)
}

func (f *fakeBYOSource) BedrockPrincipal() string {
	if f.bedrockPrincipal != nil {
		return *f.bedrockPrincipal
	}
	return "arn:aws:iam::999999999999:role/jennah-byo-broker"
}

func (f *fakeBYOSource) BedrockAmbientEnabled() bool {
	return f.bedrockAmbient
}

func (f *fakeBYOSource) SealOpenAIKey(ent, apiKey string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.sealErr; err != nil {
		f.sealErr = nil
		return nil, err
	}
	return []byte("sealed:" + ent + ":" + apiKey), nil
}

func (f *fakeBYOSource) EnsureServiceAccount(_ context.Context, ent string) (string, error) {
	return byomodel.ServiceAccountEmail("jennah-byo", byomodel.ServiceAccountID(ent)), nil
}

func (f *fakeBYOSource) AddAnthropicKey(_ context.Context, ent, key string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.addErr; err != nil {
		f.addErr = nil
		return "", err
	}
	if f.keys == nil {
		f.keys = map[string]map[string]string{}
	}
	if f.keys[ent] == nil {
		f.keys[ent] = map[string]string{}
	}
	f.nextVer++
	v := fmt.Sprintf("projects/test-project/secrets/%s/versions/%d", byomodel.AnthropicSecretID(ent), f.nextVer)
	f.keys[ent][v] = key
	return v, nil
}

func (f *fakeBYOSource) ReleaseAnthropicKeys(_ context.Context, ent, keep string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases = append(f.releases, ent+" keep="+keep)
	for v := range f.keys[ent] {
		if v != keep {
			delete(f.keys[ent], v)
		}
	}
	return nil
}

// liveKeys is the enterprise's stored keys, by version.
func (f *fakeBYOSource) liveKeys(ent string) map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for v, k := range f.keys[ent] {
		out[v] = k
	}
	return out
}

// byoFixture is a token fixture whose enterprise has a Bedrock BYO model set. The
// platform model and the BYO model are separate doubles, so a test can assert
// which one a formation reached.
type byoFixture struct {
	*tokenFixture
	platform *scriptedModel
	byo      *scriptedModel
	source   *fakeBYOSource
	stored   authstore.FormationModel
}

func newBYOFixture(t *testing.T, byo *scriptedModel) *byoFixture {
	t.Helper()
	platform := &scriptedModel{answers: []string{noCandidates, noCandidates}}
	fx := newTokenFixture(t, platform)
	fx.memory.appdata.AuthStore = authstore.New(fx.sc)
	src := &fakeBYOSource{configured: map[cognition.Provider]bool{cognition.ProviderBedrock: true}, model: byo}
	fx.memory.appdata.BYOFormationModels = src
	ctx := context.Background()
	if _, err := fx.memory.appdata.AuthStore.PrepareFormationModel(ctx, fx.entID, authstore.FormationProviderBedrock, nil); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	stored, err := fx.memory.appdata.AuthStore.SetFormationModel(ctx, authstore.FormationModel{
		EnterpriseID: fx.entID, Provider: authstore.FormationProviderBedrock,
		RoleARN: "arn:aws:iam::123456789012:role/jennah", AWSRegion: "ap-southeast-5",
		Model: "global.anthropic.claude-sonnet-5-5",
	}, "admin-1")
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	return &byoFixture{tokenFixture: fx, platform: platform, byo: byo, source: src, stored: stored}
}

const byoName = "bedrock:ap-southeast-5/global.anthropic.claude-sonnet-5-5"

// The routing branch (task 6.1): with a BYO model set, both calls go to it, none
// to the platform's model, under the BYO endpoint; the formation is metered once
// with 0 units, its receipt says 0, and its token row names the BYO model.
func TestBYOFormationRunsOnTheEnterpriseModel(t *testing.T) {
	// Extraction only: the emulator fixture has no embedding, so a formation that
	// extracted something could not recall. Routing is decided before either call.
	byo := &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{16552, 70000}}}
	fx := newBYOFixture(t, byo)

	receipt, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierPro, time.Time{}), fx.request())
	if err != nil {
		t.Fatalf("FormMemory: %v", err)
	}
	if n := byo.calls.Load(); n != 1 {
		t.Errorf("BYO model calls = %d, want 1", n)
	}
	if n := fx.platform.calls.Load(); n != 0 {
		t.Errorf("platform model calls = %d, want 0", n)
	}
	if receipt.GetFormationUnits() != 0 {
		t.Errorf("receipt units = %d, want 0", receipt.GetFormationUnits())
	}
	// Reached as the enterprise, at the configuration version that was set.
	if len(fx.source.targets) != 1 || fx.source.targets[0].EnterpriseID != fx.entID ||
		fx.source.targets[0].ExternalID == "" || fx.source.targets[0].Version != fx.stored.Version {
		t.Errorf("targets = %+v", fx.source.targets)
	}
	if n := fx.meterCount(t); n != 1 {
		t.Errorf("meter rows = %d, want 1", n)
	}
	if u := fx.meterUnits(t); u != 0 {
		t.Errorf("ceiling units = %d, want 0", u)
	}
	row := fx.oneTokenRow(t)
	if row.model != byoName || row.out != 70000 {
		t.Errorf("token row = %+v, want model %s and 70000 output", row, byoName)
	}
}

// The BYO endpoint is held to the region's time bound and the BYO model's own
// output bound and level, never the tier's clamps (design D7). Free would clamp a
// platform call to 32,768; a BYO model keeps its Bedrock default.
func TestBYOFormationIgnoresTierClamps(t *testing.T) {
	byo := &boundModel{scriptedModel: scriptedModel{answers: []string{noCandidates}}}
	fx := newBYOFixture(t, &byo.scriptedModel)
	fx.source.model = byo
	if _, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierPro, time.Time{}), fx.request()); err != nil {
		t.Fatalf("FormMemory: %v", err)
	}
	if got := byo.callBounds(); len(got) != 1 || got[0] != cognition.DefaultClaudeMaxOutputTokens {
		t.Errorf("BYO call bounds = %v, want [%d]", got, cognition.DefaultClaudeMaxOutputTokens)
	}
}

// Exempt from the ceiling (design D7, D9): an enterprise whose platform-model
// units are spent forms on its BYO model; without one it is refused.
func TestBYOFormationIsExemptFromTheCeiling(t *testing.T) {
	byo := &scriptedModel{answers: []string{noCandidates}}
	fx := newBYOFixture(t, byo)
	e, _ := entitlements.For(entitlements.TierPro)
	for i := int64(0); i < e.MaxFormationUnits; i += 100 {
		if err := fx.memory.appdata.AgentStore.RecordFormation(context.Background(), fx.entID, fx.scopeID, "us-east-1",
			fmt.Sprintf("spent-%d", i), 100); err != nil {
			t.Fatal(err)
		}
	}
	ctx := withTier(fx.caller, entitlements.TierPro, time.Time{})
	if _, err := fx.memory.FormMemory(ctx, fx.request()); err != nil {
		t.Fatalf("BYO formation past the ceiling: %v", err)
	}
	if n := byo.calls.Load(); n != 1 {
		t.Errorf("BYO calls = %d", n)
	}
}

// The submission cap still applies (design D7): an oversized submission is refused
// exactly as on the platform model, before any call.
func TestBYOFormationKeepsTheSubmissionCap(t *testing.T) {
	byo := &scriptedModel{answers: []string{noCandidates}}
	fx := newBYOFixture(t, byo)
	req := fx.request()
	req.Turns[0].Content = strings.Repeat("Osaka is a city in Japan. ", 4000)
	_, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierPro, time.Time{}), req)
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(status.Convert(err).Message(), "input cap") {
		t.Fatalf("oversized BYO formation = %v, want the submission-cap refusal", err)
	}
	if byo.calls.Load() != 0 || fx.platform.calls.Load() != 0 {
		t.Error("a refused submission reached a model")
	}
}

// A tier that does not grant BYO refuses the formation, naming the remedy, and
// calls no model (design D10).
func TestBYOFormationRefusedOnATierWithoutIt(t *testing.T) {
	byo := &scriptedModel{answers: []string{noCandidates}}
	fx := newBYOFixture(t, byo)
	_, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierFree, time.Time{}), fx.request())
	st := status.Convert(err)
	if st.Code() != codes.FailedPrecondition || !strings.Contains(st.Message(), "no longer includes") ||
		!strings.Contains(st.Message(), "remove the formation model") {
		t.Fatalf("Free with a BYO model = %s %q", st.Code(), st.Message())
	}
	if byo.calls.Load() != 0 || fx.platform.calls.Load() != 0 || fx.meterCount(t) != 0 {
		t.Error("a refused formation reached a model or was metered")
	}

	// Removing the model restores the platform's, under Free's own limits.
	if _, err := fx.memory.appdata.AuthStore.RemoveFormationModel(context.Background(), fx.entID, "admin-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierFree, time.Time{}), fx.request()); err != nil {
		t.Fatalf("after remove: %v", err)
	}
	if fx.platform.calls.Load() == 0 || byo.calls.Load() != 0 {
		t.Errorf("after remove: platform calls %d, BYO calls %d", fx.platform.calls.Load(), byo.calls.Load())
	}
}

// A provider the deployment cannot reach refuses, and is never re-routed (D12).
func TestBYOFormationProviderNotConfigured(t *testing.T) {
	fx := newBYOFixture(t, &scriptedModel{})
	fx.source.configured = map[cognition.Provider]bool{}
	_, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierPro, time.Time{}), fx.request())
	st := status.Convert(err)
	if st.Code() != codes.FailedPrecondition || !strings.Contains(st.Message(), "not available on this deployment") {
		t.Fatalf("unconfigured provider = %s %q", st.Code(), st.Message())
	}
	if fx.platform.calls.Load() != 0 {
		t.Error("an unconfigured provider fell back to the platform model")
	}
}

// A region with no configured model still forms on a BYO model (spec: "Region has
// no configured model").
func TestBYOFormationInARegionWithoutAModel(t *testing.T) {
	byo := &scriptedModel{answers: []string{noCandidates}}
	fx := newBYOFixture(t, byo)
	empty, _ := cognition.NewRegistry(nil)
	fx.memory.appdata.FormationModels = empty
	if _, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierPro, time.Time{}), fx.request()); err != nil {
		t.Fatalf("FormMemory: %v", err)
	}
	if byo.calls.Load() != 1 {
		t.Error("the BYO model was not called")
	}
}

// THE NO-FALLBACK TEST (task 6.2), with the status mapping of each class (task
// 6.3): whatever the BYO model fails with, the platform model is never called,
// nothing is written, and the status names the BYO model or the bound.
func TestBYOFormationNeverFallsBack(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		code codes.Code
		says string
	}{
		{"access denied", fmt.Errorf("%w: could not assume role", cognition.ErrModelAccessDenied), codes.FailedPrecondition, "could not obtain access"},
		{"not found", fmt.Errorf("%w: model x in ap-southeast-5: The provided model identifier is invalid.", cognition.ErrModelRejected), codes.FailedPrecondition, "refused the request"},
		{"throttled", fmt.Errorf("%w: ThrottlingException", cognition.ErrModelUnavailable), codes.Unavailable, "unavailable"},
		{"deadline", fmt.Errorf("cognition: bedrock call: %w", context.DeadlineExceeded), codes.DeadlineExceeded, "did not answer"},
		{"output bound", fmt.Errorf("%w (stopReason max_tokens)", cognition.ErrOutputBound), codes.Aborted, "output bound of 32000"},
	} {
		t.Run(c.name, func(t *testing.T) {
			byo := &scriptedModel{errs: []error{c.err}, tokens: [][2]int{{100, 50}}}
			fx := newBYOFixture(t, byo)
			_, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierPro, time.Time{}), fx.request())
			st := status.Convert(err)
			if st.Code() != c.code || !strings.Contains(st.Message(), c.says) {
				t.Fatalf("status = %s %q, want %s mentioning %q", st.Code(), st.Message(), c.code, c.says)
			}
			if c.code == codes.FailedPrecondition || c.code == codes.Unavailable {
				if !strings.Contains(st.Message(), byoName) {
					t.Errorf("message does not name the BYO model: %q", st.Message())
				}
			}
			if n := fx.platform.calls.Load(); n != 0 {
				t.Fatalf("the platform model was called %d time(s) after a BYO failure", n)
			}
			if n := countRows(t, fx.sc, "AgentVectorContext", fx.entID, fx.scopeID); n != 0 {
				t.Errorf("%d chunk(s) written by a failed formation", n)
			}
			// It reached the model, so it is metered, as BYO.
			if fx.meterCount(t) != 1 || fx.meterUnits(t) != 0 {
				t.Errorf("meter rows %d units %d, want 1 and 0", fx.meterCount(t), fx.meterUnits(t))
			}
		})
	}

	t.Run("model cannot be built", func(t *testing.T) {
		fx := newBYOFixture(t, &scriptedModel{})
		fx.source.buildErr = errors.New("something unexpected")
		_, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierPro, time.Time{}), fx.request())
		if status.Code(err) == codes.OK || fx.platform.calls.Load() != 0 {
			t.Fatalf("an unbuildable BYO model: err %v, platform calls %d", err, fx.platform.calls.Load())
		}
	})
}

// Set then form, remove then form: each formation decides from the stored state at
// that moment (spec: "A just-saved BYO model is used by the next formation").
func TestBYOFormationFollowsSetAndRemove(t *testing.T) {
	byo := &scriptedModel{answers: []string{noCandidates, noCandidates}}
	fx := newBYOFixture(t, byo)
	ctx := withTier(fx.caller, entitlements.TierPro, time.Time{})
	if _, err := fx.memory.FormMemory(ctx, fx.request()); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.memory.appdata.AuthStore.RemoveFormationModel(context.Background(), fx.entID, "admin-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.memory.FormMemory(ctx, fx.request()); err != nil {
		t.Fatal(err)
	}
	if byo.calls.Load() != 1 || fx.platform.calls.Load() == 0 {
		t.Errorf("BYO calls %d, platform calls %d; want 1 and some", byo.calls.Load(), fx.platform.calls.Load())
	}
}

const anthropicByoName = "anthropic:us/claude-sonnet-5-5"

// newAnthropicBYOFixture is newBYOFixture with a Claude API model set: no prepare,
// a pinned key version, and an inference geography.
func newAnthropicBYOFixture(t *testing.T, byo cognition.Model) *byoFixture {
	t.Helper()
	platform := &scriptedModel{answers: []string{noCandidates, noCandidates}}
	fx := newTokenFixture(t, platform)
	fx.memory.appdata.AuthStore = authstore.New(fx.sc)
	src := &fakeBYOSource{configured: map[cognition.Provider]bool{cognition.ProviderAnthropic: true}, model: byo}
	fx.memory.appdata.BYOFormationModels = src
	stored, err := fx.memory.appdata.AuthStore.SetFormationModel(context.Background(), authstore.FormationModel{
		EnterpriseID: fx.entID, Provider: authstore.FormationProviderAnthropic, Model: "claude-sonnet-5-5", InferenceGeo: "us",
		AnthropicSecretVersion: "projects/jennah-byo/secrets/" + byomodel.AnthropicSecretID(fx.entID) + "/versions/3",
		AnthropicKeyHint:       "wxyz",
	}, "admin-1")
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	sm, _ := byo.(*scriptedModel)
	return &byoFixture{tokenFixture: fx, platform: platform, byo: sm, source: src, stored: stored}
}

// TestAnthropicBYOFormationRunsOnTheEnterpriseModel: routed to the enterprise's
// Claude API model, reached with the key version its row pins, metered at 0
// units, and recorded under anthropic:<geo>/<model>.
func TestAnthropicBYOFormationRunsOnTheEnterpriseModel(t *testing.T) {
	byo := &scriptedModel{answers: []string{noCandidates}, tokens: [][2]int{{2686, 239}}}
	fx := newAnthropicBYOFixture(t, byo)
	receipt, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierPro, time.Time{}), fx.request())
	if err != nil {
		t.Fatalf("FormMemory: %v", err)
	}
	if byo.calls.Load() != 1 || fx.platform.calls.Load() != 0 || receipt.GetFormationUnits() != 0 {
		t.Errorf("BYO calls %d, platform calls %d, units %d; want 1, 0, 0",
			byo.calls.Load(), fx.platform.calls.Load(), receipt.GetFormationUnits())
	}
	if len(fx.source.targets) != 1 || fx.source.targets[0].Provider != cognition.ProviderAnthropic ||
		fx.source.targets[0].AnthropicSecretVersion != fx.stored.AnthropicSecretVersion || fx.source.targets[0].APIKey != "" {
		t.Errorf("targets = %+v; want the pinned version and no plaintext key", fx.source.targets)
	}
	if fx.meterCount(t) != 1 || fx.meterUnits(t) != 0 {
		t.Errorf("meter rows %d units %d, want 1 and 0", fx.meterCount(t), fx.meterUnits(t))
	}
	if row := fx.oneTokenRow(t); row.model != anthropicByoName || row.out != 239 {
		t.Errorf("token row = %+v, want model %s", row, anthropicByoName)
	}
}

// TestAnthropicBYOFormationNeverFallsBack is the no-fallback test for a Claude API
// model (task 6.4): for every failure, the platform model is never called and
// nothing is written.
func TestAnthropicBYOFormationNeverFallsBack(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		code codes.Code
		says string
	}{
		{"access denied", fmt.Errorf("%w: model anthropic:us/claude-sonnet-5-5: authentication_error: invalid x-api-key", cognition.ErrModelAccessDenied),
			codes.FailedPrecondition, "API key is still active"},
		{"unknown model", fmt.Errorf("%w: model anthropic:us/claude-sonnet-5-5: not_found_error: model: claude-sonnet-5-5", cognition.ErrModelRejected),
			codes.FailedPrecondition, "your Anthropic organization"},
		{"refusal", fmt.Errorf("%w: model anthropic:us/claude-sonnet-5-5 declined (category cyber)", cognition.ErrModelRefused),
			codes.FailedPrecondition, "declined"},
		{"overloaded", fmt.Errorf("%w: 529 overloaded_error: Overloaded", cognition.ErrModelUnavailable), codes.Unavailable, "unavailable"},
		{"deadline", fmt.Errorf("cognition: anthropic call: %w", context.DeadlineExceeded), codes.DeadlineExceeded, "did not answer"},
		{"output bound", fmt.Errorf("%w (stop_reason max_tokens)", cognition.ErrOutputBound), codes.Aborted, "output bound of 32000"},
	} {
		t.Run(c.name, func(t *testing.T) {
			byo := &scriptedModel{errs: []error{c.err}, tokens: [][2]int{{100, 50}}}
			fx := newAnthropicBYOFixture(t, byo)
			_, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierPro, time.Time{}), fx.request())
			st := status.Convert(err)
			if st.Code() != c.code || !strings.Contains(st.Message(), c.says) {
				t.Fatalf("status = %s %q, want %s mentioning %q", st.Code(), st.Message(), c.code, c.says)
			}
			if c.code == codes.FailedPrecondition || c.code == codes.Unavailable {
				if !strings.Contains(st.Message(), anthropicByoName) {
					t.Errorf("message does not name the BYO model: %q", st.Message())
				}
			}
			if n := fx.platform.calls.Load(); n != 0 {
				t.Fatalf("the platform model was called %d time(s) after a BYO failure", n)
			}
			if n := countRows(t, fx.sc, "AgentVectorContext", fx.entID, fx.scopeID); n != 0 {
				t.Errorf("%d chunk(s) written by a failed formation", n)
			}
			if fx.meterCount(t) != 1 || fx.meterUnits(t) != 0 {
				t.Errorf("meter rows %d units %d, want 1 and 0", fx.meterCount(t), fx.meterUnits(t))
			}
			if row := fx.oneTokenRow(t); row.model != anthropicByoName {
				t.Errorf("token row model %q, want %q", row.model, anthropicByoName)
			}
		})
	}

	t.Run("key cannot be read", func(t *testing.T) {
		fx := newAnthropicBYOFixture(t, &scriptedModel{})
		fx.source.buildErr = fmt.Errorf("%w: read the stored API key: unavailable", cognition.ErrModelAccessDenied)
		_, err := fx.memory.FormMemory(withTier(fx.caller, entitlements.TierPro, time.Time{}), fx.request())
		if st := status.Convert(err); st.Code() != codes.FailedPrecondition || !strings.Contains(st.Message(), anthropicByoName) {
			t.Fatalf("status = %s %q", st.Code(), st.Message())
		}
		if fx.platform.calls.Load() != 0 {
			t.Fatal("an unreadable key fell back to the platform model")
		}
	})
}

func TestBedrockMarketplaceAccessHint(t *testing.T) {
	ep := cognition.Endpoint{Provider: cognition.ProviderBedrock, AWSRegion: "ap-northeast-1", Model: "global.anthropic.claude-opus-5-6"}
	r := &byoRoute{endpoint: ep}
	marketplaceErr := fmt.Errorf("%w: model %s in %s: Model access is denied due to IAM user or service role is not authorized to perform the required AWS Marketplace actions (aws-marketplace:ViewSubscriptions, aws-marketplace:Subscribe) to enable access to this model.",
		cognition.ErrModelAccessDenied, ep.Model, ep.AWSRegion)

	t.Run("formation error", func(t *testing.T) {
		mapped, ok := byoFormationError(marketplaceErr, r)
		if !ok {
			t.Fatal("expected marketplace access error to be mapped")
		}
		msg := wantNoInternalNames(t, "bedrock marketplace", mapped, codes.FailedPrecondition)
		for _, want := range []string{"one-time AWS Marketplace subscription", "aws-marketplace:Subscribe", "5 minutes"} {
			if !strings.Contains(msg, want) {
				t.Errorf("message %q missing %q", msg, want)
			}
		}
	})

	t.Run("probe failure", func(t *testing.T) {
		err := probeFailed(cognition.ProbeStepAccess, ep, marketplaceErr)
		msg := wantNoInternalNames(t, "probe marketplace", err, codes.FailedPrecondition)
		for _, want := range []string{"one-time AWS Marketplace subscription", "aws-marketplace:Subscribe", "5 minutes"} {
			if !strings.Contains(msg, want) {
				t.Errorf("message %q missing %q", msg, want)
			}
		}
	})

	t.Run("regular role access denied keeps role hint", func(t *testing.T) {
		roleErr := fmt.Errorf("%w: could not assume role", cognition.ErrModelAccessDenied)
		mapped, ok := byoFormationError(roleErr, r)
		if !ok {
			t.Fatal("expected role access error to be mapped")
		}
		msg := wantNoInternalNames(t, "bedrock role", mapped, codes.FailedPrecondition)
		if !strings.Contains(msg, "CloudFormation stack") {
			t.Errorf("message %q missing CloudFormation hint", msg)
		}
		if strings.Contains(msg, "AWS Marketplace") {
			t.Errorf("message %q unexpectedly includes Marketplace hint", msg)
		}
	})

	t.Run("payment instrument error does not trigger subscribe hint", func(t *testing.T) {
		paymentErr := fmt.Errorf("%w: model %s in %s: Model access is denied due to INVALID_PAYMENT_INSTRUMENT: A valid payment instrument must be provided. Your AWS Marketplace subscription for this model cannot be completed at this time.",
			cognition.ErrModelAccessDenied, ep.Model, ep.AWSRegion)
		mapped, ok := byoFormationError(paymentErr, r)
		if !ok {
			t.Fatal("expected payment access error to be mapped")
		}
		msg := wantNoInternalNames(t, "bedrock payment", mapped, codes.FailedPrecondition)
		if strings.Contains(msg, "one-time AWS Marketplace subscription") || strings.Contains(msg, "5 minutes") {
			t.Errorf("message %q should not emit subscribe/cooldown hint for payment errors", msg)
		}
		if !strings.Contains(msg, "INVALID_PAYMENT_INSTRUMENT") {
			t.Errorf("message %q dropped provider detail", msg)
		}
	})
}
