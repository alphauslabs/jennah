package subcmds

import (
	"fmt"

	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
)

// VersionCmd prints the CLI version. The value is injected into package main at
// build time via -ldflags "-X main.version=..." and copied to params.Version;
// the installers rely on `jnh version` for a post-install sanity check.
func VersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:         "version",
		Short:       "Print the CLI version",
		Annotations: noStructuredOutput(),
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Fprintln(stdout, params.Version)
			return nil
		},
	}
}
