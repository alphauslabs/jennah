package subcmds

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
)

// BillingCmd reports the active enterprise's plan: what tier it is on, which
// source owns that tier, and every subscription bound to it.
//
// It reads the plan itself, and its one child sets the overage multiple. The plan
// operations that might sit beside them are deliberately never coming: binding a
// marketplace registration completes a browser redirect carrying a single-use
// handle (asking a person to paste a bearer capability into a shell, where it
// lands in history, is not an improvement), and the subscription bind/unbind/
// transfer surface is an operator action against the store rather than a tenant
// API. The overage multiple is not the plan: it is a spending limit the
// enterprise sets for itself.
//
// The window's formation usage is printed as the billing state publishes it and
// nothing more. No remaining count and no price: either would be a number the
// CLI invented for a value the platform enforces.
func BillingCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "billing",
		Short: "Show the active enterprise's plan, formation usage, and subscriptions",
		Long: `Show what plan the active enterprise is on, which source owns that plan, the
formation units it has used against its allowance, its overage settings, and
every subscription bound to it.

Formation units are counted per window: the calendar month (UTC) on a paid
plan, the day (UTC) on the free plan, and the whole trial on a trial. Usage is
reported as allowance and units used. No remaining count and no price is
printed. Run jnh usage for a breakdown of formations and tokens.

On a plan billed for overage, formations past the allowance continue into an
overage band of OVERAGE MULTIPLE times the plan's monthly fee, in units, and
are refused once the band is used. A root or administrator can change the
multiple with jnh billing set-overage-cap.

A plan owned by an external billing source cannot be changed here, or anywhere
else in the app; the command prints the URL where it is managed instead.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out billingpb.GetBillingStateResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.getBillingState(ctx, tok, &out)
			}); err != nil {
				return billingFailure(err)
			}
			return printBillingState(&out)
		},
	}
	cmd.AddCommand(billingSetOverageCapCmd())
	return cmd
}

// billingSetOverageCapCmd sets the active enterprise's overage multiple.
//
// The multiple is a required positional with no default and no flag form. The
// request field has no presence, so an empty body sets 0 and turns overage off: a
// command that could run without the value would do exactly that by accident.
// The range (0 to 10 in steps of 0.5) is the server's to check, so there is one
// copy of the rule; the CLI only refuses what is not a number at all.
func billingSetOverageCapCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "set-overage-cap <multiple>",
		Short: "Set how far formations may run past the allowance, in months of the plan's fee",
		Long: `Set the active enterprise's overage multiple.

On a plan billed for overage, formations past the allowance continue into an
overage band worth <multiple> months of the plan's fee, in units, and are
refused once the band is used. 0 turns overage off: formations are refused at
the allowance. The multiple is from 0 to 10, in steps of 0.5, and the default
is 2.

The change applies to the next formation. Lowering the multiple below what the
window has already used refuses the next formation; it does not reverse overage
already used. The multiple can be set on a plan not billed for overage, where
it has no effect until the plan is.

