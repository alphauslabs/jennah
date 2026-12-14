package subcmds

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// apiKeyListPageSize is the page size a `list` walk asks for when the caller
// names none. Today's backend ignores it and returns every key in one page; the
// walk is written for the day it does not.
const apiKeyListPageSize = 100

// KeysCmd is the parent for API-key lifecycle commands (create/list/revoke),
// mapping to the AuthService REST surface under /v1/apikeys.
//
// A key is an enterprise-scoped service principal, peer to an agent workspace
// and a dataset rather than a property of the logged-in user, so this is a
// top-level command rather than a branch of `jnh whoami`. A key minted by a root
// user outlives that user's membership; filing it under the account would say
// otherwise.
func KeysCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "keys",
		Short: "Manage enterprise API keys",
		Long: `Mint, list, and revoke API keys for your active enterprise.

An API key is a long-lived credential for non-interactive callers: CI jobs,
containers, and agent runtimes that have no browser to sign in with. Its
permissions (scopes) and its reach (selectors) are fixed when it is created and
cannot be changed afterwards; to change either, revoke the key and mint a new
one.

Minting and revoking are management-class operations, so they need an
interactive login (` + "`jnh login`" + `): no API key can ever mint or revoke a key.`,
		Example: `  # Mint a key that reaches one dataset, capturing the whole response
  jnh keys create --label ci --datasets analytics.* -o json > key.json

  # What exists, and what each key can reach
  jnh keys list
  jnh keys list --details

  # Only the active keys' ids
  jnh keys list --active -o name

  # Kill one (prompts unless --yes)
  jnh keys revoke <key-id>`,
	}
	cmd.AddCommand(keyCreateCmd(), keyListCmd(), keyRevokeCmd(), keyPermissionsCmd())
	return cmd
}

// keyPermissionsCmd lists the permission catalog a --scopes may name.
//
// It is the companion to `create --scopes`, the same way `jnh agents regions` is
// the companion to `agents create --region`: a flag whose legal values the client
// cannot otherwise discover needs somewhere to learn them, or the only way to
// find a scope id is to read the docs in a browser.
func keyPermissionsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "permissions",
		Short: "List the permissions a key's --scopes may name",
		Long: `List the RBAC permission catalog: every id that may appear in a role or,
where the catalog allows it, in an API key's --scopes.

Management-class permissions are marked. They gate administrative operations and
can NEVER appear in a key's scope, no matter who mints it, so they are listed
here for completeness rather than as something to pass to ` + "`jnh keys create`" + `.

The catalog is fixed platform metadata, not anything about you: it describes what
is grantable, not what you hold. Run ` + "`jnh whoami`" + ` for the latter.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out authpb.ListPermissionsResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.listPermissions(ctx, tok, &out)
			}); err != nil {
				return err
			}
			return printListing(permissionView, out.GetPermissions(), &out,
				listNotes{empty: "The permission catalog came back empty."})
		},
	}
	return cmd
}

// permissionView presents the RBAC catalog. The class is computed rather than
// carried: the message has a boolean, and "management (never in a key scope)" is
// the fact a caller reading this list needs.
var permissionView = view[*authpb.Permission]{
	id: "id",
	cols: []column[*authpb.Permission]{
		{name: "id", header: "PERMISSION", value: func(p *authpb.Permission) string { return p.GetId() }},
		{name: "class", header: "CLASS", value: func(p *authpb.Permission) string {
			if p.GetManagement() {
				return "management (never in a key scope)"
			}
			return "data"
		}},
		{name: "group", header: "GROUP", value: func(p *authpb.Permission) string { return dashIfEmpty(p.GetGroup()) }},
	},
}

func keyCreateCmd() *cobra.Command {
	var label, expiresIn, expiresAt string
	var scopes, agents, datasets, subjects []string
	cmd := &cobra.Command{
		Use:   "create --label <label>",
		Short: "Mint an API key and print its one-time secret",
		Long: `Mint an API key for your active enterprise.

The secret is returned exactly once, at creation, and is not stored anywhere
retrievable. A run whose output is lost has destroyed the key, and the answer is
to revoke it and mint another.

Scopes and selectors default in OPPOSITE directions, which is the one thing to
know before running this:

  --scopes    omitted, the key gets the member-equivalent data-plane permissions
  --agents    omitted, the key reaches NO agent
  --datasets  omitted, the key reaches NO dataset
  --subjects  omitted, the key reaches NO subject scope

So a key minted with no selectors authenticates successfully and is refused by
everything. Name the agents, datasets and subject scopes it should reach.

A selector is an exact id (support.tier1.bot-01), a prefix glob (support.*), or
* for every one of them. You can never grant more reach than you hold yourself,
and a key never inherits its creator's reach.

The three namespaces are INDEPENDENT: reach is contained by your own reach in the
SAME namespace, and each needs that namespace's own access:manage. Blanket agent
reach funds no subject selector at all.

Expiry is optional and takes either form:

  --expires-in 90d          also 12h, 6w, 1y, or any Go duration
  --expires-at 2027-01-31   a bare date means the END of that day, local time
  --expires-at "2027-01-31 09:00"

