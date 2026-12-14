package subcmds

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alphauslabs/jennah-sdk-go/credentials"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The two repeatable flags that look symmetrical on the command line are not
// symmetrical on the wire, and the request builder is where that lives: an
// absent scope list means "apply the member data-plane default", an absent
// selector list means "reach nothing". Both are asserted together because it is
// the CONTRAST that is load-bearing.
func TestCreateRequestScopeAndSelectorDefaults(t *testing.T) {
	now := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)

	bare, err := buildCreateAPIKeyRequest("ci", nil, nil, nil, nil, "", "", now)
	if err != nil {
		t.Fatalf("buildCreateAPIKeyRequest: %v", err)
	}
	if bare.GetScopes() != nil {
		t.Errorf("scopes = %v with no --scopes, want absent so the server applies its default bundle", bare.GetScopes())
	}
	if bare.GetAgentSelectors() != nil || bare.GetDatasetSelectors() != nil || bare.GetSubjectSelectors() != nil {
		t.Errorf("selectors = %v/%v/%v with no --agents/--datasets/--subjects, want absent (the server reads that as reaching nothing)",
			bare.GetAgentSelectors(), bare.GetDatasetSelectors(), bare.GetSubjectSelectors())
	}
	if bare.GetLabel() != "ci" {
		t.Errorf("label = %q, want ci", bare.GetLabel())
	}
	if bare.GetExpiresAt() != nil {
		t.Errorf("expires_at = %v with neither expiry flag, want absent (never expires)", bare.GetExpiresAt())
	}

	full, err := buildCreateAPIKeyRequest("", []string{"agent.memory:read"}, []string{"support.*"}, []string{"acme.prod"}, []string{"acme.user.*"}, "", "", now)
	if err != nil {
		t.Fatalf("buildCreateAPIKeyRequest: %v", err)
	}
	if got := full.GetScopes(); len(got) != 1 || got[0] != "agent.memory:read" {
		t.Errorf("scopes = %v, want the one requested", got)
	}
	if got := full.GetAgentSelectors(); len(got) != 1 || got[0] != "support.*" {
		t.Errorf("agent_selectors = %v, want the one requested", got)
	}
	if got := full.GetDatasetSelectors(); len(got) != 1 || got[0] != "acme.prod" {
		t.Errorf("dataset_selectors = %v, want the one requested", got)
	}
	if got := full.GetSubjectSelectors(); len(got) != 1 || got[0] != "acme.user.*" {
		t.Errorf("subject_selectors = %v, want the one requested", got)
	}
}

// The two expiry flags name the same instant two ways, so they must produce the
// same message and must not be combinable.
func TestCreateRequestExpiry(t *testing.T) {
	now := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	want := now.Add(24 * time.Hour)

	rel, err := buildCreateAPIKeyRequest("", nil, nil, nil, nil, "24h", "", now)
	if err != nil {
		t.Fatalf("--expires-in: %v", err)
	}
	abs, err := buildCreateAPIKeyRequest("", nil, nil, nil, nil, "", want.Format(time.RFC3339), now)
	if err != nil {
		t.Fatalf("--expires-at: %v", err)
	}
	if !rel.GetExpiresAt().AsTime().Equal(want) || !abs.GetExpiresAt().AsTime().Equal(want) {
		t.Errorf("expires_at = %v (relative) and %v (absolute), want both %v",
			rel.GetExpiresAt().AsTime(), abs.GetExpiresAt().AsTime(), want)
	}

	cases := []struct {
		name      string
		expiresIn string
		expiresAt string
		want      string
	}{
		{"both flags", "1h", want.Format(time.RFC3339), "not both"},
		{"negative duration", "-1h", "", "must be positive"},
		{"zero duration", "0h", "", "must be positive"},
		{"negative calendar unit", "-5d", "", "must be positive"},
		{"unit with no number", "d", "", "whole number"},
		{"unparseable duration", "soon", "", "not a duration"},
		{"unparseable instant", "", "next tuesday", "not a date or instant"},
		{"instant in the past", "", now.Add(-time.Minute).Format(time.RFC3339), "in the past"},
		{"bare date in the past", "", "2020-01-01", "in the past"},
	}
	for _, c := range cases {
		_, err := buildCreateAPIKeyRequest("", nil, nil, nil, nil, c.expiresIn, c.expiresAt, now)
		if err == nil {
			t.Errorf("%s was accepted; want it refused locally", c.name)
			continue
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s error = %q, want it to mention %q", c.name, err, c.want)
		}
	}
}

