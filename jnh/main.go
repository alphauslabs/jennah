// Command jnh is the Jennah command-line client. It signs a user in with
// Google or GitHub — via a browser loopback flow, or a device-code flow for
// headless/SSH sessions — and calls the authenticated API.
//
// It speaks only HTTP to the jennah proxy and never gRPC, so it reaches the
// platform exactly as an outside integrator would. The /v1 surface is carried as
// protojson of the published request and response messages from jennah-sdk-go,
// matching the runnable examples: the wire bytes are what hand-built JSON
// produced, but field names, enum spellings, and int64 encoding come from the
// generated types instead of string literals the compiler cannot check. The
// /auth endpoints stay hand-rolled JSON — the loopback and device-code flows are
// proxy-native and have no proto to marshal.
//
// The trade that buys: the CLI now tracks SDK releases to reach a new endpoint,
// where before a new route needed only a path and a map literal.
//
// main.go holds only the root command and flag/subcommand registration; each
// subcommand lives in package subcmds, mirroring the jennah server binary.
package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/alphauslabs/jennah/jnh/subcmds"
	"github.com/spf13/cobra"
)

// defaultEndpoint is the public origin of the jennah proxy the CLI talks to.
const defaultEndpoint = "https://jennah.alphaus.cloud"

// version is the CLI version, injected at build time via
// -ldflags "-X main.version=...". It stays "dev" for local builds. It must live
// in package main so the linker flag resolves; it is copied into params.Version
// for the subcommands to read.
var version = "dev"

var rootCmd = &cobra.Command{
	Use:   "jnh",
	Short: "Jennah CLI",
	Long: `Command-line client for Jennah: sign in with Google/GitHub and call the API.

Every command prints a readable table by default and can return the API response
verbatim instead. The format is chosen by the invocation and never by whether the
output is a terminal or a pipe, so a command's output is the same wherever it
goes: set it per command with -o, or once for a session with $JENNAH_OUTPUT.`,
	Example: `  # The readable default
  jnh datasets list

  # The response as the platform expressed it
  jnh datasets list -o json

  # One record per line, for a stream consumer
  jnh scopes memory inspect my.agent --chunks -o ndjson

  # Identifiers alone, to loop over
  jnh agents list -o name

  # A few named fields, in any format
  jnh datasets list --fields datasetId,status

  # Declare once that this session's output is read by a program
  export JENNAH_OUTPUT=json

  # See the request a mutating command would send, without sending it
  jnh agents create my.agent --dry-run`,
	SilenceUsage:  true,
	SilenceErrors: true,
	// Resolve how this invocation prints before the command runs, so a bad
	// format or an impossible flag combination is refused once, here, rather
	// than by each command discovering it separately.
	PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
		return subcmds.ResolveOutput(cmd)
	},
}

