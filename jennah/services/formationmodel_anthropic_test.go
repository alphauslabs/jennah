package services

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// add-byo-anthropic-formation-model, tasks 6.1 and 6.2: the Claude API provider on
// the formation-model RPCs. Emulator-backed, with key custody faked in memory.

const (
	firstKey  = "sk-ant-api03-FIRSTKEYabcdefghijklmnopqrstuvwxyz0123456789-wxyz"
	secondKey = "sk-ant-api03-SECONDKEYabcdefghijklmnopqrstuvwxyz012345678-abcd"
)

// newAnthropicAdmin is newModelAdmin with the Anthropic provider configured and a
// probe model that answers every call.
func newAnthropicAdmin(t *testing.T) *modelAdmin {
	t.Helper()
	probe := &scriptedModel{answers: []string{usableProbe, usableProbe, usableProbe, usableProbe, usableProbe, usableProbe}}
	a := newModelAdmin(t, authstore.RoleAdmin, probe)
	a.source.configured[cognition.ProviderAnthropic] = true
	return a
}

func anthropicRequest(key, level string) *agentpb.SetFormationModelRequest {
	return &agentpb.SetFormationModelRequest{Model: &agentpb.FormationModel{
		Provider:      agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_ANTHROPIC,
		ThinkingLevel: level,
		Anthropic:     &agentpb.AnthropicFormationModel{Model: "claude-sonnet-5-5", InferenceGeo: "us", ApiKey: key},
	}}
}

func (a *modelAdmin) stored(t *testing.T) (authstore.FormationModel, bool) {
	t.Helper()
	m, ok, err := a.fx.memory.appdata.AuthStore.FormationModel(context.Background(), a.fx.entID)
	if err != nil {
		t.Fatal(err)
	}
	return m, ok
}

// captureLogs sends everything glog writes, at every verbosity, to a buffer until
// the returned function is called, which restores the previous settings and
// fails the test if either key appears in what was written.
func captureLogs(t *testing.T) func() {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prevStderr := os.Stderr
	prev := map[string]string{}
	for name, v := range map[string]string{"logtostderr": "true", "v": "10"} {
		prev[name] = flag.Lookup(name).Value.String()
		flag.Set(name, v)
	}
	os.Stderr = w
	var buf bytes.Buffer
	copied := make(chan struct{})
	go func() { io.Copy(&buf, r); close(copied) }()
	return func() {
		t.Helper()
		glog.Flush()
		os.Stderr = prevStderr
		w.Close()
		<-copied
		for name, v := range prev {
			flag.Set(name, v)
		}
		out := buf.String()
		if !strings.Contains(out, "formation model:") {
			t.Fatalf("captured no handler log lines; the capture is not working")
		}
		for _, k := range []string{firstKey, secondKey} {
			if strings.Contains(out, k) || strings.Contains(out, k[:len(k)-4]) {
				t.Errorf("the handler logged an API key:\n%s", out)
			}
		}
	}
}

// assertNoKey fails if any rendering of msg carries either key, or the part of one
// that the hint does not already show.
func assertNoKey(t *testing.T, what string, msg proto.Message) {
	t.Helper()
	text := protojson.Format(msg) + fmt.Sprint(msg)
	for _, k := range []string{firstKey, secondKey} {
		if strings.Contains(text, k) || strings.Contains(text, k[:len(k)-4]) {
			t.Errorf("%s carries an API key: %s", what, text)
		}
	}
}

