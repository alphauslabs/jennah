package app

import (
	"strings"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/entitlements"
)

// validMarketplaceConfig is the shape a working deployment has: one listing, one
// paid monthly dimension, federation credentials, and a queue co-located with the
// marketplace control APIs. Each test mutates one field away from valid, so a
// failure names exactly the check that fired.
func validMarketplaceConfig() *Config {
	return &Config{
		Auth: &AuthConfig{
			PublicBaseURL:     "https://jennah.example.com",
			AllowedAppOrigins: []string{"https://app.jennah.example.com"},
		},
		Billing: &BillingConfig{
			AWSMarketplace: &AWSMarketplaceConfig{
				Listings: map[string]*MarketplaceListingConfig{
					"1a2b3c4d5e6f": {
						Dimensions: map[string]string{"pro": string(entitlements.TierPro)},
						ListingURL: "https://aws.amazon.com/marketplace/pp/prodview-abc",
					},
				},
				RoleARN:        "arn:aws:iam::123456789012:role/jennah-marketplace",
				QueueURL:       "https://sqs.us-east-1.amazonaws.com/123456789012/jennah-mp-events",
				ConsoleBindURL: "https://app.jennah.example.com/billing/aws/complete",
			},
		},
	}
}

func TestResolveMarketplaceParams_Defaults(t *testing.T) {
	p, err := validMarketplaceConfig().ResolveMarketplaceParams()
	if err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if p.Region != defaultMarketplaceRegion {
		t.Errorf("Region = %q, want %q (marketplace control APIs live there regardless of where jennah runs)", p.Region, defaultMarketplaceRegion)
	}
	// D12's 3 days is a contract with the customer, not an incidental default.
	if p.CancellationGrace != 72*time.Hour {
		t.Errorf("CancellationGrace = %v, want 72h", p.CancellationGrace)
	}
	if p.HandleTTL != defaultMarketplaceHandleTTL {
		t.Errorf("HandleTTL = %v, want %v", p.HandleTTL, defaultMarketplaceHandleTTL)
	}
	if got, ok := p.TierFor("1a2b3c4d5e6f", "pro"); !ok || got != entitlements.TierPro {
		t.Errorf("TierFor(pro) = %q,%v; want %q,true", got, ok, entitlements.TierPro)
	}
}

// An unconfigured deployment is the normal case and must not error: absent the
// block the integration is inert, not broken.
func TestResolveMarketplaceParams_Unconfigured(t *testing.T) {
	for _, c := range []*Config{
		{},
		{Billing: &BillingConfig{}},
	} {
		if c.MarketplaceEnabled() {
			t.Fatalf("MarketplaceEnabled() = true for %+v", c)
		}
		p, err := c.ResolveMarketplaceParams()
		if err != nil {
			t.Fatalf("unconfigured billing errored: %v", err)
		}
		if len(p.Listings) != 0 {
			t.Errorf("unconfigured billing yielded listings: %v", p.Listings)
		}
	}
}

// TierFor misses are not errors: an unmapped dimension is recorded and ignored,
// because a dimension we do not recognize must never read as a cancellation.
func TestMarketplaceParams_TierForMisses(t *testing.T) {
	p, err := validMarketplaceConfig().ResolveMarketplaceParams()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.TierFor("1a2b3c4d5e6f", "unmapped"); ok {
		t.Error("unmapped dimension resolved to a tier")
	}
	if _, ok := p.TierFor("otherproduct", "pro"); ok {
		t.Error("a dimension resolved under the wrong product code")
	}
}

