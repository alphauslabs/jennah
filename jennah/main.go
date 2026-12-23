package main

import (
	goflag "flag"
	"log"
	"os"

	"github.com/alphauslabs/jennah/jennah/params"
	"github.com/alphauslabs/jennah/jennah/subcmds"
	"github.com/golang/glog"
	"github.com/spf13/cobra"
	flag "github.com/spf13/pflag"
)

// version is the release this binary was built from, injected at build time via
// -ldflags "-X main.version=..." (see the Makefile). It stays "dev" for a plain
// go build. It must live in package main so the linker flag resolves; it is
// copied into params.Version for the subcommands to read.
var version = "dev"

var (
	rootCmd = &cobra.Command{
		Use:   "jennah",
		Short: "Main agent for Jennah",
		Long:  `Main agent for Jennah.`,
		PersistentPreRun: func(cmd *cobra.Command, args []string) {
			goflag.Parse() // for cobra + glog flags
		},
		Run: func(cmd *cobra.Command, args []string) {
			glog.Info("invalid cmd, please run -h")
		},
	}
)

func init() {
	rootCmd.Flags().SortFlags = false
	rootCmd.PersistentFlags().SortFlags = false
	rootCmd.PersistentFlags().StringVar(
		&params.Config,
		"config",
		"/etc/jennah/config.yaml",
		"Path to config file (YAML)",
	)

	rootCmd.AddCommand(
		subcmds.RunCmd(),
		subcmds.MigrateCmd(),
		subcmds.BootstrapCmd(),
		subcmds.GatewayCmd(),
		subcmds.KeygenCmd(),
		subcmds.TestGrpcCmd(),
		// BEIR-format retrieval benchmark, comparing vector-only against hybrid over
		// one ingested corpus. Separate from longmemeval because the corpus model and
		// the scoring unit differ; see beir.go.
		subcmds.BeirCmd(),
		subcmds.WireSmokeCmd(),
		subcmds.ApprovalSmokeCmd(),
		subcmds.LongMemEvalCmd(),
		subcmds.LoCoMoCmd(),
	)

	goflag.Set("logtostderr", "true")                 // enable by default
	flag.CommandLine.AddGoFlagSet(goflag.CommandLine) // cobra + glog flags
}

func main() {
	log.SetOutput(os.Stdout)
	params.Version = version
	rootCmd.AddCommand(subcmds.ExtraCommands()...)
	cobra.EnableCommandSorting = false
	// Cobra has already printed the error. Exit non-zero so a script, a release job,
	// or a container that waits on this command can tell that it failed.
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}
