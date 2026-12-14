package cognition

import "testing"

func TestUnits(t *testing.T) {
	for _, tc := range []struct {
		name      string
		in, out   int64
		wantUnits int64
	}{
		{"ordinary formation", 2700, 1700, 1},
		{"output beyond a unit's share", 2680, 16222, 2},
		{"large submission, output dominates", 16552, 70000, 9},
		{"calls reported nothing", 0, 0, 1},
		{"exactly one unit of each", UnitInputTokens, UnitOutputTokens, 1},
		{"one token over the input share", UnitInputTokens + 1, 0, 2},
		{"input dominates", 100000, 1000, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Units(Usage{InputTokens: tc.in, OutputTokens: tc.out}); got != tc.wantUnits {
				t.Errorf("Units(%d in, %d out) = %d, want %d", tc.in, tc.out, got, tc.wantUnits)
			}
		})
	}
}
