package subcmds

import (
	"fmt"
	"os"
	"strings"

	"github.com/alphauslabs/jennah/internal/wiresmoke"
	"github.com/golang/glog"
	"github.com/spf13/cobra"
)

// WireSmokeCmd exercises the platform's RPCs OVER THE WIRE, THROUGH THE PROXY: it
// talks HTTP/JSON to the jennah-proxy (a grpc-gateway) exactly the way a real
// external caller does, attaches a Bearer credential, and drives the real RPCs end
// to end. Unlike `dp-smoke`, `ds-smoke`, `approval-smoke` and `mp-smoke` — which
// call the store layer in-process and so bypass auth/entitlement/authorization and
// the whole transport — this proves the full public stack a real caller hits:
// HTTP/JSON → proxy gateway → gRPC → authmw (token → EnterpriseId) → entitlemw →
// aclmw → handlers → store → Spanner. The gateway forwards the Authorization
// header to gRPC metadata, so EnterpriseId is still derived from the credential; no
// request carries a tenant field.
//
// The suite is partitioned by category, and each category runs on its own:
//
//	jennah wire-smoke platform # PlatformService discovery endpoints
//	jennah wire-smoke gateway  # GatewayService, OTLP/HTTP, and ext_authz/OTLP gRPC
//	jennah wire-smoke memory   # AgentService, MemoryService, ScopeService
//	jennah wire-smoke all      # every category
//
// A deployment usually touches one subsystem, and being forced to run every case
// to check the one that changed makes verification something people skip.
//
// The axis lives in the SUBCOMMAND, not in a family of top-level commands: every
// category takes the same flags, and a parent declares them once. It also keeps a
// wire-level category from colliding with the store-level smokes that already own
// the short names (`dp-smoke`, `ds-smoke`, `approval-smoke`, `mp-smoke`), where the
// distinction between the two layers is the one thing that must not be easy to get
// wrong.
//
// It requires a reachable proxy origin and a Bearer credential (a JWT access token
// or a jennah_sk_ API key) for an enterprise that is entitled and authorized for the
// platform — the same gates every real caller passes.
//
// --endpoint defaults to prod (https://jennah.alphaus.cloud), because that is the
// deployment people actually verify after a roll; a local stack is the special case
// and names itself.
//
//	# straight at prod (the default target):
//	jennah wire-smoke gateway --token "$JENNAH_TOKEN"
//	jennah wire-smoke memory --token "$JENNAH_TOKEN"
//	# or against a local stack, server + proxy, with the server's dataPlane
//	# pointed at the target DB by its config:
//	jennah run --config /etc/jennah/config.yaml
//	jennah-proxy --grpc-endpoint 127.0.0.1:8080
//	jennah wire-smoke all --endpoint http://127.0.0.1:8090 --token "$JENNAH_TOKEN"
//
// By default the semantic cases use managed embedding (raw_content / query_text
// embedded server-side via ML.PREDICT), so no vector width is needed on the client
// — this requires the target region to have an embedding endpoint configured. For a
// region without one, pass --dim N to bring your own width-N synthetic vectors.
func WireSmokeCmd() *cobra.Command {
	cfg := &wiresmoke.Config{}

	cmd := &cobra.Command{
		Use:   "wire-smoke <category>",
		Short: "End-to-end WIRE test of the served RPCs through the proxy (HTTP/JSON, per category)",
		Long: `Talk HTTP/JSON to the jennah-proxy with a Bearer credential and drive the
served RPCs the way an external caller does, exercising the full
proxy → auth/entitlement/authorization + backend stack that the store-level
smokes (dp-smoke, ds-smoke, approval-smoke, mp-smoke) bypass.

Each category runs on its own; ` + "`all`" + ` runs every one of them. A case
reports PASS, FAIL, or SKIP with a reason, and the run exits non-zero if and
only if a case FAILED: a run with skips is never a clean pass.

Runs against ` + "`--endpoint`" + `, which defaults to prod
(https://jennah.alphaus.cloud). For a local stack, pass
` + "`--endpoint http://127.0.0.1:8090`" + ` with ` + "`jennah-proxy`" + ` (HTTP
on :8090) in front of the server (` + "`jennah run`" + `, gRPC on :8080). Either
way it needs a token for an entitled enterprise.`,
		// Bare `wire-smoke` does NOT default to a category. A runbook still saying
		// `jennah wire-smoke --token ...` (which used to run the memory cases) must
		// fail loudly rather than quietly run a subset of what it used to.
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Fprintf(os.Stderr, "wire-smoke needs a category. Available: %s\n\n", strings.Join(categoryNames(), ", "))
			fmt.Fprintf(os.Stderr, "  jennah wire-smoke gateway --token \"$JENNAH_TOKEN\"\n")
			fmt.Fprintf(os.Stderr, "  jennah wire-smoke memory --token \"$JENNAH_TOKEN\"\n")
			fmt.Fprintf(os.Stderr, "  jennah wire-smoke all --endpoint http://127.0.0.1:8090 --token \"$JENNAH_TOKEN\"\n\n")
			fmt.Fprintf(os.Stderr, "NOTE: `wire-smoke` with no category used to run the memory cases. It no longer does.\n")
			// main() discards Execute's error, so the exit status has to be set here.
			glog.Flush()
			os.Exit(2)
			return nil
		},
	}

	// Declared once on the parent: every category takes the same set.
	cmd.PersistentFlags().SortFlags = false
	cmd.PersistentFlags().StringVar(&cfg.Endpoint, "endpoint", "https://jennah.alphaus.cloud", "jennah proxy origin (http/https URL); TLS is implied by the scheme")
	cmd.PersistentFlags().StringVar(&cfg.Token, "token", "", "Bearer credential: a JWT access token or a jennah_sk_ API key (REQUIRED)")
	cmd.PersistentFlags().StringVar(&cfg.Region, "region", "", "Jennah region id for the resources a run creates (empty = server defaultRegion)")
	cmd.PersistentFlags().StringVar(&cfg.RegionB, "region-b", "", "Second region for the cross-region co-residency case (empty = auto-pick another agent location from /v1/locations, or skip if there is only one)")
	cmd.PersistentFlags().StringVar(&cfg.GatewayEndpoint, "gateway-endpoint", "", "Optional override for the gateway gRPC ext_authz and OTLP endpoint (for example, https://jennah-gw.alphaus.cloud or 127.0.0.1:8085); empty auto-discovers from GetGatewayStatus")
	cmd.PersistentFlags().IntVar(&cfg.Dim, "dim", 0, "Memory category: bring-your-own-vector width; 0 = managed embedding (needs a Vertex endpoint configured for the region)")
	cmd.PersistentFlags().BoolVar(&cfg.Keep, "keep", false, "Do not delete what the run created (leaves its memory in place); never suppresses revoking a minted credential")
	cmd.PersistentFlags().BoolVar(&cfg.Formation, "formation", false, "Memory category: run the memory:form cases that SPEND REAL MODEL TOKENS (2 generative calls). The formation refusal cases, which prove the route is served, run without this")
	cmd.PersistentFlags().StringVar(&outputFormat, "output", "text", "Output format: text, or json for one machine-readable object on stdout with the run log on stderr")

	for _, category := range wiresmoke.Categories {
		if !category.Implemented() {
			// Declared in the harness but with no cases yet. Offering the subcommand
			// would report a category with nothing in it as a clean pass.
			continue
		}
		cmd.AddCommand(categoryCmd(cfg, category))
	}
	cmd.AddCommand(allCmd(cfg))
	return cmd
}

