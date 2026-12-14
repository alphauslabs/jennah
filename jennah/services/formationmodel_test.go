package services

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-byo-formation-model, task 7.2: the four formation-model RPCs. Emulator-backed.

// modelAdmin is a fixture enterprise with a caller holding role, and a BYO source
// whose model answers the probe with probeAnswer (or fails with probeErr).
type modelAdmin struct {
	fx     *tokenFixture
	source *fakeBYOSource
	model  *scriptedModel
	ctx    context.Context
}

const usableProbe = `{"facts":[{"text":"The user moved to Lisbon."}],"relationships":[]}`

func newModelAdmin(t *testing.T, role string, probe *scriptedModel) *modelAdmin {
	t.Helper()
	fx := newTokenFixture(t, &scriptedModel{})
	userID := "u-" + role
	if _, err := fx.sc.Apply(context.Background(), []*spanner.Mutation{spanner.InsertMap("Memberships", map[string]any{
		"UserId": userID, "EnterpriseId": fx.entID, "Role": role, "CreatedAt": spanner.CommitTimestamp,
	})}); err != nil {
		t.Fatalf("membership: %v", err)
	}
	fx.memory.appdata.AuthStore = authstore.New(fx.sc)
	src := &fakeBYOSource{configured: map[cognition.Provider]bool{cognition.ProviderBedrock: true, cognition.ProviderVertex: true}, model: probe}
	fx.memory.appdata.BYOFormationModels = src
	return &modelAdmin{fx: fx, source: src, model: probe,
		ctx: authctx.With(context.Background(), &authctx.Identity{UserID: userID, EnterpriseID: fx.entID})}
}

func bedrockRequest(model string) *agentpb.SetFormationModelRequest {
	return &agentpb.SetFormationModelRequest{Model: &agentpb.FormationModel{
		Provider: agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_BEDROCK,
		Bedrock: &agentpb.BedrockFormationModel{
			RoleArn: "arn:aws:iam::123456789012:role/jennah", Region: "ap-southeast-5", Model: model,
		},
	}}
}

var prepareBedrock = &agentpb.PrepareFormationModelRequest{Provider: agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_BEDROCK}

