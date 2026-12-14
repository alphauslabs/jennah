package subcmds

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// platformPlan is the trial case: a tier the platform assigned, nothing bought.
func platformPlan() *billingpb.GetBillingStateResponse {
	return &billingpb.GetBillingStateResponse{
		Tier:     "trial",
		Source:   billingpb.BillingSource_BILLING_SOURCE_PLATFORM,
		SourceId: "platform",
	}
}

// marketplacePlan holds TWO concurrent agreements, which is legitimate: a second
// team buying separately, or a channel offer alongside a direct one.
func marketplacePlan() *billingpb.GetBillingStateResponse {
	return &billingpb.GetBillingStateResponse{
		Tier:              "pro",
		Source:            billingpb.BillingSource_BILLING_SOURCE_AWS_MARKETPLACE,
		SourceId:          "aws-marketplace",
		ExternallyManaged: true,
		ManageUrl:         "https://aws.amazon.com/marketplace/library",
		Subscriptions: []*billingpb.BoundSubscription{
			{
				Source:         billingpb.BillingSource_BILLING_SOURCE_AWS_MARKETPLACE,
				SubscriptionId: "arn:aws:license-manager::1:license:l-aaa",
				AccountRef:     "111111111111",
				ProductRef:     "prod-a",
				Tier:           "pro",
				State:          billingpb.SubscriptionState_SUBSCRIPTION_STATE_ACTIVE,
				Quantity:       1,
				ExpiresAt:      timestamppb.New(time.Date(2026, 8, 30, 16, 52, 42, 0, time.UTC)),
			},
			{
				Source:         billingpb.BillingSource_BILLING_SOURCE_AWS_MARKETPLACE,
				SubscriptionId: "arn:aws:license-manager::1:license:l-bbb",
				AccountRef:     "222222222222",
				ProductRef:     "prod-b",
				Tier:           "starter",
				State:          billingpb.SubscriptionState_SUBSCRIPTION_STATE_NEEDS_ATTENTION,
				Quantity:       3,
			},
		},
	}
}

// overagePlan is the spec's billable case: Pro, default multiple, 700 of 550
// units used.
func overagePlan() *billingpb.GetBillingStateResponse {
	return &billingpb.GetBillingStateResponse{
		Tier:                    "pro",
		Source:                  billingpb.BillingSource_BILLING_SOURCE_AWS_MARKETPLACE,
		SourceId:                "aws-marketplace",
		ExternallyManaged:       true,
		ManageUrl:               "https://aws.amazon.com/marketplace/library",
		FormationUnitsAllowance: 550,
		FormationUnitsUsed:      700,
		FormationOverageUnits:   150,
		OverageMultiple:         2,
		OverageUnitBand:         992,
		OverageBillable:         true,
	}
}