// RFC3339 is not a thing people type. --expires-in takes calendar units that
// time.ParseDuration has never had (it stops at hours, so "three months" would be
// 2160h), and they mean what a calendar means rather than a fixed multiple of 24h.
func TestParseExpiresInAcceptsCalendarUnits(t *testing.T) {
	// Deliberately spans a leap day: 2028 has a February 29th, so a "1y" that
	// were really 365 days would land a day early.
	now := time.Date(2027, 3, 1, 9, 30, 0, 0, time.UTC)
	cases := []struct {
		in   string
		want time.Time
	}{
		{"90d", time.Date(2027, 5, 30, 9, 30, 0, 0, time.UTC)},
		{"6w", time.Date(2027, 4, 12, 9, 30, 0, 0, time.UTC)},
		{"1y", time.Date(2028, 3, 1, 9, 30, 0, 0, time.UTC)},
		{"12h", time.Date(2027, 3, 1, 21, 30, 0, 0, time.UTC)},
		{"90m", time.Date(2027, 3, 1, 11, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		got, err := parseExpiresIn(c.in, now)
		if err != nil {
			t.Errorf("parseExpiresIn(%q) = error %v", c.in, err)
			continue
		}
		if !got.Equal(c.want) {
			t.Errorf("parseExpiresIn(%q) = %s, want %s", c.in, got.Format(time.RFC3339), c.want.Format(time.RFC3339))
		}
	}
}

// A bare date must resolve to the END of that day. Resolving it to 00:00 would
// kill the key at the start of a day the caller plainly expected it to survive,
// which is a silent off-by-one-day rather than a visible error.
func TestParseExpiresAtSpellings(t *testing.T) {
	// A fixed non-UTC zone, so "local" being honored is actually observable.
	tokyo := time.FixedZone("JST", 9*3600)
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, tokyo)

	endOfJan31 := time.Date(2027, 1, 31, 23, 59, 59, int(time.Second-time.Nanosecond), tokyo)
	cases := []struct {
		in   string
		want time.Time
	}{
		{"2027-01-31", endOfJan31},
		{"2027-01-31 09:00", time.Date(2027, 1, 31, 9, 0, 0, 0, tokyo)},
		{"2027-01-31 09:00:30", time.Date(2027, 1, 31, 9, 0, 30, 0, tokyo)},
		{"2027-01-31T09:00", time.Date(2027, 1, 31, 9, 0, 0, 0, tokyo)},
		{"2027-01-31T09:00:30", time.Date(2027, 1, 31, 9, 0, 30, 0, tokyo)},
		// An explicit offset wins over the local zone.
		{"2027-01-31T09:00:00Z", time.Date(2027, 1, 31, 9, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		got, err := parseExpiresAt(c.in, now)
		if err != nil {
			t.Errorf("parseExpiresAt(%q) = error %v", c.in, err)
			continue
		}
		if !got.Equal(c.want) {
			t.Errorf("parseExpiresAt(%q) = %s, want %s", c.in, got.Format(time.RFC3339Nano), c.want.Format(time.RFC3339Nano))
		}
	}

	// The end-of-day resolution must land INSIDE the named day, in the caller's
	// zone. This is the assertion that catches a 00:00 regression.
	got, err := parseExpiresAt("2027-01-31", now)
	if err != nil {
		t.Fatalf("parseExpiresAt: %v", err)
	}
	if d := got.In(tokyo).Day(); d != 31 {
		t.Errorf("a bare date resolved into day %d, want it to stay inside the 31st", d)
	}
	if !got.After(time.Date(2027, 1, 31, 12, 0, 0, 0, tokyo)) {
		t.Errorf("a bare date resolved to %s, want the END of that day, not its start", got.Format(time.RFC3339))
	}
}

// Minting and revoking are management-class, and a management-class permission
// can never appear in ANY key's scope: no widening of this key or any other
// makes the call succeed. Reading is data-class, so a key may legitimately hold
// it and must NOT be refused.
func TestManagementRefusedForKeySessionsOnly(t *testing.T) {
	viaKey := &Credentials{viaAPIKey: true}
	viaLogin := &Credentials{}

	for _, action := range []string{"mint an API key", "revoke an API key"} {
		err := refuseManagementByKey(viaKey, action)
		if err == nil {
			t.Fatalf("%s with an API key was allowed; want it refused before any request", action)
		}
		// The message must not read as a permission a wider scope would fix, and
		// the way out travels as the hint, which is printed for a reader and
		// carried as a field for a program.
		if !strings.Contains(err.Error(), "management-class") {
			t.Errorf("%s error = %q, want the structural reason", action, err)
		}
		body := classify(err)
		if body.Reason != ReasonManagementByKey {
			t.Errorf("%s reason = %q, want %q", action, body.Reason, ReasonManagementByKey)
		}
		if !strings.Contains(body.Hint, "jnh login") {
			t.Errorf("%s hint = %q, want the way out", action, body.Hint)
		}
		if err := refuseManagementByKey(viaLogin, action); err != nil {
			t.Errorf("%s with a login session was refused: %v", action, err)
		}
	}
}

// Revocation wins over expiry when both apply: expiry is a deadline that passed,
// revocation is something someone did, and the second is the fact worth
// reporting after an incident.
func TestKeyStatus(t *testing.T) {
	now := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	past := timestamppb.New(now.Add(-time.Hour))
	future := timestamppb.New(now.Add(time.Hour))

	cases := []struct {
		name string
		key  *authpb.ApiKey
		want string
	}{
		{"no expiry, not revoked", &authpb.ApiKey{}, keyStatusActive},
		{"expiry in the future", &authpb.ApiKey{ExpiresAt: future}, keyStatusActive},
		{"expiry in the past", &authpb.ApiKey{ExpiresAt: past}, keyStatusExpired},
		{"revoked", &authpb.ApiKey{RevokedAt: past}, keyStatusRevoked},
		{"revoked and expired", &authpb.ApiKey{RevokedAt: past, ExpiresAt: past}, keyStatusRevoked},
		{"expiring exactly now", &authpb.ApiKey{ExpiresAt: timestamppb.New(now)}, keyStatusExpired},
	}
	for _, c := range cases {
		if got := keyStatus(c.key, now); got != c.want {
			t.Errorf("%s: keyStatus = %q, want %q", c.name, got, c.want)
		}
	}
}

// --active filters on the same labelling the table shows, so what is hidden is
// exactly what is marked revoked or expired.
func TestFilterActiveKeys(t *testing.T) {
	now := time.Date(2026, 8, 16, 12, 0, 0, 0, time.UTC)
	past := timestamppb.New(now.Add(-time.Hour))
	keys := []*authpb.ApiKey{
		{KeyId: "live"},
		{KeyId: "dead", RevokedAt: past},
		{KeyId: "stale", ExpiresAt: past},
	}
	got := filterActiveKeys(keys, now)
	if len(got) != 1 || got[0].GetKeyId() != "live" {
		t.Errorf("filterActiveKeys kept %v, want only the active key", keyIDs(got))
	}
}

// A blank reach column must never be rendered as an assertion that the key
// reaches nothing: the response omits a namespace's selectors when the caller
// lacks its read permission, and a repeated field carries no presence, so the
// two cases are identical on the wire.
func TestSelectorCellDoesNotAssertEmptiness(t *testing.T) {
	if got := selectorCell(nil); got != "-" {
		t.Errorf("selectorCell(nil) = %q, want %q (ambiguous, not an assertion)", got, "-")
	}
	if got := selectorCell([]string{"support.*", "finance.*"}); got != "support.*,finance.*" {
		t.Errorf("selectorCell = %q, want both selectors in request order", got)
	}
	// An empty scope list means the member default bundle, which IS an answer,
	// unlike a blank selector list. The two blanks must not read alike.
	if got := scopeCell(nil); got == "-" {
		t.Errorf("scopeCell(nil) = %q, want the member-default answer rather than the ambiguous dash", got)
	}
}

// A narrowly scoped key shows what it can do; a broad one shows how broad it is.
// The cutoff exists because the member data-plane bundle is nineteen
// permissions, and joining those into a table cell makes the whole listing
// unreadable at any terminal width.
func TestScopeCellSummarizesLongLists(t *testing.T) {
	short := []string{"datastore.data:read", "datastore.data:write"}
	if got := scopeCell(short); got != "datastore.data:read,datastore.data:write" {
		t.Errorf("scopeCell(2 scopes) = %q, want them spelled out", got)
	}
	long := make([]string, scopeCellMax+1)
	for i := range long {
		long[i] = fmt.Sprintf("ns.res%d:read", i)
	}
	want := fmt.Sprintf("%d permissions", len(long))
	if got := scopeCell(long); got != want {
		t.Errorf("scopeCell(%d scopes) = %q, want %q", len(long), got, want)
	}
}

// The listing walks to exhaustion. Today's backend returns everything in one
// page with an always-empty token, so the loop is exercised here against a
// server that DOES page: the failure being guarded against is a client that
// silently truncates on the day that changes.
func TestWalkAPIKeysFollowsPagesToExhaustion(t *testing.T) {
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/apikeys" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		requests = append(requests, r.URL.RawQuery)
		switch r.URL.Query().Get("pageToken") {
		case "":
			fmt.Fprint(w, `{"keys":[{"key_id":"k1"}],"next_page_token":"p2"}`)
		case "p2":
			// A page that merely ended still carries a token; only an empty one
			// proves exhaustion.
			fmt.Fprint(w, `{"keys":[{"key_id":"k2"}],"next_page_token":""}`)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	keys, err := walkAPIKeys(context.Background(), newClient(srv.URL), testSession(srv.URL), 100)
	if err != nil {
		t.Fatalf("walkAPIKeys: %v", err)
	}
	if got := keyIDs(keys); len(got) != 2 || got[0] != "k1" || got[1] != "k2" {
		t.Errorf("walked keys = %v, want both pages in order", got)
	}
	if len(requests) != 2 {
		t.Fatalf("requests = %v, want two (the first page and the continuation)", requests)
	}
	if !strings.Contains(requests[0], "pageSize=100") {
		t.Errorf("first request = %q, want it to carry the page size", requests[0])
	}
	if !strings.Contains(requests[1], "pageToken=p2") {
		t.Errorf("second request = %q, want it to carry the continuation token", requests[1])
	}
}

// Revoking an already-revoked key would silently move its RevokedAt, losing the
// instant that matters. The guard catches it before the request, and the
// lookup's whole purpose is that a caller confirms an identity rather than a
// UUID, so an unknown id stops too.
func TestConfirmKeyRevokeRefusesBeforeAnyRequest(t *testing.T) {
	var revokes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ":revoke") {
			revokes++
			fmt.Fprint(w, `{}`)
			return
		}
		fmt.Fprint(w, `{"keys":[{"key_id":"dead","label":"old-ci","revoked_at":"2026-08-01T00:00:00Z"}]}`)
	}))
	defer srv.Close()

	cl, creds := newClient(srv.URL), testSession(srv.URL)
	err := confirmKeyRevoke(context.Background(), cl, creds, "dead")
	if err == nil || !strings.Contains(err.Error(), "already revoked") {
		t.Errorf("revoking an already-revoked key: err = %v, want a refusal naming it", err)
	}
	err = confirmKeyRevoke(context.Background(), cl, creds, "never-existed")
	if err == nil || !strings.Contains(err.Error(), "no API key with id") {
		t.Errorf("revoking an unknown id: err = %v, want a refusal naming it", err)
	}
	if revokes != 0 {
		t.Errorf("revoke requests = %d, want 0: both refusals are local", revokes)
	}
}

