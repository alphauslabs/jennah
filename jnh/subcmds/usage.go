package subcmds

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	"github.com/spf13/cobra"
)

// UsageCmd is the `jnh usage` group: what the enterprise has spent. Only formation
// tokens today; the group exists so another meter has an obvious home.
func UsageCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "usage",
		Short: "Show what the active enterprise has used",
	}
	cmd.AddCommand(usageTokensCmd())
	return cmd
}

// usageNote is the fixed line under the table. Fixed text, so it keeps the
// rendering byte-identical for identical data.
const usageNote = "Counts are what the model reported, input and output kept apart. They are not a bill."

func usageTokensCmd() *cobra.Command {
	var since, until, per, by, scope, caller, model, region, tz string
	cmd := &cobra.Command{
		Use:   "tokens",
		Short: "Show formation token usage, by period and one dimension",
		Long: `Show the active enterprise's formation token usage: what memory formation
spent in model tokens, input and output kept apart, how many formations
reached the model, and the formation units they consumed (what the formation
allowance counts).

--per splits the range into calendar days, ISO weeks (Monday start) or months in
--tz. --by splits it by one of scope, caller, model or region. Each filter flag
narrows what is counted without grouping by it.

--since and --until take a duration counted back from now (30d, 6w, 1y, 12h), a
date, or an instant. A date means midnight at the start of that day in --tz, and
--tz defaults to UTC rather than this machine's zone, so the same command prints
the same result wherever it runs.

Requires billing.usage:read, which the built-in member role does not carry.
Grouping or filtering by scope also requires reach over every scope. Counts are
model-reported tokens; nothing here is priced.`,
		Example: `  jnh usage tokens
  jnh usage tokens --since 2026-09-01 --per day --tz Asia/Tokyo
  jnh usage tokens --per week --by model
  jnh usage tokens --by caller -o json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			loc, err := time.LoadLocation(tz)
			if err != nil || tz == "Local" {
				return fmt.Errorf("--tz %q is not an IANA zone name, such as Asia/Tokyo or UTC", tz)
			}
			now := time.Now()
			q := url.Values{"timeZone": {tz}}
			start, err := parseUsageBound("--since", since, now, loc)
			if err != nil {
				return err
			}
			q.Set("startTime", start.UTC().Format(time.RFC3339Nano))
			if until != "" {
				end, err := parseUsageBound("--until", until, now, loc)
				if err != nil {
					return err
				}
				q.Set("endTime", end.UTC().Format(time.RFC3339Nano))
			}
			grain, err := usageGrainOf(per)
			if err != nil {
				return err
			}
			if grain != "" {
				q.Set("grain", grain)
			}
			dim, header, err := usageDimensionOf(by)
			if err != nil {
				return err
			}
			if dim != "" {
				q.Set("groupBy", dim)
			}
			if caller != "" {
				kind, id, err := parseUsageCaller(caller)
				if err != nil {
					return err
				}
				q.Set("filter.callerKind", kind)
				q.Set("filter.callerId", id)
			}
			for k, v := range map[string]string{"filter.scopeId": scope, "filter.model": model, "filter.region": region} {
				if v != "" {
					q.Set(k, v)
				}
			}

			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out billingpb.GetFormationTokenUsageResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.getFormationTokenUsage(ctx, tok, q, &out)
			}); err != nil {
				return usageFailure(err)
			}
			return printTokenUsage(&out, per != "", header)
		},
	}
	f := cmd.Flags()
	f.StringVar(&since, "since", "30d", "start of the range: a duration back from now (30d, 6w, 1y, 12h), a date, or an instant")
	f.StringVar(&until, "until", "", "end of the range, in the same forms as --since (default now)")
	f.StringVar(&per, "per", "", "split the range into periods: day, week (ISO, Monday start), or month")
	f.StringVar(&by, "by", "", "split by one dimension: scope, caller, model, or region")
	f.StringVar(&scope, "scope", "", "count only this scope (requires reach over every scope)")
	f.StringVar(&caller, "caller", "", "count only this caller: user:<id> or api_key:<id>")
	f.StringVar(&model, "model", "", "count only this model")
	f.StringVar(&region, "region", "", "count only this region")
	f.StringVar(&tz, "tz", "UTC", "IANA time zone the periods and bare dates are read in")
	return cmd
}

// usageGrainOf maps --per onto the API's grain enum name.
func usageGrainOf(per string) (string, error) {
	switch per {
	case "":
		return "", nil
	case "day":
		return billingpb.TokenUsageGrain_TOKEN_USAGE_GRAIN_DAY.String(), nil
	case "week":
		return billingpb.TokenUsageGrain_TOKEN_USAGE_GRAIN_WEEK.String(), nil
	case "month":
		return billingpb.TokenUsageGrain_TOKEN_USAGE_GRAIN_MONTH.String(), nil
	}
	return "", fmt.Errorf("--per %q must be day, week, or month", per)
}

// usageDimensionOf maps --by onto the API's dimension enum name and the column
// header the table prints for it.
func usageDimensionOf(by string) (dim, header string, err error) {
	switch by {
	case "":
		return "", "", nil
	case "scope":
		return billingpb.TokenUsageDimension_TOKEN_USAGE_DIMENSION_SCOPE.String(), "SCOPE", nil
	case "caller":
		return billingpb.TokenUsageDimension_TOKEN_USAGE_DIMENSION_CALLER.String(), "CALLER", nil
	case "model":
		return billingpb.TokenUsageDimension_TOKEN_USAGE_DIMENSION_MODEL.String(), "MODEL", nil
	case "region":
		return billingpb.TokenUsageDimension_TOKEN_USAGE_DIMENSION_REGION.String(), "REGION", nil
	}
	return "", "", fmt.Errorf("--by %q must be scope, caller, model, or region", by)
}

// tokenUsageView declares the bucket columns for one invocation: PERIOD only with
// --per, the dimension's column only with --by, and never a column adding input
// to output, which are priced differently.
func tokenUsageView(withPeriod bool, dimHeader string) view[*billingpb.TokenUsageBucket] {
	v := view[*billingpb.TokenUsageBucket]{}
	if withPeriod {
		v.cols = append(v.cols, column[*billingpb.TokenUsageBucket]{name: "period", header: "PERIOD",
			value: func(b *billingpb.TokenUsageBucket) string { return b.GetPeriodStart() }})
	}
	if dimHeader != "" {
		name := strings.ToLower(dimHeader)
		v.id = name
		v.cols = append(v.cols, column[*billingpb.TokenUsageBucket]{name: name, header: dimHeader,
			value: func(b *billingpb.TokenUsageBucket) string {
				if b.GetKey() == "" {
					return "-"
				}
				return b.GetKey()
			}})
	}
	v.cols = append(v.cols,
		column[*billingpb.TokenUsageBucket]{name: "formations", header: "FORMATIONS",
			value: func(b *billingpb.TokenUsageBucket) string { return strconv.FormatInt(b.GetFormations(), 10) }},
		column[*billingpb.TokenUsageBucket]{name: "units", header: "UNITS",
			value: func(b *billingpb.TokenUsageBucket) string { return strconv.FormatInt(b.GetUnits(), 10) }},
		column[*billingpb.TokenUsageBucket]{name: "input", header: "INPUT",
			value: func(b *billingpb.TokenUsageBucket) string { return strconv.FormatInt(b.GetInputTokens(), 10) }},
		column[*billingpb.TokenUsageBucket]{name: "output", header: "OUTPUT",
			value: func(b *billingpb.TokenUsageBucket) string { return strconv.FormatInt(b.GetOutputTokens(), 10) }},
	)
	return v
}

// printTokenUsage renders the buckets. Every format but the plain table goes
// through printListing, so --fields, -o name, json and ndjson behave as they do
// everywhere. The plain table adds what only a table has: a TOTAL row when there
// is more than one row, and the fixed note.
func printTokenUsage(out *billingpb.GetFormationTokenUsageResponse, withPeriod bool, dimHeader string) error {
	v := tokenUsageView(withPeriod, dimHeader)
	rows := out.GetBuckets()
	if pres.format != FormatTable || pres.projecting() {
		return printListing(v, rows, out, listNotes{})
	}
	if len(rows) == 0 {
		note("No formation token usage in this range.")
		return nil
	}
	w := newTable()
	fmt.Fprintln(w, strings.Join(headers(v.cols), "\t"))
	var formations, units, in, outTok int64
	for _, r := range rows {
		fmt.Fprintln(w, strings.Join(values(v.cols, r), "\t"))
		formations += r.GetFormations()
		units += r.GetUnits()
		in += r.GetInputTokens()
		outTok += r.GetOutputTokens()
	}
	// The columns before the four counts are the period and the dimension; the
	// TOTAL label takes the first of them. With neither there is exactly one row,
	// so no total is needed.
	if prefix := len(v.cols) - 4; len(rows) > 1 && prefix > 0 {
		total := append([]string{"TOTAL"}, make([]string, prefix-1)...)
		total = append(total, strconv.FormatInt(formations, 10), strconv.FormatInt(units, 10),
			strconv.FormatInt(in, 10), strconv.FormatInt(outTok, 10))
		fmt.Fprintln(w, strings.Join(total, "\t"))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	loc := zoneOr(out.GetTimeZone())
	note(fmt.Sprintf("%s to %s, %s.",
		out.GetStartTime().AsTime().In(loc).Format("2006-01-02 15:04"),
		out.GetEndTime().AsTime().In(loc).Format("2006-01-02 15:04"), out.GetTimeZone()))
	note(usageNote)
	return nil
}

// zoneOr loads the zone the server echoed, falling back to UTC for a name this
// machine's zone database lacks.
func zoneOr(tz string) *time.Location {
	if loc, err := time.LoadLocation(tz); err == nil {
		return loc
	}
	return time.UTC
}

// usageFailure adds the remediation specific to this surface to a server
// rejection, leaving its status, reason and origin the server's.
func usageFailure(err error) error {
	var ae *apiError
	if !errors.As(err, &ae) {
		return err
	}
	switch {
	case ae.status == http.StatusForbidden && strings.Contains(ae.message, "reach over every"):
		ae.withHint("grouping or filtering by scope requires reach over every agent workspace and every subject scope; drop --by scope and --scope to see the enterprise's other breakdowns")
	case ae.status == http.StatusForbidden:
		ae.withHint("reading token usage requires billing.usage:read, which the built-in member role does not carry; an administrator can grant it through a custom role or an explicitly scoped API key")
	case ae.status == http.StatusNotFound || ae.status == http.StatusNotImplemented:
		ae.withHint("this deployment predates jnh usage tokens; it does not offer the token usage read yet")
	}
	return err
}

// parseUsageBound resolves a --since or --until value for `jnh usage tokens`.
//
// A duration (30d, 6w, 1y with calendar arithmetic, or a Go duration such as
// 12h) counts BACK from now. Anything else is an absolute instant in the CLI's one
// date vocabulary (see instantLayouts), with a bare date meaning the START of that
// day and every offset-less spelling read in loc, the --tz zone, never the
// machine's: the same invocation must mean the same range wherever it runs.
func parseUsageBound(flag, s string, now time.Time, loc *time.Location) (time.Time, error) {
	if s == "" {
		return time.Time{}, fmt.Errorf("%s was given no value", flag)
	}
	if unit, ok := calendarUnits[s[len(s)-1]]; ok {
		if n, err := strconv.Atoi(s[:len(s)-1]); err == nil {
			if n <= 0 {
				return time.Time{}, fmt.Errorf("%s must be positive, got %q", flag, s)
			}
			return now.AddDate(-unit.years*n, -unit.months*n, -unit.days*n), nil
		}
	}
	if d, err := time.ParseDuration(s); err == nil {
		if d <= 0 {
			return time.Time{}, fmt.Errorf("%s must be positive, got %q", flag, s)
		}
		return now.Add(-d), nil
	}
	if t, ok := parseInstant(s, now.In(loc), startOfDay); ok {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("%s %q is not a duration or a date: use 30d, 6w, 1y, 12h, 2026-09-01, "+
		"\"2026-09-01 09:00\", or RFC3339 (2026-09-01T09:00:00Z). A bare date means the START of that day in --tz", flag, s)
}

// parseUsageCaller splits a --caller value into the kind and id the API filters
// on. Only the two recorded kinds are accepted, and the refusal happens here,
// before any request, because a bare id would silently match nothing.
func parseUsageCaller(s string) (kind, id string, err error) {
	kind, id, ok := strings.Cut(s, ":")
	if !ok || (kind != "user" && kind != "api_key") || id == "" {
		return "", "", fmt.Errorf("--caller %q must be user:<id> or api_key:<id>", s)
	}
	return kind, id, nil
}