The resolved instant is printed back after minting, so an input you spelled one
way and meant another is visible immediately.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// The secret is shown exactly once and is unrecoverable afterwards, so
			// a projection that selected fields other than it would destroy the
			// point of the command. Refused before the mint, not after: refusing
			// after would have already burned the key. The structured formats are
			// fine, because the secret is IN the response.
			if pres.projecting() {
				return refuse(ReasonConflictingFlags,
					"%s cannot be used when minting a key: its secret is shown exactly once and would be dropped",
					projectionFlag()).withHint("use -o json to capture the whole response, secret included")
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "mint an API key"); err != nil {
				return err
			}
			in, err := buildCreateAPIKeyRequest(label, scopes, agents, datasets, subjects, expiresIn, expiresAt, time.Now())
			if err != nil {
				return err
			}
			if err := checkScopesAgainstCatalog(ctx, cl, creds, in.GetScopes()); err != nil {
				return err
			}
			var out authpb.CreateApiKeyResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.createApiKey(ctx, tok, in, &out)
			}); err != nil {
				return err
			}
			if pres.format.structured() {
				// The raw response carries the secret, and a caller who asked for
				// machine-readable output is not served by warning text mixed into
				// it. Same choice `jnh datasets create --with-key -o json` makes.
				return printProto(&out)
			}
			printOneTimeKey(out.GetKey().GetKeyId(), out.GetSecret())
			printKeyReach(in)
			return nil
		},
	}
	cmd.Flags().StringVar(&label, "label", "", "human-readable label for the key (recommended: it is how you will recognize it later)")
	cmd.Flags().StringSliceVar(&scopes, "scopes", nil, "permissions the key carries (comma-separated or repeated); defaults to the member data-plane set when empty")
	cmd.Flags().StringSliceVar(&agents, "agents", nil, "agent selectors the key may reach (comma-separated or repeated); EMPTY MEANS NO AGENT")
	cmd.Flags().StringSliceVar(&datasets, "datasets", nil, "dataset selectors the key may reach (comma-separated or repeated); EMPTY MEANS NO DATASET")
	cmd.Flags().StringSliceVar(&subjects, "subjects", nil, "subject-scope selectors the key may reach (comma-separated or repeated); EMPTY MEANS NO SUBJECT SCOPE")
	cmd.Flags().StringVar(&expiresIn, "expires-in", "", "expire the key this long from now: 90d, 6w, 1y, 12h, or any Go duration; never expires when unset")
	cmd.Flags().StringVar(&expiresAt, "expires-at", "", "expire the key at a date or instant: 2027-01-31 (end of that day), \"2027-01-31 09:00\", or RFC3339; never expires when unset")
	return cmd
}

// buildCreateAPIKeyRequest assembles the mint request from the flags, refusing
// locally what the API would refuse anyway. now is passed in so the past-expiry
// check is testable.
//
// The two selector fields are left unset when empty and the scope field is
// OMITTED when empty, which look like the same thing in Go and are not the same
// thing on the wire: an absent scope list means "apply the member data-plane
// default" and an absent selector list means "reach nothing". Both are the
// backend's documented reading of an absent field, so neither needs an explicit
// empty list, and protojson could not send one anyway.
func buildCreateAPIKeyRequest(label string, scopes, agents, datasets, subjects []string, expiresIn, expiresAt string, now time.Time) (*authpb.CreateApiKeyRequest, error) {
	in := &authpb.CreateApiKeyRequest{
		Label:            label,
		Scopes:           nonEmpty(scopes),
		AgentSelectors:   nonEmpty(agents),
		DatasetSelectors: nonEmpty(datasets),
		SubjectSelectors: nonEmpty(subjects),
	}
	expiresIn, expiresAt = strings.TrimSpace(expiresIn), strings.TrimSpace(expiresAt)
	var (
		expiry time.Time
		err    error
	)
	switch {
	case expiresIn != "" && expiresAt != "":
		return nil, refuse(ReasonConflictingFlags, "pass either --expires-in or --expires-at, not both")
	case expiresIn != "":
		expiry, err = parseExpiresIn(expiresIn, now)
	case expiresAt != "":
		expiry, err = parseExpiresAt(expiresAt, now)
	default:
		return in, nil // no expiry: the key lives until it is revoked
	}
	if err != nil {
		return nil, err
	}
	if !expiry.After(now) {
		return nil, fmt.Errorf("that expiry is in the past (%s); a key that expires on creation is never usable",
			expiry.Format(expiryDisplayLayout))
	}
	in.ExpiresAt = timestamppb.New(expiry)
	return in, nil
}

// expiryDisplayLayout renders a resolved expiry back to the caller. It carries
// the offset, because the whole point of echoing the instant is that a caller who
// typed a bare date can see which day it actually lands on and in whose clock.
const expiryDisplayLayout = "2006-01-02 15:04:05 MST"

