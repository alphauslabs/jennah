package subcmds

import (
	"context"
	"fmt"
	"sync"

	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/schemachk"
	"github.com/spf13/cobra"
)

func fail(op string, err error) error {
	return fmt.Errorf("FAIL: %s: %w", op, err)
}

// Plugin lets downstream compositions (such as jennah-enterprise) attach
// proprietary config validators, runtime initializers, Spanner control-plane
// migrations, and operator CLI subcommands without modifying OSS core packages.
type Plugin struct {
	Name string
	// ValidateConfig runs during server config loading in `jennah run`.
	ValidateConfig func(cfg *app.Config) error
	// SetupRuntime runs during `jennah run` after auth and storage are open,
	// allowing the plugin to register handlers, workers, reconcile hooks, and
	// onboard notifiers on appdata.Extensions.
	SetupRuntime func(ctx context.Context, appdata *app.Data) error
	// ControlPlaneDDL returns extra Spanner control-plane DDL statements
	// appended during `jennah migrate`.
	ControlPlaneDDL func() []string
	// ControlPlaneInventory declares the objects ControlPlaneDDL creates, so the
	// startup check covers them. A plugin that sets ControlPlaneDDL should set this
	// too, with a test that holds the two in agreement.
	ControlPlaneInventory func() schemachk.Inventory
	// PostControlPlaneMigrate runs optional post-DDL Spanner control-plane
	// backfills during `jennah migrate`.
	PostControlPlaneMigrate func(ctx context.Context, mainDB string) error
	// Commands returns extra cobra subcommands attached to the root CLI.
	Commands func() []*cobra.Command
}

var (
	pluginMu sync.RWMutex
	plugins  []Plugin
)

// RegisterPlugin registers a server/CLI plugin. Intended to be called from
// package init() in downstream wrappers (such as jennah-enterprise).
func RegisterPlugin(p Plugin) {
	pluginMu.Lock()
	defer pluginMu.Unlock()
	plugins = append(plugins, p)
}

func registeredPlugins() []Plugin {
	pluginMu.RLock()
	defer pluginMu.RUnlock()
	return append([]Plugin(nil), plugins...)
}

// ExtraCommands collects all cobra subcommands provided by registered plugins.
func ExtraCommands() []*cobra.Command {
	var out []*cobra.Command
	for _, p := range registeredPlugins() {
		if p.Commands != nil {
			out = append(out, p.Commands()...)
		}
	}
	return out
}
