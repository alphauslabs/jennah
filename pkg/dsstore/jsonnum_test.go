package dsstore

import (
	"errors"
	"math"
	"math/rand"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// spannerRefused lists numbers production Spanner refused in their shortest form
// ("cannot round-trip through string representation"), each with the form
// Spanner renders for the same double. Observed on 2026-12-15 with
// SAFE.PARSE_JSON and PARSE_JSON(..., wide_number_mode=>'round'), out of 6,000
// sampled values; the first is the value that stalled a production outbox.
var spannerRefused = [][2]string{
	{"7.68499314", "7.6849931399999996"},
	{"10.74121112", "10.741211119999999"},
	{"88.518459", "88.51845899999999"},
	{"44.069191", "44.069190999999996"},
	{"15.004969", "15.004968999999999"},
	{"69.705762", "69.70576199999999"},
	{"27.900366", "27.900366000000002"},
	{"12.555701", "12.555700999999999"},
	{"3.23401421", "3.2340142099999998"},
	{"5.60960744", "5.6096074399999996"},
	{"9.46654076", "9.466540760000001"},
	{"31.943384", "31.943383999999998"},
	{"18.52806058", "18.528060579999998"},
	{"11.38638496", "11.386384960000001"},
	{"602.980415187397", "602.9804151873971"},
}

func TestGrisu2MatchesSpanner(t *testing.T) {
	for _, c := range spannerRefused {
		f, _ := strconv.ParseFloat(c[0], 64)
		d, e := grisu2(f)
		gd, ge := trimDecimal(string(d), e)
		wd, we, _ := decimalOf(c[1])
		if gd != wd || ge != we {
			t.Errorf("grisu2(%s) = %se%d, Spanner renders %s", c[0], gd, ge, c[1])
		}
	}
}

// Grisu2 must always round-trip, whatever it renders.
func TestGrisu2RoundTrips(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	check := func(f float64) {
		d, e := grisu2(f)
		if len(d) > 17 {
			t.Fatalf("grisu2(%v) produced %d digits", f, len(d))
		}
		got, err := strconv.ParseFloat(string(d)+"e"+strconv.Itoa(e), 64)
		if err != nil || got != f {
			t.Fatalf("grisu2(%v) = %se%d, which parses as %v (%v)", f, d, e, got, err)
		}
	}
	for _, f := range []float64{5e-324, 2.2250738585072014e-308, math.MaxFloat64, 1, 0.1, 100, 1e21, 1e-7, 2.5} {
		check(f)
	}
	for i := 0; i < 200000; i++ {
		f := math.Float64frombits(r.Uint64())
		if math.IsNaN(f) || math.IsInf(f, 0) || f == 0 {
			continue
		}
		check(math.Abs(f))
	}
}

func TestSpannerJSONRewritesRefusedNumbers(t *testing.T) {
	for _, c := range spannerRefused {
		f, _ := strconv.ParseFloat(c[0], 64)
		forms := []string{c[0], strconv.FormatFloat(f, 'e', 16, 64)} // shortest and 17-digit
		for _, in := range forms {
			got := spannerJSON(`{"a":` + in + `}`)
			num := got[len(`{"a":`) : len(got)-1]
			gd, ge, ok := decimalOf(num)
			wd, we, _ := decimalOf(c[1])
			if !ok || gd != wd || ge != we {
				t.Errorf("spannerJSON(%s) wrote %s, want the value %s", in, num, c[1])
			}
			if back, _ := strconv.ParseFloat(num, 64); back != f {
				t.Errorf("spannerJSON(%s) wrote %s, a different double", in, num)
			}
		}
	}
}

func TestSpannerJSONLeavesOtherTextAlone(t *testing.T) {
	cases := []string{
		`{"a":7.684993}`,                          // already Spanner's form
		`{"a":0.1,"b":1.5e-7,"c":-2.25}`,          // already Spanner's form
		`{"a":12345678901234567890}`,              // fits uint64
		`{"a":-9223372036854775808}`,              // fits int64
		`{"a":123456789012345678901234567890}`,    // loses precision: Spanner decides
		`{"a":7.684993140000000000000001}`,        // loses precision: Spanner decides
		`{"a":0,"b":-0.0,"c":0e10}`,               // zero
		`{"s":"7.68499314","k\"7.68499314":true}`, // inside strings, with an escaped quote
		`[true,false,null,"x"]`,
		`{"a":7.68499314`, // invalid JSON
		``,
	}
	for _, in := range cases {
		if got := spannerJSON(in); got != in {
			t.Errorf("spannerJSON(%s) = %s, want it unchanged", in, got)
		}
	}
}

func TestSpannerJSONKeepsTheRestOfTheDocument(t *testing.T) {
	in := "{\"event\":\"usage_summary\",\n  \"detail\":{\"calls\":171,\"estimated_usd\":7.68499314,\"neg\":-88.518459,\"list\":[1,2.5,10.74121112]}}"
	want := "{\"event\":\"usage_summary\",\n  \"detail\":{\"calls\":171,\"estimated_usd\":7.6849931399999996,\"neg\":-88.51845899999999,\"list\":[1,2.5,10.741211119999999]}}"
	if got := spannerJSON(in); got != want {
		t.Errorf("spannerJSON:\n got %s\nwant %s", got, want)
	}
}

func TestFormatDecimal(t *testing.T) {
	cases := []struct {
		digits string
		exp    int
		want   string
	}{
		{"76849931399999996", -16, "7.6849931399999996"},
		{"5", -324, "5e-324"},
		{"17976931348623157", 292, "1.7976931348623157e308"},
		{"12", 3, "12000"},
		{"12", -3, "0.012"},
		{"1", -6, "0.000001"},
		{"1", -7, "1e-7"},
		{"1", 21, "1e21"},
		{"1", 20, "100000000000000000000"},
	}
	for _, c := range cases {
		if got := formatDecimal(c.digits, c.exp); got != c.want {
			t.Errorf("formatDecimal(%s, %d) = %s, want %s", c.digits, c.exp, got, c.want)
		}
		if a, _ := strconv.ParseFloat(c.want, 64); a == 0 {
			t.Errorf("%s does not parse", c.want)
		}
	}
}

func TestClassifyJSON(t *testing.T) {
	refused := status.Error(codes.OutOfRange, `Error parsing JSON: Input number: 7.68499314 cannot round-trip through string representation`)
	got := classifyJSON(refused)
	if !errors.Is(got, ErrInvalidJSON) {
		t.Fatalf("classifyJSON(%v) = %v, want ErrInvalidJSON", refused, got)
	}
	if want := "the number 7.68499314 cannot"; !strings.Contains(got.Error(), want) {
		t.Errorf("classifyJSON message %q does not name the number", got)
	}
	other := status.Error(codes.InvalidArgument, `Invalid JSON literal: syntax error`)
	if got := classifyJSON(other); !errors.Is(got, ErrInvalidJSON) {
		t.Errorf("classifyJSON(%v) = %v, want ErrInvalidJSON", other, got)
	}
	for _, err := range []error{
		nil,
		status.Error(codes.OutOfRange, "int64 overflow: 1 + 2"),
		status.Error(codes.Internal, "Error parsing JSON: Input number: 1.5 cannot round-trip"),
	} {
		if got := classifyJSON(err); errors.Is(got, ErrInvalidJSON) {
			t.Errorf("classifyJSON(%v) = %v, want it unclassified", err, got)
		}
	}
}
