// Package aws registers AWS Secrets Manager ("aws-sm" / "aws-secretsmanager")
// and AWS Systems Manager Parameter Store ("aws-ssm") providers with
// pkg/secrets using the standard AWS SDK v2 default credential chain (IAM
// roles, IRSA, EKS Pod Identity, and environment credentials).
package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/alphauslabs/jennah/pkg/secrets"
	awsSDK "github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

func init() {
	secrets.Register(NewSecretsManagerProvider())
	secrets.Register(NewSSMProvider())
}

// SecretsManagerClient is the minimal AWS Secrets Manager API used by
// SecretsManagerProvider.
type SecretsManagerClient interface {
	GetSecretValue(ctx context.Context, params *secretsmanager.GetSecretValueInput, optFns ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error)
}

// SecretsManagerFactory builds a SecretsManagerClient for an optional region.
type SecretsManagerFactory func(ctx context.Context, region string) (SecretsManagerClient, error)

// SecretsManagerProvider resolves aws-sm:// and aws-secretsmanager:// references.
//
// Reference syntax:
//
//	aws-sm://<secret-id-or-arn>[?region=<region>&versionId=<id>&versionStage=<stage>][#<json-key>]
//
// When region is omitted and the secret identifier is an ARN, the region is
// extracted from the ARN automatically. When #<json-key> is present, the secret
// payload is parsed as a JSON object and the named field is returned.
type SecretsManagerProvider struct {
	factory SecretsManagerFactory
}

// NewSecretsManagerProvider returns a SecretsManagerProvider backed by the
// default AWS SDK v2 credential chain.
func NewSecretsManagerProvider() *SecretsManagerProvider {
	return &SecretsManagerProvider{factory: defaultSecretsManagerClient}
}

// NewSecretsManagerProviderWithFactory returns a SecretsManagerProvider using
// a custom client factory (for tests).
func NewSecretsManagerProviderWithFactory(fn SecretsManagerFactory) *SecretsManagerProvider {
	return &SecretsManagerProvider{factory: fn}
}

// Scheme returns secrets.SchemeAWSSM ("aws-sm").
func (p *SecretsManagerProvider) Scheme() string { return secrets.SchemeAWSSM }

// Resolve fetches the secret from AWS Secrets Manager.
func (p *SecretsManagerProvider) Resolve(ctx context.Context, body string) ([]byte, error) {
	ref, err := parseSMRef(body)
	if err != nil {
		return nil, err
	}
	client, err := p.factory(ctx, ref.region)
	if err != nil {
		return nil, fmt.Errorf("secrets/aws-sm: build client: %w", err)
	}
	in := &secretsmanager.GetSecretValueInput{
		SecretId: awsSDK.String(ref.secretID),
	}
	if ref.versionID != "" {
		in.VersionId = awsSDK.String(ref.versionID)
	}
	if ref.versionStage != "" {
		in.VersionStage = awsSDK.String(ref.versionStage)
	}
	out, err := client.GetSecretValue(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("secrets/aws-sm: get %q: %w", ref.secretID, err)
	}
	var raw []byte
	switch {
	case out.SecretString != nil:
		raw = []byte(*out.SecretString)
	case len(out.SecretBinary) > 0:
		raw = out.SecretBinary
	default:
		return nil, fmt.Errorf("secrets/aws-sm: secret %q returned an empty payload", ref.secretID)
	}
	if ref.jsonKey == "" {
		return raw, nil
	}
	return extractJSONField(ref.secretID, raw, ref.jsonKey)
}

type smRef struct {
	secretID     string
	region       string
	versionID    string
	versionStage string
	jsonKey      string
}

func parseSMRef(body string) (smRef, error) {
	rest := strings.TrimSpace(body)
	var jsonKey string
	if idx := strings.IndexByte(rest, '#'); idx >= 0 {
		jsonKey = strings.TrimSpace(rest[idx+1:])
		rest = rest[:idx]
		if jsonKey == "" {
			return smRef{}, fmt.Errorf("secrets/aws-sm: empty JSON key fragment in %q: %w", body, secrets.ErrInvalidRef)
		}
	}
	var query url.Values
	if idx := strings.IndexByte(rest, '?'); idx >= 0 {
		var err error
		query, err = url.ParseQuery(rest[idx+1:])
		if err != nil {
			return smRef{}, fmt.Errorf("secrets/aws-sm: parse query in %q: %w", body, secrets.ErrInvalidRef)
		}
		rest = rest[:idx]
	}
	secretID := strings.TrimSpace(rest)
	if secretID == "" {
		return smRef{}, fmt.Errorf("secrets/aws-sm: missing secret id in %q: %w", body, secrets.ErrInvalidRef)
	}
	region := strings.TrimSpace(query.Get("region"))
	if region == "" {
		region = regionFromARN(secretID)
	}
	return smRef{
		secretID:     secretID,
		region:       region,
		versionID:    strings.TrimSpace(query.Get("versionId")),
		versionStage: strings.TrimSpace(query.Get("versionStage")),
		jsonKey:      jsonKey,
	}, nil
}