// Two listings must resolve under their own mappings — the hedge against a
// pricing model that cannot be changed in place.
func TestResolveMarketplaceParams_PerProductCodeMapping(t *testing.T) {
	c := validMarketplaceConfig()
	c.Billing.AWSMarketplace.Listings["9z8y7x6w5v4u"] = &MarketplaceListingConfig{
		Dimensions: map[string]string{"pro": string(entitlements.TierTeam)},
	}
	p, err := c.ResolveMarketplaceParams()
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := p.TierFor("1a2b3c4d5e6f", "pro"); got != entitlements.TierPro {
		t.Errorf("listing one: got %q, want %q", got, entitlements.TierPro)
	}
	if got, _ := p.TierFor("9z8y7x6w5v4u", "pro"); got != entitlements.TierTeam {
		t.Errorf("listing two: got %q, want %q — the same dimension name must resolve per product code", got, entitlements.TierTeam)
	}
	if pcs := p.ProductCodes(); len(pcs) != 2 || pcs[0] != "1a2b3c4d5e6f" {
		t.Errorf("ProductCodes() = %v, want both sorted ascending", pcs)
	}
}

// Spec: only a consumption product's subscribers are eligible for overage. The
// entitlement-only listing stays configured beside the consumption one, and only
// the second is in the set the formation ceiling checks against.
func TestResolveMarketplaceParams_ConsumptionProducts(t *testing.T) {
	c := validMarketplaceConfig()
	c.Billing.AWSMarketplace.Listings["9z8y7x6w5v4u"] = &MarketplaceListingConfig{
		Dimensions: map[string]string{
			"pro":   string(entitlements.TierPro),
			"scale": string(entitlements.TierScale),
			"team":  string(entitlements.TierTeam),
		},
		ConsumptionDimension: " form_unit ",
	}
	p, err := c.ResolveMarketplaceParams()
	if err != nil {
		t.Fatal(err)
	}
	if got := p.ConsumptionProductCodes(); len(got) != 1 || got[0] != "9z8y7x6w5v4u" {
		t.Errorf("ConsumptionProductCodes() = %v, want only the consumption listing", got)
	}
	if d, ok := p.ConsumptionDimensionFor("9z8y7x6w5v4u"); !ok || d != "form_unit" {
		t.Errorf("ConsumptionDimensionFor(consumption) = %q,%v; want form_unit,true (trimmed)", d, ok)
	}
	if _, ok := p.ConsumptionDimensionFor("1a2b3c4d5e6f"); ok {
		t.Error("the entitlement-only listing reported a consumption dimension")
	}
	// Reporting is off unless the config turns it on, so a deploy cannot start
	// billing before the IAM grant exists.
	if p.UsageReporting {
		t.Error("UsageReporting defaulted to true")
	}
	c.Billing.AWSMarketplace.UsageReporting = true
	if p, _ = c.ResolveMarketplaceParams(); !p.UsageReporting {
		t.Error("usageReporting: true did not resolve")
	}
}

