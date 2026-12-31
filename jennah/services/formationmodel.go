package services

import (
	"context"
	"errors"
	"fmt"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/byomodel"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/golang/glog"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The enterprise's own formation model (add-byo-formation-model, design D11):
// prepare, set, get and remove.
//
// ALL FOUR ARE AUTHORIZED BY THE CALLER'S LIVE ROLE, not by a permission: the
// registry lists them as non-delegable, so no custom role can grant them, and the
// handlers below read the caller's membership role on every call and admit only
// root and admin. Which follows that they must refuse API keys first: a key's
// identity carries its creator's user id, so an unrefused key would clear the role
// check by presenting its creator's role.

// ReasonFormationModelProbeFailed is the ErrorInfo.Reason for a set refused
// because its probe failed. Metadata `step` names the step (access, model, answer).
const ReasonFormationModelProbeFailed = "FORMATION_MODEL_PROBE_FAILED"

// apiKeyRefusal is what every formation-model handler answers an API key with.
// The check itself is written in each handler, where the authz source guard looks
// for it.
func apiKeyRefusal(verb string) error {
	return status.Errorf(codes.PermissionDenied,
		"API keys cannot %s the formation model. A root or administrator must do it while signed in.", verb)
}

// formationModelAdmin returns the caller, refusing anyone who is not the
// enterprise's root or an administrator right now. Each handler refuses API keys
// before calling it.
func (s *memoryService) formationModelAdmin(ctx context.Context) (*authctx.Identity, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "Authentication is required.")
	}
	if s.appdata.AuthStore == nil {
		return nil, status.Error(codes.FailedPrecondition, "The formation model is not available on this deployment.")
	}
	role, err := s.appdata.AuthStore.RoleFor(ctx, id.UserID, id.EnterpriseID)
	switch {
	case errors.Is(err, authstore.ErrNotMember):
		return nil, status.Error(codes.PermissionDenied, "Only a root or administrator of the active enterprise can manage its formation model.")
	case err != nil:
		glog.Errorf("formation model: role ent=%s user=%s: %v", id.EnterpriseID, id.UserID, err)
		return nil, status.Error(codes.Internal, "Failed to check your role.")
	case role != authstore.RoleRoot && role != authstore.RoleAdmin:
		return nil, status.Error(codes.PermissionDenied, "Only a root or administrator of the active enterprise can manage its formation model.")
	}
	return id, nil
}

// providerOf maps the wire provider to the stored one.
func providerOf(p agentpb.FormationModelProvider) (string, error) {
	switch p {
	case agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_BEDROCK:
		return authstore.FormationProviderBedrock, nil
	case agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_VERTEX:
		return authstore.FormationProviderVertex, nil
	case agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_ANTHROPIC:
		return authstore.FormationProviderAnthropic, nil
	case agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_OPENAI_COMPATIBLE:
		return authstore.FormationProviderOpenAICompatible, nil
	}
	return "", status.Error(codes.InvalidArgument, "The provider must be BEDROCK, VERTEX, ANTHROPIC, or OPENAI_COMPATIBLE.")
}

func providerPB(p string) agentpb.FormationModelProvider {
	switch p {
	case authstore.FormationProviderBedrock:
		return agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_BEDROCK
	case authstore.FormationProviderVertex:
		return agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_VERTEX
	case authstore.FormationProviderAnthropic:
		return agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_ANTHROPIC
	case authstore.FormationProviderOpenAICompatible:
		return agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_OPENAI_COMPATIBLE
	}
	return agentpb.FormationModelProvider_FORMATION_MODEL_PROVIDER_UNSPECIFIED
}

// requireProvider refuses a provider this deployment has no identity
// configuration for (design D12).
func (s *memoryService) requireProvider(p string) error {
	if s.appdata.BYOFormationModels == nil || !s.appdata.BYOFormationModels.Configured(cognition.Provider(p)) {
		return status.Errorf(codes.FailedPrecondition, "Formation models on %s are not available on this deployment.", p)
	}
	return nil
}

