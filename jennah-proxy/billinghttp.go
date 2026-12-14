package main

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// marketplaceTokenField is the form field AWS Marketplace posts the buyer's
// browser with. It is fixed by AWS, not by us.
const marketplaceTokenField = "x-amzn-marketplace-token"

// Token sanity bounds, applied before any backend call. They are deliberately
// loose: the token is an opaque AWS value whose exact alphabet is not contractual,
// so this rejects obvious junk (empty, absurd, control characters) without
// guessing a format AWS may change. A real token that somehow fails these would
// be a bug in favour of the attacker's rate limit, not a rejected purchase — the
// buyer can re-enter from AWS and the agreement still arrives as an event.
const (
	minTokenLen = 16
	maxTokenLen = 8192
)

// billingHandlers serves the one hand-written billing route. Like authHandlers it
// holds no state and no secrets: the single stateful, credential-bearing step is
// a gRPC call to the backend. In particular it holds no AWS credentials and makes
// no AWS call — the edge must never be where marketplace credentials live.
type billingHandlers struct {
	client  billingpb.BillingServiceClient
	limiter *sourceLimiter
}

func newBillingHandlers(client billingpb.BillingServiceClient) *billingHandlers {
	return &billingHandlers{client: client, limiter: newSourceLimiter(registerRate, registerBurst)}
}

// awsRegister receives AWS Marketplace's browser POST and hands the buyer on to
// the console.
//
// It is unauthenticated by construction: AWS posts the buyer's browser
// cross-site, form-encoded, with no cookie and no bearer credential, and the
// buyer may have no jennah account at all. The request carries exactly one thing
// of value — the registration token — and the backend authenticates it by
// exchanging it with AWS.
//
// Everything expensive happens behind two cheap gates, because this is an
// unauthenticated path that causes an outbound AWS call: a per-source rate limit,
// and token sanity checks that run before the backend is touched at all.
func (h *billingHandlers) awsRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		// AWS always POSTs. A GET here is a buyer pasting the URL, a scanner, or a
		// bookmark; none of them should reach the backend.
		w.Header().Set("Allow", http.MethodPost)
		writeBillingError(w, http.StatusMethodNotAllowed, false)
		return
	}
	if !h.limiter.allow(sourceAddr(r), time.Now()) {
		glog.Warningf("billing register: rate limited source=%s", sourceAddr(r))
		writeBillingError(w, http.StatusTooManyRequests, true)
		return
	}
	if err := r.ParseForm(); err != nil {
		writeBillingError(w, http.StatusBadRequest, false)
		return
	}

	tok := strings.TrimSpace(r.PostFormValue(marketplaceTokenField))
	if !plausibleToken(tok) {
		// Rejected without an AWS call: an invalid token must cost us nothing but a
		// log line, or the endpoint becomes an amplifier into someone else's API.
		glog.Warningf("billing register: malformed token from source=%s (len=%d)", sourceAddr(r), len(tok))
		writeBillingError(w, http.StatusBadRequest, false)
		return
	}

	resp, err := h.client.ResolveMarketplaceRegistration(r.Context(),
		&billingpb.ResolveMarketplaceRegistrationRequest{RegistrationToken: tok})
	if err != nil {
		st, _ := status.FromError(err)
		// Retryable vs permanent decides what the buyer is told. On the retryable
		// side nothing was lost: no handle was minted, no partial subscription
		// written, and the agreement reaches us independently as an event — so
		// "try again" is honest rather than hopeful.
		retryable := st.Code() == codes.Unavailable || st.Code() == codes.DeadlineExceeded
		glog.Errorf("billing register: resolve failed (code=%s retryable=%v): %v", st.Code(), retryable, err)
		writeBillingError(w, runtimeHTTPStatus(st.Code().String()), retryable)
		return
	}
	if resp.GetRedirectUrl() == "" {
		glog.Errorf("billing register: backend returned no redirect URL")
		writeBillingError(w, http.StatusInternalServerError, true)
		return
	}
	http.Redirect(w, r, resp.GetRedirectUrl(), http.StatusFound)
}

// plausibleToken applies the pre-backend sanity checks. It does not attempt to
// validate the token's structure — only AWS can do that, and hardcoding an
// alphabet here would turn an AWS format change into a wall of rejected
// purchases.
func plausibleToken(tok string) bool {
	if len(tok) < minTokenLen || len(tok) > maxTokenLen {
		return false
	}
	for _, r := range tok {
		// Control characters and whitespace never appear in an opaque credential and
		// are a reliable sign of a probe or a mangled request.
		if r < 0x20 || r == 0x7f || r == ' ' {
			return false
		}
	}
	return true
}