// TestAnthropicSetGetRotateRemove walks the lifecycle: a first set with no prepare,
// a settings-only re-set that keeps the key, a rotation, and a remove, checking
// after each that the row pins the right version and no other version is live.
func TestAnthropicSetGetRotateRemove(t *testing.T) {
	a := newAnthropicAdmin(t)
	s := a.fx.memory
	defer captureLogs(t)()

	// Prepare is answered with nothing to grant, and is not required.
	prep, err := s.PrepareFormationModel(a.ctx, &agentpb.PrepareFormationModelRequest{Provider: agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_ANTHROPIC})
	if err != nil || prep.GetBedrock() != nil || prep.GetVertex() != nil {
		t.Fatalf("prepare anthropic = %+v, %v; want an empty setup", prep, err)
	}
	if _, ok, _ := a.fx.memory.appdata.AuthStore.FormationModelSetup(context.Background(), a.fx.entID, authstore.FormationProviderAnthropic); ok {
		t.Error("prepare stored a setup row for anthropic")
	}

	// First set: probed with the plaintext key, then stored.
	set, err := s.SetFormationModel(a.ctx, anthropicRequest(firstKey, ""))
	if err != nil {
		t.Fatalf("first set: %v", err)
	}
	assertNoKey(t, "set response", set)
	if am := set.GetModel().GetAnthropic(); am.GetModel() != "claude-sonnet-5-5" || am.GetInferenceGeo() != "us" ||
		am.GetApiKeyHint() != "wxyz" || am.GetApiKey() != "" {
		t.Errorf("set = %+v", set.GetModel())
	}
	if tg := a.source.targets[0]; tg.APIKey != firstKey || tg.AnthropicSecretVersion != "" {
		t.Errorf("probe target: key set %v, version %q; want the plaintext key and no version", tg.APIKey == firstKey, tg.AnthropicSecretVersion)
	}
	m1, _ := a.stored(t)
	live := a.source.liveKeys(a.fx.entID)
	if len(live) != 1 || live[m1.AnthropicSecretVersion] != firstKey || m1.AnthropicKeyHint != "wxyz" {
		t.Fatalf("after first set: row %q, live %d versions", m1.AnthropicSecretVersion, len(live))
	}

	// Settings only: no key, so the stored key is kept and the probe reads it.
	again, err := s.SetFormationModel(a.ctx, anthropicRequest("", cognition.ThinkingLow))
	if err != nil {
		t.Fatalf("settings-only set: %v", err)
	}
	m2, _ := a.stored(t)
	if m2.AnthropicSecretVersion != m1.AnthropicSecretVersion || m2.ThinkingLevel != cognition.ThinkingLow || m2.Version <= m1.Version ||
		again.GetModel().GetAnthropic().GetApiKeyHint() != "wxyz" {
		t.Errorf("settings-only set: row %+v", m2)
	}
	if tg := a.source.targets[1]; tg.APIKey != "" || tg.AnthropicSecretVersion != m1.AnthropicSecretVersion {
		t.Errorf("settings-only probe target: plaintext %v, version %q", tg.APIKey != "", tg.AnthropicSecretVersion)
	}
	if live := a.source.liveKeys(a.fx.entID); len(live) != 1 {
		t.Errorf("settings-only set changed the stored keys: %d live", len(live))
	}

	// Rotation: the new key is pinned and the old one destroyed.
	if _, err := s.SetFormationModel(a.ctx, anthropicRequest(secondKey, "")); err != nil {
		t.Fatalf("rotation: %v", err)
	}
	m3, _ := a.stored(t)
	live = a.source.liveKeys(a.fx.entID)
	if m3.AnthropicSecretVersion == m1.AnthropicSecretVersion || len(live) != 1 || live[m3.AnthropicSecretVersion] != secondKey || m3.AnthropicKeyHint != "abcd" {
		t.Errorf("after rotation: row %q, live %v", m3.AnthropicSecretVersion, len(live))
	}

	// Get and Check show the hint and never a key.
	got, err := s.GetFormationModel(a.ctx, &agentpb.GetFormationModelRequest{})
	if err != nil || got.GetModel().GetAnthropic().GetApiKeyHint() != "abcd" {
		t.Fatalf("get = %+v, %v", got, err)
	}
	assertNoKey(t, "get response", got)
	chk, err := s.CheckFormationModel(a.ctx, &agentpb.CheckFormationModelRequest{})
	if err != nil || !chk.GetOk() {
		t.Fatalf("check = %+v, %v", chk, err)
	}
	assertNoKey(t, "check response", chk)
	if tg := a.source.targets[len(a.source.targets)-1]; tg.APIKey != "" || tg.AnthropicSecretVersion != m3.AnthropicSecretVersion {
		t.Errorf("check reached the model with plaintext %v, version %q", tg.APIKey != "", tg.AnthropicSecretVersion)
	}

	// Remove: the secret goes with the model.
	rm, err := s.RemoveFormationModel(a.ctx, &agentpb.RemoveFormationModelRequest{})
	if err != nil || !rm.GetRemoved() {
		t.Fatalf("remove = %+v, %v", rm, err)
	}
	assertNoKey(t, "remove response", rm)
	if live := a.source.liveKeys(a.fx.entID); len(live) != 0 {
		t.Errorf("after remove %d key version(s) survive", len(live))
	}

	// The audit names the hints, in order, and never a key.
	changes, err := a.fx.memory.appdata.AuthStore.FormationModelChanges(context.Background(), a.fx.entID, 10)
	if err != nil || len(changes) != 4 {
		t.Fatalf("audit = %+v, %v", changes, err)
	}
	for i, want := range []string{"abcd", "abcd", "wxyz", "wxyz"} {
		if changes[i].Model.AnthropicKeyHint != want {
			t.Errorf("change %d hint %q, want %q", i, changes[i].Model.AnthropicKeyHint, want)
		}
		if text := fmt.Sprint(changes[i]); strings.Contains(text, firstKey) || strings.Contains(text, secondKey) {
			t.Errorf("change %d carries a key", i)
		}
	}
}

