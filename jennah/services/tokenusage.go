package services

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"cloud.google.com/go/civil"
	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Formation token usage reads (add-formation-token-usage-cli). The store returns
// one row per (calendar day, dimension value); everything here is what the
// handler decides around that: which requests are answerable, and how days roll
// up to the requested grain.

const (
	// tokenUsageRetention matches AgentFormationTokens' row deletion policy. A range
	// starting earlier is refused: deletion runs lazily, so an answer drawing on
	// whatever old rows remain would change from one day to the next.
	tokenUsageRetention = 400 * 24 * time.Hour

	// tokenUsageRowCap bounds the (day, key) rows read from the store, and
	// tokenUsageBucketCap the rolled-up buckets returned. Past either the request
	// is refused, never truncated: a truncated aggregate reads as a complete one.
	tokenUsageRowCap    = 100000
	tokenUsageBucketCap = 10000
)

// Token usage grains, as the handler passes them to rollupTokenUsage. The empty
// string is no grain: the whole range is one period.
const (
	tokenUsageGrainDay   = "day"
	tokenUsageGrainWeek  = "week"
	tokenUsageGrainMonth = "month"
)

// GetFormationTokenUsage reads the caller's enterprise's formation token usage as
// aggregated buckets.
//
// It does NOT call enabled(), unlike every other method on this service: it reads
// only AgentFormationTokens, which every deployment writes whether or not a billing
// provider is configured. Permission (billing.usage:read) is enforced by the
// authorization interceptor; the blanket-reach rule for scope breakdowns is here,
// because the request carries no top-level scope for aclmw to act on.
func (s *billingService) GetFormationTokenUsage(ctx context.Context, in *billingpb.GetFormationTokenUsageRequest) (*billingpb.GetFormationTokenUsageResponse, error) {
	id, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	start, end, err := resolveTokenUsageRange(timeOrZero(in.GetStartTime()), timeOrZero(in.GetEndTime()), now)
	if err != nil {
		return nil, err
	}
	tz, err := resolveTokenUsageZone(in.GetTimeZone())
	if err != nil {
		return nil, err
	}
	grain, err := tokenUsageGrainOf(in.GetGrain())
	if err != nil {
		return nil, err
	}
	dim, err := tokenUsageDimensionOf(in.GetGroupBy())
	if err != nil {
		return nil, err
	}
	f := in.GetFilter()
	if err := validateTokenUsageCaller(f.GetCallerKind(), f.GetCallerId()); err != nil {
		return nil, err
	}
	if dim == agentstore.TokenUsageByScope || f.GetScopeId() != "" {
		if err := requireBlanketScopeReach(ctx); err != nil {
			return nil, err
		}
	}

	rows, err := s.appdata.AgentStore.FormationTokenUsage(ctx, id.EnterpriseID, agentstore.TokenUsageQuery{
		Start: start, End: end, TimeZone: tz, GroupBy: dim,
		Scope: f.GetScopeId(), CallerKind: f.GetCallerKind(), CallerID: f.GetCallerId(),
		Model: f.GetModel(), Region: f.GetRegion(),
		RowCap: tokenUsageRowCap,
	})
	switch {
	case errors.Is(err, agentstore.ErrTokenUsageTooLarge):
		return nil, tooLargeTokenUsage()
	case err != nil:
		glog.Errorf("GetFormationTokenUsage: ent=%s: %v", id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to read formation token usage.")
	}
	buckets := rollupTokenUsage(rows, grain)
	if len(buckets) > tokenUsageBucketCap {
		return nil, tooLargeTokenUsage()
	}

	out := &billingpb.GetFormationTokenUsageResponse{
		StartTime: timestamppb.New(start), EndTime: timestamppb.New(end), TimeZone: tz,
		Buckets: make([]*billingpb.TokenUsageBucket, 0, len(buckets)),
	}
	for _, b := range buckets {
		out.Buckets = append(out.Buckets, &billingpb.TokenUsageBucket{
			PeriodStart: b.periodStart, Key: b.key, Formations: b.formations,
			InputTokens: b.inputTokens, OutputTokens: b.outputTokens, Units: b.units,
		})
	}
	return out, nil
}

// timeOrZero converts an optional timestamp, keeping "unset" distinguishable from
// the epoch.
func timeOrZero(ts *timestamppb.Timestamp) time.Time {
	if ts == nil {
		return time.Time{}
	}
	return ts.AsTime()
}

// tokenUsageGrainOf maps the wire grain onto rollupTokenUsage's. An enum value
// this build does not know is refused rather than read as "no grain", which would
// answer a different question from the one asked.
func tokenUsageGrainOf(g billingpb.TokenUsageGrain) (string, error) {
	switch g {
	case billingpb.TokenUsageGrain_TOKEN_USAGE_GRAIN_UNSPECIFIED:
		return "", nil
	case billingpb.TokenUsageGrain_TOKEN_USAGE_GRAIN_DAY:
		return tokenUsageGrainDay, nil
	case billingpb.TokenUsageGrain_TOKEN_USAGE_GRAIN_WEEK:
		return tokenUsageGrainWeek, nil
	case billingpb.TokenUsageGrain_TOKEN_USAGE_GRAIN_MONTH:
		return tokenUsageGrainMonth, nil
	}
	return "", status.Errorf(codes.InvalidArgument, "The grain %d is not one this deployment knows.", int32(g))
}

// tokenUsageDimensionOf maps the wire dimension onto the store's, refusing an
// unknown value for the same reason tokenUsageGrainOf does.
func tokenUsageDimensionOf(d billingpb.TokenUsageDimension) (string, error) {
	switch d {
	case billingpb.TokenUsageDimension_TOKEN_USAGE_DIMENSION_UNSPECIFIED:
		return "", nil
	case billingpb.TokenUsageDimension_TOKEN_USAGE_DIMENSION_SCOPE:
		return agentstore.TokenUsageByScope, nil
	case billingpb.TokenUsageDimension_TOKEN_USAGE_DIMENSION_CALLER:
		return agentstore.TokenUsageByCaller, nil
	case billingpb.TokenUsageDimension_TOKEN_USAGE_DIMENSION_MODEL:
		return agentstore.TokenUsageByModel, nil
	case billingpb.TokenUsageDimension_TOKEN_USAGE_DIMENSION_REGION:
		return agentstore.TokenUsageByRegion, nil
	}
	return "", status.Errorf(codes.InvalidArgument, "The group_by dimension %d is not one this deployment knows.", int32(d))
}

// tokenUsageBucket is one rolled-up period for one dimension value.
type tokenUsageBucket struct {
	periodStart  string // YYYY-MM-DD, or "" with no grain
	key          string
	formations   int64
	inputTokens  int64
	outputTokens int64
	units        int64 // summed per formation, so it rolls up by plain addition
}

// resolveTokenUsageRange validates a request's range against now. A zero end
// means now, and an end past now is now: nothing can have been recorded later.
func resolveTokenUsageRange(start, end, now time.Time) (time.Time, time.Time, error) {
	if start.IsZero() {
		return time.Time{}, time.Time{}, status.Error(codes.InvalidArgument, "A start_time is required.")
	}
	if end.IsZero() || end.After(now) {
		end = now
	}
	if !end.After(start) {
		return time.Time{}, time.Time{}, status.Errorf(codes.InvalidArgument,
			"The end_time (%s) must be after the start_time (%s).", end.UTC().Format(time.RFC3339), start.UTC().Format(time.RFC3339))
	}
	if start.Before(now.Add(-tokenUsageRetention)) {
		return time.Time{}, time.Time{}, status.Errorf(codes.InvalidArgument,
			"The start_time %s is earlier than the %d-day retention period for token usage; start no earlier than %s.",
			start.UTC().Format(time.RFC3339), int(tokenUsageRetention/(24*time.Hour)),
			now.Add(-tokenUsageRetention).UTC().Format(time.RFC3339))
	}
	return start, end, nil
}

// resolveTokenUsageZone validates an IANA zone name, defaulting to UTC. "Local" is
// refused: it names the server's zone, which is not something a caller can mean.
func resolveTokenUsageZone(tz string) (string, error) {
	if tz == "" {
		return "UTC", nil
	}
	if tz == "Local" {
		return "", status.Error(codes.InvalidArgument, `The time_zone "Local" is not an IANA zone name; name the zone, such as "Asia/Tokyo".`)
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return "", status.Errorf(codes.InvalidArgument, "The time_zone %q is not a known IANA zone name.", tz)
	}
	return tz, nil
}

// validateTokenUsageCaller checks the caller filter's shape: both halves or
// neither, and a known kind.
func validateTokenUsageCaller(kind, id string) error {
	switch {
	case kind == "" && id == "":
		return nil
	case kind != agentstore.CallerKindUser && kind != agentstore.CallerKindAPIKey:
		return status.Errorf(codes.InvalidArgument, "The caller_kind %q is not %q or %q.", kind, agentstore.CallerKindUser, agentstore.CallerKindAPIKey)
	case id == "":
		return status.Error(codes.InvalidArgument, "A caller filter needs a caller_id with its caller_kind.")
	}
	return nil
}

// requireBlanketScopeReach admits a scope breakdown only for a caller reaching
// every scope in BOTH namespaces. A usage row's ScopeId does not say which kind
// of scope it names, and resolving each one's kind to filter would bring back the
// partial, reach-filtered answer this rule exists to avoid.
//
// The refusal names the rule and no scope, so it is the same for an existing and
// an absent scope id and tests nothing about which ids exist.
func requireBlanketScopeReach(ctx context.Context) error {
	g, ok := authz.SelectorsFromContext(ctx)
	if ok && g.For(authz.NamespaceAgent).IsBlanket() && g.For(authz.NamespaceSubject).IsBlanket() {
		return nil
	}
	return status.Error(codes.PermissionDenied,
		"Grouping or filtering token usage by scope requires reach over every agent workspace and every subject scope in the enterprise.")
}

// rollupTokenUsage folds calendar-day rows into the requested grain, ordered by
// period then key. Weeks are ISO weeks beginning Monday; working on calendar dates
// rather than instants is what keeps DST and half-hour offsets out of it.
func rollupTokenUsage(rows []agentstore.TokenUsageRow, grain string) []tokenUsageBucket {
	type bk struct{ period, key string }
	sums := map[bk]*tokenUsageBucket{}
	for _, r := range rows {
		k := bk{periodOf(r.Day, grain), r.Key}
		b, ok := sums[k]
		if !ok {
			b = &tokenUsageBucket{periodStart: k.period, key: k.key}
			sums[k] = b
		}
		b.formations += r.Formations
		b.inputTokens += r.InputTokens
		b.outputTokens += r.OutputTokens
		b.units += r.Units
	}
	out := make([]tokenUsageBucket, 0, len(sums))
	for _, b := range sums {
		out = append(out, *b)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].periodStart != out[j].periodStart {
			return out[i].periodStart < out[j].periodStart
		}
		return out[i].key < out[j].key
	})
	return out
}

// periodOf is the first date of the grain's period containing d, or "" with no
// grain.
func periodOf(d civil.Date, grain string) string {
	switch grain {
	case tokenUsageGrainDay:
		return d.String()
	case tokenUsageGrainWeek:
		// Monday is 0 days back, Sunday 6.
		back := (int(d.In(time.UTC).Weekday()) + 6) % 7
		return d.AddDays(-back).String()
	case tokenUsageGrainMonth:
		return civil.Date{Year: d.Year, Month: d.Month, Day: 1}.String()
	}
	return ""
}

// tooLargeTokenUsage is the refusal for a result past either cap.
func tooLargeTokenUsage() error {
	return status.Error(codes.InvalidArgument, fmt.Sprintf(
		"The token usage result is larger than the %d buckets one request may return. Narrow the range, use a coarser grain, or add a filter.",
		tokenUsageBucketCap))
}