func TestResolveMarketplaceParams_Rejects(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*Config)
		wantSub string
	}{{
		name:    "no listings",
		mutate:  func(c *Config) { c.Billing.AWSMarketplace.Listings = nil },
		wantSub: "at least one product code",
	}, {
		name: "listing with no dimensions",
		mutate: func(c *Config) {
			c.Billing.AWSMarketplace.Listings["1a2b3c4d5e6f"] = &MarketplaceListingConfig{}
		},
		wantSub: "at least one dimension",
	}, {
		name: "tier absent from the catalog",
		mutate: func(c *Config) {
			c.Billing.AWSMarketplace.Listings["1a2b3c4d5e6f"].Dimensions = map[string]string{"pro": "platinum"}
		},
		wantSub: "not in the entitlement catalog",
	}, {
		// A terminal tier is where a cancellation lands; selling it would bill a
		// customer into the state that blocks them.
		name: "terminal tier is not sellable",
		mutate: func(c *Config) {
			c.Billing.AWSMarketplace.Listings["1a2b3c4d5e6f"].Dimensions =
				map[string]string{"pro": string(entitlements.TierCancelled)}
		},
		wantSub: "not sellable",
	}, {
		// A marketplace free trial is a paid tier that ends, not jennah's trial.
		name: "trial tier is not sellable",
		mutate: func(c *Config) {
			c.Billing.AWSMarketplace.Listings["1a2b3c4d5e6f"].Dimensions =
				map[string]string{"pro": string(entitlements.TierTrial)}
		},
		wantSub: "must not map to the trial tier",
	}, {
		// AWS caps a dimension's API name at 15 chars, permanently. A longer key is
		// a typo that would silently never match.
		name: "over-long dimension API name",
		mutate: func(c *Config) {
			c.Billing.AWSMarketplace.Listings["1a2b3c4d5e6f"].Dimensions =
				map[string]string{"professional_monthly_plan": string(entitlements.TierPro)}
		},
		wantSub: "AWS caps it at 15",
	}, {
		// Spec: a consumption dimension mapped to a tier fails startup. Usage is
		// reported on it, so it must never also resolve a tier.
		name: "consumption dimension mapped to a tier",
		mutate: func(c *Config) {
			l := c.Billing.AWSMarketplace.Listings["1a2b3c4d5e6f"]
			l.Dimensions["form_unit"] = string(entitlements.TierPro)
			l.ConsumptionDimension = "form_unit"
		},
		wantSub: "also mapped to a tier",
	}, {
		name: "over-long consumption dimension API name",
		mutate: func(c *Config) {
			c.Billing.AWSMarketplace.Listings["1a2b3c4d5e6f"].ConsumptionDimension = "formation_unit_overage"
		},
		wantSub: "AWS caps it at 15",
	}, {
		name:    "missing queue URL",
		mutate:  func(c *Config) { c.Billing.AWSMarketplace.QueueURL = "" },
		wantSub: "queueURL is required",
	}, {
		name:    "queue URL is not an SQS URL",
		mutate:  func(c *Config) { c.Billing.AWSMarketplace.QueueURL = "https://example.com/queue" },
		wantSub: "is not an SQS queue URL",
	}, {
		// Parses fine, then receives nothing forever.
		name: "queue in the wrong region",
		mutate: func(c *Config) {
			c.Billing.AWSMarketplace.QueueURL = "https://sqs.ap-northeast-1.amazonaws.com/123456789012/jennah-mp-events"
		},
		wantSub: "but region is",
	}, {
		name: "dead-letter queue in the wrong region",
		mutate: func(c *Config) {
			c.Billing.AWSMarketplace.DeadLetterQueueURL = "https://sqs.eu-west-1.amazonaws.com/123456789012/jennah-mp-dlq"
		},
		wantSub: "deadLetterQueueURL",
	}, {
		name:    "no credentials",
		mutate:  func(c *Config) { c.Billing.AWSMarketplace.RoleARN = "" },
		wantSub: "no AWS credentials configured",
	}, {
		name: "both credential modes",
		mutate: func(c *Config) {
			c.Billing.AWSMarketplace.AccessKeyID = "projects/p/secrets/ak/versions/latest"
			c.Billing.AWSMarketplace.SecretAccessKey = "projects/p/secrets/sk/versions/latest"
		},
		wantSub: "not both",
	}, {
		name: "half a static key pair",
		mutate: func(c *Config) {
			c.Billing.AWSMarketplace.RoleARN = ""
			c.Billing.AWSMarketplace.AccessKeyID = "projects/p/secrets/ak/versions/latest"
		},
		wantSub: "must both be set",
	}, {
		name:    "missing console bind URL",
		mutate:  func(c *Config) { c.Billing.AWSMarketplace.ConsoleBindURL = "" },
		wantSub: "consoleBindURL is required",
	}, {
		name:    "console bind URL is relative",
		mutate:  func(c *Config) { c.Billing.AWSMarketplace.ConsoleBindURL = "/billing/aws/complete" },
		wantSub: "is not an absolute URL",
	}, {
		// The buyer lands there mid-login, so an origin the login flow would refuse
		// to return to strands them right after they paid.
		name: "console bind URL outside the app-redirect allowlist",
		mutate: func(c *Config) {
			c.Billing.AWSMarketplace.ConsoleBindURL = "https://evil.example.com/billing/aws/complete"
		},
		wantSub: "not in auth.allowedAppOrigins",
	}, {
		name: "handle TTL beyond the bearer-capability cap",
		mutate: func(c *Config) {
			c.Billing.AWSMarketplace.HandleTTL = "24h"
		},
		wantSub: "exceeds the 1h0m0s cap",
	}, {
		// Otherwise a pending-verification subscription leaves the frequent band
		// before its grace window elapses and sits entitled far longer than promised.
		name: "near-expiry window narrower than the grace window",
		mutate: func(c *Config) {
			c.Billing.AWSMarketplace.NearExpiryWindow = "24h"
		},
		wantSub: "must exceed cancellationGrace",
	}, {
		name: "near-expiry interval longer than the grace window",
		mutate: func(c *Config) {
			c.Billing.AWSMarketplace.NearExpiryInterval = "168h"
		},
		wantSub: "must be shorter than cancellationGrace",
	}}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := validMarketplaceConfig()
			tt.mutate(c)
			_, err := c.ResolveMarketplaceParams()
			if err == nil {
				t.Fatalf("config accepted, want rejection containing %q", tt.wantSub)
			}
			if !strings.Contains(err.Error(), tt.wantSub) {
				t.Errorf("error = %q, want it to contain %q", err, tt.wantSub)
			}
		})
	}
}

