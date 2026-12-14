package lifecycle

import "testing"

// SubjectKey's job is to make one subject's key unable to collide with another's
// WITHIN an enterprise — the enterprise itself is the journal's leading key column,
// not a part of this string. The interesting cases are the ones where a part could
// smuggle in the separator or vanish, because either turns two distinct subjects into
// one key.
func TestSubjectKey(t *testing.T) {
	cases := []struct {
		name    string
		parts   []string
		want    string
		wantErr bool
	}{
		// A dataset or agent intent needs no composition at all.
		{name: "dataset", parts: []string{"sales"}, want: "sales"},
		{name: "agent", parts: []string{"support.tier1"}, want: "support.tier1"},
		// Only a schema intent is composite: dataset + logical table.
		{name: "schema", parts: []string{"sales", "orders"}, want: "sales/orders"},

		{name: "no parts", parts: nil, wantErr: true},
		// An empty part would collapse two separators together, so ("","orders") and
		// ("orders") would differ only by a separator run — the kind of near-collision
		// that is invisible in a report.
		{name: "empty part", parts: []string{"", "orders"}, wantErr: true},
		// The separator itself is the collision: ("a/b") and ("a","b") would produce
		// the same key, so one dataset could name another's schema intent.
		{name: "part contains separator", parts: []string{"a/b"}, wantErr: true},
		{name: "separator at edge", parts: []string{"sales", "/leading"}, wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := SubjectKey(c.parts...)
			if c.wantErr {
				if err == nil {
					t.Fatalf("SubjectKey(%q) = %q, want an error", c.parts, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("SubjectKey(%q): %v", c.parts, err)
			}
			if got != c.want {
				t.Errorf("SubjectKey(%q) = %q, want %q", c.parts, got, c.want)
			}
		})
	}
}

// The collision the separator check exists to prevent, stated as its own test so the
// property is named rather than implied by a table row.
func TestSubjectKeyCannotCollideAcrossPartSplits(t *testing.T) {
	if _, err := SubjectKey("a/b"); err == nil {
		t.Fatal("a part carrying the separator was accepted; it would collide with SubjectKey(\"a\",\"b\")")
	}
	two, err := SubjectKey("a", "b")
	if err != nil {
		t.Fatalf("SubjectKey: %v", err)
	}
	if two != "a/b" {
		t.Fatalf("got %q", two)
	}
}
