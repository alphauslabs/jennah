package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeBillingClient records whether the backend was called, which is the point of
// several of these tests: the cheap gates must run BEFORE the backend, or an
// unauthenticated endpoint becomes an amplifier into AWS.
type fakeBillingClient struct {
	billingpb.BillingServiceClient
	calls    int
	lastTok  string
	redirect string
	err      error
}

func (f *fakeBillingClient) ResolveMarketplaceRegistration(ctx context.Context,
	in *billingpb.ResolveMarketplaceRegistrationRequest, _ ...grpc.CallOption) (*billingpb.ResolveMarketplaceRegistrationResponse, error) {
	f.calls++
	f.lastTok = in.GetRegistrationToken()
	if f.err != nil {
		return nil, f.err
	}
	return &billingpb.ResolveMarketplaceRegistrationResponse{RedirectUrl: f.redirect}, nil
}

const goodToken = "AQECAHhaLBLm2wV0h1Ffs5rSqTPYIcHJmXQfake0token0value"

func postRegister(t *testing.T, h *billingHandlers, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/billing/aws/register", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.RemoteAddr = "203.0.113.7:41234"
	w := httptest.NewRecorder()
	h.awsRegister(w, r)
	return w
}

// The happy path: AWS's cross-site form POST, no cookie, no credential, and the
// buyer leaves with a 302 into the console.
func TestAWSRegisterHappyPath(t *testing.T) {
	fake := &fakeBillingClient{redirect: "https://jennah-app.alphaus.cloud/billing/aws/complete?handle=jennah_mpr_abc"}
	h := newBillingHandlers(fake)

	w := postRegister(t, h, url.Values{marketplaceTokenField: {goodToken}})

	if w.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusFound)
	}
	loc := w.Header().Get("Location")
	if loc != fake.redirect {
		t.Errorf("Location = %q, want %q", loc, fake.redirect)
	}
	if !strings.HasPrefix(loc, "https://jennah-app.alphaus.cloud/") {
		t.Errorf("redirect must land on the console origin, got %q", loc)
	}
	if fake.calls != 1 {
		t.Errorf("backend called %d times, want 1", fake.calls)
	}
	if fake.lastTok != goodToken {
		t.Errorf("token forwarded as %q, want it verbatim", fake.lastTok)
	}
}

// No cookie, no Authorization header, and a cross-site Origin — exactly what AWS
// sends — must be processed normally.
func TestAWSRegisterNeedsNoSessionOrOrigin(t *testing.T) {
	fake := &fakeBillingClient{redirect: "https://jennah-app.alphaus.cloud/billing/aws/complete?handle=x"}
	h := newBillingHandlers(fake)

	r := httptest.NewRequest(http.MethodPost, "/billing/aws/register",
		strings.NewReader(url.Values{marketplaceTokenField: {goodToken}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "https://aws.amazon.com")
	r.RemoteAddr = "203.0.113.8:1234"
	w := httptest.NewRecorder()
	h.awsRegister(w, r)

	if w.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d — a cross-site form POST with no session must work", w.Code, http.StatusFound)
	}
	if len(r.Cookies()) != 0 {
		t.Fatal("test bug: the request should carry no cookies")
	}
}

// A malformed token must cost nothing but a log line. If the backend is reached,
// so is AWS, and the endpoint becomes an amplifier.
func TestAWSRegisterMalformedTokenNeverReachesBackend(t *testing.T) {
	tests := []struct {
		name string
		form url.Values
	}{
		{"missing field", url.Values{}},
		{"empty", url.Values{marketplaceTokenField: {""}}},
		{"whitespace only", url.Values{marketplaceTokenField: {"   "}}},
		{"too short", url.Values{marketplaceTokenField: {"abc"}}},
		{"too long", url.Values{marketplaceTokenField: {strings.Repeat("a", maxTokenLen+1)}}},
		{"embedded space", url.Values{marketplaceTokenField: {"aaaaaaaaaaaaaaaa bbbb"}}},
		{"control character", url.Values{marketplaceTokenField: {"aaaaaaaaaaaaaaaa\x00bbbb"}}},
		{"newline injection", url.Values{marketplaceTokenField: {"aaaaaaaaaaaaaaaa\nSet-Cookie: x=1"}}},
		{"wrong field name", url.Values{"token": {goodToken}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeBillingClient{redirect: "https://example.invalid/"}
			h := newBillingHandlers(fake)

			w := postRegister(t, h, tt.form)

			if w.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d", w.Code, http.StatusBadRequest)
			}
			if fake.calls != 0 {
				t.Errorf("backend was called %d times for a malformed token; it must be rejected first", fake.calls)
			}
		})
	}
}