// The bind URL may also live on the public base URL itself, not only on an
// explicit allowedAppOrigins entry.
func TestResolveMarketplaceParams_BindURLOnPublicBase(t *testing.T) {
	c := validMarketplaceConfig()
	c.Billing.AWSMarketplace.ConsoleBindURL = "https://jennah.example.com/billing/aws/complete"
	if _, err := c.ResolveMarketplaceParams(); err != nil {
		t.Fatalf("bind URL on publicBaseURL rejected: %v", err)
	}
}

// Billing configured with no auth block cannot validate the bind URL against
// anything, so it must fail rather than accept an unchecked redirect target.
func TestResolveMarketplaceParams_NoAuthBlock(t *testing.T) {
	c := validMarketplaceConfig()
	c.Auth = nil
	_, err := c.ResolveMarketplaceParams()
	if err == nil || !strings.Contains(err.Error(), "allowedAppOrigins") {
		t.Fatalf("err = %v, want the bind-URL origin check to fail with no auth block", err)
	}
}

// Every default must survive being written out explicitly, so an operator copying
// the documented values into config.yaml does not accidentally trip a bound check.
func TestResolveMarketplaceParams_ExplicitDefaultsAreValid(t *testing.T) {
	c := validMarketplaceConfig()
	mc := c.Billing.AWSMarketplace
	mc.Region = defaultMarketplaceRegion
	mc.PollWaitTime = defaultMarketplacePollWaitTime.String()
	mc.PollMaxMessages = defaultMarketplacePollMaxMessages
	mc.VisibilityTimeout = defaultMarketplaceVisibilityTimeout.String()
	mc.HandleTTL = defaultMarketplaceHandleTTL.String()
	mc.CancellationGrace = defaultMarketplaceCancellationGrace.String()
	mc.NearExpiryWindow = defaultMarketplaceNearExpiryWindow.String()
	mc.NearExpiryInterval = defaultMarketplaceNearExpiryInterval.String()
	mc.FullSweepInterval = defaultMarketplaceFullSweepInterval.String()
	mc.UnboundAlertAge = defaultMarketplaceUnboundAlertAge.String()
	mc.DeadLetterQueueURL = "https://sqs.us-east-1.amazonaws.com/123456789012/jennah-mp-dlq"

	p, err := c.ResolveMarketplaceParams()
	if err != nil {
		t.Fatalf("explicitly-written defaults rejected: %v", err)
	}
	if p.PollMaxMessages != defaultMarketplacePollMaxMessages {
		t.Errorf("PollMaxMessages = %d, want %d", p.PollMaxMessages, defaultMarketplacePollMaxMessages)
	}
	if p.FullSweepInterval != defaultMarketplaceFullSweepInterval {
		t.Errorf("FullSweepInterval = %v, want %v", p.FullSweepInterval, defaultMarketplaceFullSweepInterval)
	}
}