// calendarUnits are the --expires-in suffixes time.ParseDuration does not have.
// It stops at hours, so the natural way to say "three months" is 2160h, which is
// exactly the arithmetic a person should not be doing on a command line.
//
// They are applied with AddDate rather than as fixed multiples of 24h, so they
// mean what a calendar means: "1y" is the same date next year across a leap day,
// and "30d" is the same wall-clock time thirty days later across a DST change.
var calendarUnits = map[byte]struct{ years, months, days int }{
	'd': {days: 1},
	'w': {days: 7},
	'y': {years: 1},
}

// parseExpiresIn resolves a relative expiry. It accepts a Go duration (12h, 45m)
// and additionally a whole number of calendar days, weeks, or years (90d, 6w, 1y).
func parseExpiresIn(s string, now time.Time) (time.Time, error) {
	if s == "" {
		return time.Time{}, errors.New("--expires-in was given no value")
	}
	if unit, ok := calendarUnits[s[len(s)-1]]; ok {
		n, err := strconv.Atoi(s[:len(s)-1])
		if err != nil {
			return time.Time{}, fmt.Errorf("--expires-in %q: %c must be preceded by a whole number, as in 90%c", s, s[len(s)-1], s[len(s)-1])
		}
		if n <= 0 {
			return time.Time{}, fmt.Errorf("--expires-in must be positive, got %q", s)
		}
		return now.AddDate(unit.years*n, unit.months*n, unit.days*n), nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return time.Time{}, fmt.Errorf("--expires-in %q is not a duration: use 90d, 6w, 1y, 12h, or a Go duration like 90m", s)
	}
	if d <= 0 {
		return time.Time{}, fmt.Errorf("--expires-in must be positive, got %q", s)
	}
	return now.Add(d), nil
}

// instantLayouts are the absolute spellings the CLI accepts wherever a flag
// takes a point in time, tried most-specific first. A layout without an offset
// is read in the caller's local zone, which is the one they were thinking in
// when they typed it.
//
// One table, so the CLI has ONE date vocabulary: a spelling that works for an
// expiry works for a validity boundary. Only what a BARE DATE means differs, and
// that is the caller's decision to make per flag, not the parser's (see
// dayResolution).
var instantLayouts = []struct {
	layout string
	zoned  bool // the layout carries its own UTC offset
	day    bool // a bare date, which names a day rather than an instant
}{
	{layout: time.RFC3339, zoned: true},
	{layout: "2006-01-02T15:04:05"},
	{layout: "2006-01-02T15:04"},
	{layout: "2006-01-02 15:04:05"},
	{layout: "2006-01-02 15:04"},
	{layout: "2006-01-02", day: true},
}

// dayResolution says which instant of a bare date the flag means. The two
// readings are a day apart and both are right somewhere, so the caller picks:
//
//   - endOfDay for a CEILING. "Expires 2027-01-31" means the key works on the
//     31st; resolving it to 00:00 would kill the key at the start of a day the
//     caller plainly expected it to survive.
//   - startOfDay for a BOUNDARY. "Valid from 2026-08-01" means the fact held on
//     the 1st; resolving it to the day's last instant would leave the fact it
//     replaced standing for a day it did not hold, and a time-travel read would
//     faithfully report that.
type dayResolution int

const (
	startOfDay dayResolution = iota
	endOfDay
)

// parseInstant resolves an absolute instant from any of the accepted spellings,
// resolving a bare date as `bare` says. The caller echoes what it resolved to,
// so an input spelled one way and meant another is visible immediately.
func parseInstant(s string, now time.Time, bare dayResolution) (time.Time, bool) {
	for _, l := range instantLayouts {
		var (
			t   time.Time
			err error
		)
		if l.zoned {
			t, err = time.Parse(l.layout, s)
		} else {
			t, err = time.ParseInLocation(l.layout, s, now.Location())
		}
		if err != nil {
			continue
		}
		if l.day && bare == endOfDay {
			// The last instant of that calendar day, via AddDate so a DST
			// transition inside the day does not shift it.
			t = t.AddDate(0, 0, 1).Add(-time.Nanosecond)
		}
		return t, true
	}
	return time.Time{}, false
}

// parseExpiresAt resolves an absolute expiry, reading a bare date as the END of
// that day.
func parseExpiresAt(s string, now time.Time) (time.Time, error) {
	t, ok := parseInstant(s, now, endOfDay)
	if !ok {
		return time.Time{}, fmt.Errorf("--expires-at %q is not a date or instant: use 2027-01-31, \"2027-01-31 09:00\", "+
			"2027-01-31T09:00:00, or RFC3339 (2027-01-31T09:00:00Z). A bare date means the end of that day", s)
	}
	return t, nil
}

// parseBoundary resolves the instant a validity window opens or closes, reading
// a bare date as the START of that day. flag names the flag it came from, so the
// refusal reads as the caller's own input rather than as a proto field.
func parseBoundary(flag, s string, now time.Time) (*timestamppb.Timestamp, error) {
	t, ok := parseInstant(s, now, startOfDay)
	if !ok {
		return nil, fmt.Errorf("%s %q is not a date or instant: use 2026-08-01, \"2026-08-01 09:00\", "+
			"2026-08-01T09:00:00, or RFC3339 (2026-08-01T09:00:00Z). A bare date means the START of that day", flag, s)
	}
	return timestamppb.New(t), nil
}

