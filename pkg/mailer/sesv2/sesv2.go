// Package sesv2 is the production mail sender, backed by Amazon SES v2.
//
// IT IS THE ONLY PLACE IN THE TREE THAT NAMES A MAIL PROVIDER. Everything above it
// holds a mailer.Sender and a mailer.Message; nothing else imports this package
// except the wiring that builds a sender from configuration. That is what makes
// replacing SES a new sibling package rather than an edit to every caller.
//
// WHY SES AND NOT SOMETHING ELSE. Weak preference, recorded so nobody re-derives
// it: the AWS account, credentials, and operational familiarity are already in the
// stack for Marketplace and SQS, so this adds no vendor relationship and no second
// credential story. The seam exists precisely because that reasoning could stop
// being true.
//
// TWO OPERATIONAL FACTS THAT ARE SHIP GATES, NOT FOOTNOTES. A sending domain must
// be verified with DKIM and SPF alignment, and the account must be out of the SES
// sandbox — in the sandbox, SES accepts mail only to verified addresses, which
// presents as silent non-delivery to every real approver. Neither is something
// this code can check for you, which is why the default sender is the non-sending
// one and per-recipient delivery state is surfaced in the API.
package sesv2

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/alphauslabs/jennah/pkg/mailer"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sesv2"
	"github.com/aws/aws-sdk-go-v2/service/sesv2/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
)

// Config is what this sender needs. It is a distinct type from the app-level
// config for the same reason awsmp.Config is: this package must not import
// jennah/app, and it has no business knowing about templates or approval TTLs.
type Config struct {
	// Region is the SES region the sending identity is verified in. Unlike the
	// marketplace APIs (which are pinned to us-east-1), this is a genuine choice
	// and it must match where the domain was verified.
	Region string

	// From is the envelope sender, e.g. "Jennah <notifications@mail.example.com>".
	// It must be an identity SES has verified in Region.
	From string

	// ReplyTo is optional. Worth setting to a monitored address: an approver who
	// replies to an approval request is a human trying to answer, and a reply that
	// bounces into nowhere is a support failure. Nothing parses inbound mail —
	// reply-to-approve is spoofable and is a permanent non-goal.
	ReplyTo string

	// ConfigurationSet is the SES configuration set that carries event
	// destinations (bounces, complaints, deliveries) and the reputation options
	// for this traffic. Optional here because it is not needed to send, and worth
	// configuring because bounce and complaint handling is how a sending domain
	// stays deliverable.
	ConfigurationSet string

	// AccessKeyID / SecretAccessKey are already-RESOLVED secret values, not Secret
	// Manager references — resolving the reference is the caller's job, so this
	// package needs no GCP dependency. Leave both empty to fall through to the
	// SDK's default credential chain, which is what a local developer with a
	// configured AWS profile wants.
	AccessKeyID     string
	SecretAccessKey string

	// RoleARN, when set, is ASSUMED before sending, using whatever credentials the
	// fields above resolve to as the assuming identity.
	//
	// This is the shape worth preferring, and the reason is the long-lived secret.
	// A static key pair carrying ses:SendEmail directly is a permanent credential
	// with a permanent capability: rotating it means re-issuing a key, and narrowing
	// what it can do means editing the policy attached to a user. Chaining instead
	// lets the key hold ONLY sts:AssumeRole, so the sending permission lives on a
	// role whose policy and trust relationship can be rescoped or revoked without
	// touching the credential jennah holds — and a leaked key grants nothing until
	// the role's trust policy also admits whoever holds it.
	//
	// The assumed credentials are short-lived and refreshed automatically. Setting
	// this WITHOUT a key pair is also valid: the default chain (an instance role, a
	// developer's profile) becomes the assuming identity.
	RoleARN string

	// RoleSessionName labels the assumed session in CloudTrail, so a send is
	// attributable to this service rather than appearing as an anonymous use of the
	// role. Defaults to defaultRoleSessionName.
	RoleSessionName string
}

