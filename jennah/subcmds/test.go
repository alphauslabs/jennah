package subcmds

import (
	"github.com/golang/glog"
	"github.com/spf13/cobra"
)

func TestCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "test",
		Short: "Anything goes here",
		Long:  `Anything goes here.`,
		Run: func(cmd *cobra.Command, args []string) {
			glog.Info("test")
		},
	}

	cmd.Flags().SortFlags = false
	return cmd
}
