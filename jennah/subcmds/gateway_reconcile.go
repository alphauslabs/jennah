package subcmds

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/jennah/params"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	jstorage "github.com/alphauslabs/jennah/pkg/storage"
	yaml "github.com/goccy/go-yaml"
	"github.com/spf13/cobra"
)

// GatewayCmd is the parent for gateway governance operator utilities.
func GatewayCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gateway",
		Short: "Gateway governance operator utilities",
		Long:  `Operator commands for maintaining gateway governance data.`,
	}
	cmd.AddCommand(gatewayReconcileUsageCmd())
	return cmd
}

func gatewayReconcileUsageCmd() *cobra.Command {
	var enterprise, sinceStr, untilStr string
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "reconcile-usage",
		Short: "Backfill or verify GatewayUsageDaily rows from retained GatewayEvents",
		Long: `Recompute UTC daily gateway usage rollup rows from retained GatewayEvents
for one enterprise (or all enterprises with retained events when --enterprise is
omitted).

Each target (enterprise, UTC day) is rebuilt atomically, so repeated runs are
idempotent and rolling-upgrade cutover days can be reconciled cleanly without
double-counting. Days outside [--since, --until] are never modified.

WARNING: Traffic recorded while audit event storage was paused
(auditStoragePaused) updated GatewayUsageDaily via RecordBudgetUsage without
inserting GatewayEvents rows. Reconciling a day that experienced paused storage
will overwrite those paused-period totals with only the stored events. Always
run with --dry-run first before applying repairs. Events that already expired
past eventRetentionDays prior to backfill cannot be reconstructed from
GatewayEvents.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			sinceDay, untilDay, err := parseReconcileUsageRange(sinceStr, untilStr, time.Now().UTC())
			if err != nil {
				return err
			}
			opts := gatewaystore.ReconcileUsageOptions{
				EnterpriseID: strings.TrimSpace(enterprise),
				SinceDay:     sinceDay,
				UntilDay:     untilDay,
				DryRun:       dryRun,
			}
			ctx := cmd.Context()
			st, cleanup, err := openGatewayStoreFromConfig(ctx, params.Config)
			if err != nil {
				return err
			}
			defer cleanup()
			return runReconcileUsage(ctx, st, opts, cmd.OutOrStdout())
		},
	}
	cmd.Flags().SortFlags = false
	cmd.Flags().StringVar(&enterprise, "enterprise", "", "limit reconciliation to one enterprise ID (default: all enterprises with retained events)")
	cmd.Flags().StringVar(&sinceStr, "since", "", "inclusive start UTC day in YYYY-MM-DD (default: 90 days ago UTC)")
	cmd.Flags().StringVar(&untilStr, "until", "", "inclusive end UTC day in YYYY-MM-DD (default: today UTC)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "report per-day drift without writing to GatewayUsageDaily")
	return cmd
}

func parseReconcileUsageRange(sinceStr, untilStr string, now time.Time) (time.Time, time.Time, error) {
	today := gatewaystore.WindowStart(now, gatewaystore.PeriodDaily)
	untilDay := today
	if s := strings.TrimSpace(untilStr); s != "" {
		parsed, err := time.Parse("2006-01-02", s)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("invalid --until %q: use YYYY-MM-DD (UTC)", untilStr)
		}
		untilDay = parsed.UTC()
	}
	sinceDay := untilDay.AddDate(0, 0, -gatewaystore.DefaultEventRetentionDays)
	if s := strings.TrimSpace(sinceStr); s != "" {
		parsed, err := time.Parse("2006-01-02", s)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("invalid --since %q: use YYYY-MM-DD (UTC)", sinceStr)
		}
		sinceDay = parsed.UTC()
	}
	return gatewaystore.NormalizeReconcileDays(sinceDay, untilDay)
}

func openGatewayStoreFromConfig(ctx context.Context, cfgPath string) (gatewaystore.Backend, func(), error) {
	if strings.TrimSpace(cfgPath) == "" {
		return nil, nil, fmt.Errorf("--config is required")
	}
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, nil, fmt.Errorf("read config %q: %w", cfgPath, err)
	}
	var cfg app.Config
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return nil, nil, fmt.Errorf("parse config: %w", err)
	}
	storageCfg, err := cfg.ResolveStorageConfig()
	if err != nil {
		return nil, nil, fmt.Errorf("invalid storage config: %w", err)
	}
	if storageCfg.Driver == jstorage.DriverPostgres {
		if err := resolveStorageSecrets(ctx, &storageCfg); err != nil {
			return nil, nil, fmt.Errorf("resolve postgres secrets: %w", err)
		}
		bundle, err := jstorage.Open(ctx, storageCfg)
		if err != nil {
			return nil, nil, fmt.Errorf("open postgres storage: %w", err)
		}
		if bundle.Gateway == nil {
			_ = bundle.CloseBundle()
			return nil, nil, fmt.Errorf("postgres storage driver returned a nil gateway store")
		}
		return bundle.Gateway, func() { _ = bundle.CloseBundle() }, nil
	}
	mainDB := storageCfg.Spanner.ControlPlaneDB
	if mainDB == "" {
		return nil, nil, fmt.Errorf("mainDB missing from config")
	}
	sc, err := spanner.NewClient(ctx, mainDB)
	if err != nil {
		return nil, nil, fmt.Errorf("spanner client: %w", err)
	}
	return gatewaystore.New(sc), sc.Close, nil
}

func runReconcileUsage(ctx context.Context, st gatewaystore.Backend, opts gatewaystore.ReconcileUsageOptions, out io.Writer) error {
	fmt.Fprintln(out, "Note: events already expired past eventRetentionDays cannot be reconstructed from GatewayEvents.")
	fmt.Fprintln(out, "Warning: reconciling a day that had auditStoragePaused traffic will overwrite paused-period rollup totals.")

	res, err := st.ReconcileUsageDays(ctx, opts)
	if err != nil {
		return err
	}
	mode := "APPLIED"
	if res.DryRun {
		mode = "DRY RUN"
	}
	fmt.Fprintf(out, "[%s] Range %s to %s: enterprises=%d days_checked=%d days_changed=%d rows_deleted=%d rows_upserted=%d actor_rows_deleted=%d actor_rows_upserted=%d\n",
		mode,
		res.SinceDay.Format("2006-01-02"),
		res.UntilDay.Format("2006-01-02"),
		res.Enterprises,
		res.DaysChecked,
		res.DaysChanged,
		res.RowsDeleted,
		res.RowsUpserted,
		res.ActorRowsDeleted,
		res.ActorRowsUpserted,
	)
	for _, d := range res.Diffs {
		fmt.Fprintf(out, "  %s %s: deleted=%d upserted=%d actor_deleted=%d actor_upserted=%d d_total=%+d d_allowed=%+d d_denied=%+d d_error=%+d d_unpriced=%+d d_in=%+d d_out=%+d d_cached=%+d d_tokens=%+d d_usd_micros=%+d\n",
			d.EnterpriseID,
			d.Day.Format("2006-01-02"),
			d.RowsDeleted,
			d.RowsUpserted,
			d.ActorRowsDeleted,
			d.ActorRowsUpserted,
			d.DeltaTotalRequests,
			d.DeltaAllowed,
			d.DeltaDenied,
			d.DeltaError,
			d.DeltaUnpriced,
			d.DeltaInputTokens,
			d.DeltaOutputTokens,
			d.DeltaCachedTokens,
			d.DeltaTotalTokens,
			d.DeltaUSDMicros,
		)
	}
	return nil
}