// AWS always POSTs. A GET is a pasted URL or a scanner and must not reach the
// backend either.
func TestAWSRegisterRejectsNonPost(t *testing.T) {
	fake := &fakeBillingClient{}
	h := newBillingHandlers(fake)
	r := httptest.NewRequest(http.MethodGet, "/billing/aws/register?"+marketplaceTokenField+"="+goodToken, nil)
	w := httptest.NewRecorder()
	h.awsRegister(w, r)

	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want %d", w.Code, http.StatusMethodNotAllowed)
	}
	if fake.calls != 0 {
		t.Errorf("backend called %d times on a GET", fake.calls)
	}
}

// Every page a buyer can land on from the fulfillment URL offers a way to sign in
// and a support contact, including a direct visit with no token (a GET).
func TestAWSRegisterErrorPagesOfferSignInAndSupport(t *testing.T) {
	for name, body := range map[string]string{"permanent": billingErrorPermanent, "retryable": billingErrorRetryable} {
		for _, want := range []string{
			`href="https://jennah-app.alphaus.cloud/"`,
			`href="mailto:support@alphaus.cloud"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s page is missing %s", name, want)
			}
		}
		if !strings.HasSuffix(strings.TrimSpace(body), "</body></html>") {
			t.Errorf("%s page does not end with </body></html>", name)
		}
	}

	h := newBillingHandlers(nil)
	w := httptest.NewRecorder()
	h.awsRegister(w, httptest.NewRequest(http.MethodGet, "/billing/aws/register", nil))
	if !strings.Contains(w.Body.String(), "Sign in to Jennah") || !strings.Contains(w.Body.String(), supportEmail) {
		t.Errorf("a direct GET shows no sign-in link or support contact:\n%s", w.Body.String())
	}
}

// A retryable backend failure must tell the buyer their subscription is safe —
// it is, because no handle was minted and the agreement arrives as an event
// regardless. A permanent one must send them back to AWS for a fresh link.
func TestAWSRegisterDistinguishesRetryableFromPermanent(t *testing.T) {
	tests := []struct {
		name         string
		err          error
		wantStatus   int
		wantContains string
	}{{
		name:         "AWS unreachable is retryable",
		err:          status.Error(codes.Unavailable, "aws down"),
		wantStatus:   http.StatusInternalServerError,
		wantContains: "temporary problem",
	}, {
		name:         "invalid token is permanent",
		err:          status.Error(codes.InvalidArgument, "bad token"),
		wantStatus:   http.StatusBadRequest,
		wantContains: "isn't valid",
	}, {
		name:         "unconfigured product is permanent",
		err:          status.Error(codes.FailedPrecondition, "product not configured"),
		wantStatus:   http.StatusPreconditionFailed,
		wantContains: "isn't valid",
	}, {
		name:         "billing not configured on the backend",
		err:          status.Error(codes.Unimplemented, "not configured"),
		wantStatus:   http.StatusNotImplemented,
		wantContains: "isn't valid",
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newBillingHandlers(&fakeBillingClient{err: tt.err})
			w := postRegister(t, h, url.Values{marketplaceTokenField: {goodToken}})

			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}
			if !strings.Contains(w.Body.String(), tt.wantContains) {
				t.Errorf("body does not mention %q; got:\n%s", tt.wantContains, w.Body.String())
			}
			// Whatever went wrong, the buyer must be told their money is not at risk.
			if !strings.Contains(w.Body.String(), "subscription is not affected") &&
				!strings.Contains(w.Body.String(), "subscription is not affected.") {
				t.Errorf("error page does not reassure the buyer about their subscription:\n%s", w.Body.String())
			}
		})
	}
}

// The error pages reflect nothing from the request, so there is no escaping
// question to get wrong on an unauthenticated cross-site endpoint.
func TestAWSRegisterErrorPagesReflectNothing(t *testing.T) {
	marker := "aaaaaaaaaaaaaaaaXSSMARKERbbbb"
	h := newBillingHandlers(&fakeBillingClient{err: status.Error(codes.InvalidArgument, marker)})
	w := postRegister(t, h, url.Values{marketplaceTokenField: {marker}})

	if strings.Contains(w.Body.String(), marker) {
		t.Fatalf("the error page reflected request/backend content:\n%s", w.Body.String())
	}
}

func TestSourceLimiter(t *testing.T) {
	now := time.Now()
	l := newSourceLimiter(time.Minute, 3)

	for i := 0; i < 3; i++ {
		if !l.allow("1.2.3.4", now) {
			t.Fatalf("request %d within burst was limited", i+1)
		}
	}
	if l.allow("1.2.3.4", now) {
		t.Error("the 4th request in the window was allowed")
	}
	// A different source has its own budget.
	if !l.allow("5.6.7.8", now) {
		t.Error("a different source was limited by another's budget")
	}
	// The window rolls.
	if !l.allow("1.2.3.4", now.Add(time.Minute+time.Second)) {
		t.Error("the budget did not reset after the window elapsed")
	}
}

// Rate limiting must also happen before the backend call.
func TestAWSRegisterRateLimitPrecedesBackend(t *testing.T) {
	fake := &fakeBillingClient{redirect: "https://jennah-app.alphaus.cloud/x"}
	h := newBillingHandlers(fake)
	form := url.Values{marketplaceTokenField: {goodToken}}

	var limited bool
	for i := 0; i < registerBurst+5; i++ {
		if w := postRegister(t, h, form); w.Code == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("the source was never rate limited")
	}
	if fake.calls > registerBurst {
		t.Errorf("backend called %d times, want at most the burst of %d", fake.calls, registerBurst)
	}
}

// sourceAddr must read the real client from the load balancer's header, or every
// request would share one budget keyed on the LB.
func TestSourceAddr(t *testing.T) {
	tests := []struct{ name, xff, remote, want string }{
		{"no header", "", "203.0.113.9:1111", "203.0.113.9"},
		{"single entry", "198.51.100.4", "10.0.0.1:1111", "198.51.100.4"},
		{"client then proxies", "198.51.100.4, 10.0.0.2, 10.0.0.3", "10.0.0.1:1111", "198.51.100.4"},
		{"padded", "  198.51.100.4 , 10.0.0.2", "10.0.0.1:1111", "198.51.100.4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/billing/aws/register", nil)
			r.RemoteAddr = tt.remote
			if tt.xff != "" {
				r.Header.Set("X-Forwarded-For", tt.xff)
			}
			if got := sourceAddr(r); got != tt.want {
				t.Errorf("sourceAddr = %q, want %q", got, tt.want)
			}
		})
	}
}

// --- 7.5: the negatives ---

// There is no notification endpoint, and there must never be one: AWS delivers
// events to the seller's own EventBridge bus, which the backend polls off SQS.
// A route appearing here would mean someone reintroduced an inbound webhook —
// along with signature verification, a signing-certificate fetch (an SSRF
// primitive), and a subscription handshake that this design deleted outright.
func TestProxyServesNoNotificationRoute(t *testing.T) {
	gwHit := false
	gw := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gwHit = true
		w.WriteHeader(http.StatusNotImplemented)
	})
	mux := newMux(&authHandlers{}, newBillingHandlers(&fakeBillingClient{}), http.NotFoundHandler(), gw)

	for _, path := range []string{
		"/billing/aws/notify",
		"/billing/aws/notification",
		"/billing/notify",
		"/billing/aws/sns",
	} {
		gwHit = false
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		// Falling through to the gateway is the correct "no such hand-written route"
		// outcome; being handled here would not be.
		if !gwHit {
			t.Errorf("%s was handled by a hand-written proxy route; no notification endpoint may exist", path)
		}
	}
}

// The registration route is served unconditionally, and an unconfigured backend
// answers Unimplemented → 501 rather than the route vanishing.
//
// This is the case that used to 404. The edge and the backend are configured
// separately, so a route that only exists when someone remembers a flag turns a
// deployment mistake into "no such endpoint" — indistinguishable from a typo or a
// missing load-balancer rule, and discovered by a buyer mid-purchase.
func TestRegistrationRouteAlwaysServed(t *testing.T) {
	gwHit := false
	gw := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gwHit = true })
	fake := &fakeBillingClient{err: status.Error(codes.Unimplemented, "billing is not configured")}
	mux := newMux(&authHandlers{}, newBillingHandlers(fake), http.NotFoundHandler(), gw)

	r := httptest.NewRequest(http.MethodPost, "/billing/aws/register",
		strings.NewReader(url.Values{marketplaceTokenField: {goodToken}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.RemoteAddr = "203.0.113.11:5555"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)

	if gwHit {
		t.Fatal("the registration path fell through to the gateway; it must be a hand-written route")
	}
	if w.Code != http.StatusNotImplemented {
		t.Errorf("status = %d, want %d — an unconfigured backend must answer 501, not 404", w.Code, http.StatusNotImplemented)
	}
	if fake.calls != 1 {
		t.Errorf("backend called %d times, want 1", fake.calls)
	}
}

// The AWS SDK must never be linked into the edge binary. The proxy holds no AWS
// credentials and makes no AWS call by design; the failure this guards against is
// someone reaching for the adapter "just to validate the token first", which
// would put marketplace credentials in the internet-facing process.
func TestProxyLinksNoAWSSDK(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").CombinedOutput()
	if err != nil {
		t.Skipf("go list unavailable: %v", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		dep := strings.TrimSpace(line)
		if strings.Contains(dep, "aws-sdk-go") || strings.Contains(dep, "aws/smithy-go") {
			t.Errorf("jennah-proxy links %s; the edge must hold no AWS credentials and make no AWS call", dep)
		}
		// The adapter is the package that would drag the SDK in with it.
		if strings.HasSuffix(dep, "jennah/internal/awsmp") {
			t.Errorf("jennah-proxy imports internal/awsmp; AWS access belongs to the backend only")
		}
	}
}