// PrepareFormationModel issues the values the enterprise needs to grant access to
// its model, for one provider. Idempotent.
func (s *memoryService) PrepareFormationModel(ctx context.Context, in *agentpb.PrepareFormationModelRequest) (*agentpb.PrepareFormationModelResponse, error) {
	if c, ok := authctx.From(ctx); ok && c.IsDelegated() {
		return nil, apiKeyRefusal("prepare")
	}
	id, err := s.formationModelAdmin(ctx)
	if err != nil {
		return nil, err
	}
	provider, err := providerOf(in.GetProvider())
	if err != nil {
		return nil, err
	}
	if err := s.requireProvider(provider); err != nil {
		return nil, err
	}
	if provider == authstore.FormationProviderAnthropic ||
		provider == authstore.FormationProviderOpenAICompatible ||
		(provider == authstore.FormationProviderBedrock && s.appdata.BYOFormationModels.BedrockPrincipal() == "") {
		// Nothing to issue: Anthropic and OpenAI-compatible endpoints use caller
		// credentials (or none in a private VPC), and ambient-only Bedrock uses
		// the serving process's own IAM role. Answered rather than refused, so a
		// client that always prepares first works for every provider.
		return &agentpb.PrepareFormationModelResponse{Provider: in.GetProvider()}, nil
	}
	setup, err := s.appdata.AuthStore.PrepareFormationModel(ctx, id.EnterpriseID, provider, func(ctx context.Context) (string, error) {
		return s.appdata.BYOFormationModels.EnsureServiceAccount(ctx, id.EnterpriseID)
	})
	if err != nil {
		glog.Errorf("formation model: prepare ent=%s provider=%s: %v", id.EnterpriseID, provider, err)
		return nil, status.Error(codes.Internal, "Failed to prepare the formation model setup.")
	}
	out := &agentpb.PrepareFormationModelResponse{Provider: in.GetProvider()}
	out.Bedrock, out.Vertex = s.setupPB(id.EnterpriseID, setup)
	return out, nil
}

// setupPB renders issued setup values; exactly one of the two is set.
func (s *memoryService) setupPB(entID string, setup authstore.FormationModelSetup) (*agentpb.BedrockFormationModelSetup, *agentpb.VertexFormationModelSetup) {
	if setup.Provider == authstore.FormationProviderBedrock {
		principal := ""
		if s.appdata.BYOFormationModels != nil {
			principal = s.appdata.BYOFormationModels.BedrockPrincipal()
		}
		// The published role template and a console link that opens it pre-filled
		// (design D11a). Both empty when the deployment publishes no template.
		cfg, _ := s.appdata.Config.ByoFormationSettings()
		return &agentpb.BedrockFormationModelSetup{
			PrincipalArn: principal, ExternalId: setup.ExternalID, SessionName: byomodel.SessionName(entID),
			RoleTemplateUrl: cfg.AWSRoleTemplateURL,
			LaunchStackUrl:  byomodel.LaunchStackURL(cfg.AWSRoleTemplateURL, principal, setup.ExternalID),
		}, nil
	}
	return nil, &agentpb.VertexFormationModelSetup{ServiceAccountEmail: setup.ServiceAccountEmail}
}

