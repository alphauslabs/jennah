package services

import (
	"context"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/oauth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestOpenAICompatibleFormationModelLifecycle(t *testing.T) {
	probe := &scriptedModel{answers: []string{usableProbe, usableProbe, usableProbe, usableProbe}}
	a := newModelAdmin(t, authstore.RoleAdmin, probe)
	a.source.configured[cognition.ProviderOpenAICompatible] = true

	// PrepareFormationModel succeeds as a no-op for OpenAI-compatible.
	prep, err := a.fx.memory.PrepareFormationModel(a.ctx, &agentpb.PrepareFormationModelRequest{
		Provider: agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_OPENAI_COMPATIBLE,
	})
	if err != nil {
		t.Fatalf("PrepareFormationModel(openai_compat): %v", err)
	}
	if prep.GetProvider() != agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_OPENAI_COMPATIBLE ||
		prep.GetBedrock() != nil || prep.GetVertex() != nil {
		t.Fatalf("unexpected prepare response: %+v", prep)
	}

	// Set keyless VPC endpoint (for example, agentgateway or Ollama).
	set1, err := a.fx.memory.SetFormationModel(a.ctx, &agentpb.SetFormationModelRequest{
		Model: &agentpb.FormationModel{
			Provider: agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_OPENAI_COMPATIBLE,
			OpenaiCompatible: &agentpb.OpenAICompatibleFormationModel{
				BaseUrl: "http://agentgateway:3000/v1/",
				Model:   "gpt-4.1-mini",
			},
		},
	})
	if err != nil {
		t.Fatalf("SetFormationModel(keyless): %v", err)
	}
	if got := set1.GetModel().GetOpenaiCompatible(); got == nil || got.GetBaseUrl() != "http://agentgateway:3000/v1" || got.GetModel() != "gpt-4.1-mini" || got.GetApiKeyHint() != "" {
		t.Fatalf("unexpected keyless model: %+v", set1.GetModel())
	}

	// Set keyed endpoint and verify key is sealed, never echoed, and hint is returned.
	set2, err := a.fx.memory.SetFormationModel(a.ctx, &agentpb.SetFormationModelRequest{
		Model: &agentpb.FormationModel{
			Provider: agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_OPENAI_COMPATIBLE,
			OpenaiCompatible: &agentpb.OpenAICompatibleFormationModel{
				BaseUrl: "https://api.openai.com/v1",
				Model:   "gpt-4.1-mini",
				ApiKey:  "sk-openai-live-secret-9876",
			},
		},
	})
	if err != nil {
		t.Fatalf("SetFormationModel(keyed): %v", err)
	}
	if got := set2.GetModel().GetOpenaiCompatible(); got.GetApiKey() != "" || got.GetApiKeyHint() != "9876" {
		t.Fatalf("unexpected keyed model response: %+v", got)
	}

	// Update settings without re-sending api_key keeps stored ciphertext and hint.
	set3, err := a.fx.memory.SetFormationModel(a.ctx, &agentpb.SetFormationModelRequest{
		Model: &agentpb.FormationModel{
			Provider:      agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_OPENAI_COMPATIBLE,
			ThinkingLevel: "low",
			OpenaiCompatible: &agentpb.OpenAICompatibleFormationModel{
				BaseUrl: "https://api.openai.com/v1",
				Model:   "gpt-4.1",
			},
		},
	})
	if err != nil {
		t.Fatalf("SetFormationModel(keep key): %v", err)
	}
	if got := set3.GetModel().GetOpenaiCompatible(); got.GetApiKeyHint() != "9876" || got.GetModel() != "gpt-4.1" {
		t.Fatalf("updated model lost key hint: %+v", got)
	}

	// CheckFormationModel succeeds on the stored model.
	chk, err := a.fx.memory.CheckFormationModel(a.ctx, &agentpb.CheckFormationModelRequest{})
	if err != nil || !chk.GetOk() {
		t.Fatalf("CheckFormationModel = (%+v, %v), want ok", chk, err)
	}

	// GetFormationModel returns normalized URL and hint, never the raw key.
	got, err := a.fx.memory.GetFormationModel(a.ctx, &agentpb.GetFormationModelRequest{})
	if err != nil || got.GetModel().GetOpenaiCompatible().GetApiKeyHint() != "9876" || got.GetModel().GetOpenaiCompatible().GetApiKey() != "" {
		t.Fatalf("GetFormationModel = (%+v, %v)", got, err)
	}
}

func TestAmbientBedrockFormationModel(t *testing.T) {
	probe := &scriptedModel{answers: []string{usableProbe, usableProbe}}
	a := newModelAdmin(t, authstore.RoleAdmin, probe)
	emptyPrincipal := ""
	a.source.bedrockPrincipal = &emptyPrincipal

	// Without ambient Bedrock enabled, empty role_arn is rejected.
	_, err := a.fx.memory.SetFormationModel(a.ctx, &agentpb.SetFormationModelRequest{
		Model: &agentpb.FormationModel{
			Provider: agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_BEDROCK,
			Bedrock: &agentpb.BedrockFormationModel{
				Region: "us-east-1",
				Model:  "global.anthropic.claude-sonnet-4",
			},
		},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty role_arn without ambient enabled: got %v, want InvalidArgument", err)
	}

	// With ambient Bedrock enabled, PrepareFormationModel is a no-op and Set succeeds without role_arn or setup row.
	a.source.bedrockAmbient = true
	prep, err := a.fx.memory.PrepareFormationModel(a.ctx, &agentpb.PrepareFormationModelRequest{
		Provider: agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_BEDROCK,
	})
	if err != nil || prep.GetBedrock() != nil {
		t.Fatalf("PrepareFormationModel(ambient bedrock) = (%+v, %v), want empty setup", prep, err)
	}

	setResp, err := a.fx.memory.SetFormationModel(a.ctx, &agentpb.SetFormationModelRequest{
		Model: &agentpb.FormationModel{
			Provider: agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_BEDROCK,
			Bedrock: &agentpb.BedrockFormationModel{
				Region: "us-east-1",
				Model:  "global.anthropic.claude-sonnet-4",
			},
		},
	})
	if err != nil {
		t.Fatalf("SetFormationModel(ambient bedrock): %v", err)
	}
	if b := setResp.GetModel().GetBedrock(); b == nil || b.GetRoleArn() != "" || b.GetRegion() != "us-east-1" {
		t.Fatalf("unexpected ambient bedrock response: %+v", setResp.GetModel())
	}

	// Cross-account role_arn on an ambient-only deployment (no broker principal) is refused.
	_, err = a.fx.memory.SetFormationModel(a.ctx, &agentpb.SetFormationModelRequest{
		Model: &agentpb.FormationModel{
			Provider: agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_BEDROCK,
			Bedrock: &agentpb.BedrockFormationModel{
				RoleArn: "arn:aws:iam::123456789012:role/cross-account",
				Region:  "us-east-1",
				Model:   "global.anthropic.claude-sonnet-4",
			},
		},
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("cross-account role on ambient-only deployment: got %v, want FailedPrecondition", err)
	}
}

type stubOIDCProvider struct{}

func (stubOIDCProvider) AuthCodeURL(state, verifier, nonce string) string {
	return "https://idp.example.com/authorize?state=" + state
}
func (stubOIDCProvider) VerifyCode(context.Context, string, string, string) (*oauth.ExternalIdentity, error) {
	return &oauth.ExternalIdentity{ProviderUID: "oidc-1", Email: "u@example.com", EmailVerified: true}, nil
}

func TestProviderOIDCMapping(t *testing.T) {
	if got := providerEnum("oidc"); got != authpb.Provider_PROVIDER_OIDC {
		t.Fatalf("providerEnum(oidc) = %v, want PROVIDER_OIDC", got)
	}

	// Unconfigured OIDC returns FailedPrecondition.
	s := &service{appdata: &app.Data{OAuth: &oauth.Registry{}}}
	if _, _, err := s.providerFor(authpb.Provider_PROVIDER_OIDC); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("unconfigured OIDC err = %v, want FailedPrecondition", err)
	}

	// Configured OIDC returns provider and canonical name "oidc".
	s.appdata.OAuth.SetOIDC(stubOIDCProvider{})
	prov, name, err := s.providerFor(authpb.Provider_PROVIDER_OIDC)
	if err != nil || prov == nil || name != "oidc" {
		t.Fatalf("configured OIDC = (%v, %q, %v)", prov, name, err)
	}
}

func TestProviderMicrosoftMapping(t *testing.T) {
	if got := providerEnum("microsoft"); got != authpb.Provider_PROVIDER_MICROSOFT {
		t.Fatalf("providerEnum(microsoft) = %v, want PROVIDER_MICROSOFT", got)
	}

	// Unconfigured Microsoft returns FailedPrecondition.
	s := &service{appdata: &app.Data{OAuth: &oauth.Registry{}}}
	if _, _, err := s.providerFor(authpb.Provider_PROVIDER_MICROSOFT); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("unconfigured Microsoft err = %v, want FailedPrecondition", err)
	}

	// Configured Microsoft returns provider and canonical name "microsoft".
	s.appdata.OAuth.SetMicrosoft(stubOIDCProvider{})
	prov, name, err := s.providerFor(authpb.Provider_PROVIDER_MICROSOFT)
	if err != nil || prov == nil || name != "microsoft" {
		t.Fatalf("configured Microsoft = (%v, %q, %v)", prov, name, err)
	}
}