// checkScopesAgainstCatalog refuses a --scopes the catalog does not contain, or
// one no key could ever hold, before the mint request goes out. It is the same
// courtesy `jnh datasets query` extends to an unknown column: catch it locally
// and say what the legal values are, rather than round-tripping a typo.
//
// It DEGRADES rather than blocks when the catalog cannot be read, and that is not
// timidity. /v1/permissions is entitlement-gated behind the custom-roles
// capability while CreateApiKey is not, so a tier that may legitimately mint a
// scoped key may be unable to read the catalog at all. Hard-failing here would
// make the CLI refuse a mint the platform allows, on the strength of a discovery
// call that was never required. The skip is announced on stderr so it is never
// silent, and the server still validates authoritatively either way.
func checkScopesAgainstCatalog(ctx context.Context, cl *apiClient, creds *Credentials, scopes []string) error {
	if len(scopes) == 0 {
		return nil // the default bundle names nothing to check
	}
	var cat authpb.ListPermissionsResponse
	if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
		return cl.listPermissions(ctx, tok, &cat)
	}); err != nil {
		fmt.Fprintf(stderr, "note: could not read the permission catalog to check --scopes locally (%v);\n"+
			"      sending the request anyway, the platform validates it authoritatively.\n", err)
		return nil
	}
	return validateScopes(scopes, cat.GetPermissions())
}

// validateScopes checks requested scopes against the catalog. It reports every
// bad scope in one error rather than the first: a caller fixing a command line
// wants the whole list, and the round trip this saves is the reason the check
// exists.
//
// An empty catalog is treated as no catalog and passes everything, so a backend
// that returns nothing cannot make every mint impossible.
func validateScopes(scopes []string, catalog []*authpb.Permission) error {
	if len(catalog) == 0 {
		return nil
	}
	unknown, management := partitionAgainstCatalog(scopes, catalog)
	switch {
	case len(unknown) > 0 && len(management) > 0:
		return fmt.Errorf("unknown permission(s) %s, and %s cannot be held by any API key (management-class); run: jnh keys permissions",
			strings.Join(unknown, ", "), strings.Join(management, ", "))
	case len(unknown) > 0:
		return fmt.Errorf("unknown permission(s): %s (run: jnh keys permissions)", strings.Join(unknown, ", "))
	case len(management) > 0:
		return fmt.Errorf("%s cannot be held by any API key: management-class permissions are never grantable to a key, whoever mints it",
			strings.Join(management, ", "))
	}
	return nil
}

// partitionAgainstCatalog splits requested permissions into the ones the catalog
// does not know and the ones it marks management-class.
//
// The two callers want different halves. A key's scope may hold neither: no API
// key can ever carry a management-class permission. A ROLE's grant may hold the
// second, because delegating administration without handing out `admin` is what a
// custom role is for. So the partition is shared and the policy is not.
func partitionAgainstCatalog(want []string, catalog []*authpb.Permission) (unknown, management []string) {
	known := make(map[string]*authpb.Permission, len(catalog))
	for _, p := range catalog {
		known[p.GetId()] = p
	}
	for _, w := range want {
		p, ok := known[w]
		switch {
		case !ok:
			unknown = append(unknown, w)
		case p.GetManagement():
			management = append(management, w)
		}
	}
	return unknown, management
}

// nonEmpty returns nil for an empty slice, so an unset repeatable flag leaves the
// field absent rather than sending an empty list the marshaler would drop anyway.
func nonEmpty(v []string) []string {
	if len(v) == 0 {
		return nil
	}
	return v
}

// printOneTimeKey prints a freshly minted key's secret. The secret is returned
// exactly once and is not retrievable afterwards through any surface, so the
// warning is part of the output rather than a doc note.
//
// Both mint paths render through here: `jnh keys create` and
// `jnh datasets create --with-key`. Two copies of a warning like this drift, and
// the copy that loses a line is the one that costs someone a key.
func printOneTimeKey(keyID, secret string) {
	if secret == "" {
		return
	}
	fmt.Fprintln(stdout)
	fmt.Fprintf(stdout, "API key id: %s\n", keyID)
	fmt.Fprintf(stdout, "Secret:     %s\n", secret)
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "This secret is shown exactly once and cannot be retrieved again. Store it now.")
	fmt.Fprintln(stdout, "Use it as: export JENNAH_API_KEY="+secret)
}

