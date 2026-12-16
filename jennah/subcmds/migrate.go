package subcmds

import (
	"context"
	"fmt"
	"os"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/jennah/fleet"
	"github.com/alphauslabs/jennah/jennah/params"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/cpcache"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
	"github.com/alphauslabs/jennah/pkg/querygate"
	jstorage "github.com/alphauslabs/jennah/pkg/storage"
	yaml "github.com/goccy/go-yaml"
	"github.com/golang/glog"
	"github.com/spf13/cobra"
)

// MigrateCmd applies the control-plane schema (auth + agent routing directory) to
// MainDB and the shared agent-platform schema to every configured data-plane
// database. Statements are idempotent, so re-running is safe and additive: mostly
// IF NOT EXISTS, plus CREATE OR REPLACE for the property graph, which has to be
// rebuilt rather than skipped so it picks up columns added after it was first
// created (see agentstore.DataPlaneSchemaDDL).
func MigrateCmd() *cobra.Command {
	var controlPlaneOnly bool
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Apply the control-plane schema to MainDB and the shared schema to each data-plane DB",
		Long: `Apply the control-plane schema (auth tables + the agent routing
directory) to MainDB, then provision the shared agent-platform schema
(AgentInstances + interleaved memory tables, the ANN vector index, and the
property graph) in each data-plane database configured under dataPlane.regions.

Tenancy is row-level, so this is a one-time per-database provisioning. Idempotent.

With --control-plane-only, apply only the control-plane DDL to mainDB and stop:
the one-off backfills and all data-plane provisioning are skipped. Use it to
stand up the schema on a fresh control-plane instance (point --config at a copy
whose mainDB names the new instance).`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()

			if params.Config == "" {
				return fmt.Errorf("--config is required")
			}
			b, err := os.ReadFile(params.Config)
			if err != nil {
				return fmt.Errorf("read config %q: %w", params.Config, err)
			}
			var cfg app.Config
			if err := yaml.Unmarshal(b, &cfg); err != nil {
				return fmt.Errorf("parse config: %w", err)
			}
			storageCfg, err := cfg.ResolveStorageConfig()
			if err != nil {
				return fmt.Errorf("invalid storage config: %w", err)
			}
			if storageCfg.Driver == jstorage.DriverPostgres {
				return migratePostgres(ctx, &cfg, storageCfg, controlPlaneOnly)
			}
			mainDB := storageCfg.Spanner.ControlPlaneDB
			if mainDB == "" {
				return fmt.Errorf("mainDB missing from config")
			}

			admin, err := database.NewDatabaseAdminClient(ctx)
			if err != nil {
				return fmt.Errorf("database admin client: %w", err)
			}
			defer admin.Close()

			// Control-plane schema: auth, the agent routing directory, the dataset
			// directory and schema catalog, the lifecycle-intent journal, the approval
			// tables, the control-plane-cache watermark table, and the hedge lock
			// table. They all live in MainDB and are applied together, so a migrated
			// deployment can never have one surface's directory without another's —
			// and in particular never a directory without the journal that records its
			// unfinished transitions.
			ddl := append(append([]string{}, authstore.DDL...), agentstore.ControlPlaneDDL...)
			ddl = append(ddl, dsstore.ControlPlaneDDL...)
			ddl = append(ddl, dsstore.CatalogDDL...)
			ddl = append(ddl, lifecycle.ControlPlaneDDL...)
			// Approvals ride the same application as the auth schema deliberately:
			// addressing an approver resolves against Memberships, and the approver
			// allowlist is meaningless without the enterprise it hangs off. A database
			// carrying one and not the other is not a shape worth being able to reach.
			ddl = append(ddl, approvals.ControlPlaneDDL...)
			ddl = append(ddl, gatewaystore.ControlPlaneDDL...)
			ddl = append(ddl, querygate.ControlPlaneDDL...)
			for _, p := range registeredPlugins() {
				if p.ControlPlaneDDL != nil {
					ddl = append(ddl, p.ControlPlaneDDL()...)
				}
			}
			ddl = append(ddl, cpcache.WatermarkDDL...)
			ddl = append(ddl, fleet.LockDDL...)
			glog.Infof("migrate: applying %d DDL statement(s) to %s", len(ddl), mainDB)
			start := time.Now()
			op, err := admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{
				Database:   mainDB,
				Statements: ddl,
			})
			if err != nil {
				glog.Infof("[spanner] UpdateDatabaseDdl %s: latency=%v err=%v", mainDB, time.Since(start), err)
				return fmt.Errorf("UpdateDatabaseDdl: %w", err)
			}
			if err := op.Wait(ctx); err != nil {
				glog.Infof("[spanner] UpdateDatabaseDdl %s: latency=%v err=%v", mainDB, time.Since(start), err)
				return fmt.Errorf("waiting for DDL to apply: %w", err)
			}
			glog.Infof("[spanner] UpdateDatabaseDdl %s: latency=%v err=<nil>", mainDB, time.Since(start))
			glog.Infof("migrate: schema applied to %s", mainDB)

			// Run plugin-registered control-plane post-DDL hooks (for example,
			// billing activity watermark backfill in hosted enterprise deployments).
			for _, p := range registeredPlugins() {
				if p.PostControlPlaneMigrate != nil {
					if err := p.PostControlPlaneMigrate(ctx, mainDB); err != nil {
						return err
					}
				}
			}

			// Control-plane-only: schema is applied; skip the one-off data
			// backfills and all data-plane provisioning. A fresh instance has no
			// legacy rows for the backfills to touch anyway.
			if controlPlaneOnly {
				glog.Infof("migrate: --control-plane-only set; skipping backfills and data-plane provisioning")
				return nil
			}

			sc, err := spanner.NewClient(ctx, mainDB)
			if err != nil {
				return fmt.Errorf("spanner client for backfill: %w", err)
			}
			defer sc.Close()
			// No agent-selector backfill here, deliberately: the 2026-08-01 cutover is
			// done, and re-running it widened keys created since with no agent reach.
			// See runControlPlaneBackfills before adding any backfill of a selector.
			if err := runControlPlaneBackfills(ctx, sc); err != nil {
				return err
			}

			// Audit, not a rewrite: agent ids created before the charset rule existed
			// may not conform to it. They keep working (an exact selector still matches
			// them, and a subtree prefix must still break on a separator), so renaming
			// them would break callers for no security gain. Reporting them tells an
			// operator which ids cannot participate in a naming hierarchy.
			if n, err := auditAgentIDs(ctx, sc); err != nil {
				// An audit failure must not fail the migration — nothing depends on it.
				glog.Warningf("migrate: agent-id audit failed (migration is unaffected): %v", err)
			} else if n > 0 {
				glog.Warningf("migrate: %d agent id(s) do not match the new charset; they remain reachable "+
					"by exact selector but cannot be covered by a subtree prefix", n)
			}

			// Data plane: provision the shared agent-platform schema in each configured
			// region's backing database. Multiple regions may share one database, so
			// dedup by database path and provision each once. Row-level tenancy means
			// this is one-time per database, not per enterprise.
			//
			// The two data-plane blocks are provisioned INDEPENDENTLY: a config carrying
			// one and not the other is a real deployment shape (agents without datasets,
			// or datasets without agents), so neither absence may skip the other's work.
			if cfg.DataPlane == nil {
				glog.Infof("migrate: no dataPlane block; skipping agent-platform provisioning")
			} else {
				// The store's Ensure* methods own the data-plane DDL; they only need the
				// admin client (cp reuses the MainDB client, dp is unused for provisioning).
				store := agentstore.New(sc, admin, nil)
				done := map[string]bool{}
				for name, rc := range cfg.DataPlane.Regions {
					if rc == nil || rc.Database == "" || done[rc.Database] {
						continue
					}
					done[rc.Database] = true
					width := rc.EmbeddingDimensions
					if width <= 0 {
						width = agentstore.DefaultEmbeddingDimensions
					}
					// The shared embedding model (managed-embedding via ML.PREDICT) is
					// registered only when an endpoint is configured; bring-your-own-vector
					// works without it.
					if rc.EmbeddingEndpoint != "" {
						if err := store.EnsureDataPlaneBase(ctx, rc.Database, rc.EmbeddingEndpoint); err != nil {
							return fmt.Errorf("provision base model in %s (region %s): %w", rc.Database, name, err)
						}
					}
					if err := store.EnsureDataPlaneSchema(ctx, rc.Database, width); err != nil {
						return fmt.Errorf("provision data-plane schema in %s (region %s): %w", rc.Database, name, err)
					}
					glog.Infof("migrate: provisioned data-plane schema in %s (region %s, width=%d)", rc.Database, name, width)
				}
			}

			// Data plane, application datastore: the commit-key table on every
			// database a DATASET can be placed on (add-commit-idempotency). Deduped
			// by database path for the same reason as above — one database backs
			// several locations — and dedup does NOT span the agent loop, because
			// these are different tables: a database serving both surfaces needs
			// both, and one serving only datasets still needs this.
			if cfg.Datastore == nil {
				glog.Infof("migrate: no datastore block; skipping commit-key provisioning")
				return nil
			}
			ds := dsstore.New(sc, admin, nil)
			retention := cfg.Datastore.CommitKeyRetention()
			dsDone := map[string]bool{}
			for id, le := range cfg.Datastore.Locations {
				if le == nil {
					continue
				}
				for _, db := range le.Databases {
					if db == "" || dsDone[db] {
						continue
					}
					dsDone[db] = true
					if err := ds.EnsureDataPlaneCommitKeys(ctx, db, retention); err != nil {
						return fmt.Errorf("provision commit keys in %s (location %s): %w", db, id, err)
					}
					glog.Infof("migrate: provisioned commit keys in %s (location %s, retention=%dd)", db, id, retention)
				}
			}
			return nil
		},
	}
	cmd.Flags().SortFlags = false
	cmd.Flags().BoolVar(&controlPlaneOnly, "control-plane-only", false, "Apply only the control-plane DDL to mainDB (idempotent); skip the one-off backfills and all data-plane provisioning")
	return cmd
}

