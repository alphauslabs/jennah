package app

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/entitlements"
)

// BillingConfig groups every external billing-source integration under one key.
// It is optional and the whole subtree defaults OFF: with no `billing` block the
// public registration route is not served, the event consumer does not start, and
// the BillingService RPCs report unimplemented. Removing the block later does NOT
// downgrade anyone — an already-applied tier stays applied.
//
// One field per source. A second source (Stripe) adds a sibling here and its own
// adapter; it does not add a second tier-writing path, because every source
// reaches the tier through authstore.SetTier.
type BillingConfig struct {
	AWSMarketplace *AWSMarketplaceConfig `yaml:"awsMarketplace"`

	// OperatorAlertEmail receives bundle grant expiry alerts
	// (add-ripple-bundle-grant): 30 days and 7 days before a grant ends, and when
	// it lapses. Empty logs the alerts and sends nothing. It does not mark
	// billing as configured; only awsMarketplace does.
	OperatorAlertEmail string `yaml:"operatorAlertEmail"`
}

// AWSMarketplaceConfig configures the AWS Marketplace billing source.
//
// Listings is keyed by AWS **product code** rather than being a single flat
// dimension map, and that shape is deliberate insurance: AWS states that a
// listing's pricing model cannot be changed after it is published to limited, so
// a future pricing change (adding pay-as-you-go overage to a contracts listing)
// may require a *second listing* with its own product code rather than an edit to
// the first. Every subscription records the product code it was resolved under,
// so serving two listings at once then costs a config block instead of a redesign.
//
// Duration fields are Go durations ("15m", "72h"); empty or unparseable values
// fall back to the defaults documented on MarketplaceParams.
type AWSMarketplaceConfig struct {
	// Listings maps an AWS Marketplace product code to that listing's own
	// dimension→tier mapping. At least one entry is required.
	Listings map[string]*MarketplaceListingConfig `yaml:"listings"`

	// Region is where the marketplace control APIs live. For commercial regions
	// this is us-east-1 regardless of where jennah itself runs, so it defaults
	// there rather than to any jennah region.
	Region string `yaml:"region"`

	// --- Credentials: exactly one mode (jennah runs on GCP, so there is no AWS
	// instance role to inherit). ---

	// RoleARN is an AWS role assumed via web-identity federation against the GCP
	// service account's OIDC token. Preferred: no long-lived secret to rotate.
	RoleARN string `yaml:"roleARN"`
	// AccessKeyID / SecretAccessKey are Secret Manager references to a static key
	// pair. Supported because it is the only thing that works for a developer
	// running the binary locally against a real listing.
	AccessKeyID     string `yaml:"accessKeyID"`
	SecretAccessKey string `yaml:"secretAccessKey"`

	// --- Event ingestion (EventBridge rule → SQS; there is no inbound endpoint) ---

	// QueueURL is the SQS queue an EventBridge rule on the seller account's default
	// bus targets. Required.
	QueueURL string `yaml:"queueURL"`
	// DeadLetterQueueURL is that queue's DLQ, monitored so a repeatedly failing
	// message is visible rather than silently dropped. Optional but strongly
	// recommended; reconciliation is the correctness backstop either way.
	DeadLetterQueueURL string `yaml:"deadLetterQueueURL"`
	// PollWaitTime is the SQS long-poll wait (default 20s, AWS's maximum).
	PollWaitTime string `yaml:"pollWaitTime"`
	// PollMaxMessages is the receive batch size (default 10, AWS's maximum).
	PollMaxMessages int `yaml:"pollMaxMessages"`
	// VisibilityTimeout is how long a received message stays hidden (default 60s).
	// Because a message is deleted only AFTER its state change is applied, this is
	// the window a crash mid-apply costs before redelivery.
	VisibilityTimeout string `yaml:"visibilityTimeout"`

	// --- Registration and binding ---

	// ConsoleBindURL is the console screen the registration POST redirects the
	// buyer's browser to, carrying the single-use handle. Its origin must be in
	// auth.allowedAppOrigins. Required.
	ConsoleBindURL string `yaml:"consoleBindURL"`
	// HandleTTL bounds the single-use binding handle's life (default 15m). It is a
	// bearer capability — whoever presents it attaches the subscription to their
	// own enterprise — so this is minutes by design, not hours.
	HandleTTL string `yaml:"handleTTL"`

	// --- Reconciliation and cancellation ---

	// CancellationGrace is the window, measured from a subscription's last known
	// entitlement expiration, during which an *inferred* absence of entitlements
	// does not cancel (default 72h = 3 days). It exists because an auto-renewing
	// contract's expiration advances only when AWS processes the renewal, so a read
	// at the boundary cannot tell "renewing now" from "ended". An *explicit* end
	// event ignores this entirely and cancels at once.
	CancellationGrace string `yaml:"cancellationGrace"`
	// NearExpiryWindow is how close to (or past) its expiration a subscription must
	// be to join the frequent reconcile band (default 96h). It must exceed
	// CancellationGrace, or a pending-verification subscription would fall out of
	// frequent reconciliation before its grace window elapsed.
	NearExpiryWindow string `yaml:"nearExpiryWindow"`
	// NearExpiryInterval is the frequent sweep's period (default 15m) — the band
	// every monthly customer passes through each cycle.
	NearExpiryInterval string `yaml:"nearExpiryInterval"`
	// FullSweepInterval is the infrequent all-bound-subscriptions sweep (default
	// 6h), the backstop for a lost or dead-lettered event.
	FullSweepInterval string `yaml:"fullSweepInterval"`
	// UnboundAlertAge is how long a subscription may stay unbound before it is
	// reported (default 24h). An unbound subscription is a paying customer with no
	// access, so it is a support queue that must be observable rather than dormant.
	UnboundAlertAge string `yaml:"unboundAlertAge"`

	// --- Usage reporting ---

	// UsageReporting turns on SENDING hourly overage reports to AWS (default
	// false). It gates the sender only: the hourly computation and its outbox run
	// regardless, so reports accumulate as pending and can be inspected before
	// anything is billed. It is turned on only after the IAM key is granted
	// BatchMeterUsage. If the grant comes late, reports older than AWS accepts are
	// marked unbilled, which is the safe direction.
	UsageReporting bool `yaml:"usageReporting"`
}

