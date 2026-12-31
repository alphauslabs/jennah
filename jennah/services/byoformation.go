package services

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/byomodel"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// byoRoute is a formation's route to the enterprise's own formation model
// (add-byo-formation-model): the model to call, the endpoint every call is held
// to, and the stored configuration it came from.
type byoRoute struct {
	model    cognition.Model
	endpoint cognition.Endpoint
	stored   authstore.FormationModel
}

// name is how every message names the enterprise's model: provider, where it is
// called, and the model id, which is what the administrator configured.
func (r *byoRoute) name() string { return r.endpoint.QualifiedModel() }

// resolveBYOFormation decides whether this formation runs on the enterprise's own
// model, and returns its route when it does. A nil route with no error is the
// platform path, unchanged.
//
// THERE IS NO PATH FROM AN ERROR HERE TO THE PLATFORM'S MODEL (design D7). A
// failed read, a plan that no longer includes a BYO model, a provider this
// deployment cannot reach, or a model that cannot be built each REFUSE the
// formation, naming why, rather than returning nil: nil means the strong read
// found no configuration, and nothing else.
//
// A nil AuthStore resolves no BYO model. That is the harness and dp-smoke, which
// build appdata without a control-plane store; every served deployment has one.
func (s *memoryService) resolveBYOFormation(ctx context.Context, rs *scopeTarget) (*byoRoute, error) {
	if s.appdata.AuthStore == nil {
		return nil, nil
	}
	m, ok, err := s.appdata.AuthStore.FormationModel(ctx, rs.entID)
	if err != nil {
		glog.Errorf("formation: read formation model ent=%s: %v", rs.entID, err)
		return nil, status.Error(codes.Unavailable,
			"Could not read your organization's formation model setting, so nothing was formed. Retry the request.")
	}
	if !ok {
		return nil, nil
	}
	described := byoDescription(m)
	if st, ok := entitlements.From(ctx); ok && !st.Ent().ByoFormationModel {
		return nil, status.Errorf(codes.FailedPrecondition,
			"Your organization's %s plan no longer includes its own formation model (%s), so nothing was formed. "+
				"Formation does not fall back to the platform's model: remove the formation model to restore it, or upgrade the plan.",
			st.Tier, described)
	}
	provider := cognition.Provider(m.Provider)
	if s.appdata.BYOFormationModels == nil || !s.appdata.BYOFormationModels.Configured(provider) {
		return nil, byoNotAvailable(provider, described)
	}
	// The time bound of the WORKSPACE'S region (design D7): the bound is part of the
	// request contract a caller in that region already sizes against. A region with
	// no configured model still forms on a BYO model, under the platform default.
	var timeout = cognition.DefaultModelTimeout
	if regionEP, err := s.appdata.FormationModels.For(rs.region); err == nil {
		timeout = regionEP.Bound()
	}
	ep, err := cognition.BYOEndpoint(byoSpec(m), timeout)
	if err != nil {
		// A stored configuration the set path validated cannot fail here unless the
		// rules changed under it; say so rather than guess.
		glog.Errorf("formation: stored formation model ent=%s is not callable: %v", rs.entID, err)
		return nil, status.Errorf(codes.FailedPrecondition,
			"Your organization's formation model (%s) is no longer a valid configuration: %v. Nothing was formed; set it again or remove it.",
			described, err)
	}
	model, err := s.appdata.BYOFormationModels.For(ctx, byoTarget(rs.entID, m))
	if err != nil {
		// Never (nil, nil): that would read as "no BYO model" and form on the
		// platform's. An unclassified failure refuses like any other.
		if mapped, ok := byoFormationError(err, &byoRoute{endpoint: ep, stored: m}); ok {
			return nil, mapped
		}
		glog.Errorf("formation: build formation model ent=%s: %v", rs.entID, err)
		return nil, status.Errorf(codes.Internal,
			"Your organization's formation model (%s) could not be prepared for this request. Nothing was formed.", described)
	}
	return &byoRoute{model: model, endpoint: ep, stored: m}, nil
}

// byoSpec is the stored model as cognition's description of it.
func byoSpec(m authstore.FormationModel) cognition.BYOSpec {
	return cognition.BYOSpec{
		Provider: cognition.Provider(m.Provider), AWSRegion: m.AWSRegion,
		VertexProject: m.VertexProject, VertexLocation: m.VertexLocation, InferenceGeo: m.InferenceGeo,
		OpenAIBaseURL: m.OpenAIBaseURL,
		Model:         m.Model, ThinkingLevel: m.ThinkingLevel, MaxOutputTokens: int(m.MaxOutputTokens),
	}
}

// byoTarget is who the stored model is reached as.
func byoTarget(entID string, m authstore.FormationModel) byomodel.Target {
	return byomodel.Target{
		EnterpriseID: entID, Provider: cognition.Provider(m.Provider),
		RoleARN: m.RoleARN, ExternalID: m.ExternalID, AWSRegion: m.AWSRegion,
		ServiceAccountEmail: m.ServiceAccountEmail, AnthropicSecretVersion: m.AnthropicSecretVersion,
		OpenAIBaseURL: m.OpenAIBaseURL, OpenAIKeyCiphertext: m.OpenAIKeyCiphertext,
		Version: m.Version,
	}
}