// SetFormationModel probes the model and stores it only if the probe passes.
func (s *memoryService) SetFormationModel(ctx context.Context, in *agentpb.SetFormationModelRequest) (*agentpb.SetFormationModelResponse, error) {
	if c, ok := authctx.From(ctx); ok && c.IsDelegated() {
		return nil, apiKeyRefusal("set")
	}
	id, err := s.formationModelAdmin(ctx)
	if err != nil {
		return nil, err
	}
	m := in.GetModel()
	if m == nil {
		return nil, status.Error(codes.InvalidArgument, "A model is required.")
	}
	provider, err := providerOf(m.GetProvider())
	if err != nil {
		return nil, err
	}
	stored := authstore.FormationModel{
		EnterpriseID: id.EnterpriseID, Provider: provider,
		ThinkingLevel: m.GetThinkingLevel(), MaxOutputTokens: int64(m.GetMaxOutputTokens()),
	}
	// apiKey is an Anthropic or OpenAI-compatible key sent with this request. It
	// lives in this function's memory until it is stored, and is never logged,
	// echoed, or rendered.
	var apiKey string
	switch provider {
	case authstore.FormationProviderBedrock:
		b := m.GetBedrock()
		if b == nil || m.GetVertex() != nil || m.GetAnthropic() != nil || m.GetOpenaiCompatible() != nil {
			return nil, status.Error(codes.InvalidArgument, "A BEDROCK model sets `bedrock` (region, model, and optional role_arn) and no other provider block.")
		}
		stored.RoleARN, stored.AWSRegion, stored.Model = b.GetRoleArn(), b.GetRegion(), b.GetModel()
		if stored.RoleARN != "" {
			if !awsRoleARNRe.MatchString(stored.RoleARN) {
				return nil, status.Errorf(codes.InvalidArgument, "role_arn %q is not an IAM role ARN.", stored.RoleARN)
			}
		} else if s.appdata.BYOFormationModels == nil || !s.appdata.BYOFormationModels.BedrockAmbientEnabled() {
			return nil, status.Errorf(codes.InvalidArgument, "role_arn %q is not an IAM role ARN.", stored.RoleARN)
		}
	case authstore.FormationProviderAnthropic:
		a := m.GetAnthropic()
		if a == nil || m.GetBedrock() != nil || m.GetVertex() != nil || m.GetOpenaiCompatible() != nil {
			return nil, status.Error(codes.InvalidArgument, "An ANTHROPIC model sets `anthropic` (model, optional inference_geo, and api_key) and no other provider block.")
		}
		stored.Model, stored.InferenceGeo = a.GetModel(), a.GetInferenceGeo()
		apiKey = a.GetApiKey()
		if apiKey != "" {
			if err := validateAPIKey(apiKey); err != nil {
				return nil, err
			}
		}
	case authstore.FormationProviderOpenAICompatible:
		o := m.GetOpenaiCompatible()
		if o == nil || m.GetBedrock() != nil || m.GetVertex() != nil || m.GetAnthropic() != nil {
			return nil, status.Error(codes.InvalidArgument, "An OPENAI_COMPATIBLE model sets `openai_compatible` (base_url, model, and optional api_key) and no other provider block.")
		}
		stored.OpenAIBaseURL, stored.Model = o.GetBaseUrl(), o.GetModel()
		apiKey = o.GetApiKey()
		if apiKey != "" {
			if err := validateOpenAIAPIKey(apiKey); err != nil {
				return nil, err
			}
		}
	default:
		v := m.GetVertex()
		if v == nil || m.GetBedrock() != nil || m.GetAnthropic() != nil || m.GetOpenaiCompatible() != nil {
			return nil, status.Error(codes.InvalidArgument, "A VERTEX model sets `vertex` (project, location, model) and no other provider block.")
		}
		stored.VertexProject, stored.VertexLocation, stored.Model = v.GetProject(), v.GetLocation(), v.GetModel()
	}
	// Static validation first, so an out-of-range bound costs no probe. The probe is
	// what rejects a bound the particular model does not accept (design D11).
	ep, err := cognition.BYOEndpoint(byoSpec(stored), cognition.DefaultModelTimeout)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "%v", err)
	}
	if provider == authstore.FormationProviderOpenAICompatible {
		stored.OpenAIBaseURL = ep.BaseURL
	}
	if err := s.requireProvider(provider); err != nil {
		return nil, err
	}
	if provider == authstore.FormationProviderBedrock && stored.RoleARN != "" && s.appdata.BYOFormationModels.BedrockPrincipal() == "" {
		return nil, status.Error(codes.FailedPrecondition,
			"Cross-account Bedrock role_arn is not enabled on this deployment; omit role_arn to use ambient AWS credentials.")
	}
	// What the enterprise has now, read strongly. It decides whether an Anthropic
	// or OpenAI-compatible set without a key may reuse the stored one, and whether
	// this set leaves an Anthropic key behind to destroy.
	current, hasCurrent, err := s.appdata.AuthStore.FormationModel(ctx, id.EnterpriseID)
	if err != nil {
		glog.Errorf("formation model: read current ent=%s: %v", id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to read the formation model.")
	}
	hadKey := hasCurrent && current.Provider == authstore.FormationProviderAnthropic

	probeTarget := byoTarget(id.EnterpriseID, stored)
	switch {
	case provider == authstore.FormationProviderAnthropic:
		// No prepare: the key is the grant (design D3).
		switch {
		case apiKey != "":
			// Probed with the plaintext key, before anything is written, so a key the
			// API rejects leaves no trace.
			probeTarget.APIKey = apiKey
		case hadKey:
			// Settings only: the stored key is kept, and the probe reads it.
			stored.AnthropicSecretVersion, stored.AnthropicKeyHint = current.AnthropicSecretVersion, current.AnthropicKeyHint
			probeTarget.AnthropicSecretVersion = stored.AnthropicSecretVersion
		default:
			return nil, status.Error(codes.InvalidArgument,
				"An API key is required: your organization's formation model is not an ANTHROPIC model, so there is no stored key to keep. Send `anthropic.api_key`.")
		}
	case provider == authstore.FormationProviderOpenAICompatible:
		// No prepare: optional bearer key for the endpoint.
		switch {
		case apiKey != "":
			probeTarget.APIKey = apiKey
		case hasCurrent && current.Provider == authstore.FormationProviderOpenAICompatible && len(current.OpenAIKeyCiphertext) > 0:
			stored.OpenAIKeyCiphertext, stored.OpenAIKeyHint = current.OpenAIKeyCiphertext, current.OpenAIKeyHint
			probeTarget.OpenAIKeyCiphertext = stored.OpenAIKeyCiphertext
		}
	case authstore.NeedsFormationModelSetup(stored):
		setup, ok, err := s.appdata.AuthStore.FormationModelSetup(ctx, id.EnterpriseID, provider)
		if err != nil {
			glog.Errorf("formation model: read setup ent=%s: %v", id.EnterpriseID, err)
			return nil, status.Error(codes.Internal, "Failed to read the formation model setup.")
		}
		if !ok {
			return nil, status.Errorf(codes.FailedPrecondition,
				"Prepare the %s setup first (PrepareFormationModel), grant access with the values it returns, then set the model.", provider)
		}
		stored.ExternalID, stored.ServiceAccountEmail = setup.ExternalID, setup.ServiceAccountEmail
		probeTarget = byoTarget(id.EnterpriseID, stored)
	}

	// The probe, uncached: a configuration that fails it must never be reachable by
	// a formation, and a cached model would be.
	model, err := s.appdata.BYOFormationModels.Build(ctx, probeTarget)
	if err == nil {
		var step string
		step, err = cognition.ProbeFormationModel(ctx, model, ep)
		if err != nil {
			return nil, probeFailed(step, ep, err)
		}
	} else {
		return nil, probeFailed(cognition.ProbeStepAccess, ep, err)
	}

	if provider == authstore.FormationProviderAnthropic && apiKey != "" {
		// Stored only after the probe passed. A failure here leaves the previous
		// model and key in place, since nothing names the new version yet.
		version, err := s.appdata.BYOFormationModels.AddAnthropicKey(ctx, id.EnterpriseID, apiKey)
		if err != nil {
			glog.Errorf("formation model: store key ent=%s: %v", id.EnterpriseID, err)
			return nil, status.Error(codes.Internal, "Failed to store the API key. Nothing was changed; any model already set is unchanged.")
		}
		stored.AnthropicSecretVersion, stored.AnthropicKeyHint = version, keyHint(apiKey)
	}
	if provider == authstore.FormationProviderOpenAICompatible && apiKey != "" {
		ct, err := s.appdata.BYOFormationModels.SealOpenAIKey(id.EnterpriseID, apiKey)
		if err != nil {
			glog.Errorf("formation model: seal openai key ent=%s: %v", id.EnterpriseID, err)
			return nil, status.Error(codes.Internal, "Failed to encrypt the API key. Nothing was changed; any model already set is unchanged.")
		}
		stored.OpenAIKeyCiphertext, stored.OpenAIKeyHint = ct, keyHint(apiKey)
	}

	saved, err := s.appdata.AuthStore.SetFormationModel(ctx, stored, id.UserID)
	if err != nil {
		// A version added above and not committed is named by no row; the key sweep
		// destroys it. Not destroyed here, because a commit error can be ambiguous,
		// and destroying a version a committed row names would break every formation.
		glog.Errorf("formation model: set ent=%s: %v", id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to save the formation model.")
	}
	glog.Infof("formation model: SET ent=%s actor=%s model=%s version=%d", id.EnterpriseID, id.UserID, ep.QualifiedModel(), saved.Version)
	if hadKey || provider == authstore.FormationProviderAnthropic {
		s.releaseAnthropicKeys(ctx, id.EnterpriseID)
	}
	return &agentpb.SetFormationModelResponse{Model: formationModelPB(saved)}, nil
}

// releaseAnthropicKeys destroys every stored key of the enterprise that its model,
// as stored NOW, does not name: the other versions when it is an anthropic model,
// the whole secret when it is not (design D3). Decided from a fresh read rather
// than from the request just served, so a concurrent set can never have the key
// it just committed destroyed by this one.
//
// After the commit, and best effort: a failure is logged and left to the key
// sweep. The change itself succeeded, and no formation uses a key its row does
// not name.
func (s *memoryService) releaseAnthropicKeys(ctx context.Context, entID string) {
	if !s.appdata.BYOFormationModels.Configured(cognition.ProviderAnthropic) {
		return
	}
	ctx = context.WithoutCancel(ctx)
	m, ok, err := s.appdata.AuthStore.FormationModel(ctx, entID)
	if err != nil {
		glog.Errorf("formation model: release keys ent=%s: read: %v (left to the key sweep)", entID, err)
		return
	}
	keep := ""
	if ok && m.Provider == authstore.FormationProviderAnthropic {
		keep = m.AnthropicSecretVersion
	}
	if err := s.appdata.BYOFormationModels.ReleaseAnthropicKeys(ctx, entID, keep); err != nil {
		glog.Errorf("formation model: release keys ent=%s keep=%q: %v (left to the key sweep)", entID, keep, err)
	}
}

// validateAPIKey refuses a value that cannot be an API key, without quoting it:
// the refusal is returned to a client and may be logged on the way.
func validateAPIKey(k string) error {
	if len(k) < 20 || len(k) > 512 {
		return status.Error(codes.InvalidArgument, "`anthropic.api_key` does not look like an API key (expected 20 to 512 characters).")
	}
	for _, r := range k {
		if r <= ' ' || r == 0x7f {
			return status.Error(codes.InvalidArgument, "`anthropic.api_key` contains whitespace or control characters; send the key exactly as the Claude Console shows it.")
		}
	}
	return nil
}

// validateOpenAIAPIKey checks an optional OpenAI-compatible bearer token
// without quoting its value.
func validateOpenAIAPIKey(k string) error {
	if len(k) > 512 {
		return status.Error(codes.InvalidArgument, "`openai_compatible.api_key` is too long (maximum 512 characters).")
	}
	for _, r := range k {
		if r <= ' ' || r == 0x7f {
			return status.Error(codes.InvalidArgument, "`openai_compatible.api_key` contains whitespace or control characters.")
		}
	}
	return nil
}

// keyHint is the part of a key any read may show: its last four characters.
func keyHint(k string) string {
	if len(k) <= 4 {
		return ""
	}
	return k[len(k)-4:]
}

// probeFailed is the refusal of a set whose probe failed, naming the step and
// passing on the provider's own words, which describe the enterprise's own account.
func probeFailed(step string, ep cognition.Endpoint, err error) error {
	what := map[string]string{
		cognition.ProbeStepAccess: "the platform could not obtain access as your organization. " + accessHint(ep.Provider, err),
		cognition.ProbeStepModel:  modelStepHint(ep.Provider),
		cognition.ProbeStepAnswer: "the model answered, but not with the structured output formation needs",
	}[step]
	st := status.New(codes.FailedPrecondition, fmt.Sprintf(
		"The formation model %s was not saved: the check call failed at the %s step: %s. Any model already set is unchanged. Detail: %s",
		ep.QualifiedModel(), step, what, truncateDetail(err)))
	withDetails, derr := st.WithDetails(&errdetails.ErrorInfo{
		Reason: ReasonFormationModelProbeFailed, Domain: entitlements.Domain,
		Metadata: map[string]string{"step": step},
	})
	if derr != nil {
		return st.Err()
	}
	return withDetails.Err()
}

// modelStepHint is what to check when the model step fails, in the provider's terms.
func modelStepHint(p cognition.Provider) string {
	switch p {
	case cognition.ProviderAnthropic:
		return "the Claude API refused or did not answer (check the model id, that your organization's workspace may use it, its settings, and the organization's credit balance)"
	case cognition.ProviderOpenAICompatible:
		return "the OpenAI-compatible endpoint refused or did not answer (check base_url, the model id, structured output support, and any quota or network policy)"
	default:
		return "the provider refused or did not answer (check the model is enabled in that region, its id, and its settings)"
	}
}

// GetFormationModel reads the model and the setup values issued for each provider.
func (s *memoryService) GetFormationModel(ctx context.Context, _ *agentpb.GetFormationModelRequest) (*agentpb.GetFormationModelResponse, error) {
	if c, ok := authctx.From(ctx); ok && c.IsDelegated() {
		return nil, apiKeyRefusal("read")
	}
	id, err := s.formationModelAdmin(ctx)
	if err != nil {
		return nil, err
	}
	out := &agentpb.GetFormationModelResponse{}
	m, ok, err := s.appdata.AuthStore.FormationModel(ctx, id.EnterpriseID)
	if err != nil {
		glog.Errorf("formation model: get ent=%s: %v", id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to read the formation model.")
	}
	if ok {
		out.Model = formationModelPB(m)
	}
	for _, p := range []string{authstore.FormationProviderBedrock, authstore.FormationProviderVertex} {
		setup, ok, err := s.appdata.AuthStore.FormationModelSetup(ctx, id.EnterpriseID, p)
		if err != nil {
			glog.Errorf("formation model: get setup ent=%s: %v", id.EnterpriseID, err)
			return nil, status.Error(codes.Internal, "Failed to read the formation model setup.")
		}
		if ok {
			b, v := s.setupPB(id.EnterpriseID, setup)
			if b != nil {
				out.BedrockSetup = b
			}
			if v != nil {
				out.VertexSetup = v
			}
		}
	}
	return out, nil
}

// RemoveFormationModel removes the model, so formation runs on the platform's
// model again from the next request.
func (s *memoryService) RemoveFormationModel(ctx context.Context, _ *agentpb.RemoveFormationModelRequest) (*agentpb.RemoveFormationModelResponse, error) {
	if c, ok := authctx.From(ctx); ok && c.IsDelegated() {
		return nil, apiKeyRefusal("remove")
	}
	id, err := s.formationModelAdmin(ctx)
	if err != nil {
		return nil, err
	}
	was, removed, err := s.appdata.AuthStore.RemoveFormationModelReturning(ctx, id.EnterpriseID, id.UserID)
	if err != nil {
		glog.Errorf("formation model: remove ent=%s: %v", id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to remove the formation model.")
	}
	glog.Infof("formation model: REMOVE ent=%s actor=%s removed=%v", id.EnterpriseID, id.UserID, removed)
	if removed && was.Provider == authstore.FormationProviderAnthropic {
		s.releaseAnthropicKeys(ctx, id.EnterpriseID)
	}
	return &agentpb.RemoveFormationModelResponse{Removed: removed}, nil
}

// formationModelPB renders a stored model. It carries identifiers only. An
// anthropic model's key is NEVER rendered, only its hint: api_key is input only,
// and this is the one function every response's model passes through.
func formationModelPB(m authstore.FormationModel) *agentpb.FormationModel {
	out := &agentpb.FormationModel{
		Provider:        providerPB(m.Provider),
		ThinkingLevel:   m.ThinkingLevel,
		MaxOutputTokens: int32(m.MaxOutputTokens),
		UpdatedBy:       m.UpdatedBy,
	}
	if !m.UpdatedAt.IsZero() {
		out.UpdateTime = timestamppb.New(m.UpdatedAt)
	}
	switch m.Provider {
	case authstore.FormationProviderBedrock:
		out.Bedrock = &agentpb.BedrockFormationModel{RoleArn: m.RoleARN, Region: m.AWSRegion, Model: m.Model}
	case authstore.FormationProviderAnthropic:
		out.Anthropic = &agentpb.AnthropicFormationModel{Model: m.Model, InferenceGeo: m.InferenceGeo, ApiKeyHint: m.AnthropicKeyHint}
	case authstore.FormationProviderOpenAICompatible:
		out.OpenaiCompatible = &agentpb.OpenAICompatibleFormationModel{BaseUrl: m.OpenAIBaseURL, Model: m.Model, ApiKeyHint: m.OpenAIKeyHint}
	default:
		out.Vertex = &agentpb.VertexFormationModel{Project: m.VertexProject, Location: m.VertexLocation, Model: m.Model}
	}
	return out
}

// CheckFormationModel runs the set-time check against the STORED model and saves
// nothing. A failed check is a successful answer with Ok false and the step,
// because the check itself ran; NotFound when no model is set.
//
// Through the CACHED model, the identity every formation uses, rather than an
// uncached build: the question is why formations fail now, and a refusal through
// it drops the stale credentials (cognition.BedrockModel.OnAccessDenied), so a
// check after the customer recreates a deleted role reports it working at once.
func (s *memoryService) CheckFormationModel(ctx context.Context, _ *agentpb.CheckFormationModelRequest) (*agentpb.CheckFormationModelResponse, error) {
	if c, ok := authctx.From(ctx); ok && c.IsDelegated() {
		return nil, apiKeyRefusal("check")
	}
	id, err := s.formationModelAdmin(ctx)
	if err != nil {
		return nil, err
	}
	stored, ok, err := s.appdata.AuthStore.FormationModel(ctx, id.EnterpriseID)
	if err != nil {
		glog.Errorf("formation model: check ent=%s: %v", id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to read the formation model.")
	}
	if !ok {
		return nil, status.Error(codes.NotFound, "Your organization has no formation model set; formation runs on the platform's model.")
	}
	out := &agentpb.CheckFormationModelResponse{Model: formationModelPB(stored)}
	if err := s.requireProvider(stored.Provider); err != nil {
		return nil, err
	}
	ep, err := cognition.BYOEndpoint(byoSpec(stored), cognition.DefaultModelTimeout)
	if err != nil {
		out.Step, out.Message = cognition.ProbeStepModel, err.Error()
		return out, nil
	}
	model, err := s.appdata.BYOFormationModels.For(ctx, byoTarget(id.EnterpriseID, stored))
	if err != nil {
		out.Step, out.Message = cognition.ProbeStepAccess, truncateDetail(err)
		return out, nil
	}
	step, err := cognition.ProbeFormationModel(ctx, model, ep)
	if err != nil {
		out.Step, out.Message = step, truncateDetail(err)
		glog.Warningf("formation model: CHECK ent=%s model=%s step=%s: %v", id.EnterpriseID, ep.QualifiedModel(), step, err)
		return out, nil
	}
	out.Ok = true
	glog.Infof("formation model: CHECK ent=%s model=%s ok", id.EnterpriseID, ep.QualifiedModel())
	return out, nil
}