// defaultRoleSessionName is what CloudTrail shows for an assumed sending session.
const defaultRoleSessionName = "jennah-mail"

// ValidateRoleARN reports whether raw looks like an IAM role ARN.
//
// Exported so the config layer can reject a typo at startup without this package
// having to trust its caller. One implementation, so the two cannot drift on what
// counts as a role ARN.
//
// Shape only. Whether the role exists, and whether its trust policy admits the
// assuming identity, are answered by STS at the first send — see New.
func ValidateRoleARN(raw string) error {
	arn := strings.TrimSpace(raw)
	if !strings.HasPrefix(arn, "arn:") || !strings.Contains(arn, ":iam:") || !strings.Contains(arn, ":role/") {
		return fmt.Errorf("sesv2: roleARN %q is not an IAM role ARN "+
			"(want arn:aws:iam::<account-id>:role/<name>)", raw)
	}
	return nil
}

// Sender sends through SES v2.
type Sender struct {
	cfg    Config
	client *sesv2.Client
}

var _ mailer.Sender = (*Sender)(nil)

// New builds an SES sender. It validates only what it can validate locally: that a
// region and a From identity are configured. Whether that identity is VERIFIED,
// and whether the account is out of the sandbox, are answered by the provider on
// the first send — see the package comment.
func New(ctx context.Context, cfg Config) (*Sender, error) {
	if cfg.Region == "" {
		return nil, fmt.Errorf("sesv2: region is required")
	}
	if cfg.From == "" {
		return nil, fmt.Errorf("sesv2: from address is required")
	}

	opts := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(cfg.Region)}
	switch {
	case cfg.AccessKeyID != "" && cfg.SecretAccessKey != "":
		opts = append(opts, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, "")))
	case cfg.AccessKeyID != "" || cfg.SecretAccessKey != "":
		// Half a key pair is a misconfiguration that would otherwise fall silently
		// through to the ambient credential chain and send as whatever identity it
		// found. Loud beats surprising.
		return nil, fmt.Errorf("sesv2: accessKeyID and secretAccessKey must be set together")
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("sesv2: load aws config: %w", err)
	}

	// Role chaining. The credentials resolved above become the ASSUMING identity,
	// and every SES call then runs as the role.
	//
	// The assume is NOT attempted here, deliberately. Doing it at startup would
	// catch a wrong ARN or a missing trust policy immediately, which is tempting and
	// is the rule this codebase follows elsewhere — but it would also make every
	// instance's startup depend on STS being reachable, so a transient AWS blip
	// would stop a MIG from bringing up new instances. Mail is not on the critical
	// path (approvals still create, decide, and expire correctly with none sent), so
	// discovering a bad role at the first send is the better trade. It surfaces as a
	// per-approver delivery failure with the STS error retained, which is visible in
	// the API rather than buried.
	if cfg.RoleARN != "" {
		// Checked here as well as in the config layer: this package is constructible
		// on its own, and refusing a malformed ARN is cheaper than a send that fails
		// against STS.
		if err := ValidateRoleARN(cfg.RoleARN); err != nil {
			return nil, err
		}
		session := cfg.RoleSessionName
		if session == "" {
			session = defaultRoleSessionName
		}
		provider := stscreds.NewAssumeRoleProvider(
			sts.NewFromConfig(awsCfg), cfg.RoleARN,
			func(o *stscreds.AssumeRoleOptions) { o.RoleSessionName = session },
		)
		// Cached so a send does not call STS every time: the cache refreshes the
		// short-lived credentials shortly before they expire.
		awsCfg.Credentials = aws.NewCredentialsCache(provider)
	}

	return &Sender{cfg: cfg, client: sesv2.NewFromConfig(awsCfg)}, nil
}

func (s *Sender) Name() string { return "sesv2" }

