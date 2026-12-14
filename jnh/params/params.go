// Package params holds the jnh CLI's global, flag-backed values, shared between
// the root command in package main (which binds them) and the subcmds package
// (which reads them). It mirrors jennah/params.
package params

var (
	// Endpoint is the jennah proxy origin, bound to the --endpoint flag.
	Endpoint string

	// BaseURL is the release-artifact origin, bound to the --base-url flag.
	BaseURL string

	// APIKey is an opaque Jennah API key used instead of an interactive login,
	// bound to the --api-key flag. It defaults to the JENNAH_API_KEY environment
	// variable, and the flag takes precedence when both are set. When non-empty
	// it authenticates every command in place of the stored session.
	APIKey string

	// Version is the CLI version. It is injected into package main at build
	// time via -ldflags "-X main.version=..." and copied here so subcommands
	// can read it without importing main.
	Version string

	// Output is the requested output format, bound to the --output flag. It is
	// empty when the flag was not passed, which is what lets the resolver tell
	// an explicit request apart from the JENNAH_OUTPUT default: the difference
	// decides whether a command with no structured result refuses or ignores it.
	Output string

	// Compact drops the indentation from json output, bound to --compact.
	Compact bool

	// Fields narrows the output to named fields, bound to --fields.
	Fields []string

	// DryRun stops the CLI before it sends anything that would change state,
	// bound to --dry-run. Reads still happen: computing what WOULD be sent needs
	// the catalog, and a read changes nothing.
	DryRun bool
)