func extractJSONField(secretID string, raw []byte, key string) ([]byte, error) {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("secrets/aws-sm: secret %q is not a JSON object (requested key %q): %w", secretID, key, err)
	}
	val, ok := obj[key]
	if !ok {
		return nil, fmt.Errorf("secrets/aws-sm: secret %q does not contain JSON key %q", secretID, key)
	}
	switch v := val.(type) {
	case string:
		return []byte(v), nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("secrets/aws-sm: marshal key %q of secret %q: %w", key, secretID, err)
		}
		return b, nil
	}
}

func regionFromARN(s string) string {
	// arn:<partition>:<service>:<region>:<account>:<resource>
	if !strings.HasPrefix(s, "arn:") {
		return ""
	}
	parts := strings.SplitN(s, ":", 6)
	if len(parts) < 6 {
		return ""
	}
	return strings.TrimSpace(parts[3])
}

// SSMClient is the minimal AWS SSM Parameter Store API used by SSMProvider.
type SSMClient interface {
	GetParameter(ctx context.Context, params *ssm.GetParameterInput, optFns ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
}

// SSMFactory builds an SSMClient for an optional region.
type SSMFactory func(ctx context.Context, region string) (SSMClient, error)

// SSMProvider resolves aws-ssm:// references.
//
// Reference syntax:
//
//	aws-ssm://<parameter-name>[?region=<region>&decrypt=true|false]
//
// Decryption defaults to true so SecureString parameters work automatically.
type SSMProvider struct {
	factory SSMFactory
}

// NewSSMProvider returns an SSMProvider backed by the default AWS SDK v2
// credential chain.
func NewSSMProvider() *SSMProvider {
	return &SSMProvider{factory: defaultSSMClient}
}

// NewSSMProviderWithFactory returns an SSMProvider using a custom client
// factory (for tests).
func NewSSMProviderWithFactory(fn SSMFactory) *SSMProvider {
	return &SSMProvider{factory: fn}
}

// Scheme returns secrets.SchemeAWSSSM ("aws-ssm").
func (p *SSMProvider) Scheme() string { return secrets.SchemeAWSSSM }

// Resolve fetches the parameter value from AWS SSM Parameter Store.
func (p *SSMProvider) Resolve(ctx context.Context, body string) ([]byte, error) {
	ref, err := parseSSMRef(body)
	if err != nil {
		return nil, err
	}
	client, err := p.factory(ctx, ref.region)
	if err != nil {
		return nil, fmt.Errorf("secrets/aws-ssm: build client: %w", err)
	}
	out, err := client.GetParameter(ctx, &ssm.GetParameterInput{
		Name:           awsSDK.String(ref.name),
		WithDecryption: awsSDK.Bool(ref.decrypt),
	})
	if err != nil {
		return nil, fmt.Errorf("secrets/aws-ssm: get %q: %w", ref.name, err)
	}
	if out.Parameter == nil || out.Parameter.Value == nil {
		return nil, fmt.Errorf("secrets/aws-ssm: parameter %q returned an empty value", ref.name)
	}
	return []byte(*out.Parameter.Value), nil
}

type ssmRef struct {
	name    string
	region  string
	decrypt bool
}

func parseSSMRef(body string) (ssmRef, error) {
	rest := strings.TrimSpace(body)
	var query url.Values
	if idx := strings.IndexByte(rest, '?'); idx >= 0 {
		var err error
		query, err = url.ParseQuery(rest[idx+1:])
		if err != nil {
			return ssmRef{}, fmt.Errorf("secrets/aws-ssm: parse query in %q: %w", body, secrets.ErrInvalidRef)
		}
		rest = rest[:idx]
	}
	name := strings.TrimSpace(rest)
	if name == "" {
		return ssmRef{}, fmt.Errorf("secrets/aws-ssm: missing parameter name in %q: %w", body, secrets.ErrInvalidRef)
	}
	decrypt := true
	if raw := strings.TrimSpace(query.Get("decrypt")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return ssmRef{}, fmt.Errorf("secrets/aws-ssm: invalid decrypt value %q in %q: %w", raw, body, secrets.ErrInvalidRef)
		}
		decrypt = b
	}
	return ssmRef{
		name:    name,
		region:  strings.TrimSpace(query.Get("region")),
		decrypt: decrypt,
	}, nil
}

func loadAWSConfig(ctx context.Context, region string) (awsSDK.Config, error) {
	var opts []func(*awsconfig.LoadOptions) error
	if region != "" {
		opts = append(opts, awsconfig.WithRegion(region))
	}
	return awsconfig.LoadDefaultConfig(ctx, opts...)
}

func defaultSecretsManagerClient(ctx context.Context, region string) (SecretsManagerClient, error) {
	cfg, err := loadAWSConfig(ctx, region)
	if err != nil {
		return nil, err
	}
	return secretsmanager.NewFromConfig(cfg), nil
}

func defaultSSMClient(ctx context.Context, region string) (SSMClient, error) {
	cfg, err := loadAWSConfig(ctx, region)
	if err != nil {
		return nil, err
	}
	return ssm.NewFromConfig(cfg), nil
}