// MarketplaceListingConfig is one AWS Marketplace listing's mapping.
type MarketplaceListingConfig struct {
	// Dimensions maps a contract dimension's **API name** to a catalog tier. AWS
	// fixes a dimension's API name permanently at creation (max 15 characters)
	// while its display name stays editable, so the key here cannot drift under us;
	// the drift to defend against is an *addition* — a dimension published before
	// its entry exists — which resolution handles by leaving the tier alone.
	//
	// At launch this has a single entry: one paid monthly dimension, with annual
	// sold as a private offer against that same dimension (a private offer changes
	// price and duration, not the dimension name).
	Dimensions map[string]string `yaml:"dimensions"`
	// ListingURL is this product's public AWS Marketplace page, shown to a
	// cancelled customer as the re-subscribe path. Optional.
	ListingURL string `yaml:"listingURL"`
	// ConsumptionDimension is the API name of the listing's consumption
	// dimension, on which formation overage is reported (`form_unit`). Optional:
	// naming one makes the product a consumption product, whose active subscribers
	// are billable for overage. A listing without one is entitlement-only, and its
	// subscribers refuse at their allowance. It must not also appear in
	// Dimensions: usage is never a tier.
	ConsumptionDimension string `yaml:"consumptionDimension"`
}

// MarketplaceManageURL is where a buyer manages an existing AWS Marketplace
// subscription. It is the same page for every seller, so it is a constant rather
// than a config field nobody would ever set differently.
//
// Verified to resolve (2026-07-31). The plausible-looking
// .../marketplace/library/subscriptions is a 404 — it was this constant's first
// value, and it shipped as a dead "Manage in AWS Marketplace" button. If this ever
// needs changing, curl it first.
const MarketplaceManageURL = "https://aws.amazon.com/marketplace/library"