// printKeyReach reports what the minted key can do and reach.
//
// It reads the REQUEST, not the response. The response's selector fields are
// gated by agent.access:read and datastore.access:read, and a repeated field
// carries no presence, so a blank there could mean "reaches nothing" or "you may
// not see this". What the caller asked for is unambiguous, and a mint that had
// not honored it would have failed rather than returned a narrower key.
func printKeyReach(in *authpb.CreateApiKeyRequest) {
	fmt.Fprintln(stdout)
	w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	if len(in.GetScopes()) == 0 {
		fmt.Fprintf(w, "Scopes\tthe member data-plane set (no --scopes given)\n")
	} else {
		fmt.Fprintf(w, "Scopes\t%s\n", strings.Join(in.GetScopes(), ", "))
	}
	fmt.Fprintf(w, "Agents\t%s\n", reachOrNone(in.GetAgentSelectors()))
	fmt.Fprintf(w, "Datasets\t%s\n", reachOrNone(in.GetDatasetSelectors()))
	fmt.Fprintf(w, "Subjects\t%s\n", reachOrNone(in.GetSubjectSelectors()))
	// The resolved expiry is echoed because the input spellings are forgiving: a
	// bare date became the end of that day and a calendar unit became a real
	// instant, and both are decisions the caller should see rather than assume.
	if exp := in.GetExpiresAt(); exp != nil {
		fmt.Fprintf(w, "Expires\t%s\n", exp.AsTime().Local().Format(expiryDisplayLayout))
	} else {
		fmt.Fprintf(w, "Expires\tnever (revoke it to end it)\n")
	}
	w.Flush()
	// "Reaches nothing" is a claim about EVERY namespace, not about two of them: a
	// key with subject reach and nothing else is fully functional over the memory
	// the platform holds about people, and telling its minter it reaches nothing
	// would send them to revoke a working key.
	if len(in.GetAgentSelectors()) == 0 && len(in.GetDatasetSelectors()) == 0 && len(in.GetSubjectSelectors()) == 0 {
		fmt.Fprintln(stdout)
		fmt.Fprintln(stdout, "This key reaches NOTHING: it authenticates, and every call it makes is refused.")
		fmt.Fprintln(stdout, "Selectors are fixed at creation. To give it reach, revoke this key and mint")
		fmt.Fprintln(stdout, "another with --agents, --datasets and/or --subjects.")
	}
}

func reachOrNone(sel []string) string {
	if len(sel) == 0 {
		return "none"
	}
	return strings.Join(sel, ", ")
}