// TestBillingUsageRowsAreAsPublished verifies the window's usage renders as the
// server reported it, that the overage rows follow the published band and
// billability rather than the tier name, and that nothing is derived.
func TestBillingUsageRowsAreAsPublished(t *testing.T) {
	overageRows := []string{"OVERAGE UNITS", "OVERAGE MULTIPLE", "OVERAGE BAND", "OVERAGE BILLED"}
	for _, tc := range []struct {
		name        string
		plan        *billingpb.GetBillingStateResponse
		want        []string
		wantOverage bool
	}{
		{
			name:        "billable in overage",
			plan:        overagePlan(),
			want:        []string{"550", "700", "150", "2x", "992 units", "yes"},
			wantOverage: true,
		},
		{
			name: "unbounded allowance",
			plan: &billingpb.GetBillingStateResponse{Tier: "enterprise", FormationUnitsAllowance: -1, FormationUnitsUsed: 12},
			want: []string{"unlimited", "12"},
		},
		{
			// A tier that offers overage by name, with no band and not billable:
			// the published values say no overage, so no rows.
			name: "no band, not billable, whatever the tier",
			plan: &billingpb.GetBillingStateResponse{Tier: "pro", FormationUnitsAllowance: 550, FormationUnitsUsed: 30},
			want: []string{"550", "30"},
		},
		{
			// A tier name the CLI has never heard of, with a band: the rows show.
			name:        "band on an unknown tier",
			plan:        &billingpb.GetBillingStateResponse{Tier: "galaxy", FormationUnitsAllowance: 10, OverageMultiple: 0.5, OverageUnitBand: 7},
			want:        []string{"0.5x", "7 units", "no"},
			wantOverage: true,
		},
		{
			// Billable with overage turned off: the band is 0 but the rows show,
			// so the caller sees that a multiple of 0 is what refuses them.
			name:        "billable, multiple 0",
			plan:        &billingpb.GetBillingStateResponse{Tier: "pro", FormationUnitsAllowance: 550, FormationUnitsUsed: 550, OverageBillable: true},
			want:        []string{"0x", "0 units", "yes"},
			wantOverage: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetPresentation(t)
			out := captureStdout(t, func() {
				if err := printBillingState(tc.plan); err != nil {
					t.Fatalf("printBillingState: %v", err)
				}
			})
			for _, w := range append([]string{"FORMATION ALLOWANCE", "FORMATION UNITS USED"}, tc.want...) {
				if !strings.Contains(out, w) {
					t.Errorf("output = %q, want it to mention %q", out, w)
				}
			}
			for _, row := range overageRows {
				if got := strings.Contains(out, row); got != tc.wantOverage {
					t.Errorf("row %s present = %v, want %v:\n%s", row, got, tc.wantOverage, out)
				}
			}
			if strings.Contains(out, "-1") {
				t.Errorf("an unbounded allowance printed as -1:\n%s", out)
			}
		})
	}
}

// TestBillingPlatformPlanStatesWhatIsAbsent verifies the trial case reads as a
// deliberate state rather than as an empty table, and that no manage URL is
// invented for a plan the platform owns.
func TestBillingPlatformPlanStatesWhatIsAbsent(t *testing.T) {
	resetPresentation(t)
	out := captureStdout(t, func() {
		if err := printBillingState(platformPlan()); err != nil {
			t.Fatalf("printBillingState: %v", err)
		}
	})

	for _, want := range []string{"trial", "platform", "No subscriptions are bound"} {
		if !strings.Contains(out, want) {
			t.Errorf("output = %q, want it to mention %q", out, want)
		}
	}
	if strings.Contains(out, "MANAGE AT") {
		t.Error("a platform-owned plan printed a manage URL; there is no elsewhere to manage it")
	}
	// A trial has no overage, so the overage note would describe ways out that
	// do not exist for it.
	if strings.Contains(out, "overage limit") {
		t.Errorf("a plan without overage printed the overage note:\n%s", out)
	}
	assertNothingDerived(t, out)
}

// TestBillingOverageNoteNamesTheWaysOut verifies a plan with overage tells a
// caller refused at the limit how the refusal ends, naming the command that
// raises it.
func TestBillingOverageNoteNamesTheWaysOut(t *testing.T) {
	resetPresentation(t)
	out := captureStdout(t, func() {
		if err := printBillingState(overagePlan()); err != nil {
			t.Fatalf("printBillingState: %v", err)
		}
	})
	for _, want := range []string{"window resets", "jnh billing set-overage-cap"} {
		if !strings.Contains(out, want) {
			t.Errorf("output = %q, want it to mention %q", out, want)
		}
	}
	assertNothingDerived(t, out)

	// A band on a plan NOT billed for overage (the tier offers it, the
	// subscription's product does not): refused at the allowance, so the note's
	// "raise the multiple" would be wrong advice.
	unbilled := overagePlan()
	unbilled.OverageBillable, unbilled.FormationOverageUnits = false, 0
	out = captureStdout(t, func() {
		if err := printBillingState(unbilled); err != nil {
			t.Fatalf("printBillingState: %v", err)
		}
	})
	if strings.Contains(out, "overage limit") {
		t.Errorf("an unbilled plan printed the overage-limit note:\n%s", out)
	}
	if !strings.Contains(out, "OVERAGE BILLED") {
		t.Errorf("an unbilled plan with a band dropped its overage rows:\n%s", out)
	}
}