// Default AWS Marketplace tunables. CancellationGrace's 3 days is the one chosen
// against a cost rather than an API limit: AWS renewal processing is an
// hours-scale operation, so 3 days is roughly two orders of magnitude of slack,
// and it spans a weekend plus a day so a Friday-night boundary does not wait for
// Monday-morning support. The price is that a genuinely cancelled customer keeps
// access for up to ~10% of a monthly cycle — the cheap side of the asymmetry,
// since the opposite error blocks someone who is paying.
const (
	defaultMarketplaceRegion             = "us-east-1"
	defaultMarketplaceHandleTTL          = 15 * time.Minute
	defaultMarketplacePollWaitTime       = 20 * time.Second
	defaultMarketplacePollMaxMessages    = 10
	defaultMarketplaceVisibilityTimeout  = 60 * time.Second
	defaultMarketplaceCancellationGrace  = 72 * time.Hour
	defaultMarketplaceNearExpiryWindow   = 96 * time.Hour
	defaultMarketplaceNearExpiryInterval = 15 * time.Minute
	defaultMarketplaceFullSweepInterval  = 6 * time.Hour
	defaultMarketplaceUnboundAlertAge    = 24 * time.Hour
)

// maxHandleTTL caps the binding handle's life. The handle is a bearer capability
// that attaches a paid subscription to whichever enterprise presents it, so a
// config that stretched it to days would quietly widen the one risk the design
// accepts rather than solves.
const maxHandleTTL = 1 * time.Hour

// maxDimensionAPINameLen is AWS's permanent limit on a contract dimension's API
// name. A configured key longer than this cannot match any real dimension, so it
// is a typo worth failing startup over rather than a mapping that silently never
// fires.
const maxDimensionAPINameLen = 15

// MarketplaceParams is the resolved (parsed, defaulted) form of
// AWSMarketplaceConfig, built once at startup and shared by the registration
// path, the SQS consumer, and the reconcile sweep — the same shape as CacheParams.
type MarketplaceParams struct {
	Region             string
	RoleARN            string
	AccessKeyID        string
	SecretAccessKey    string
	QueueURL           string
	DeadLetterQueueURL string
	PollWaitTime       time.Duration
	PollMaxMessages    int
	VisibilityTimeout  time.Duration
	ConsoleBindURL     string
	HandleTTL          time.Duration
	CancellationGrace  time.Duration
	NearExpiryWindow   time.Duration
	NearExpiryInterval time.Duration
	FullSweepInterval  time.Duration
	UnboundAlertAge    time.Duration
	// Listings is the validated dimension→tier mapping per product code. Tier
	// values are catalog tiers, already checked to exist and to be purchasable.
	Listings map[string]MarketplaceListing
	// UsageReporting gates sending usage reports to AWS (see the config field).
	UsageReporting bool
}

// MarketplaceListing is one listing's resolved mapping.
type MarketplaceListing struct {
	Dimensions map[string]entitlements.Tier
	ListingURL string
	// ConsumptionDimension is empty for an entitlement-only listing.
	ConsumptionDimension string
}

// ConsumptionProductCodes returns, sorted ascending, the product codes that name
// a consumption dimension. An enterprise is billable for overage only while it
// holds an active subscription under one of these.
func (p MarketplaceParams) ConsumptionProductCodes() []string {
	var out []string
	for pc, l := range p.Listings {
		if l.ConsumptionDimension != "" {
			out = append(out, pc)
		}
	}
	sort.Strings(out)
	return out
}

// ConsumptionDimensionFor returns the consumption dimension usage is reported on
// for productCode, and whether that product has one.
func (p MarketplaceParams) ConsumptionDimensionFor(productCode string) (string, bool) {
	l, ok := p.Listings[productCode]
	if !ok || l.ConsumptionDimension == "" {
		return "", false
	}
	return l.ConsumptionDimension, true
}

// TierFor returns the catalog tier a dimension maps to under productCode, and
// whether the mapping exists. A miss is NOT an error at this layer: an unmapped
// dimension is recorded and ignored for tier resolution, because "I don't
// recognize this dimension" and "this customer's entitlements were revoked" look
// identical in shape and opposite in meaning.
func (p MarketplaceParams) TierFor(productCode, dimension string) (entitlements.Tier, bool) {
	l, ok := p.Listings[productCode]
	if !ok {
		return "", false
	}
	t, ok := l.Dimensions[dimension]
	return t, ok
}