// The per-command --json is gone: -o json is the only spelling. The removal has
// to fail loudly, because the alternative is a caller's script silently getting
// a table where it asked for a document.
func TestPerCommandJSONFlagIsGone(t *testing.T) {
	cmd := keyListCmd()
	cmd.SetArgs([]string{"--json"})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err := cmd.Execute()
	if err == nil {
		t.Fatal("--json was accepted; want it gone")
	}
	if !strings.Contains(err.Error(), "unknown flag") {
		t.Errorf("error = %q, want an unrecognised-flag failure", err)
	}
}

// --details is a table layout, so a structured format (which already carries
// every field it spells out) and a projection (which asks for fewer) both have
// to discard one of the two. Serving one and dropping the other is how a script
// ends up parsing a table. The refusal is asserted through the command itself,
// since the conflict lives in its RunE rather than in a helper.
func TestListRefusesConflictingRenderings(t *testing.T) {
	resetPresentation(t)
	for _, p := range []presentation{
		{format: FormatJSON},
		{format: FormatNDJSON},
		{format: FormatName},
		{format: FormatTable, fields: []string{"keyId"}},
	} {
		pres = p
		cmd := keyListCmd()
		cmd.SetArgs([]string{"--details"})
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err := cmd.Execute()
		if err == nil {
			t.Fatalf("%+v with --details was accepted; want it refused rather than one silently winning", p)
		}
		var ce *cliError
		if !errors.As(err, &ce) || ce.Reason() != ReasonConflictingFlags {
			t.Errorf("error = %v, want a %s refusal", err, ReasonConflictingFlags)
		}
	}
}