func keyListCmd() *cobra.Command {
	var pageSize int
	var activeOnly, details bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List your enterprise's API keys (never their secrets)",
		Long: `List the API keys of your active enterprise, with what each one carries.

Secrets are never listed: only a key's id, its last four characters, and its
metadata. The listing is walked to EXHAUSTION, so what you see is every key,
never a first page that looks complete.

Revoked and expired keys are shown by default and marked as such: that a key was
killed, and when, is exactly what is asked for after an incident. --active hides
them.

The table summarizes a long scope list as a count, since the member data-plane
bundle alone is nineteen permissions. --details spells every one of them out.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// --details is a table layout. A structured format already carries
			// every field it would spell out, and a projection asks for fewer
			// fields than it prints, so both combinations would have to discard
			// one of the two. Refusing beats picking a winner: a caller who passed
			// both wanted something, and silently serving the other is how a
			// script ends up parsing a table.
			if details && (pres.format.structured() || pres.projecting()) {
				return refuse(ReasonConflictingFlags,
					"--details is a table layout and cannot be combined with -o %s or a projection: the structured output already carries every field it spells out",
					pres.format)
			}
			cl, creds, err := session()
			if err != nil {
				return err
			}
			size := pageSize
			if size <= 0 {
				size = apiKeyListPageSize
			}
			keys, err := walkAPIKeys(cmd.Context(), cl, creds, size)
			if err != nil {
				return err
			}
			now := time.Now()
			if activeOnly {
				keys = filterActiveKeys(keys, now)
			}
			if details {
				printAPIKeyDetails(keys, now, activeOnly)
				return nil
			}
			// The walk is exhaustive, so the merged listing carries no
			// continuation token: there is nothing left to continue.
			return printListing(apiKeyView(now).selecting(
				"keyId", "label", "last4", "status", "scopes", "agentSelectors", "datasetSelectors", "subjectSelectors", "expiresAt", "lastUsedAt"),
				keys, &authpb.ListApiKeysResponse{Keys: keys}, apiKeyListNotes(keys, activeOnly))
		},
	}
	cmd.Flags().IntVar(&pageSize, "page-size", 0, "keys per request while walking the listing (server default when 0)")
	cmd.Flags().BoolVar(&activeOnly, "active", false, "hide revoked and expired keys")
	cmd.Flags().BoolVar(&details, "details", false, "one key per block with every scope and selector spelled out")
	return cmd
}

// walkAPIKeys pages ListApiKeys to exhaustion and returns every key the caller's
// enterprise holds. It stops when the continuation token comes back EMPTY, which
// is the API's proof of exhaustion.
//
// Today's backend returns every key in one page and an always-empty token, so
// this loop runs once. It is written as a walk anyway: the failure it avoids is
// a client that silently truncates on the day the server starts paging, and
// that failure is invisible in exactly the way that makes it expensive.
func walkAPIKeys(ctx context.Context, cl *apiClient, creds *Credentials, pageSize int) ([]*authpb.ApiKey, error) {
	var all []*authpb.ApiKey
	token := ""
	for {
		q := url.Values{}
		q.Set("pageSize", strconv.Itoa(pageSize))
		if token != "" {
			q.Set("pageToken", token)
		}
		var page authpb.ListApiKeysResponse
		if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
			return cl.listApiKeys(ctx, tok, q, &page)
		}); err != nil {
			return nil, err
		}
		all = append(all, page.GetKeys()...)
		token = page.GetNextPageToken()
		if token == "" {
			return all, nil
		}
	}
}

func filterActiveKeys(keys []*authpb.ApiKey, now time.Time) []*authpb.ApiKey {
	out := make([]*authpb.ApiKey, 0, len(keys))
	for _, k := range keys {
		if keyStatus(k, now) == keyStatusActive {
			out = append(out, k)
		}
	}
	return out
}

const (
	keyStatusActive  = "active"
	keyStatusRevoked = "revoked"
	keyStatusExpired = "expired"
)

// keyStatus labels a key for display. Revocation wins over expiry when both
// apply: expiry is a deadline that passed, revocation is something someone did,
// and the second is the fact worth reporting.
//
// Expiry is decided here against the local clock, which can disagree with the
// server's around the boundary. That is a display artifact only: the platform
// decides expiry on the request path, and this label gates nothing.
func keyStatus(k *authpb.ApiKey, now time.Time) string {
	if k.GetRevokedAt() != nil {
		return keyStatusRevoked
	}
	if exp := k.GetExpiresAt(); exp != nil && !exp.AsTime().After(now) {
		return keyStatusExpired
	}
	return keyStatusActive
}

// apiKeyView presents an API key. It is a function rather than a package
// variable because two of its columns are relative to now (a key is "expired"
// against a clock), and the clock has to be the one the caller's listing was
// filtered with, not a second reading of it.
func apiKeyView(now time.Time) view[*authpb.ApiKey] {
	return view[*authpb.ApiKey]{
		id: "keyId",
		cols: []column[*authpb.ApiKey]{
			{name: "keyId", header: "KEY ID", value: func(k *authpb.ApiKey) string { return k.GetKeyId() }},
			{name: "label", header: "LABEL", value: func(k *authpb.ApiKey) string { return dashIfEmpty(k.GetLabel()) }},
			{name: "last4", header: "LAST4", value: func(k *authpb.ApiKey) string { return dashIfEmpty(k.GetLast4()) }},
			{name: "status", header: "STATUS", value: func(k *authpb.ApiKey) string { return keyStatus(k, now) }},
			{name: "scopes", header: "SCOPES", value: func(k *authpb.ApiKey) string { return scopeCell(k.GetScopes()) }},
			{name: "agentSelectors", header: "AGENTS", value: func(k *authpb.ApiKey) string { return selectorCell(k.GetAgentSelectors()) }},
			{name: "datasetSelectors", header: "DATASETS", value: func(k *authpb.ApiKey) string { return selectorCell(k.GetDatasetSelectors()) }},
			{name: "subjectSelectors", header: "SUBJECTS", value: func(k *authpb.ApiKey) string { return selectorCell(k.GetSubjectSelectors()) }},
			{name: "createdAt", header: "CREATED", value: func(k *authpb.ApiKey) string { return dashIfEmpty(formatTimestamp(k.GetCreatedAt())) }},
			{name: "expiresAt", header: "EXPIRES", value: func(k *authpb.ApiKey) string { return dashIfEmpty(formatTimestamp(k.GetExpiresAt())) }},
			{name: "lastUsedAt", header: "LAST USED", value: func(k *authpb.ApiKey) string { return dashIfEmpty(formatTimestamp(k.GetLastUsedAt())) }},
			{name: "revokedAt", header: "REVOKED", omitEmpty: true, value: func(k *authpb.ApiKey) string { return formatTimestamp(k.GetRevokedAt()) }},
		},
	}
}

// completeKeyIDs offers the enterprise's key ids, labelled so a caller picks by
// what the key is FOR rather than by a UUID prefix. Revoked keys are excluded:
// the only command that completes a key id is the one that revokes it.
func completeKeyIDs(cmd *cobra.Command) ([]string, error) {
	cl, creds, err := session()
	if err != nil {
		return nil, err
	}
	keys, err := walkAPIKeys(cmd.Context(), cl, creds, apiKeyListPageSize)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var ids []string
	for _, k := range filterActiveKeys(keys, now) {
		if label := k.GetLabel(); label != "" {
			ids = append(ids, k.GetKeyId()+"\t"+label)
			continue
		}
		ids = append(ids, k.GetKeyId())
	}
	return ids, nil
}

// apiKeyListNotes carries the two things the key listing has to say about
// itself: what an empty result means, and what a dash means.
//
// The dash note is a footer rather than a cell, because it is about the
// rendering: a repeated proto field cannot distinguish "reaches nothing" from
// "you may not see this", so the table prints the same dash for both and says so
// once, rather than claiming either.
func apiKeyListNotes(keys []*authpb.ApiKey, activeOnly bool) listNotes {
	empty := "No API keys in this enterprise."
	if activeOnly {
		empty = "No active API keys (revoked and expired keys are hidden by --active)."
	}
	notes := listNotes{empty: empty}
	for _, k := range keys {
		if selectorCell(k.GetAgentSelectors()) == "-" || selectorCell(k.GetDatasetSelectors()) == "-" ||
			selectorCell(k.GetSubjectSelectors()) == "-" {
			notes.footer = "\n'-' under AGENTS, DATASETS or SUBJECTS means the key reaches nothing there, OR that\n" +
				"you lack that namespace's access:read permission to see it. The API cannot tell them\n" +
				"apart, and the three permissions are held independently."
			break
		}
	}
	return notes
}

// printAPIKeyDetails renders one key per block, spelling out every scope and
// selector. This is what `--details` exists for: a scope list the table
// summarizes as a count is exactly what an audit needs to read, and sending
// someone to `-o json` for it would make the CLI's own formatting the reason
// something the API reported is unreadable.
func printAPIKeyDetails(keys []*authpb.ApiKey, now time.Time, activeOnly bool) {
	if len(keys) == 0 {
		// Shares the listing's empty wording rather than restating it.
		note(apiKeyListNotes(keys, activeOnly).empty)
		return
	}
	for i, k := range keys {
		if i > 0 {
			fmt.Fprintln(stdout)
		}
		w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintf(w, "KEY ID\t%s\n", k.GetKeyId())
		fmt.Fprintf(w, "LABEL\t%s\n", cell(dashIfEmpty(k.GetLabel())))
		fmt.Fprintf(w, "LAST4\t%s\n", dashIfEmpty(k.GetLast4()))
		fmt.Fprintf(w, "STATUS\t%s\n", keyStatus(k, now))
		fmt.Fprintf(w, "CREATED\t%s\n", dashIfEmpty(formatTimestamp(k.GetCreatedAt())))
		fmt.Fprintf(w, "EXPIRES\t%s\n", dashIfEmpty(formatTimestamp(k.GetExpiresAt())))
		fmt.Fprintf(w, "LAST USED\t%s\n", dashIfEmpty(formatTimestamp(k.GetLastUsedAt())))
		if revoked := formatTimestamp(k.GetRevokedAt()); revoked != "" {
			fmt.Fprintf(w, "REVOKED\t%s\n", revoked)
		}
		if len(k.GetScopes()) == 0 {
			fmt.Fprintf(w, "SCOPES\t(member default: no explicit scope, so the key tracks that bundle)\n")
		} else {
			for j, s := range k.GetScopes() {
				if j == 0 {
					fmt.Fprintf(w, "SCOPES\t%s\n", s)
					continue
				}
				fmt.Fprintf(w, "\t%s\n", s)
			}
		}
		fmt.Fprintf(w, "AGENTS\t%s\n", selectorCell(k.GetAgentSelectors()))
		fmt.Fprintf(w, "DATASETS\t%s\n", selectorCell(k.GetDatasetSelectors()))
		fmt.Fprintf(w, "SUBJECTS\t%s\n", selectorCell(k.GetSubjectSelectors()))
		w.Flush()
	}
}

// scopeCellMax is the most scopes a table cell spells out. Above it the cell
// carries a count and `--details` spells them out, because the member data-plane
// bundle is nineteen permissions and joining those into a row makes the whole
// table unreadable at any terminal width.
//
// The cutoff is a display rule, not a threshold with meaning: a narrowly scoped
// key (the recommended shape) shows what it can do, a broad one shows how broad
// it is. Deterministic either way, so two runs of an unchanged listing still
// render identically.
const scopeCellMax = 3

// scopeCell renders a key's scopes for the table. An EMPTY scope list is not "no
// permissions": it means the key carries no explicit scope and resolves to the
// member data-plane default, tracking that bundle rather than a frozen copy of
// it.
func scopeCell(scopes []string) string {
	switch {
	case len(scopes) == 0:
		return "(member default)"
	case len(scopes) <= scopeCellMax:
		return strings.Join(scopes, ",")
	default:
		return fmt.Sprintf("%d permissions", len(scopes))
	}
}

func selectorCell(sel []string) string {
	if len(sel) == 0 {
		return "-"
	}
	return strings.Join(sel, ",")
}

func dashIfEmpty(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func keyRevokeCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "revoke <key-id>",
		Short: "Revoke an API key (takes effect on its next request)",
		Long: `Revoke an API key. The key stops working within seconds and cannot be
un-revoked; its row survives with the revocation instant recorded, so the
listing keeps showing that it was killed and when.

The key id is a UUID, and the mistake this invites is revoking the wrong one. So
this command looks the key up first and shows you its label, its last four
characters, and when it was last used, then asks you to confirm. --yes skips
both the lookup and the prompt, which is what a script wants.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(completeKeyIDs),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "revoke an API key"); err != nil {
				return err
			}
			// A dry run sends nothing, so there is nothing to confirm.
			if !yes && !params.DryRun {
				if err := confirmKeyRevoke(ctx, cl, creds, args[0]); err != nil {
					return err
				}
			}
			var out authpb.RevokeApiKeyResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.revokeApiKey(ctx, tok, args[0], &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				fmt.Fprintf(stdout, "Revoked key %s at %s\n", args[0], formatTimestamp(out.GetRevokedAt()))
			})
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip the lookup and the confirmation prompt (required when stdin is not a terminal)")
	return cmd
}

