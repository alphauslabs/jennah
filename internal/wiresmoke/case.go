package wiresmoke

import (
	"context"
	"fmt"
	"sort"
)

// Category is one partition of the suite. The categories follow the served
// services, and each is runnable on its own: a deployment usually touches one
// subsystem, and being forced to run every case to check the one that changed
// makes verification something people skip.
type Category string

const (
	CategoryPlatform Category = "platform"
	CategoryGateway  Category = "gateway"
	CategoryMemory   Category = "memory"
	CategoryData     Category = "data"
	CategoryTeam     Category = "team"
)

// Categories is every category in registration order, which is also the order
// `all` runs them in.
var Categories = []Category{
	CategoryPlatform,
	CategoryGateway,
	CategoryMemory,
	CategoryData,
	CategoryTeam,
}

// Implemented reports whether any case is registered for the category. Every
// declared category has cases today, so this is a backstop rather than a filter:
// a category declared and left empty would otherwise be offered as a subcommand
// that reports a clean pass having run nothing.
func (c Category) Implemented() bool { return len(Cases(c)) > 0 }

// Case is one unit of the suite: a thing that either holds over the wire or does
// not, together with the RPCs driving it exercises.
type Case struct {
	// ID names the case in the output and in the machine-readable result. It is
	// unique across the whole suite, not only within the category.
	ID string

	// Category is the partition the case belongs to.
	Category Category

	// Title is the one-line description printed when the case starts.
	Title string

	// Covers is the fully qualified RPCs this case drives, as the SDK's generated
	// *_FullMethodName constants rather than string literals: a renamed or removed
	// RPC then breaks the build, instead of leaving an orphaned claim that keeps
	// the coverage guard quiet about a method nobody drives any more.
	Covers []string

	// Precondition answers a question about the DEPLOYMENT, before the case body
	// runs: whether the region has an embedding endpoint, whether there is a
	// second region, whether an opt-in was given. It returns true with a reason to
	// skip the case.
	//
	// A case body cannot decide to skip itself, deliberately. If it could, the
	// natural way to write "the platform refused a setup call I was entitled to
	// make" would be to skip with that as the reason, and the defect class this
	// suite exists to find would be reported as an unmet precondition. A
	// precondition that cannot reach an answer returns false and lets the body
	// fail loudly.
	Precondition func(context.Context, *Env) (bool, string)

	// Run is the case body. A non-nil error is a failure; the error is the message
	// the summary reports.
	Run func(context.Context, *Env) error
}

// registry holds every registered case in registration order. Order matters
// within a category: the memory cases build on a shared per-run fixture and read
// what the earlier ones wrote, the same way the single command they came from
// did. It does not matter across categories, which share nothing.
var registry []Case

// Register adds a case to the suite. It panics on a duplicate id or an unknown
// category, both of which are programmer errors visible the first time the
// binary runs a case.
func Register(cases ...Case) {
	for _, c := range cases {
		if c.ID == "" {
			panic("wiresmoke: a case must have an id")
		}
		if c.Run == nil {
			panic(fmt.Sprintf("wiresmoke: case %q has no Run", c.ID))
		}
		if !knownCategory(c.Category) {
			panic(fmt.Sprintf("wiresmoke: case %q names unknown category %q", c.ID, c.Category))
		}
		for _, existing := range registry {
			if existing.ID == c.ID {
				panic(fmt.Sprintf("wiresmoke: duplicate case id %q", c.ID))
			}
		}
		registry = append(registry, c)
	}
}

// Cases is the registered cases of one category, in registration order.
func Cases(category Category) []Case {
	var out []Case
	for _, c := range registry {
		if c.Category == category {
			out = append(out, c)
		}
	}
	return out
}

// AllCases is every registered case, in registration order.
func AllCases() []Case {
	out := make([]Case, len(registry))
	copy(out, registry)
	return out
}

// Coverage maps each claimed RPC to the ids of the cases claiming it. It is the
// numerator the coverage guard compares against the served surface; the guard
// lives in `jennah/subcmds`, where `ServiceDescs()` is.
func Coverage() map[string][]string {
	out := map[string][]string{}
	for _, c := range registry {
		for _, m := range c.Covers {
			out[m] = append(out[m], c.ID)
		}
	}
	for m := range out {
		sort.Strings(out[m])
	}
	return out
}

func knownCategory(c Category) bool {
	for _, known := range Categories {
		if known == c {
			return true
		}
	}
	return false
}