// ProductCodes returns the configured product codes sorted ascending, for
// deterministic logging and error messages.
func (p MarketplaceParams) ProductCodes() []string {
	out := make([]string, 0, len(p.Listings))
	for pc := range p.Listings {
		out = append(out, pc)
	}
	sort.Strings(out)
	return out
}

// MarketplaceEnabled reports whether the AWS Marketplace integration is
// configured at all. Everything the integration adds — the proxy route, the SQS
// consumer, the reconcile sweep, the BillingService registration — is gated on
// this, so an unconfigured deployment is inert rather than half-wired.
func (c *Config) MarketplaceEnabled() bool {
	return c.Billing != nil && c.Billing.AWSMarketplace != nil
}

// sqsQueueURLRe matches an SQS queue URL and captures its region, so a queue in
// the wrong region is caught at startup rather than as a runtime credential
// error. Format: https://sqs.<region>.amazonaws.com/<account-id>/<queue-name>
var sqsQueueURLRe = regexp.MustCompile(`^https://sqs\.([a-z0-9-]+)\.amazonaws\.com/(\d{12})/([A-Za-z0-9_.-]+)$`)

// ResolveMarketplaceParams parses and validates the AWS Marketplace block. It
// returns an error rather than defaulting past a problem, because every check
// here is one whose failure mode is a *customer's* purchase breaking: a mistyped
// dimension resolves to no tier, a queue in the wrong region receives nothing, a
// bind URL outside the app-redirect allowlist strands the buyer after payment.
// Startup is the only place those are cheap to catch.
//
// It returns (zero, nil) when the integration is not configured at all, which is
// the normal state of a deployment that does not sell through AWS.
func (c *Config) ResolveMarketplaceParams() (MarketplaceParams, error) {
	if !c.MarketplaceEnabled() {
		return MarketplaceParams{}, nil
	}
	mc := c.Billing.AWSMarketplace

	p := MarketplaceParams{
		Region:             defaultMarketplaceRegion,
		RoleARN:            strings.TrimSpace(mc.RoleARN),
		AccessKeyID:        strings.TrimSpace(mc.AccessKeyID),
		SecretAccessKey:    strings.TrimSpace(mc.SecretAccessKey),
		QueueURL:           strings.TrimSpace(mc.QueueURL),
		DeadLetterQueueURL: strings.TrimSpace(mc.DeadLetterQueueURL),
		PollWaitTime:       defaultMarketplacePollWaitTime,
		PollMaxMessages:    defaultMarketplacePollMaxMessages,
		VisibilityTimeout:  defaultMarketplaceVisibilityTimeout,
		ConsoleBindURL:     strings.TrimSpace(mc.ConsoleBindURL),
		HandleTTL:          defaultMarketplaceHandleTTL,
		CancellationGrace:  defaultMarketplaceCancellationGrace,
		NearExpiryWindow:   defaultMarketplaceNearExpiryWindow,
		NearExpiryInterval: defaultMarketplaceNearExpiryInterval,
		FullSweepInterval:  defaultMarketplaceFullSweepInterval,
		UnboundAlertAge:    defaultMarketplaceUnboundAlertAge,
		Listings:           map[string]MarketplaceListing{},
	}
	if r := strings.TrimSpace(mc.Region); r != "" {
		p.Region = r
	}
	if mc.PollMaxMessages > 0 {
		p.PollMaxMessages = mc.PollMaxMessages
	}
	for _, d := range []struct {
		raw string
		dst *time.Duration
	}{
		{mc.PollWaitTime, &p.PollWaitTime},
		{mc.VisibilityTimeout, &p.VisibilityTimeout},
		{mc.HandleTTL, &p.HandleTTL},
		{mc.CancellationGrace, &p.CancellationGrace},
		{mc.NearExpiryWindow, &p.NearExpiryWindow},
		{mc.NearExpiryInterval, &p.NearExpiryInterval},
		{mc.FullSweepInterval, &p.FullSweepInterval},
		{mc.UnboundAlertAge, &p.UnboundAlertAge},
	} {
		if v, err := time.ParseDuration(d.raw); err == nil && v > 0 {
			*d.dst = v
		}
	}

	// At least one listing, and every mapped tier must exist in the catalog and be
	// something a buyer can actually hold.
	if len(mc.Listings) == 0 {
		return MarketplaceParams{}, fmt.Errorf("billing.awsMarketplace: at least one product code must be configured under listings")
	}
	for pc, lc := range mc.Listings {
		if strings.TrimSpace(pc) == "" {
			return MarketplaceParams{}, fmt.Errorf("billing.awsMarketplace.listings: empty product code")
		}
		if lc == nil || len(lc.Dimensions) == 0 {
			return MarketplaceParams{}, fmt.Errorf("billing.awsMarketplace.listings[%s]: at least one dimension→tier mapping is required", pc)
		}
		dims := make(map[string]entitlements.Tier, len(lc.Dimensions))
		for dim, tier := range lc.Dimensions {
			dim = strings.TrimSpace(dim)
			if dim == "" {
				return MarketplaceParams{}, fmt.Errorf("billing.awsMarketplace.listings[%s]: empty dimension name", pc)
			}
			if len(dim) > maxDimensionAPINameLen {
				return MarketplaceParams{}, fmt.Errorf(
					"billing.awsMarketplace.listings[%s].dimensions[%s]: dimension API name is %d chars, AWS caps it at %d — this can never match a real dimension",
					pc, dim, len(dim), maxDimensionAPINameLen)
			}
			t := entitlements.Tier(strings.TrimSpace(tier))
			if _, known := entitlements.For(t); !known {
				return MarketplaceParams{}, fmt.Errorf(
					"billing.awsMarketplace.listings[%s].dimensions[%s]: tier %q is not in the entitlement catalog",
					pc, dim, tier)
			}
			if !purchasable(t) {
				return MarketplaceParams{}, fmt.Errorf(
					"billing.awsMarketplace.listings[%s].dimensions[%s]: tier %q is not sellable (a terminal tier is a destination, never a purchase)",
					pc, dim, tier)
			}
			if t == entitlements.TierTrial {
				return MarketplaceParams{}, fmt.Errorf(
					"billing.awsMarketplace.listings[%s].dimensions[%s]: a paid dimension must not map to the trial tier — a marketplace free trial is a paid tier that ends, not jennah's trial",
					pc, dim)
			}
			dims[dim] = t
		}
		consumption := strings.TrimSpace(lc.ConsumptionDimension)
		if len(consumption) > maxDimensionAPINameLen {
			return MarketplaceParams{}, fmt.Errorf(
				"billing.awsMarketplace.listings[%s].consumptionDimension: dimension API name is %d chars, AWS caps it at %d, so this can never match a real dimension",
				pc, len(consumption), maxDimensionAPINameLen)
		}
		// A dimension that is both a tier and the overage meter would make every
		// usage report look like a purchase to resolution, and every purchase look
		// like usage to the reporter.
		if _, mapped := dims[consumption]; consumption != "" && mapped {
			return MarketplaceParams{}, fmt.Errorf(
				"billing.awsMarketplace.listings[%s]: consumption dimension %q is also mapped to a tier under dimensions; usage is reported on it and must never resolve a tier",
				pc, consumption)
		}
		p.Listings[pc] = MarketplaceListing{
			Dimensions:           dims,
			ListingURL:           strings.TrimSpace(lc.ListingURL),
			ConsumptionDimension: consumption,
		}
	}
	p.UsageReporting = mc.UsageReporting

	// The queue must exist and live in the same region as the control APIs: a
	// cross-region URL parses fine and then receives nothing forever.
	if p.QueueURL == "" {
		return MarketplaceParams{}, fmt.Errorf("billing.awsMarketplace: queueURL is required (events are polled, not pushed)")
	}
	for _, q := range []struct{ label, raw string }{
		{"queueURL", p.QueueURL},
		{"deadLetterQueueURL", p.DeadLetterQueueURL},
	} {
		if q.raw == "" {
			continue
		}
		m := sqsQueueURLRe.FindStringSubmatch(q.raw)
		if m == nil {
			return MarketplaceParams{}, fmt.Errorf("billing.awsMarketplace.%s: %q is not an SQS queue URL (want https://sqs.<region>.amazonaws.com/<account-id>/<name>)", q.label, q.raw)
		}
		if m[1] != p.Region {
			return MarketplaceParams{}, fmt.Errorf("billing.awsMarketplace.%s: queue is in region %q but region is %q", q.label, m[1], p.Region)
		}
	}

	// Exactly one credential mode. Neither means every AWS call fails at runtime;
	// both means the effective identity depends on SDK precedence rather than on
	// what the operator wrote down.
	hasRole := p.RoleARN != ""
	hasKeys := p.AccessKeyID != "" || p.SecretAccessKey != ""
	switch {
	case hasRole && hasKeys:
		return MarketplaceParams{}, fmt.Errorf("billing.awsMarketplace: set either roleARN (web-identity federation) or accessKeyID/secretAccessKey, not both")
	case !hasRole && !hasKeys:
		return MarketplaceParams{}, fmt.Errorf("billing.awsMarketplace: no AWS credentials configured; set roleARN (preferred) or accessKeyID/secretAccessKey")
	case hasKeys && (p.AccessKeyID == "" || p.SecretAccessKey == ""):
		return MarketplaceParams{}, fmt.Errorf("billing.awsMarketplace: accessKeyID and secretAccessKey must both be set")
	}

	// The bind URL must be somewhere the console actually is. Reusing the OAuth
	// app-redirect allowlist is the point: the buyer lands there mid-login, so an
	// origin the login flow would refuse to return to is one that strands them
	// immediately after they paid.
	if p.ConsoleBindURL == "" {
		return MarketplaceParams{}, fmt.Errorf("billing.awsMarketplace: consoleBindURL is required (it is where the registration POST sends the buyer)")
	}
	u, err := url.Parse(p.ConsoleBindURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return MarketplaceParams{}, fmt.Errorf("billing.awsMarketplace.consoleBindURL: %q is not an absolute URL", p.ConsoleBindURL)
	}
	origin := u.Scheme + "://" + u.Host
	if !c.originAllowedForApp(origin) {
		return MarketplaceParams{}, fmt.Errorf(
			"billing.awsMarketplace.consoleBindURL: origin %q is not in auth.allowedAppOrigins (and is not auth.publicBaseURL)", origin)
	}

	if p.HandleTTL > maxHandleTTL {
		return MarketplaceParams{}, fmt.Errorf(
			"billing.awsMarketplace.handleTTL: %v exceeds the %v cap — the handle is a bearer capability and must stay minutes-long", p.HandleTTL, maxHandleTTL)
	}
	// The frequent band has to be wide enough to contain the grace window, or a
	// subscription marked pending verification drops back to the slow sweep before
	// its window elapses and sits entitled far longer than the window promises.
	if p.NearExpiryWindow <= p.CancellationGrace {
		return MarketplaceParams{}, fmt.Errorf(
			"billing.awsMarketplace: nearExpiryWindow (%v) must exceed cancellationGrace (%v), or a pending-verification subscription leaves the frequent reconcile band before its grace window ends",
			p.NearExpiryWindow, p.CancellationGrace)
	}
	if p.NearExpiryInterval >= p.CancellationGrace {
		return MarketplaceParams{}, fmt.Errorf(
			"billing.awsMarketplace: nearExpiryInterval (%v) must be shorter than cancellationGrace (%v), or an absence is never re-read inside the window",
			p.NearExpiryInterval, p.CancellationGrace)
	}

	return p, nil
}

// purchasable reports whether a tier may be sold. It asks the catalog rather than
// hardcoding a list, so a tier added later is classified by its own definition.
func purchasable(t entitlements.Tier) bool {
	for _, pt := range entitlements.PurchasableTiers() {
		if pt == t {
			return true
		}
	}
	return false
}

// originAllowedForApp reports whether origin is somewhere the platform already
// agreed to send an authenticated browser: the public base URL, or an explicit
// entry in auth.allowedAppOrigins. Exact origin match, same as the OAuth
// app_redirect check.
func (c *Config) originAllowedForApp(origin string) bool {
	if c.Auth == nil {
		return false
	}
	if base := strings.TrimSpace(c.Auth.PublicBaseURL); base != "" {
		if u, err := url.Parse(base); err == nil && u.Scheme != "" && u.Host != "" {
			if origin == u.Scheme+"://"+u.Host {
				return true
			}
		}
	}
	for _, a := range c.Auth.AllowedAppOrigins {
		if strings.TrimSpace(a) == origin {
			return true
		}
	}
	return false
}