// confirmKeyRevoke identifies the key and asks the caller to confirm it.
//
// It resolves the id through the listing rather than a read of one key, because
// the API publishes no GetApiKey and inventing one out of a filtered listing
// would misrepresent the surface. A listing failure stops the command: falling
// through to an unguarded revoke would turn the guard into an illusion in
// exactly the case it exists for.
func confirmKeyRevoke(ctx context.Context, cl *apiClient, creds *Credentials, keyID string) error {
	keys, err := walkAPIKeys(ctx, cl, creds, apiKeyListPageSize)
	if err != nil {
		return fmt.Errorf("could not list keys to confirm which one %q is: %w (pass --yes to revoke without the check)", keyID, err)
	}
	var found *authpb.ApiKey
	for _, k := range keys {
		if k.GetKeyId() == keyID {
			found = k
			break
		}
	}
	if found == nil {
		return fmt.Errorf("no API key with id %q in this enterprise (run: jnh keys list)", keyID)
	}
	if found.GetRevokedAt() != nil {
		return fmt.Errorf("key %q was already revoked at %s; nothing to do",
			keyID, formatTimestamp(found.GetRevokedAt()))
	}

	fmt.Fprintln(stderr, "About to revoke:")
	w := tabwriter.NewWriter(stderr, 0, 2, 2, ' ', 0)
	fmt.Fprintf(w, "  KEY ID\t%s\n", found.GetKeyId())
	fmt.Fprintf(w, "  LABEL\t%s\n", cell(dashIfEmpty(found.GetLabel())))
	fmt.Fprintf(w, "  LAST4\t%s\n", dashIfEmpty(found.GetLast4()))
	fmt.Fprintf(w, "  CREATED\t%s\n", dashIfEmpty(formatTimestamp(found.GetCreatedAt())))
	fmt.Fprintf(w, "  LAST USED\t%s\n", dashIfEmpty(formatTimestamp(found.GetLastUsedAt())))
	w.Flush()
	fmt.Fprintln(stderr, "Anything still using this key stops working. This cannot be undone.")

	return confirmRevoke(fmt.Sprintf("revoke key %q", keyID))
}