// sourceAddr is the client address for rate limiting. Behind the GCP load
// balancer the leftmost X-Forwarded-For entry is the real client.
//
// It is spoofable by a determined attacker rotating the header, and that is
// accepted: this limit exists to cap accidental and unsophisticated abuse of an
// endpoint that makes an outbound AWS call, not to be a DoS defence. Real
// volumetric protection belongs at the load balancer.
func sourceAddr(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if first, _, ok := strings.Cut(xff, ","); ok {
			return strings.TrimSpace(first)
		}
		return strings.TrimSpace(xff)
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// Per-source budget for the registration endpoint. A real buyer registers once,
// maybe a handful of times if they retry, so this is generous for legitimate use
// and still bounds how fast one source can drive AWS calls.
const (
	registerRate  = time.Minute
	registerBurst = 10
)

// sourceLimiter is a fixed-window counter per source address.
//
// Per instance, not per deployment: the proxy runs behind a MIG, so the effective
// fleet-wide limit is burst × instances. That is fine for what this defends
// against and avoids putting shared state in a binary whose whole discipline is
// holding none.
type sourceLimiter struct {
	mu     sync.Mutex
	window time.Duration
	burst  int
	seen   map[string]*windowCount
}

type windowCount struct {
	start time.Time
	n     int
}

func newSourceLimiter(window time.Duration, burst int) *sourceLimiter {
	return &sourceLimiter{window: window, burst: burst, seen: map[string]*windowCount{}}
}

// allow reports whether a request from src is within budget at now, and records
// it. Expired entries are swept opportunistically so the map cannot grow without
// bound from one-shot sources — an unauthenticated endpoint is exactly where an
// unbounded per-source map becomes the vulnerability it was meant to prevent.
func (l *sourceLimiter) allow(src string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.seen) > 4096 {
		for k, v := range l.seen {
			if now.Sub(v.start) >= l.window {
				delete(l.seen, k)
			}
		}
	}
	c, ok := l.seen[src]
	if !ok || now.Sub(c.start) >= l.window {
		l.seen[src] = &windowCount{start: now, n: 1}
		return true
	}
	if c.n >= l.burst {
		return false
	}
	c.n++
	return true
}

// writeBillingError renders a plain page for a browser that arrived here from
// AWS. Nothing from the request is reflected into the response — no token, no
// query, no header — so there is no escaping question to get wrong on an
// unauthenticated, cross-site endpoint.
func writeBillingError(w http.ResponseWriter, code int, retryable bool) {
	body := billingErrorPermanent
	if retryable {
		body = billingErrorRetryable
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(body))
}

// The console's sign-in page and the support address, as shown on the pages
// below. These pages are what a buyer, or an AWS reviewer, sees when they open the
// fulfillment URL without a fresh token, so they must offer a way in and a way to
// get help (AWS's SaaS guidelines ask for both on the fulfillment page). The
// console origin is the one in config auth.allowedAppOrigins; the proxy does not
// read that config, so keep the two in step.
const (
	consoleSignInURL = "https://jennah-app.alphaus.cloud/"
	supportEmail     = "support@alphaus.cloud"
)

// billingErrorFooter is shared by both pages.
const billingErrorFooter = `<p>Already have an account? <a href="` + consoleSignInURL + `">Sign in to Jennah</a>.</p>
<p>Questions about your subscription or a refund? Email <a href="mailto:` + supportEmail + `">` + supportEmail + `</a>.</p>
`

const billingErrorRetryable = `<!doctype html>
<html><head><meta charset="utf-8"><title>Jennah — setup temporarily unavailable</title></head>
<body style="font-family:system-ui,sans-serif;max-width:34rem;margin:4rem auto;line-height:1.6">
<h1>We couldn't finish setting up your account just now</h1>
<p>This is a temporary problem on our side. <strong>Your subscription is not affected</strong> — you are
subscribed, and nothing has been lost.</p>
<p>Please return to AWS Marketplace and click <em>Set up your account</em> again in a few minutes.</p>
` + billingErrorFooter + `</body></html>
`

const billingErrorPermanent = `<!doctype html>
<html><head><meta charset="utf-8"><title>Jennah — registration link not valid</title></head>
<body style="font-family:system-ui,sans-serif;max-width:34rem;margin:4rem auto;line-height:1.6">
<h1>This registration link isn't valid</h1>
<p>Registration links from AWS Marketplace are short-lived and can only be used once.
<strong>Your subscription is not affected.</strong></p>
<p>Please return to AWS Marketplace and click <em>Set up your account</em> to get a fresh link.</p>
` + billingErrorFooter + `</body></html>
`