// assertNothingDerived fails when output carries a value the billing state does
// not publish: a remaining count or a price.
func assertNothingDerived(t *testing.T, out string) {
	t.Helper()
	lower := strings.ToLower(out)
	for _, banned := range []string{"remaining", " left", "$", "usd", "jpy"} {
		if strings.Contains(lower, banned) {
			t.Errorf("output mentions %q, a value the billing state does not publish:\n%s", banned, out)
		}
	}
}

// TestBillingExternalPlanNamesOwnerAndEverySubscription verifies the externally
// managed case reports where the plan is managed, and lists every agreement
// rather than only the one that decided the tier.
func TestBillingExternalPlanNamesOwnerAndEverySubscription(t *testing.T) {
	resetPresentation(t)
	out := captureStdout(t, func() {
		if err := printBillingState(marketplacePlan()); err != nil {
			t.Fatalf("printBillingState: %v", err)
		}
	})

	for _, want := range []string{
		"aws-marketplace",
		"https://aws.amazon.com/marketplace/library",
		"l-aaa",
		"l-bbb",           // the non-tier-deciding agreement is listed too
		"needs attention", // the state renders readably, not as its enum name
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output = %q, want it to mention %q", out, want)
		}
	}
	// The identifier a support conversation turns on is printed whole: the tail
	// is what distinguishes one license from another.
	if !strings.Contains(out, "arn:aws:license-manager::1:license:l-aaa") {
		t.Error("the subscription identifier was truncated in the default rendering")
	}
}

// TestBillingSourceLabelFallsBackToRawId verifies a source this build predates is
// still nameable. Printing BILLING_SOURCE_UNSPECIFIED would say "nothing owns
// this" about a plan that is owned, which is why source_id is published at all.
func TestBillingSourceLabelFallsBackToRawId(t *testing.T) {
	unknown := billingpb.BillingSource(99)
	if got := billingSourceLabel(unknown, "stripe"); got != "stripe" {
		t.Errorf("label = %q, want the raw source id %q", got, "stripe")
	}
	if got := billingSourceLabel(billingpb.BillingSource_BILLING_SOURCE_AWS_MARKETPLACE, "aws-marketplace"); got != "aws-marketplace" {
		t.Errorf("label = %q, want the known enum's short name", got)
	}
	// Nothing to fall back to: still not the raw enum constant.
	if got := billingSourceLabel(billingpb.BillingSource_BILLING_SOURCE_UNSPECIFIED, ""); strings.Contains(got, "BILLING_SOURCE") {
		t.Errorf("label = %q, want no raw enum spelling", got)
	}
}

// TestBillingProjectionSpansSections verifies a projection is refused only when
// both vocabularies would print, matching what `agents memory query` does.
func TestBillingProjectionSpansSections(t *testing.T) {
	resetPresentation(t)

	pres = presentation{format: FormatTable, fields: []string{"tier"}}
	err := printBillingState(marketplacePlan())
	var refusal *cliError
	if !errors.As(err, &refusal) || refusal.Reason() != ReasonConflictingFlags {
		t.Fatalf("err = %v, want a %s refusal when both sections print", err, ReasonConflictingFlags)
	}

	// One vocabulary: the projection means exactly one thing, so it stands.
	pres = presentation{format: FormatTable, fields: []string{"tier"}}
	out := captureStdout(t, func() {
		if err := printBillingState(platformPlan()); err != nil {
			t.Fatalf("printBillingState with no subscriptions: %v", err)
		}
	})
	if !strings.Contains(out, "trial") {
		t.Errorf("output = %q, want the projected tier", out)
	}

	// The usage fields are plan columns, so they project like any other.
	pres = presentation{format: FormatTable, fields: []string{"formationUnitsUsed", "overageMultiple"}}
	out = captureStdout(t, func() {
		if err := printBillingState(overagePlan()); err != nil {
			t.Fatalf("printBillingState projecting usage: %v", err)
		}
	})
	for _, want := range []string{"700", "2x"} {
		if !strings.Contains(out, want) {
			t.Errorf("output = %q, want the projected %q", out, want)
		}
	}
	if strings.Contains(out, "TIER") || strings.Contains(out, "992") {
		t.Errorf("output = %q, want only the projected fields", out)
	}
}

