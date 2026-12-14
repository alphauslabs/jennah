package subcmds

import "testing"

func TestStripLmePrefix(t *testing.T) {
	const raw = "[2023/05/24 (Wed) 08:18] user: I need help with meal planning."
	if got, want := stripLmePrefix(raw, stripDate), "user: I need help with meal planning."; got != want {
		t.Errorf("date strip = %q, want %q", got, want)
	}
	if got, want := stripLmePrefix(raw, stripBoth), "I need help with meal planning."; got != want {
		t.Errorf("date+role strip = %q, want %q", got, want)
	}
	if got := stripLmePrefix("no prefix here", stripBoth); got != "no prefix here" {
		t.Errorf("unprefixed content was altered: %q", got)
	}
}