// A scope the catalog does not contain, and one no key could ever hold, are
// different failures and must read differently: the first is a typo, the second
// is impossible whoever asks. Every offending value is reported at once, because
// a caller fixing a command line wants the whole list.
func TestValidateScopes(t *testing.T) {
	catalog := []*authpb.Permission{
		{Id: "agent.memory:read"},
		{Id: "agent.memory:write"},
		{Id: "iam.members:manage", Management: true},
	}
	cases := []struct {
		name   string
		scopes []string
		want   []string // substrings the error must carry; nil means accept
	}{
		{"all known and data-class", []string{"agent.memory:read", "agent.memory:write"}, nil},
		{"none requested", nil, nil},
		{"typo", []string{"agent.memory:raed"}, []string{"unknown permission", "agent.memory:raed", "jnh keys permissions"}},
		{"management-class", []string{"iam.members:manage"}, []string{"management-class", "never grantable"}},
		{"both kinds at once", []string{"nope", "iam.members:manage"}, []string{"nope", "iam.members:manage"}},
		{"every bad value reported", []string{"nope1", "nope2"}, []string{"nope1", "nope2"}},
	}
	for _, c := range cases {
		err := validateScopes(c.scopes, catalog)
		if c.want == nil {
			if err != nil {
				t.Errorf("%s: rejected with %v, want it accepted", c.name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: accepted, want it refused locally", c.name)
			continue
		}
		for _, want := range c.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error = %q, want it to mention %q", c.name, err, want)
			}
		}
	}
}