func migratePostgres(ctx context.Context, cfg *app.Config, storageCfg jstorage.Config, controlPlaneOnly bool) error {
	if err := resolveStorageSecrets(ctx, &storageCfg); err != nil {
		return fmt.Errorf("resolve postgres secrets: %w", err)
	}
	width := agentstore.DefaultEmbeddingDimensions
	if cfg.DataPlane != nil {
		for _, id := range cfg.DataPlane.RegionIDs() {
			if rc := cfg.DataPlane.Regions[id]; rc != nil && rc.EmbeddingDimensions > 0 {
				width = rc.EmbeddingDimensions
				break
			}
		}
	}
	bundle, err := jstorage.Open(ctx, storageCfg)
	if err != nil {
		return fmt.Errorf("open postgres storage: %w", err)
	}
	defer func() {
		if cerr := bundle.CloseBundle(); cerr != nil {
			glog.Errorf("migrate: close postgres storage: %v", cerr)
		}
	}()
	if bundle.Migrate == nil {
		return fmt.Errorf("postgres storage driver provides no Migrate hook")
	}
	start := time.Now()
	glog.Infof("migrate: applying PostgreSQL schema (controlPlaneOnly=%v embeddingDimensions=%d)", controlPlaneOnly, width)
	if err := bundle.Migrate(ctx, jstorage.MigrateOptions{
		ControlPlaneOnly:    controlPlaneOnly,
		EmbeddingDimensions: width,
	}); err != nil {
		return fmt.Errorf("postgres migrate: %w", err)
	}
	glog.Infof("migrate: PostgreSQL schema applied in %v", time.Since(start))
	return nil
}