// Send delivers one message, translating SES's error vocabulary into the seam's
// transient/permanent bit.
func (s *Sender) Send(ctx context.Context, m mailer.Message) error {
	if err := m.Validate(); err != nil {
		return mailer.Permanentf("sesv2.Send", err)
	}

	body := &types.Body{Text: content(m.Text)}
	if m.HTML != "" {
		body.Html = content(m.HTML)
	}
	in := &sesv2.SendEmailInput{
		FromEmailAddress: aws.String(s.cfg.From),
		Destination:      &types.Destination{ToAddresses: []string{m.To}},
		Content: &types.EmailContent{Simple: &types.Message{
			Subject: content(m.Subject),
			Body:    body,
		}},
	}
	if s.cfg.ReplyTo != "" {
		in.ReplyToAddresses = []string{s.cfg.ReplyTo}
	}
	if s.cfg.ConfigurationSet != "" {
		in.ConfigurationSetName = aws.String(s.cfg.ConfigurationSet)
	}

	if _, err := s.client.SendEmail(ctx, in); err != nil {
		return classify(err)
	}
	return nil
}

func content(s string) *types.Content {
	return &types.Content{Data: aws.String(s), Charset: aws.String("UTF-8")}
}

// classify maps SES's errors onto the seam's one bit.
//
// The split is by WHETHER SENDING THE SAME MESSAGE LATER COULD WORK, not by
// whether the error is our fault. A throttle is transient; a rejected address is
// permanent no matter how many times it is retried. Anything unrecognized is
// transient, per the seam's fail-retryable default: over-retrying costs a bounded
// number of attempts and then ends terminally anyway, while wrongly giving up
// strands a human who is waiting to be asked something.
func classify(err error) error {
	const op = "sesv2.SendEmail"

	// Permanent: retrying changes nothing about any of these.
	var (
		rejected  *types.MessageRejected
		badReq    *types.BadRequestException
		notFound  *types.NotFoundException
		mailFrom  *types.MailFromDomainNotVerifiedException
		suspended *types.AccountSuspendedException
	)
	switch {
	case errors.As(err, &rejected):
		// SES refused the message outright — most often an address it will not
		// deliver to, or one on the account's suppression list.
		return mailer.RecipientRejectedf(op, err)
	case errors.As(err, &badReq):
		// SES raises this for a malformed destination address. It can also mean a
		// request the platform built badly, but the address is the only part a
		// caller controls, and a platform-built fault would fail every approval,
		// which the logs make obvious (fix-approval-delivery-error-text D2).
		return mailer.RecipientRejectedf(op, err)
	case errors.As(err, &notFound):
		// A resource the platform named (a configuration set, an identity) does not
		// exist: the platform's own setup, not the address.
		return mailer.Permanentf(op, err)
	case errors.As(err, &mailFrom), errors.As(err, &suspended):
		// Configuration and account-state failures. Classified permanent because
		// no amount of retrying fixes them and a retry loop would only obscure
		// them; the retained LastDeliveryError is how an operator sees the real
		// problem instead of a queue that never drains.
		return mailer.Permanentf(op, err)
	}

	// Transient: rate limits, quota windows, a paused sending state that an
	// operator can resume, and SES's own internal errors.
	var (
		tooMany  *types.TooManyRequestsException
		limit    *types.LimitExceededException
		paused   *types.SendingPausedException
		internal *types.InternalServiceErrorException
	)
	switch {
	case errors.As(err, &tooMany), errors.As(err, &limit),
		errors.As(err, &paused), errors.As(err, &internal):
		return mailer.Transientf(op, err)
	}

	// Anything else the SDK surfaces as a retryable API error (throttling it
	// recognizes generically, 5xx responses, connection failures) is transient.
	var api smithy.APIError
	if errors.As(err, &api) {
		if api.ErrorFault() == smithy.FaultClient {
			// A 4xx SES did not name above: the request itself is wrong, so the
			// same message will be wrong next time too.
			return mailer.Permanentf(op, err)
		}
	}
	return mailer.Transientf(op, err)
}