Only a root or administrator of the active enterprise can change it, signed in
with jnh login. No API key can, including one created by an administrator.
Run jnh billing to see the multiple and the band it gives.`,
		Example: `  jnh billing set-overage-cap 4
  jnh billing set-overage-cap 0      # overage off
  jnh billing set-overage-cap 2.5 --dry-run`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := parseOverageMultiple(args[0])
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseOverageCapByKey(creds); err != nil {
				return err
			}
			// The generic dry run prints the body, and at 0 the body is {}: protojson
			// omits a zero scalar. Stated on stderr for every dry run, so a caller
			// turning overage off sees what they asked for, and -o json stays clean.
			if params.DryRun {
				fmt.Fprintf(stderr, "would set the overage multiple to %s\n", formatMultiple(m))
			}
			var out billingpb.SetFormationOverageCapResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.setFormationOverageCap(ctx, tok, &billingpb.SetFormationOverageCapRequest{OverageMultiple: m}, &out)
			}); err != nil {
				return billingFailure(err)
			}
			return printReceipt(&out, func() {
				fmt.Fprintf(stdout, "Overage multiple is now %s.\n", formatMultiple(out.GetOverageMultiple()))
				if out.GetOverageMultiple() == 0 {
					fmt.Fprintln(stdout, "Overage is off: formations are refused once the allowance is used.")
				}
				note("run `jnh billing` to see the overage band this gives.")
			})
		},
	}
}

// parseOverageMultiple accepts any finite number. NaN and the infinities parse
// but are not numbers a caller means, so they are refused here rather than sent.
func parseOverageMultiple(s string) (float64, error) {
	m, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(m) || math.IsInf(m, 0) {
		return 0, fmt.Errorf("%q is not a number; the overage multiple is from 0 to 10, in steps of 0.5", s)
	}
	return m, nil
}

// refuseOverageCapByKey refuses an API key before anything is sent.
//
// Like refuseManagementByKey, and for the same reason: no key can ever pass, so
// the server's refusal would only cost a round trip. Its own sentence, because
// the cap is not a permission at all, let alone a management-class one: the
// server checks the signed-in user's live role and refuses every key first,
// since a key's identity is its creator's user id and an administrator's key
// would otherwise pass as the administrator.
func refuseOverageCapByKey(creds *Credentials) error {
	if creds == nil || !creds.viaAPIKey {
		return nil
	}
	return refuse(ReasonManagementByKey,
		"cannot change the overage multiple while authenticated with an API key: "+
			"no API key can change it, including one created by an administrator").
		withHint("sign in with `jnh login`, then retry without --api-key/$JENNAH_API_KEY")
}

// printBillingState renders the plan and, beneath it, the subscriptions behind
// it.
//
// The plan is a record (one row of unrelated fields, as `whoami` is) and the
// subscriptions are a table, so the two print through different machinery. json
// prints the response verbatim, because the response IS the document. A
// projection is refused when both sections would print: they publish different
// field names, so one selection cannot mean the same thing in both. With no
// subscriptions there is one vocabulary, and a projection over the plan stands.
func printBillingState(out *billingpb.GetBillingStateResponse) error {
	subs := out.GetSubscriptions()

	if pres.format == FormatJSON && !pres.projecting() {
		return printProto(out)
	}
	if pres.projecting() && len(subs) > 0 {
		return refuseMultiSectionProjection()
	}
	if pres.format == FormatNDJSON {
		if pres.projecting() {
			return refuseMultiSectionProjection()
		}
		// The plan record is emitted WITHOUT its subscriptions, which follow as
		// records of their own. A stream is records, and a record that nested the
		// next records inside itself would deliver each subscription twice, once
		// where a reader is looking for it and once where they are not.
		plan, ok := proto.Clone(out).(*billingpb.GetBillingStateResponse)
		if !ok {
			plan = out
		}
		plan.Subscriptions = nil
		if err := streamTagged("plan", []*billingpb.GetBillingStateResponse{plan}); err != nil {
			return err
		}
		return streamTagged("subscription", subs)
	}

	if err := printRecord(planView, out, out); err != nil {
		return err
	}
	// A projection reaching here has no subscriptions to print (refused above
	// otherwise), so the plan record is its whole answer. Running the selection
	// through the subscription view as well would refuse every plan field that
	// view happens not to share.
	if pres.projecting() {
		return nil
	}
	sectionBreak()
	if err := printListing(subscriptionView, subs, out, listNotes{
		empty: "No subscriptions are bound to this enterprise (the plan is platform-assigned).",
	}); err != nil {
		return err
	}
	// Bundle grants in effect (add-ripple-bundle-grant): what a contract made
	// outside Jennah includes. Prose like the notes, so an enterprise with none
	// prints nothing here; the structured formats carry them in the response.
	if gs := out.GetGrants(); len(gs) > 0 && !pres.format.machine() {
		sectionBreak()
		for _, g := range gs {
			note(bundleGrantLine(g))
		}
	}
	// Said where a caller who came here after a FORMATION_OVERAGE_LIMIT refusal
	// will read it: the two ways that refusal ends. Only on a plan BILLED for
	// overage, the only plan that refusal reaches: an unbilled one is refused at
	// the allowance, where raising the multiple changes nothing, even though its
	// tier still publishes a band.
	if out.GetOverageBillable() {
		note("\nformations refused at the overage limit resume when the window resets, or when a root or administrator raises the multiple with `jnh billing set-overage-cap`.")
	}
	return nil
}

// planView is the plan itself: what tier, owned by whom, and where it is managed.
var planView = view[*billingpb.GetBillingStateResponse]{
	id: "tier",
	cols: []column[*billingpb.GetBillingStateResponse]{
		{name: "tier", header: "TIER", value: func(r *billingpb.GetBillingStateResponse) string {
			return dashIfEmpty(r.GetTier())
		}},
		{name: "source", header: "SOURCE", value: func(r *billingpb.GetBillingStateResponse) string {
			return billingSourceLabel(r.GetSource(), r.GetSourceId())
		}},
		{name: "externallyManaged", header: "EXTERNALLY MANAGED", value: func(r *billingpb.GetBillingStateResponse) string {
			return yesNo(r.GetExternallyManaged())
		}},
		// Empty for a platform-owned plan, and omitted rather than dashed: there
		// is no elsewhere to manage a plan the platform owns.
		{name: "manageUrl", header: "MANAGE AT", omitEmpty: true, value: func(r *billingpb.GetBillingStateResponse) string {
			return r.GetManageUrl()
		}},
		// The window's formation usage, printed as published. There is deliberately
		// no remaining count: the server publishes none, and a subtraction here would
		// be a second source for a number the platform enforces.
		{name: "formationUnitsAllowance", header: "FORMATION ALLOWANCE", value: func(r *billingpb.GetBillingStateResponse) string {
			if r.GetFormationUnitsAllowance() < 0 {
				return "unlimited"
			}
			return strconv.FormatInt(r.GetFormationUnitsAllowance(), 10)
		}},
		{name: "formationUnitsUsed", header: "FORMATION UNITS USED", value: func(r *billingpb.GetBillingStateResponse) string {
			return strconv.FormatInt(r.GetFormationUnitsUsed(), 10)
		}},
		// Formations sent to the enterprise's own model, failed ones included. They
		// consume no units, so they are not in the row above; omitted for an
		// enterprise that has none.
		{name: "byoFormations", header: "SENT TO OWN MODEL", omitEmpty: true, value: func(r *billingpb.GetBillingStateResponse) string {
			if r.GetByoFormations() == 0 {
				return ""
			}
			return strconv.FormatInt(r.GetByoFormations(), 10)
		}},
		{name: "formationOverageUnits", header: "OVERAGE UNITS", omitEmpty: true, value: func(r *billingpb.GetBillingStateResponse) string {
			if !offersOverage(r) {
				return ""
			}
			return strconv.FormatInt(r.GetFormationOverageUnits(), 10)
		}},
		{name: "overageMultiple", header: "OVERAGE MULTIPLE", omitEmpty: true, value: func(r *billingpb.GetBillingStateResponse) string {
			if !offersOverage(r) {
				return ""
			}
			return formatMultiple(r.GetOverageMultiple()) + "x"
		}},
		{name: "overageUnitBand", header: "OVERAGE BAND", omitEmpty: true, value: func(r *billingpb.GetBillingStateResponse) string {
			if !offersOverage(r) {
				return ""
			}
			return strconv.FormatInt(r.GetOverageUnitBand(), 10) + " units"
		}},
		{name: "overageBillable", header: "OVERAGE BILLED", omitEmpty: true, value: func(r *billingpb.GetBillingStateResponse) string {
			if !offersOverage(r) {
				return ""
			}
			return yesNo(r.GetOverageBillable())
		}},
	},
}

// offersOverage reports whether the overage rows mean anything for this plan.
//
// Decided from published values only. The console mirrors the server's list of
// tiers that offer overage; the CLI does not, because the band is documented as 0
// on a tier with no overage, which is the same signal without a second copy of
// the tier gate to drift. Billed-but-zero-band (a multiple of 0) still shows the
// rows, so a caller can see that overage is billable and turned off.
func offersOverage(r *billingpb.GetBillingStateResponse) bool {
	return r.GetOverageUnitBand() > 0 || r.GetOverageBillable()
}

// formatMultiple prints a multiple in its shortest exact form: 2, 2.5, 0.
func formatMultiple(m float64) string {
	return strconv.FormatFloat(m, 'f', -1, 64)
}

// subscriptionView lists what is behind the plan. The three identifier columns
// lead because they are what a support conversation is verified against: the
// agreement, the buyer's account, and the product it was resolved under.
var subscriptionView = view[*billingpb.BoundSubscription]{
	id: "subscriptionId",
	cols: []column[*billingpb.BoundSubscription]{
		// Printed WHOLE, unlike every other free-length cell in the CLI. This one
		// is a license ARN whose identifying half is its tail, so the usual
		// end-truncation would cut off exactly the part a support conversation
		// turns on, and leave the value reachable only through -o json.
		{name: "subscriptionId", header: "SUBSCRIPTION", value: func(s *billingpb.BoundSubscription) string {
			return dashIfEmpty(s.GetSubscriptionId())
		}},
		{name: "accountRef", header: "ACCOUNT", value: func(s *billingpb.BoundSubscription) string {
			return dashIfEmpty(s.GetAccountRef())
		}},
		{name: "productRef", header: "PRODUCT", value: func(s *billingpb.BoundSubscription) string {
			return dashIfEmpty(s.GetProductRef())
		}},
		{name: "tier", header: "TIER", value: func(s *billingpb.BoundSubscription) string {
			return dashIfEmpty(s.GetTier())
		}},
		{name: "state", header: "STATE", value: func(s *billingpb.BoundSubscription) string {
			return subscriptionStateLabel(s.GetState())
		}},
		{name: "quantity", header: "QUANTITY", value: func(s *billingpb.BoundSubscription) string {
			return strconv.FormatInt(s.GetQuantity(), 10)
		}},
		{name: "expiresAt", header: "EXPIRES", value: func(s *billingpb.BoundSubscription) string {
			return formatTimestamp(s.GetExpiresAt())
		}},
	},
}

// billingSourceLabel names the source that owns the tier.
//
// The enum is preferred and the RAW stored id is the fallback, which is what
// source_id is published for: a deployment newer than this binary can own a plan
// through a source whose enum value this build has never heard of, and printing
// BILLING_SOURCE_UNSPECIFIED at a caller would say "nothing owns this" about a
// plan that is owned. Never used to decide whether the plan is externally
// managed: the server computes that, precisely so it stays right for a source the
// client does not know.
func billingSourceLabel(s billingpb.BillingSource, rawID string) string {
	switch s {
	case billingpb.BillingSource_BILLING_SOURCE_PLATFORM:
		return "platform"
	case billingpb.BillingSource_BILLING_SOURCE_OPERATOR:
		return "operator"
	case billingpb.BillingSource_BILLING_SOURCE_AWS_MARKETPLACE:
		return "aws-marketplace"
	}
	if rawID != "" {
		return rawID
	}
	return dashIfEmpty(strings.ToLower(strings.TrimPrefix(s.String(), "BILLING_SOURCE_")))
}

// subscriptionStateLabel renders a subscription's state, passing an unrecognized
// value through as its enum name so a state this build predates is still shown.
func subscriptionStateLabel(s billingpb.SubscriptionState) string {
	name := strings.TrimPrefix(s.String(), "SUBSCRIPTION_STATE_")
	if name == "" || name == "UNSPECIFIED" {
		return "-"
	}
	return strings.ToLower(strings.ReplaceAll(name, "_", " "))
}

// billingFailure explains the one refusal that describes the DEPLOYMENT rather
// than the call.
//
// A billing integration is enabled only by its own configuration block, and every
// billing RPC reports unimplemented without it. That arrives as the CLI's ordinary
// unimplemented failure, which is already distinguishable by reason and exit code;
// what it lacks is a sentence saying the condition is a configuration choice, so a
// caller reading it cold does not suspect the CLI or an outage.
func billingFailure(err error) error {
	var ae *apiError
	if errors.As(err, &ae) && ae.status == http.StatusNotImplemented {
		ae.withHint("this deployment has no billing integration configured, so there is no plan to report")
	}
	return err
}

// bundleGrantLine says what a grant includes and its last day. The grant ends at
// the start of ends_at (exclusive), so the last covered day is the one before.
func bundleGrantLine(g *billingpb.BundleGrant) string {
	what := g.GetGrant()
	if what == "managed-agents" {
		what = "Managed agents"
	}
	from := g.GetSource()
	if from == "ripple" {
		from = "Ripple"
	}
	line := fmt.Sprintf("%s are included with your %s contract", what, from)
	if g.GetEndsAt() != nil {
		line += " until " + g.GetEndsAt().AsTime().Add(-time.Nanosecond).UTC().Format("2006-01-02")
	}
	return line + "."
}