// Prepare issues the trust values once; set probes, stores and audits; get shows
// the model and setup with no credential; remove restores the platform model.
func TestFormationModelLifecycle(t *testing.T) {
	a := newModelAdmin(t, authstore.RoleAdmin, &scriptedModel{answers: []string{usableProbe}})
	s := a.fx.memory

	p1, err := s.PrepareFormationModel(a.ctx, prepareBedrock)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	p2, _ := s.PrepareFormationModel(a.ctx, prepareBedrock)
	b := p1.GetBedrock()
	if b.GetExternalId() == "" || b.GetExternalId() != p2.GetBedrock().GetExternalId() ||
		b.GetPrincipalArn() == "" || b.GetSessionName() != "jennah-"+a.fx.entID {
		t.Fatalf("prepare = %+v then %+v", p1, p2)
	}
	// No template configured: no link, rather than a link to nothing.
	if b.GetRoleTemplateUrl() != "" || b.GetLaunchStackUrl() != "" {
		t.Errorf("template fields set with no template configured: %+v", b)
	}
	a.fx.memory.appdata.Config.ByoFormation = &app.ByoFormationConfig{AWSRoleTemplateURL: "https://jennah-byo.s3.amazonaws.com/bedrock-role-v1.yaml"}
	withTmpl, _ := s.PrepareFormationModel(a.ctx, prepareBedrock)
	if tb := withTmpl.GetBedrock(); tb.GetRoleTemplateUrl() == "" ||
		!strings.Contains(tb.GetLaunchStackUrl(), "param_ExternalId="+b.GetExternalId()) {
		t.Errorf("with a template: %+v", tb)
	}
	vx, err := s.PrepareFormationModel(a.ctx, &agentpb.PrepareFormationModelRequest{Provider: agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_VERTEX})
	if err != nil || !strings.HasPrefix(vx.GetVertex().GetServiceAccountEmail(), "jbyo-") {
		t.Fatalf("prepare vertex = %+v, %v", vx, err)
	}

	set, err := s.SetFormationModel(a.ctx, bedrockRequest("global.anthropic.claude-sonnet-5-5"))
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	if a.model.calls.Load() != 1 {
		t.Errorf("probe calls = %d, want 1", a.model.calls.Load())
	}
	if set.GetModel().GetBedrock().GetModel() != "global.anthropic.claude-sonnet-5-5" || set.GetModel().GetUpdatedBy() != "u-admin" {
		t.Errorf("set = %+v", set.GetModel())
	}
	// The probe reached the model as this enterprise, with its external ID.
	if tg := a.source.targets[0]; tg.EnterpriseID != a.fx.entID || tg.ExternalID != b.GetExternalId() {
		t.Errorf("probe target = %+v", tg)
	}

	got, err := s.GetFormationModel(a.ctx, &agentpb.GetFormationModelRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetModel() == nil || got.GetBedrockSetup().GetExternalId() != b.GetExternalId() || got.GetVertexSetup() == nil {
		t.Errorf("get = %+v", got)
	}
	// Identifiers only: nothing in the response looks like a key.
	if text := fmt.Sprint(got); strings.Contains(strings.ToLower(text), "secret") || strings.Contains(text, "AKIA") {
		t.Errorf("get carries credential-like material: %s", text)
	}

	rm, err := s.RemoveFormationModel(a.ctx, &agentpb.RemoveFormationModelRequest{})
	if err != nil || !rm.GetRemoved() {
		t.Fatalf("remove = %+v, %v", rm, err)
	}
	if again, _ := s.RemoveFormationModel(a.ctx, &agentpb.RemoveFormationModelRequest{}); again.GetRemoved() {
		t.Error("a second remove reported a removal")
	}
	changes, err := a.fx.memory.appdata.AuthStore.FormationModelChanges(context.Background(), a.fx.entID, 10)
	if err != nil || len(changes) != 2 || changes[0].Action != "remove" || changes[1].Action != "set" || changes[1].UserID != "u-admin" {
		t.Errorf("audit = %+v, %v", changes, err)
	}
}

// A failed probe stores nothing, leaves the previous model in place, and names the
// step that failed.
func TestFormationModelFailedProbeStoresNothing(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		ans  string
		step string
	}{
		{"role not assumable", fmt.Errorf("%w: AccessDenied", cognition.ErrModelAccessDenied), "", cognition.ProbeStepAccess},
		{"model not enabled", fmt.Errorf("%w: ValidationException", cognition.ErrModelRejected), "", cognition.ProbeStepModel},
		{"no structured output", nil, `I moved to Lisbon.`, cognition.ProbeStepAnswer},
	} {
		t.Run(c.name, func(t *testing.T) {
			probe := &scriptedModel{answers: []string{usableProbe, c.ans}, errs: []error{nil, c.err}}
			a := newModelAdmin(t, authstore.RoleRoot, probe)
			s := a.fx.memory
			if _, err := s.PrepareFormationModel(a.ctx, prepareBedrock); err != nil {
				t.Fatal(err)
			}
			if _, err := s.SetFormationModel(a.ctx, bedrockRequest("first-model")); err != nil {
				t.Fatalf("first set: %v", err)
			}
			_, err := s.SetFormationModel(a.ctx, bedrockRequest("second-model"))
			st := status.Convert(err)
			if st.Code() != codes.FailedPrecondition || !strings.Contains(st.Message(), c.step+" step") {
				t.Fatalf("failed probe = %s %q", st.Code(), st.Message())
			}
			var step string
			for _, d := range st.Details() {
				if info, ok := d.(*errdetails.ErrorInfo); ok && info.Reason == ReasonFormationModelProbeFailed {
					step = info.Metadata["step"]
				}
			}
			if step != c.step {
				t.Errorf("ErrorInfo step = %q, want %q", step, c.step)
			}
			got, _ := s.GetFormationModel(a.ctx, &agentpb.GetFormationModelRequest{})
			if got.GetModel().GetBedrock().GetModel() != "first-model" {
				t.Errorf("model after a failed set = %+v, want the first one intact", got.GetModel())
			}
		})
	}
}

// Members and API keys are refused every RPC, whatever the key's creator could do.
func TestFormationModelRefusesMembersAndKeys(t *testing.T) {
	a := newModelAdmin(t, authstore.RoleMember, &scriptedModel{answers: []string{usableProbe}})
	s := a.fx.memory
	if _, err := s.SetFormationModel(a.ctx, bedrockRequest("m")); status.Code(err) != codes.PermissionDenied {
		t.Errorf("member set = %v, want PermissionDenied", err)
	}
	if a.model.calls.Load() != 0 {
		t.Error("a refused set probed the model")
	}

	admin := newModelAdmin(t, authstore.RoleAdmin, &scriptedModel{})
	key := authctx.With(context.Background(), &authctx.Identity{UserID: "u-admin", EnterpriseID: admin.fx.entID, ViaAPIKey: true, APIKeyID: "k1"})
	for name, call := range map[string]func() error{
		"prepare": func() error { _, err := admin.fx.memory.PrepareFormationModel(key, prepareBedrock); return err },
		"set":     func() error { _, err := admin.fx.memory.SetFormationModel(key, bedrockRequest("m")); return err },
		"get": func() error {
			_, err := admin.fx.memory.GetFormationModel(key, &agentpb.GetFormationModelRequest{})
			return err
		},
		"remove": func() error {
			_, err := admin.fx.memory.RemoveFormationModel(key, &agentpb.RemoveFormationModelRequest{})
			return err
		},
	} {
		if err := call(); status.Code(err) != codes.PermissionDenied || !strings.Contains(status.Convert(err).Message(), "API keys") {
			t.Errorf("API key %s = %v, want PermissionDenied naming API keys", name, err)
		}
	}
}