// TestBillingNDJSONDoesNotRepeatSubscriptions verifies the plan record is emitted
// without the subscriptions that follow it. A stream is records, and nesting the
// next records inside the current one delivers each subscription twice.
func TestBillingNDJSONDoesNotRepeatSubscriptions(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatNDJSON}

	plan := marketplacePlan()
	plan.FormationUnitsUsed = 700
	plan.OverageUnitBand = 992
	out := captureStdout(t, func() {
		if err := printBillingState(plan); err != nil {
			t.Fatalf("printBillingState: %v", err)
		}
	})

	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d records, want 1 plan + 2 subscriptions:\n%s", len(lines), out)
	}
	if strings.Contains(lines[0], "l-aaa") {
		t.Errorf("the plan record carried its subscriptions:\n%s", lines[0])
	}
	for _, want := range []string{`"formationUnitsUsed":"700"`, `"overageUnitBand":"992"`} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("the plan record is missing %s:\n%s", want, lines[0])
		}
	}
	if !strings.Contains(lines[1], "l-aaa") || !strings.Contains(lines[2], "l-bbb") {
		t.Errorf("subscription records are missing or out of order:\n%s", out)
	}
	// Streaming must not have emptied the caller's response.
	if len(plan.GetSubscriptions()) != 2 {
		t.Error("printing mutated the response it was given")
	}
}

// TestBillingFailureExplainsAnUnconfiguredDeployment verifies the one refusal
// that describes the deployment rather than the call. The reason and origin stay
// the server's; only the advice is the CLI's.
func TestBillingFailureExplainsAnUnconfiguredDeployment(t *testing.T) {
	err := billingFailure(&apiError{status: http.StatusNotImplemented, message: "Billing is not configured on this deployment."})
	body := classify(err)

	if body.Reason != "UNIMPLEMENTED" {
		t.Errorf("reason = %q, want UNIMPLEMENTED", body.Reason)
	}
	if body.Origin != originServer {
		t.Errorf("origin = %q, want the rejection attributed to the server", body.Origin)
	}
	if !strings.Contains(body.Hint, "no billing integration configured") {
		t.Errorf("hint = %q, want it to name the deployment's configuration", body.Hint)
	}

	// Every other status keeps the hint it already had.
	unauth := billingFailure(&apiError{status: http.StatusUnauthorized, message: "no"})
	if h := classify(unauth).Hint; !strings.Contains(h, "jnh login") {
		t.Errorf("hint = %q, want the untouched 401 hint", h)
	}
}

// TestSetOverageCapRequestShape verifies the route, the method, and that the body
// decodes to the multiple, including 0, which protojson sends as an empty body.
func TestSetOverageCapRequestShape(t *testing.T) {
	for _, m := range []float64{4, 2.5, 0} {
		var gotMethod, gotPath string
		var got billingpb.SetFormationOverageCapRequest
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotMethod, gotPath = r.Method, r.URL.Path
			b, _ := io.ReadAll(r.Body)
			if err := protojson.Unmarshal(b, &got); err != nil {
				t.Errorf("body %q does not decode: %v", b, err)
			}
			_, _ = w.Write(b)
		}))

		var out billingpb.SetFormationOverageCapResponse
		in := &billingpb.SetFormationOverageCapRequest{OverageMultiple: m}
		if _, err := newClient(srv.URL).setFormationOverageCap(context.Background(), "at_test", in, &out); err != nil {
			t.Fatalf("setFormationOverageCap(%v): %v", m, err)
		}
		srv.Close()

		if gotMethod != http.MethodPut || gotPath != "/v1/billing/formation-overage-cap" {
			t.Errorf("request = %s %s, want PUT /v1/billing/formation-overage-cap", gotMethod, gotPath)
		}
		if got.GetOverageMultiple() != m {
			t.Errorf("server decoded %v, want %v", got.GetOverageMultiple(), m)
		}
	}
}