// A backend that returns an empty catalog must not make every scoped mint
// impossible: no catalog and an empty one are the same absence of information.
func TestValidateScopesWithoutACatalogAcceptsEverything(t *testing.T) {
	for _, catalog := range [][]*authpb.Permission{nil, {}} {
		if err := validateScopes([]string{"anything.at:all"}, catalog); err != nil {
			t.Errorf("validateScopes with an empty catalog = %v, want it to pass everything", err)
		}
	}
}

// Reading the catalog is entitlement-gated behind custom roles; minting a scoped
// key is not. So a tenant may legitimately be able to mint a key they cannot
// validate locally, and a client that refused would withhold an operation the
// platform permits. The check is skipped, loudly, and the mint proceeds.
func TestScopeCheckSkippedWhenTheCatalogIsUnreadable(t *testing.T) {
	var catalogCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/permissions" {
			catalogCalls++
			w.WriteHeader(http.StatusBadRequest) // the shape the entitlements gate returns
			fmt.Fprint(w, `{"message":"capability not available on this tier"}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	stderr := captureStderr(t, func() {
		if err := checkScopesAgainstCatalog(context.Background(), newClient(srv.URL), testSession(srv.URL),
			[]string{"agent.memory:read"}); err != nil {
			t.Fatalf("checkScopesAgainstCatalog = %v, want the mint to proceed", err)
		}
	})
	if catalogCalls != 1 {
		t.Errorf("catalog reads = %d, want exactly 1", catalogCalls)
	}
	if !strings.Contains(stderr, "could not read the permission catalog") {
		t.Errorf("stderr = %q, want the skipped check reported rather than silent", stderr)
	}
}

// The default bundle names nothing to check, so an unscoped mint must not spend a
// request on the catalog at all.
func TestScopeCheckSkipsTheRequestWhenNoScopeIsNamed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request to %s: an unscoped mint has nothing to validate", r.URL.Path)
	}))
	defer srv.Close()
	if err := checkScopesAgainstCatalog(context.Background(), newClient(srv.URL), testSession(srv.URL), nil); err != nil {
		t.Fatalf("checkScopesAgainstCatalog with no scopes = %v", err)
	}
}

// The warning is the only thing standing between a caller and a lost key, so it
// must actually print. The empty-secret branch matters too: it is what
// `jnh datasets create` WITHOUT --with-key relies on to print nothing at all.
func TestPrintOneTimeKey(t *testing.T) {
	out := captureStdout(t, func() { printOneTimeKey("key-123", "jennah_sk_abc") })
	for _, want := range []string{"key-123", "jennah_sk_abc", "shown exactly once", "cannot be retrieved again", "JENNAH_API_KEY"} {
		if !strings.Contains(out, want) {
			t.Errorf("printOneTimeKey output = %q, want it to carry %q", out, want)
		}
	}
	if silent := captureStdout(t, func() { printOneTimeKey("key-123", "") }); silent != "" {
		t.Errorf("printOneTimeKey with no secret printed %q, want nothing: there is no secret to warn about", silent)
	}
}

// captureStderr is captureStdout's counterpart (that one lives in memory_test.go).
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stderr = w
	fn()
	w.Close()
	os.Stderr = orig
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read captured stderr: %v", err)
	}
	return string(b)
}

// testSession is a login-backed session pointed at a test server. It is NOT an
// API-key session: those are refused before any request for the management
// commands.
func testSession(endpoint string) *Credentials {
	return &Credentials{Session: credentials.Session{
		Endpoint:    endpoint,
		AccessToken: "at_test",
		TokenType:   "Bearer",
	}}
}

func keyIDs(keys []*authpb.ApiKey) []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k.GetKeyId())
	}
	return out
}