// outputFormat is the parent's --output: text or json. The machine-readable form
// is the harness's own object rather than anything from jnh's output package,
// which carries table rendering and diff-stability rules this owes nothing to.
var outputFormat string

// categoryCmd is one category's subcommand.
func categoryCmd(cfg *wiresmoke.Config, category wiresmoke.Category) *cobra.Command {
	cases := wiresmoke.Cases(category)
	return &cobra.Command{
		Use:           string(category),
		Short:         fmt.Sprintf("Run the %s wire cases (%d)", category, len(cases)),
		SilenceUsage:  true,
		SilenceErrors: false,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCategories(cmd, cfg, []wiresmoke.Category{category})
		},
	}
}

// allCmd runs every implemented category and reports one aggregate summary.
//
// It runs EVERY category rather than stopping at the first that fails. The point
// of the full invocation is a post-rollout report, and a report that stops at the
// first problem tells an operator about one subsystem while leaving the rest
// unknown, which is the state they ran it to get out of. A failure anywhere still
// decides the exit status.
func allCmd(cfg *wiresmoke.Config) *cobra.Command {
	return &cobra.Command{
		Use:          "all",
		Short:        "Run every category",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			var implemented []wiresmoke.Category
			for _, c := range wiresmoke.Categories {
				if c.Implemented() {
					implemented = append(implemented, c)
				}
			}
			return runCategories(cmd, cfg, implemented)
		},
	}
}

// runCategories is the one place a run is started, so the exit status is decided
// once. main() discards Execute's error and cobra does not set a status of its
// own, so every non-zero exit is set here or an automated run reads a FAIL as a
// success:
//
//	0  every case that ran passed (skips do not affect it)
//	1  at least one case FAILED
//	2  the run could not be attempted (no credential, an unimplemented flag)
func runCategories(cmd *cobra.Command, cfg *wiresmoke.Config, categories []wiresmoke.Category) error {
	fatal := func(err error) error {
		fmt.Fprintf(os.Stderr, "wire-smoke: %v\n", err)
		glog.Flush()
		os.Exit(2)
		return nil
	}
	switch outputFormat {
	case "text":
	case "json":
		// The object has to be the ONLY thing on stdout, or whatever parses it has to
		// separate the two streams itself. The run log moves to stderr rather than
		// being discarded: an automated run that fails still wants the narrative
		// beside the object naming the case.
		wiresmoke.SetProgressWriter(os.Stderr)
	default:
		return fatal(fmt.Errorf("--output %q is not a format; use text or json", outputFormat))
	}

	summary, err := wiresmoke.Run(cmd.Context(), *cfg, categories)
	glog.Flush()
	if err != nil {
		return fatal(err)
	}
	if outputFormat == "json" {
		if err := summary.WriteJSON(os.Stdout); err != nil {
			// The run happened and its result is known; only the reporting failed.
			// Exiting 2 here would report "could not be attempted" for a run that was.
			fmt.Fprintf(os.Stderr, "wire-smoke: %v\n", err)
		}
	}
	// The exit rule lives on the summary so it is stated once, next to the counts it
	// reads: non-zero if and only if a case FAILED.
	if code := summary.ExitCode(); code != 0 {
		os.Exit(code)
	}
	return nil
}

// categoryNames is the categories that have cases, for the bare command's message.
func categoryNames() []string {
	out := []string{}
	for _, c := range wiresmoke.Categories {
		if c.Implemented() {
			out = append(out, string(c))
		}
	}
	return append(out, "all")
}
