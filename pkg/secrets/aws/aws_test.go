package aws

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/alphauslabs/jennah/pkg/secrets"
	awsSDK "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

type fakeSMClient struct {
	fn func(ctx context.Context, in *secretsmanager.GetSecretValueInput) (*secretsmanager.GetSecretValueOutput, error)
}

func (f fakeSMClient) GetSecretValue(ctx context.Context, params *secretsmanager.GetSecretValueInput, _ ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	return f.fn(ctx, params)
}

type fakeSSMClient struct {
	fn func(ctx context.Context, in *ssm.GetParameterInput) (*ssm.GetParameterOutput, error)
}

func (f fakeSSMClient) GetParameter(ctx context.Context, params *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	return f.fn(ctx, params)
}

func TestInitRegistersAWSProviders(t *testing.T) {
	got := secrets.RegisteredSchemes()
	for _, want := range []string{secrets.SchemeAWSSM, secrets.SchemeAWSSSM} {
		if !slices.Contains(got, want) {
			t.Fatalf("expected %q in RegisteredSchemes, got %v", want, got)
		}
	}
}

func TestSecretsManagerProvider(t *testing.T) {
	var seenRegion string
	var seenIn *secretsmanager.GetSecretValueInput
	var nextOut *secretsmanager.GetSecretValueOutput

	p := NewSecretsManagerProviderWithFactory(func(_ context.Context, region string) (SecretsManagerClient, error) {
		seenRegion = region
		return fakeSMClient{fn: func(_ context.Context, in *secretsmanager.GetSecretValueInput) (*secretsmanager.GetSecretValueOutput, error) {
			seenIn = in
			return nextOut, nil
		}}, nil
	})
	r := secrets.NewResolver()
	r.Register(p)
	ctx := context.Background()

	// Plain string secret with explicit query options.
	nextOut = &secretsmanager.GetSecretValueOutput{SecretString: awsSDK.String("postgres://u:p@rds:5432/jennah")}
	got, err := r.Resolve(ctx, "aws-sm://jennah/prod/db-dsn?region=ap-northeast-1&versionStage=AWSPREVIOUS&versionId=v2")
	if err != nil {
		t.Fatalf("Resolve(aws-sm): %v", err)
	}
	if string(got) != "postgres://u:p@rds:5432/jennah" {
		t.Fatalf("got = %q", string(got))
	}
	if seenRegion != "ap-northeast-1" || awsSDK.ToString(seenIn.SecretId) != "jennah/prod/db-dsn" ||
		awsSDK.ToString(seenIn.VersionStage) != "AWSPREVIOUS" || awsSDK.ToString(seenIn.VersionId) != "v2" {
		t.Fatalf("unexpected request: region=%q in=%+v", seenRegion, seenIn)
	}

	// ARN auto-extracts region + #jsonKey extraction + alias scheme.
	nextOut = &secretsmanager.GetSecretValueOutput{SecretString: awsSDK.String(`{"dsn":"postgres://from-json","port":5432}`)}
	arn := "arn:aws:secretsmanager:us-west-2:123456789012:secret:jennah/rds-AbCdEf"
	got, err = r.Resolve(ctx, "aws-secretsmanager://"+arn+"#dsn")
	if err != nil {
		t.Fatalf("Resolve(arn#key): %v", err)
	}
	if string(got) != "postgres://from-json" || seenRegion != "us-west-2" || awsSDK.ToString(seenIn.SecretId) != arn {
		t.Fatalf("got=%q region=%q id=%q", string(got), seenRegion, awsSDK.ToString(seenIn.SecretId))
	}

	// Binary secret payload.
	nextOut = &secretsmanager.GetSecretValueOutput{SecretBinary: []byte{0x01, 0x02, 0x03}}
	got, err = r.Resolve(ctx, "aws-sm://jennah/bin")
	if err != nil || len(got) != 3 || got[2] != 0x03 {
		t.Fatalf("Resolve(binary) = (%v, %v)", got, err)
	}

	// Missing JSON key fails clearly.
	nextOut = &secretsmanager.GetSecretValueOutput{SecretString: awsSDK.String(`{"other":"v"}`)}
	if _, err := r.Resolve(ctx, "aws-sm://jennah/json#missing"); err == nil {
		t.Fatal("expected error for missing JSON key")
	}

	// Empty secret id or empty fragment is rejected with ErrInvalidRef.
	if _, err := r.Resolve(ctx, "aws-sm://"); !errors.Is(err, secrets.ErrInvalidRef) {
		t.Fatalf("Resolve(empty) err = %v, want ErrInvalidRef", err)
	}
	if _, err := r.Resolve(ctx, "aws-sm://foo#"); !errors.Is(err, secrets.ErrInvalidRef) {
		t.Fatalf("Resolve(empty fragment) err = %v, want ErrInvalidRef", err)
	}
}

func TestSSMProvider(t *testing.T) {
	var seenRegion string
	var seenIn *ssm.GetParameterInput

	p := NewSSMProviderWithFactory(func(_ context.Context, region string) (SSMClient, error) {
		seenRegion = region
		return fakeSSMClient{fn: func(_ context.Context, in *ssm.GetParameterInput) (*ssm.GetParameterOutput, error) {
			seenIn = in
			return &ssm.GetParameterOutput{
				Parameter: &ssmtypes.Parameter{Value: awsSDK.String("ssm-secret-val")},
			}, nil
		}}, nil
	})
	r := secrets.NewResolver()
	r.Register(p)
	ctx := context.Background()

	// Default decrypt=true with leading slash parameter path.
	got, err := r.Resolve(ctx, "aws-ssm:///jennah/prod/jwt-key?region=us-east-1")
	if err != nil {
		t.Fatalf("Resolve(aws-ssm): %v", err)
	}
	if string(got) != "ssm-secret-val" {
		t.Fatalf("got = %q", string(got))
	}
	if seenRegion != "us-east-1" || awsSDK.ToString(seenIn.Name) != "/jennah/prod/jwt-key" || !awsSDK.ToBool(seenIn.WithDecryption) {
		t.Fatalf("unexpected SSM request: region=%q name=%q decrypt=%v",
			seenRegion, awsSDK.ToString(seenIn.Name), awsSDK.ToBool(seenIn.WithDecryption))
	}

	// Explicit decrypt=false.
	if _, err := r.Resolve(ctx, "aws-ssm:///jennah/plain?decrypt=false"); err != nil {
		t.Fatalf("Resolve(decrypt=false): %v", err)
	}
	if awsSDK.ToBool(seenIn.WithDecryption) {
		t.Fatal("expected WithDecryption=false")
	}

	// Invalid inputs.
	if _, err := r.Resolve(ctx, "aws-ssm://"); !errors.Is(err, secrets.ErrInvalidRef) {
		t.Fatalf("Resolve(empty) err = %v, want ErrInvalidRef", err)
	}
	if _, err := r.Resolve(ctx, "aws-ssm:///jennah/p?decrypt=maybe"); !errors.Is(err, secrets.ErrInvalidRef) {
		t.Fatalf("Resolve(bad decrypt) err = %v, want ErrInvalidRef", err)
	}
}