// TestBillingReadIsNotADryRunTarget verifies --dry-run does not suppress this
// command: it is a read, and a dry run that blocked reads would leave a caller
// unable to look at the plan while inspecting a script.
func TestBillingReadIsNotADryRunTarget(t *testing.T) {
	params.DryRun = true
	t.Cleanup(func() { params.DryRun = false })

	var served bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served = true
		if r.URL.Path != "/v1/billing" {
			t.Errorf("path = %q, want /v1/billing", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"tier":"trial"}`))
	}))
	defer srv.Close()

	var out billingpb.GetBillingStateResponse
	if _, err := newClient(srv.URL).getBillingState(context.Background(), "at_test", &out); err != nil {
		t.Fatalf("getBillingState: %v", err)
	}
	if !served {
		t.Error("--dry-run blocked a read")
	}
	if out.GetTier() != "trial" {
		t.Errorf("tier = %q, want the served response", out.GetTier())
	}
}

// capServer is a stand-in for the cap route that counts what reached it and
// answers with status and body, or echoes the request when body is empty.
type capServer struct {
	*httptest.Server
	hits   int
	bodies []string
}

func newCapServer(t *testing.T, status int, body string) *capServer {
	t.Helper()
	s := &capServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits++
		b, _ := io.ReadAll(r.Body)
		s.bodies = append(s.bodies, string(b))
		w.Header().Set("Content-Type", "application/json")
		if status != 0 {
			w.WriteHeader(status)
		}
		if body != "" {
			_, _ = io.WriteString(w, body)
			return
		}
		_, _ = w.Write(b)
	}))
	t.Cleanup(s.Close)
	return s
}

// runSetOverageCap runs `jnh billing set-overage-cap` as a signed-in user (a
// stored login, no API key) against endpoint, returning stdout, stderr and the
// error.
func runSetOverageCap(t *testing.T, endpoint string, args ...string) (string, string, error) {
	t.Helper()
	resetPresentation(t)
	t.Setenv("JENNAH_API_KEY", "")
	path := isolateCredentials(t)
	writeFixture(t, path, `{"endpoint":"`+endpoint+`","access_token":"at_test","refresh_token":"rt_test","token_type":"Bearer","expires_at":4102444800}`)

	var err error
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() {
			cmd := BillingCmd()
			cmd.SetArgs(append([]string{"set-overage-cap"}, args...))
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err = cmd.Execute()
		})
	})
	return stdout, stderr, err
}

// TestSetOverageCapRefusesBadInputLocally verifies a missing or non-numeric
// multiple sends nothing. A missing one matters most: the empty body it would
// send turns overage off.
func TestSetOverageCapRefusesBadInputLocally(t *testing.T) {
	for _, args := range [][]string{nil, {"four"}, {"NaN"}, {"Inf"}, {"2", "3"}} {
		srv := newCapServer(t, 0, "")
		if _, _, err := runSetOverageCap(t, srv.URL, args...); err == nil {
			t.Errorf("args %q: want a usage error", args)
		}
		if srv.hits != 0 {
			t.Errorf("args %q: %d request(s) sent, want none", args, srv.hits)
		}
	}
}

// TestSetOverageCapReceipts verifies the receipt reports the multiple as stored,
// and that 0 says overage is off rather than leaving "0" to be read as a default.
func TestSetOverageCapReceipts(t *testing.T) {
	for _, tc := range []struct {
		arg, want string
		off       bool
	}{
		{"4", "Overage multiple is now 4.", false},
		{"2.5", "Overage multiple is now 2.5.", false},
		{"0", "Overage multiple is now 0.", true},
	} {
		srv := newCapServer(t, 0, "")
		out, _, err := runSetOverageCap(t, srv.URL, tc.arg)
		if err != nil {
			t.Fatalf("set-overage-cap %s: %v", tc.arg, err)
		}
		if srv.hits != 1 {
			t.Fatalf("set-overage-cap %s: %d requests, want 1", tc.arg, srv.hits)
		}
		if !strings.Contains(out, tc.want) {
			t.Errorf("output = %q, want %q", out, tc.want)
		}
		if got := strings.Contains(out, "Overage is off"); got != tc.off {
			t.Errorf("set-overage-cap %s: off sentence present = %v, want %v", tc.arg, got, tc.off)
		}
	}
}

// TestSetOverageCapDryRunAtZero verifies a dry run sends nothing and states the
// multiple, since at 0 the printed body is empty.
func TestSetOverageCapDryRunAtZero(t *testing.T) {
	params.DryRun = true
	t.Cleanup(func() { params.DryRun = false })

	srv := newCapServer(t, 0, "")
	_, stderr, err := runSetOverageCap(t, srv.URL, "0")
	if err != nil && !errors.Is(err, ErrDryRun) {
		t.Fatalf("dry run: %v", err)
	}
	if srv.hits != 0 {
		t.Errorf("a dry run sent %d request(s)", srv.hits)
	}
	if !strings.Contains(stderr, "would set the overage multiple to 0") {
		t.Errorf("stderr = %q, want the multiple stated", stderr)
	}
}

// TestSetOverageCapRefusesAnAPIKeyLocally verifies a key is refused before any
// request, dry run included: whether the credential is a key is something the
// CLI knows, and no key can ever pass.
func TestSetOverageCapRefusesAnAPIKeyLocally(t *testing.T) {
	for _, dry := range []bool{false, true} {
		resetPresentation(t)
		srv := newCapServer(t, 0, "")
		params.APIKey, params.Endpoint, params.DryRun = "jennah_sk_test", srv.URL, dry
		t.Cleanup(func() { params.APIKey, params.Endpoint, params.DryRun = "", "", false })

		cmd := BillingCmd()
		cmd.SetArgs([]string{"set-overage-cap", "4"})
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err := cmd.Execute()

		var refusal *cliError
		if !errors.As(err, &refusal) || refusal.Reason() != ReasonManagementByKey {
			t.Fatalf("dry=%v: err = %v, want a %s refusal", dry, err, ReasonManagementByKey)
		}
		body := classify(err)
		if body.Origin != originClient || !strings.Contains(body.Hint, "jnh login") {
			t.Errorf("dry=%v: origin %q hint %q, want a client refusal pointing at jnh login", dry, body.Origin, body.Hint)
		}
		if srv.hits != 0 {
			t.Errorf("dry=%v: %d request(s) reached the server, want none", dry, srv.hits)
		}
	}
}

// TestSetOverageCapPassesServerRefusalsThrough verifies the platform's range and
// role refusals arrive with the server's reason, not as a CLI failure.
func TestSetOverageCapPassesServerRefusalsThrough(t *testing.T) {
	for _, tc := range []struct {
		name, arg string
		status    int
		body      string
		reason    string
	}{
		{"out of range", "12", http.StatusBadRequest,
			`{"code":3,"message":"The overage multiple must be between 0 and 10, in steps of 0.5."}`, "INVALID_ARGUMENT"},
		{"member", "4", http.StatusForbidden,
			`{"code":7,"message":"Only a root or administrator of the active enterprise can change the overage limit.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"ADMIN_REQUIRED","domain":"jennah.billing"}]}`, "ADMIN_REQUIRED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newCapServer(t, tc.status, tc.body)
			_, _, err := runSetOverageCap(t, srv.URL, tc.arg)
			if err == nil {
				t.Fatal("want the server's refusal")
			}
			body := classify(err)
			if body.Origin != originServer || body.Reason != tc.reason {
				t.Errorf("origin %q reason %q, want server / %s (err: %v)", body.Origin, body.Reason, tc.reason, err)
			}
		})
	}
}

// TestBillingShowsBundleGrants verifies a grant in effect prints one line with its
// last day, and that an enterprise without grants prints none
// (add-ripple-bundle-grant, task 4.3).
func TestBillingShowsBundleGrants(t *testing.T) {
	resetPresentation(t)
	plan := platformPlan()
	plan.Grants = []*billingpb.BundleGrant{{
		Grant: "managed-agents", Source: "ripple",
		EndsAt: timestamppb.New(time.Date(2027, 12, 1, 0, 0, 0, 0, time.UTC)),
	}}
	out := captureStdout(t, func() {
		if err := printBillingState(plan); err != nil {
			t.Fatalf("printBillingState: %v", err)
		}
	})
	want := "Managed agents are included with your Ripple contract until 2027-11-30."
	if strings.Count(out, want) != 1 {
		t.Errorf("output = %q, want one line %q", out, want)
	}

	out = captureStdout(t, func() {
		if err := printBillingState(platformPlan()); err != nil {
			t.Fatalf("printBillingState: %v", err)
		}
	})
	if strings.Contains(out, "included with") {
		t.Errorf("no grants, but a grant line printed:\n%s", out)
	}
}