// confirmRevoke requires an interactive "yes". When stdin is not a terminal it
// refuses rather than auto-confirming: a piped or redirected stdin cannot
// answer, and proceeding anyway would make the guard an illusion in the scripted
// case it exists for.
//
// `jnh datasets delete` asks for the id to be typed back instead. The guard
// differs because the mistake differs: a dataset id is something the caller
// knows and can retype, while a key id is a UUID they can only copy, so the
// recognition happens against the printed label above rather than at the prompt.
func confirmRevoke(what string) error {
	info, err := os.Stdin.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return refuse(ReasonConfirmationRequired, "refusing to %s without confirmation: stdin is not a terminal", what).withHint("pass --yes to assert the intent explicitly")
	}
	fmt.Fprintf(stderr, "Type 'yes' to confirm: ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) && strings.TrimSpace(line) == "" {
			// stdin is readable but answers nothing: /dev/null passes the
			// character-device check above. Same situation, same refusal.
			return refuse(ReasonConfirmationRequired, "refusing to %s without confirmation: nothing was read from stdin", what).withHint("pass --yes to assert the intent explicitly")
		}
		return fmt.Errorf("read confirmation: %w", err)
	}
	if strings.TrimSpace(line) != "yes" {
		return refuse(ReasonConfirmationRequired, "confirmation did not match; nothing was revoked")
	}
	return nil
}

// refuseManagementByKey refuses a management-class key operation attempted with
// an API-key session, before any request is issued.
//
// The CLI does not usually pre-judge authorization: the server owns it and the
// answer depends on live permissions. This is the exception, because it is not a
// permission the caller happens to lack. iam.apikeys:create and
// iam.apikeys:revoke are management-class, and a management-class permission can
// never appear in ANY key's scope, so no widening of this key or any other would
// make the call succeed. The server's own message ("caller lacks the ... permission")
// is accurate and reads like something a role change fixes.
//
// `jnh keys list` is deliberately not refused this way: iam.apikeys:read is
// data-class, so a key can legitimately hold it. The same test decides for every
// caller of this helper — the permission's CLASS, not the operation's verb. So
// `jnh team invites` IS refused (a read, but gated on the management-class
// iam.members:invite), while `jnh team remove` is NOT: its authorization is
// dynamic, and self-removal needs no permission at all.
func refuseManagementByKey(creds *Credentials, action string) error {
	if creds == nil || !creds.viaAPIKey {
		return nil
	}
	return refuse(ReasonManagementByKey,
		"cannot %s while authenticated with an API key: that is a management-class "+
			"operation, and no API key can ever hold a management-class permission", action).
		withHint("sign in with `jnh login`, then retry without --api-key/$JENNAH_API_KEY")
}
