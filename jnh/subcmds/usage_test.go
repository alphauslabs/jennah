package subcmds

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestParseUsageBound(t *testing.T) {
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 30, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		in   string
		loc  *time.Location
		want time.Time
	}{
		// Calendar arithmetic, across the end of February.
		{"30d", time.UTC, time.Date(2026, 2, 28, 12, 0, 0, 0, time.UTC)},
		{"1w", time.UTC, time.Date(2026, 3, 23, 12, 0, 0, 0, time.UTC)},
		{"1y", time.UTC, time.Date(2025, 3, 30, 12, 0, 0, 0, time.UTC)},
		{"12h", time.UTC, time.Date(2026, 3, 30, 0, 0, 0, 0, time.UTC)},
		// A bare date is local midnight in --tz, not in UTC and not in the machine's zone.
		{"2026-09-01", tokyo, time.Date(2026, 8, 31, 15, 0, 0, 0, time.UTC)},
		{"2026-09-01", time.UTC, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)},
		{"2026-09-01 09:00", tokyo, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)},
		// An explicit offset wins over --tz.
		{"2026-09-01T09:00:00Z", tokyo, time.Date(2026, 9, 1, 9, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		got, err := parseUsageBound("--since", c.in, now, c.loc)
		if err != nil {
			t.Errorf("%q: %v", c.in, err)
			continue
		}
		if !got.Equal(c.want) {
			t.Errorf("%q in %s = %v, want %v", c.in, c.loc, got.UTC(), c.want)
		}
	}
	for _, bad := range []string{"", "0d", "-1w", "soon", "2026-13-01"} {
		if _, err := parseUsageBound("--since", bad, now, time.UTC); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestParseUsageCaller(t *testing.T) {
	for in, want := range map[string][2]string{
		"user:u1":    {"user", "u1"},
		"api_key:k1": {"api_key", "k1"},
	} {
		k, id, err := parseUsageCaller(in)
		if err != nil || k != want[0] || id != want[1] {
			t.Errorf("%q = %q, %q, %v", in, k, id, err)
		}
	}
	for _, bad := range []string{"25678126-312d-4804-abee-f0adf163acbc", "key:k1", "user:", ":u1"} {
		if _, _, err := parseUsageCaller(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func usageResponse() *billingpb.GetFormationTokenUsageResponse {
	return &billingpb.GetFormationTokenUsageResponse{
		StartTime: timestamppb.New(time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC)),
		EndTime:   timestamppb.New(time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)),
		TimeZone:  "UTC",
		Buckets: []*billingpb.TokenUsageBucket{
			{PeriodStart: "2026-09-21", Key: "gemini-3.8-flash", Formations: 3, Units: 4, InputTokens: 7943, OutputTokens: 4183},
			{PeriodStart: "2026-09-28", Key: "gemini-3.8-flash", Formations: 1, Units: 1, InputTokens: 2510, OutputTokens: 1283},
		},
	}
}

// The table carries PERIOD, a column named for the dimension, the four counts,
// a TOTAL row, and the fixed note, and no column combining input and output.
func TestTokenUsageTable(t *testing.T) {
	resetPresentation(t)
	out := captureStdout(t, func() {
		if err := printTokenUsage(usageResponse(), true, "MODEL"); err != nil {
			t.Fatal(err)
		}
	})
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if f := strings.Fields(lines[0]); strings.Join(f, " ") != "PERIOD MODEL FORMATIONS UNITS INPUT OUTPUT" {
		t.Errorf("header = %q", lines[0])
	}
	if f := strings.Fields(lines[3]); strings.Join(f, " ") != "TOTAL 4 5 10453 5466" {
		t.Errorf("total row = %q", lines[3])
	}
	if !strings.Contains(out, usageNote) || !strings.Contains(out, "2026-09-21 00:00 to 2026-09-30 00:00, UTC.") {
		t.Errorf("notes missing:\n%s", out)
	}
	if strings.Contains(strings.ToUpper(lines[0]), "TOTAL") {
		t.Error("a combined column appeared in the header")
	}
}

// One row prints no TOTAL.
func TestTokenUsageSingleRowHasNoTotal(t *testing.T) {
	resetPresentation(t)
	r := usageResponse()
	r.Buckets = r.Buckets[:1]
	out := captureStdout(t, func() {
		if err := printTokenUsage(r, false, ""); err != nil {
			t.Fatal(err)
		}
	})
	if strings.Contains(out, "TOTAL") {
		t.Errorf("a single row printed a TOTAL:\n%s", out)
	}
	if f := strings.Fields(strings.Split(out, "\n")[0]); strings.Join(f, " ") != "FORMATIONS UNITS INPUT OUTPUT" {
		t.Errorf("header with neither --per nor --by = %v", f)
	}
}

// The same response renders byte-identically on every run.
func TestTokenUsageTableIsStable(t *testing.T) {
	resetPresentation(t)
	render := func() string {
		return captureStdout(t, func() {
			if err := printTokenUsage(usageResponse(), true, "MODEL"); err != nil {
				t.Fatal(err)
			}
		})
	}
	if a, b := render(), render(); a != b {
		t.Errorf("two renders differ:\n%s\n---\n%s", a, b)
	}
}

// json is the response verbatim: no TOTAL, no note. ndjson is one bucket per line.
func TestTokenUsageStructuredOutput(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatJSON}
	out := captureStdout(t, func() {
		if err := printTokenUsage(usageResponse(), true, "MODEL"); err != nil {
			t.Fatal(err)
		}
	})
	if strings.Contains(out, "TOTAL") || strings.Contains(out, usageNote) {
		t.Errorf("json carried table-only content:\n%s", out)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("json output does not parse: %v\n%s", err, out)
	}
	if b, _ := doc["buckets"].([]any); len(b) != 2 {
		t.Errorf("json buckets = %v", doc["buckets"])
	} else if first, _ := b[0].(map[string]any); first["units"] == nil {
		t.Errorf("json bucket has no units field: %v", first)
	}

	pres = presentation{format: FormatNDJSON}
	out = captureStdout(t, func() {
		if err := printTokenUsage(usageResponse(), true, "MODEL"); err != nil {
			t.Fatal(err)
		}
	})
	if n := len(strings.Split(strings.TrimSpace(out), "\n")); n != 2 {
		t.Errorf("ndjson printed %d lines, want 2:\n%s", n, out)
	}

	pres = presentation{format: FormatName}
	out = captureStdout(t, func() {
		if err := printTokenUsage(usageResponse(), true, "MODEL"); err != nil {
			t.Fatal(err)
		}
	})
	if strings.TrimSpace(out) != "gemini-3.8-flash\ngemini-3.8-flash" {
		t.Errorf("-o name = %q, want the dimension's values", out)
	}
}

// Each refusal gets the hint that says what would allow the read, and stays the
// server's.
func TestTokenUsageFailureHints(t *testing.T) {
	cases := []struct {
		err  *apiError
		want string
	}{
		{&apiError{status: http.StatusForbidden, message: "Permission denied."}, "billing.usage:read"},
		{&apiError{status: http.StatusForbidden, message: "Grouping or filtering token usage by scope requires reach over every agent workspace and every subject scope in the enterprise."}, "reach over every agent workspace"},
		{&apiError{status: http.StatusNotFound, message: "Not Found"}, "predates jnh usage tokens"},
		{&apiError{status: http.StatusNotImplemented, message: "method not implemented"}, "predates jnh usage tokens"},
	}
	for _, c := range cases {
		body := classify(usageFailure(c.err))
		if !strings.Contains(body.Hint, c.want) {
			t.Errorf("%d %q: hint = %q, want it to mention %q", c.err.status, c.err.message, body.Hint, c.want)
		}
		if body.Origin != originServer {
			t.Errorf("%d: origin = %q, want the server's", c.err.status, body.Origin)
		}
	}
	// A range refusal is reported as the server worded it, with no added hint of ours.
	bad := &apiError{status: http.StatusBadRequest, message: "The start_time ... is earlier than the 400-day retention period"}
	if got := usageFailure(bad).(*apiError).hint; got != "" {
		t.Errorf("a range refusal got a hint: %q", got)
	}
}