// TestAnthropicFailedRotationKeepsTheOldKey: a new key the probe rejects is never
// stored, and the previous key and model stay in use.
func TestAnthropicFailedRotationKeepsTheOldKey(t *testing.T) {
	a := newAnthropicAdmin(t)
	s := a.fx.memory
	if _, err := s.SetFormationModel(a.ctx, anthropicRequest(firstKey, "")); err != nil {
		t.Fatal(err)
	}
	before, _ := a.stored(t)

	a.model.errs = make([]error, a.model.calls.Load()+1)
	a.model.errs[a.model.calls.Load()] = fmt.Errorf("%w: model anthropic:us/claude-sonnet-5-5: authentication_error: invalid x-api-key", cognition.ErrModelAccessDenied)
	_, err := s.SetFormationModel(a.ctx, anthropicRequest(secondKey, ""))
	st := status.Convert(err)
	if st.Code() != codes.FailedPrecondition || !strings.Contains(st.Message(), "access step") {
		t.Fatalf("rejected key = %s %q, want the access step", st.Code(), st.Message())
	}
	if strings.Contains(st.Message(), secondKey) {
		t.Error("the refusal quotes the key")
	}
	after, _ := a.stored(t)
	live := a.source.liveKeys(a.fx.entID)
	if after.Version != before.Version || after.AnthropicSecretVersion != before.AnthropicSecretVersion ||
		len(live) != 1 || live[before.AnthropicSecretVersion] != firstKey {
		t.Errorf("a failed rotation changed the model or keys: row %+v, live %d", after, len(live))
	}
}

// TestAnthropicSetRefusals: the static refusals, none of which probes or stores.
func TestAnthropicSetRefusals(t *testing.T) {
	a := newAnthropicAdmin(t)
	s := a.fx.memory

	// A first anthropic set needs a key, including from a bedrock model.
	if _, err := s.SetFormationModel(a.ctx, anthropicRequest("", "")); status.Code(err) != codes.InvalidArgument ||
		!strings.Contains(status.Convert(err).Message(), "API key is required") {
		t.Errorf("first set without a key = %v", err)
	}
	if _, err := s.PrepareFormationModel(a.ctx, prepareBedrock); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFormationModel(a.ctx, bedrockRequest("global.anthropic.claude-sonnet-5-5")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFormationModel(a.ctx, anthropicRequest("", "")); status.Code(err) != codes.InvalidArgument {
		t.Errorf("switch from bedrock without a key = %v", err)
	}

	for name, req := range map[string]*agentpb.SetFormationModelRequest{
		"key too short":    anthropicRequest("sk-ant-short", ""),
		"key with a space": anthropicRequest("sk-ant-api03-has a space in it 0123456789", ""),
		"bedrock request carrying a key": {Model: &agentpb.FormationModel{
			Provider:  agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_BEDROCK,
			Bedrock:   bedrockRequest("m").GetModel().GetBedrock(),
			Anthropic: &agentpb.AnthropicFormationModel{ApiKey: firstKey},
		}},
		"anthropic without a model": {Model: &agentpb.FormationModel{
			Provider:  agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_ANTHROPIC,
			Anthropic: &agentpb.AnthropicFormationModel{ApiKey: firstKey},
		}},
	} {
		_, err := s.SetFormationModel(a.ctx, req)
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
		if err != nil && (strings.Contains(err.Error(), firstKey) || strings.Contains(err.Error(), "has a space")) {
			t.Errorf("%s: the refusal quotes the key: %v", name, err)
		}
	}
	if live := a.source.liveKeys(a.fx.entID); len(live) != 0 {
		t.Errorf("a refused set stored %d key(s)", len(live))
	}

	// Not configured on this deployment.
	a.source.configured[cognition.ProviderAnthropic] = false
	if _, err := s.SetFormationModel(a.ctx, anthropicRequest(firstKey, "")); status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(status.Convert(err).Message(), "not available on this deployment") {
		t.Errorf("unconfigured = %v", err)
	}
}

// TestAnthropicSwitchAwayDestroysTheKey: a set of another provider deletes the
// secret once the new model is committed.
func TestAnthropicSwitchAwayDestroysTheKey(t *testing.T) {
	a := newAnthropicAdmin(t)
	s := a.fx.memory
	if _, err := s.SetFormationModel(a.ctx, anthropicRequest(firstKey, "")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PrepareFormationModel(a.ctx, prepareBedrock); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFormationModel(a.ctx, bedrockRequest("global.anthropic.claude-sonnet-5-5")); err != nil {
		t.Fatal(err)
	}
	m, _ := a.stored(t)
	if m.Provider != authstore.FormationProviderBedrock || m.AnthropicSecretVersion != "" {
		t.Errorf("row after switch %+v", m)
	}
	if live := a.source.liveKeys(a.fx.entID); len(live) != 0 {
		t.Errorf("after switching to bedrock %d key version(s) survive", len(live))
	}
	if last := a.source.releases[len(a.source.releases)-1]; last != a.fx.entID+" keep=" {
		t.Errorf("last release %q, want the whole secret", last)
	}
}

// TestAnthropicKeyStoreFailureChangesNothing: a key that passed its probe but could
// not be stored leaves the previous model in place.
func TestAnthropicKeyStoreFailureChangesNothing(t *testing.T) {
	a := newAnthropicAdmin(t)
	s := a.fx.memory
	a.source.addErr = errors.New("secret manager unavailable")
	_, err := s.SetFormationModel(a.ctx, anthropicRequest(firstKey, ""))
	if status.Code(err) != codes.Internal || strings.Contains(err.Error(), firstKey) {
		t.Fatalf("store failure = %v", err)
	}
	if _, ok := a.stored(t); ok {
		t.Error("a model was stored without its key")
	}
}