func init() {
	params.Version = version
	rootCmd.Version = version
	// Setting rootCmd.Version makes cobra register --version (shorthand -v), but
	// its default template prints "jnh version <v>" while `jnh version` prints
	// the bare value the installers parse. Match the subcommand so either form
	// is safe to capture.
	rootCmd.SetVersionTemplate("{{.Version}}\n")
	// --endpoint takes $JENNAH_ENDPOINT as its default. Unlike --api-key, the
	// value is not a secret, so rendering it into help text is informative rather
	// than dangerous: a caller pointed at a non-production origin should see that
	// in `jnh --help`.
	rootCmd.PersistentFlags().StringVar(&params.Endpoint, "endpoint", endpointDefault(), "jennah API endpoint (proxy origin; default $JENNAH_ENDPOINT)")
	rootCmd.PersistentFlags().StringVar(&params.BaseURL, "base-url", subcmds.DefaultBaseURL(), "release artifact base URL (for upgrade)")
	// --api-key carries NO default value. It resolves $JENNAH_API_KEY when read
	// (see subcmds.APIKey) rather than defaulting to it, because cobra renders a
	// flag's default into help text: with the environment variable set, the live
	// secret appeared in `jnh --help` and in every subcommand's help, which is
	// output people paste into bug reports.
	rootCmd.PersistentFlags().StringVar(&params.APIKey, "api-key", "", "Jennah API key to authenticate with (overrides the stored login; defaults to $JENNAH_API_KEY)")
	// Presentation flags are declared once, here, rather than registered by each
	// command: a registration a future command forgets is exactly the
	// per-command inconsistency this contract exists to remove.
	rootCmd.PersistentFlags().StringVarP(&params.Output, "output", "o", "", `output format: table, json, ndjson, or name (default "table", or $`+subcmds.OutputEnv+`)`)
	rootCmd.PersistentFlags().BoolVar(&params.Compact, "compact", false, "print json output on one line")
	rootCmd.PersistentFlags().StringSliceVar(&params.Fields, "fields", nil, "print only these fields, by the names shown in table headers (repeatable, comma-separated)")
	rootCmd.PersistentFlags().BoolVar(&params.DryRun, "dry-run", false, "print the request a mutating command would send and issue nothing (reads still happen; nothing is checked with the platform)")
	rootCmd.AddCommand(
		subcmds.LoginCmd(),
		subcmds.LogoutCmd(),
		subcmds.WhoamiCmd(),
		subcmds.EnterpriseCmd(),
		subcmds.AgentsCmd(),
		subcmds.ScopesCmd(),
		subcmds.VocabularyCmd(),
		subcmds.FormationModelCmd(),
		subcmds.BillingCmd(),
		subcmds.UsageCmd(),
		subcmds.ApprovalsCmd(),
		subcmds.DatasetsCmd(),
		subcmds.GatewayCmd(),
		subcmds.KeysCmd(),
		subcmds.TeamCmd(),
		subcmds.LocationsCmd(),
		subcmds.DoctorCmd(),
		subcmds.MCPCmd(),
		subcmds.UpgradeCmd(),
		subcmds.VersionCmd(),
	)
	// Materialize cobra's generated `completion` command now, rather than at
	// Execute, so it can be marked like the other commands whose result is not a
	// resource: a shell script is not something --output can encode. The call is
	// idempotent, so cobra's own later invocation is a no-op.
	rootCmd.InitDefaultCompletionCmd()
	for _, c := range rootCmd.Commands() {
		if c.Name() == "completion" {
			subcmds.MarkNoStructuredOutput(c)
		}
	}
	// Last, so every command the tree will ever hold is already in it.
	subcmds.AttachDocs(rootCmd)
}

// endpointDefault resolves the API origin this invocation targets when no
// --endpoint is passed: $JENNAH_ENDPOINT, or the public proxy.
//
// Note that `jnh login` stores the endpoint it signed in against, and commands
// prefer the stored session's origin; this is the default for the flag, not the
// last word on where a request goes.
func endpointDefault() string {
	if v := strings.TrimSpace(os.Getenv("JENNAH_ENDPOINT")); v != "" {
		return v
	}
	return defaultEndpoint
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Preserve subcommand registration order in -h output (don't sort
	// alphabetically), matching the jennah server CLI.
	cobra.EnableCommandSorting = false

	// Non-blocking, throttled nudge when a newer release is published.
	subcmds.MaybeNotifyUpdate(ctx)

	err := rootCmd.ExecuteContext(ctx)
	// The output writers can hold the last bytes of a write (half a character,
	// say), and os.Exit below skips deferred calls, so flush on every path.
	defer subcmds.FlushOutput()
	// A dry run is a success that stopped early. The depiction has already been
	// printed, so there is nothing to report and nothing to signal.
	if errors.Is(err, subcmds.ErrDryRun) {
		return
	}
	if err != nil {
		// One failure value, rendered in one place: as the line the CLI has
		// always written, or, when a structured format was asked for, as an
		// envelope a program can branch on. Either way it goes to STDERR, so
		// stdout holds only well-formed output of the requested format or
		// nothing at all. The exit code is unchanged and stays authoritative
		// (see ExitCode). The writer escapes the line in the human rendering,
		// since a failure message can quote text the platform was sent.
		subcmds.PrintFailure(subcmds.ErrorOutput(), err)
		subcmds.FlushOutput()
		os.Exit(subcmds.ExitCode(err))
	}
}