// auditAgentIDs counts the agent ids in AgentDirectory that do not satisfy the
// charset CreateAgent now enforces (add-agent-access-control), logging each one so
// an operator can see them by name. It returns the count.
//
// It reports rather than rewrites, and that is the point: an id created before the
// rule existed keeps working — an exact selector still matches it, and a subtree
// selector still has to break on a separator to reach it, so a non-conforming id
// can never act as a pattern. Renaming it would break every caller that already
// uses it, for no security gain. What the operator loses is only the ability to
// cover that id with a prefix.
//
// The query lives here rather than in agentstore because it is cross-tenant, and
// that package's row-level-tenancy guard requires every statement to clamp an
// EnterpriseId.
func auditAgentIDs(ctx context.Context, sc *spanner.Client) (int, error) {
	iter := sc.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT EnterpriseId, AgentInstanceId FROM AgentDirectory WHERE DeletedAt IS NULL`,
	})
	defer iter.Stop()
	var bad int
	err := iter.Do(func(r *spanner.Row) error {
		var entID, agentID string
		if err := r.Columns(&entID, &agentID); err != nil {
			return err
		}
		if !authz.IsValidAgentID(agentID) {
			bad++
			glog.Warningf("migrate: agent id %q (enterprise %s) does not match the current charset", agentID, entID)
		}
		return nil
	})
	return bad, err
}

// runControlPlaneBackfills runs migrate's one-off backfills against MainDB. Each
// one only touches rows that predate the column it fills, so a re-run changes
// nothing.
//
// THE AGENT-SELECTOR BACKFILL IS GONE, AND MUST NOT COME BACK (fix-agent-selector-
// backfill). It granted the blanket selector to every key and role whose
// AgentSelectors was NULL, for the add-agent-access-control cutover on 2026-08-01.
// That job was done by the first migrate after the cutover. But NULL is also how a
// key or role created since then with deliberately NO agent reach is stored, so
// every later run widened those to every agent; on 2026-10-26 it widened two live
// production keys. Unlike the backfills below, whose columns every insert stamps,
// an empty selector set is a legitimate value, so no backfill can tell "predates
// the column" from "chose nothing". Migrate writes no principal's selectors.
func runControlPlaneBackfills(ctx context.Context, sc *spanner.Client) error {
	// One-off backfill: give every pre-existing enterprise (created before
	// the TrialEndsAt column existed) a fresh trial window from now.
	// Idempotent — it only touches rows where TrialEndsAt IS NULL, so newly
	// created enterprises (stamped at insert) and re-runs are unaffected.
	deadline := time.Now().Add(authstore.TrialDuration)
	n, err := authstore.New(sc).BackfillTrialEndsAt(ctx, deadline)
	if err != nil {
		return fmt.Errorf("backfill TrialEndsAt: %w", err)
	}
	glog.Infof("migrate: backfilled TrialEndsAt on %d enterprise(s), deadline=%s", n, deadline.UTC().Format(time.RFC3339))

	// One-off backfill: give every pre-existing enterprise (created before
	// the Tier column existed) the trial tier — exactly the tier every
	// identity site hardcoded before the column existed, so this changes no
	// enterprise's effective entitlements. Idempotent (only touches
	// Tier IS NULL).
	tierN, err := authstore.New(sc).BackfillTier(ctx)
	if err != nil {
		return fmt.Errorf("backfill Tier: %w", err)
	}
	glog.Infof("migrate: backfilled Tier on %d enterprise(s)", tierN)

	// One-off backfill of the control-plane-cache commit-timestamp column on
	// rows that predate it, so the polling puller sees every existing row.
	// Idempotent (only touches UpdatedAt IS NULL). AgentDirectory shares the
	// MainDB client, so the agent store is built against sc as well.
	entN, keyN, mbrN, rolN, err := authstore.New(sc).BackfillCacheColumns(ctx)
	if err != nil {
		return fmt.Errorf("backfill cache columns (auth): %w", err)
	}
	// AgentDirectory's cross-tenant backfill lives here (not in agentstore)
	// so the agentstore package holds only tenant-clamped statements
	// (enforced by its row-level-tenancy guard test). Stamp the same far-past
	// timestamp authstore uses, so the poller picks pre-existing rows up.
	dirN, err := sc.PartitionedUpdate(ctx, spanner.Statement{
		SQL:    `UPDATE AgentDirectory SET UpdatedAt = @ts WHERE UpdatedAt IS NULL`,
		Params: map[string]any{"ts": time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)},
	})
	if err != nil {
		return fmt.Errorf("backfill cache columns (directory): %w", err)
	}
	glog.Infof("migrate: backfilled UpdatedAt on %d enterprise(s), %d api key(s), %d membership(s), %d role(s), %d agent(s)", entN, keyN, mbrN, rolN, dirN)
	return nil
}