// byoDescription names a stored model for a message, before an endpoint exists.
func byoDescription(m authstore.FormationModel) string {
	switch m.Provider {
	case authstore.FormationProviderBedrock:
		return fmt.Sprintf("%s:%s/%s", m.Provider, m.AWSRegion, m.Model)
	case authstore.FormationProviderAnthropic:
		if m.InferenceGeo != "" {
			return fmt.Sprintf("%s:%s/%s", m.Provider, m.InferenceGeo, m.Model)
		}
		return fmt.Sprintf("%s:%s", m.Provider, m.Model)
	case authstore.FormationProviderOpenAICompatible:
		return fmt.Sprintf("%s:%s/%s", m.Provider, m.OpenAIBaseURL, m.Model)
	}
	return fmt.Sprintf("%s:%s/%s/%s", m.Provider, m.VertexProject, m.VertexLocation, m.Model)
}

// byoNotAvailable refuses a provider this deployment has no identity
// configuration for (design D12).
func byoNotAvailable(p cognition.Provider, described string) error {
	return status.Errorf(codes.FailedPrecondition,
		"Formation models on %s are not available on this deployment, so your organization's formation model (%s) cannot be reached and nothing was formed. "+
			"Formation does not fall back to the platform's model; remove the formation model to restore it.",
		p, described)
}

// byoFormationError maps a failure of the enterprise's own model onto a status
// naming that model (design D8), reporting false for a failure that is not about
// the model. Those (a conflict, an oversized submission, the time and output
// bounds) go to formationError and are reported exactly as for the platform's.
func byoFormationError(err error, r *byoRoute) (error, bool) {
	name := r.name()
	switch {
	case errors.Is(err, byomodel.ErrProviderNotConfigured):
		return byoNotAvailable(r.endpoint.Provider, name), true
	case errors.Is(err, cognition.ErrModelAccessDenied):
		return status.Errorf(codes.FailedPrecondition,
			"Your organization's formation model %s could not be reached: the platform could not obtain access as your organization. Nothing was formed. "+
				"%s Detail: %s",
			name, accessHint(r.endpoint.Provider, err), truncateDetail(err)), true
	case errors.Is(err, cognition.ErrModelRejected):
		return status.Errorf(codes.FailedPrecondition,
			"Your organization's formation model %s refused the request: the model is not enabled, not found, or does not accept its settings in %s. Nothing was formed. Detail: %s",
			name, byoWhere(r.endpoint), truncateDetail(err)), true
	case errors.Is(err, cognition.ErrModelRefused):
		// The model's own answer, so a resend under the same conversation gets the
		// same one. Nothing re-serves it: not the platform's model, and not another
		// model on the provider's side, which the platform never asks for.
		return status.Errorf(codes.FailedPrecondition,
			"Your organization's formation model %s declined to process this conversation. Nothing was formed. "+
				"Formation does not fall back to the platform's model or to any other model. Detail: %s",
			name, truncateDetail(err)), true
	case errors.Is(err, cognition.ErrModelUnavailable):
		return status.Errorf(codes.Unavailable,
			"Your organization's formation model %s is unavailable (throttled or failing) and did not answer after a retry. Nothing was formed. "+
				"Formation does not fall back to the platform's model; resend with the same formation_key later. Detail: %s",
			name, truncateDetail(err)), true
	}
	return nil, false
}

// accessHint is what to check when the access step fails, in the provider's own
// terms: a Bedrock administrator has a role and no service account, and the most
// common causes there are a deleted CloudFormation stack or an unsubscribed
// third-party AWS Marketplace model.
func accessHint(p cognition.Provider, err error) string {
	switch p {
	case cognition.ProviderVertex:
		return "Check that the service account still has Vertex AI access in your project."
	case cognition.ProviderAnthropic:
		return "Check that the API key is still active in your Anthropic organization and that its workspace may use the model; if it was revoked, set the formation model again with a new key."
	case cognition.ProviderOpenAICompatible:
		return "Check that the bearer API key (if required by the endpoint) is valid and active."
	}
	if isBedrockMarketplaceDenied(err) {
		return "This third-party Bedrock model needs a one-time AWS Marketplace subscription in your AWS account. Subscribe once using an admin principal with aws-marketplace:ViewSubscriptions and aws-marketplace:Subscribe (keep the formation role least-privilege), and wait about 5 minutes if the role already hit this 403."
	}
	return "Check that the role still exists (for example, that its CloudFormation stack was not deleted) and that its trust policy names the platform's principal with your external ID, or that the ambient AWS IAM role has Bedrock InvokeModel permissions."
}

// isBedrockMarketplaceDenied reports whether a Bedrock AccessDenied error came
// from missing AWS Marketplace subscription permissions on an unsubscribed
// third-party model, rather than an IAM role/trust-policy or billing failure.
func isBedrockMarketplaceDenied(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "aws-marketplace:subscribe") ||
		strings.Contains(msg, "aws-marketplace:viewsubscriptions") ||
		strings.Contains(msg, "required aws marketplace actions")
}

// byoWhere is where the endpoint is called, for a message.
func byoWhere(ep cognition.Endpoint) string {
	switch {
	case ep.IsBedrock():
		return ep.AWSRegion
	case ep.IsAnthropic():
		return "your Anthropic organization"
	case ep.IsOpenAICompatible():
		return ep.BaseURL
	}
	return ep.Location
}

// truncateDetail bounds the provider's own message quoted to the caller: it
// describes the enterprise's own account, so it is useful, but it is not ours to
// make long.
func truncateDetail(err error) string {
	const max = 400
	msg := err.Error()
	if len(msg) > max {
		return msg[:max] + "..."
	}
	return msg
}

// awsRoleARNRe is an IAM role ARN, as a set request must name one.
var awsRoleARNRe = regexp.MustCompile(`^arn:aws(-[a-z]+)*:iam::\d{12}:role/[\w+=,.@/-]+$`)