// Static validation, prepare-first, and a provider this deployment cannot reach
// (task 8.1), all before any probe.
func TestFormationModelSetRefusals(t *testing.T) {
	a := newModelAdmin(t, authstore.RoleAdmin, &scriptedModel{})
	s := a.fx.memory

	tooBig := bedrockRequest("m")
	tooBig.Model.MaxOutputTokens = 65537
	if _, err := s.SetFormationModel(a.ctx, tooBig); status.Code(err) != codes.InvalidArgument || !strings.Contains(status.Convert(err).Message(), "65536") {
		t.Errorf("bound above the ceiling = %v, want InvalidArgument naming the range", err)
	}
	notRole := bedrockRequest("m")
	notRole.Model.Bedrock.RoleArn = "arn:aws:iam::123456789012:user/alice"
	if _, err := s.SetFormationModel(a.ctx, notRole); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a user ARN = %v, want InvalidArgument", err)
	}
	if _, err := s.SetFormationModel(a.ctx, bedrockRequest("m")); status.Code(err) != codes.FailedPrecondition ||
		!strings.Contains(status.Convert(err).Message(), "Prepare") {
		t.Errorf("set before prepare = %v, want FailedPrecondition saying to prepare", err)
	}

	a.source.configured = map[cognition.Provider]bool{}
	for name, err := range map[string]error{
		"prepare": func() error { _, err := s.PrepareFormationModel(a.ctx, prepareBedrock); return err }(),
		"set":     func() error { _, err := s.SetFormationModel(a.ctx, bedrockRequest("m")); return err }(),
	} {
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), "not available on this deployment") {
			t.Errorf("%s on an unconfigured provider = %v", name, err)
		}
	}
	if a.model.calls.Load() != 0 {
		t.Error("a refused set probed the model")
	}
}

// CheckFormationModel reports ok or the failed step against the stored model,
// writes nothing, and refuses members and keys like the others.
func TestFormationModelCheck(t *testing.T) {
	probe := &scriptedModel{
		answers: []string{usableProbe, usableProbe, "", usableProbe},
		errs:    []error{nil, nil, fmt.Errorf("%w: AccessDenied", cognition.ErrModelAccessDenied), nil},
	}
	a := newModelAdmin(t, authstore.RoleAdmin, probe)
	s := a.fx.memory

	if _, err := s.CheckFormationModel(a.ctx, &agentpb.CheckFormationModelRequest{}); status.Code(err) != codes.NotFound {
		t.Fatalf("check with no model = %v, want NotFound", err)
	}
	if _, err := s.PrepareFormationModel(a.ctx, prepareBedrock); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFormationModel(a.ctx, bedrockRequest("m")); err != nil { // probe 1
		t.Fatal(err)
	}
	before, _ := a.fx.memory.appdata.AuthStore.FormationModelChanges(context.Background(), a.fx.entID, 10)

	ok, err := s.CheckFormationModel(a.ctx, &agentpb.CheckFormationModelRequest{}) // probe 2
	if err != nil || !ok.GetOk() || ok.GetModel().GetBedrock().GetModel() != "m" {
		t.Fatalf("working model: %+v, %v", ok, err)
	}
	bad, err := s.CheckFormationModel(a.ctx, &agentpb.CheckFormationModelRequest{}) // probe 3: role gone
	if err != nil || bad.GetOk() || bad.GetStep() != cognition.ProbeStepAccess || !strings.Contains(bad.GetMessage(), "AccessDenied") {
		t.Fatalf("role refused: %+v, %v", bad, err)
	}
	again, _ := s.CheckFormationModel(a.ctx, &agentpb.CheckFormationModelRequest{}) // probe 4: recreated
	if !again.GetOk() {
		t.Fatalf("after recovery: %+v", again)
	}

	after, _ := a.fx.memory.appdata.AuthStore.FormationModelChanges(context.Background(), a.fx.entID, 10)
	if len(after) != len(before) {
		t.Errorf("a check wrote %d audit record(s)", len(after)-len(before))
	}
	if got, _, _ := a.fx.memory.appdata.AuthStore.FormationModel(context.Background(), a.fx.entID); got.Model != "m" {
		t.Errorf("the stored model changed: %+v", got)
	}

	key := authctx.With(context.Background(), &authctx.Identity{UserID: "u-admin", EnterpriseID: a.fx.entID, ViaAPIKey: true})
	if _, err := s.CheckFormationModel(key, &agentpb.CheckFormationModelRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("API key check = %v", err)
	}
	m := newModelAdmin(t, authstore.RoleMember, &scriptedModel{})
	if _, err := m.fx.memory.CheckFormationModel(m.ctx, &agentpb.CheckFormationModelRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("member check = %v", err)
	}
}
