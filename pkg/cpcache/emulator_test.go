package cpcache

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/google/uuid"
)

// Emulator-gated integration suite for the puller, watermark, GC, full reload,
// failover-resume, and self-heal convergence — the parts unit tests can't reach
// because they need real commit timestamps and DML.
//
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./internal/cpcache/ -run TestEmu -v
//
// The three cached tables are declared inline (a cpcache test cannot import
// authstore/agentstore, which import cpcache) with exactly the columns the puller
// and cache read.

const emuProject = "test-project"
const emuInstance = "test-instance"

var minimalDDL = []string{
	`CREATE TABLE IF NOT EXISTS Enterprises (
		EnterpriseId              STRING(64) NOT NULL,
		TrialEndsAt               TIMESTAMP,
		Tier                      STRING(MAX),
		AccessTokensInvalidBefore TIMESTAMP,
		LexicalEnabledAt          TIMESTAMP,
		LexicalReadyAt            TIMESTAMP,
		GatewayPlanEndedAt        TIMESTAMP,
		DeletedAt                 TIMESTAMP,
		UpdatedAt                 TIMESTAMP OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (EnterpriseId)`,
	`CREATE TABLE IF NOT EXISTS ApiKeys (
		KeyId           STRING(64) NOT NULL,
		KeyHash         STRING(64) NOT NULL,
		EnterpriseId    STRING(64) NOT NULL,
		CreatedByUserId STRING(64),
		ExpiresAt       TIMESTAMP,
		RevokedAt       TIMESTAMP,
		Scopes           ARRAY<STRING(64)>,
		AgentSelectors   ARRAY<STRING(128)>,
		DatasetSelectors ARRAY<STRING(128)>,
		SubjectSelectors ARRAY<STRING(128)>,
		DeletedAt       TIMESTAMP,
		UpdatedAt       TIMESTAMP OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (KeyId)`,
	`CREATE TABLE IF NOT EXISTS AgentDirectory (
		EnterpriseId    STRING(64)  NOT NULL,
		AgentInstanceId STRING(128) NOT NULL,
		AgentName       STRING(256),
		Region          STRING(32)  NOT NULL,
		Status          STRING(16)  NOT NULL,
		CreatedAt       TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		DeletedAt       TIMESTAMP,
		UpdatedAt       TIMESTAMP OPTIONS (allow_commit_timestamp=true),
		ScopeKind       STRING(16),
	) PRIMARY KEY (EnterpriseId, AgentInstanceId)`,
	`CREATE TABLE IF NOT EXISTS Memberships (
		UserId       STRING(64) NOT NULL,
		EnterpriseId STRING(64) NOT NULL,
		Role         STRING(64) NOT NULL,
		DeletedAt    TIMESTAMP,
		UpdatedAt    TIMESTAMP OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (UserId, EnterpriseId)`,
	`CREATE TABLE IF NOT EXISTS Roles (
		EnterpriseId STRING(64) NOT NULL,
		RoleId       STRING(64) NOT NULL,
		Permissions    ARRAY<STRING(64)>,
		AgentSelectors   ARRAY<STRING(128)>,
		DatasetSelectors ARRAY<STRING(128)>,
		SubjectSelectors ARRAY<STRING(128)>,
		DeletedAt    TIMESTAMP,
		UpdatedAt    TIMESTAMP OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (EnterpriseId, RoleId)`,
	// The dataset directory joins the cached tables as the placement resolver
	// (add-app-datastore). LoadAll reads every table in cpcache.Tables, so this
	// must exist here or the emulator bootstrap fails on a missing table.
	`CREATE TABLE IF NOT EXISTS DatasetDirectory (
		EnterpriseId  STRING(64)  NOT NULL,
		DatasetId     STRING(128) NOT NULL,
		DisplayName   STRING(256),
		Location STRING(64)  NOT NULL,
		Database      STRING(512) NOT NULL,
		Status        STRING(16)  NOT NULL,
		StatusDetail  STRING(MAX),
		CreatedAt     TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		UpdatedAt     TIMESTAMP   OPTIONS (allow_commit_timestamp=true),
		DeletedAt     TIMESTAMP,
	) PRIMARY KEY (EnterpriseId, DatasetId)`,
}

func newEmuDB(t *testing.T) *spanner.Client {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping cpcache emulator test")
	}
	ctx := context.Background()
	dac, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatalf("db admin client: %v", err)
	}
	t.Cleanup(func() { dac.Close() })

	dbID := "cpcache_db"
	parent := "projects/" + emuProject + "/instances/" + emuInstance
	dbPath := parent + "/databases/" + dbID
	_ = dac.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: dbPath})
	cop, err := dac.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          parent,
		CreateStatement: "CREATE DATABASE `" + dbID + "`",
	})
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	if _, err := cop.Wait(ctx); err != nil {
		t.Fatalf("wait create db: %v", err)
	}
	op, err := dac.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{
		Database:   dbPath,
		Statements: append(append([]string{}, minimalDDL...), WatermarkDDL...),
	})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("apply DDL: %v", err)
	}
	sc, err := spanner.NewClient(ctx, dbPath)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(func() { sc.Close() })
	return sc
}

// upsertEnterprise writes an enterprise row stamping UpdatedAt with the commit
// timestamp, returning that timestamp. Tier is always "trial", matching what the
// signup path stamps and what the migrate backfill gives pre-existing rows.
func upsertEnterprise(t *testing.T, sc *spanner.Client, entID string, onTrial bool, deleted bool) time.Time {
	t.Helper()
	m := map[string]any{"EnterpriseId": entID, "Tier": "trial", "UpdatedAt": spanner.CommitTimestamp}
	if onTrial {
		m["TrialEndsAt"] = time.Now().Add(time.Hour)
	}
	if deleted {
		m["DeletedAt"] = time.Now() // app-side; matches the real schema (no allow_commit_timestamp)
	}
	ts, err := sc.Apply(context.Background(), []*spanner.Mutation{spanner.InsertOrUpdateMap("Enterprises", m)})
	if err != nil {
		t.Fatalf("upsert enterprise: %v", err)
	}
	return ts
}

// A poll from the zero watermark sees an inserted enterprise as an upsert; a
// subsequent tombstone shows up as a delete delta.
func TestEmuPollUpsertThenDelete(t *testing.T) {
	sc := newEmuDB(t)
	ctx := context.Background()
	entID := uuid.NewString()
	upsertEnterprise(t, sc, entID, true, false)

	p := NewPollingPuller(sc, time.Millisecond, 0) // no safety margin for the test
	deltas, err := p.pollTable(ctx, TableEnterprises, time.Time{}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if len(deltas) != 1 || deltas[0].Op != OpUpsert || deltas[0].Key != entID {
		t.Fatalf("want one upsert for %s, got %+v", entID, deltas)
	}
	if deltas[0].Row.TrialEndsAt.IsZero() {
		t.Fatal("upsert delta lost TrialEndsAt")
	}
	if deltas[0].Row.Tier != "trial" {
		t.Fatalf("upsert delta Tier = %q, want %q", deltas[0].Row.Tier, "trial")
	}
	since := deltas[0].CommitTs

	// Tombstone it; poll from the prior watermark yields exactly a delete delta.
	upsertEnterprise(t, sc, entID, true, true)
	deltas, err = p.pollTable(ctx, TableEnterprises, since, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("poll after delete: %v", err)
	}
	if len(deltas) != 1 || deltas[0].Op != OpDelete || deltas[0].Key != entID {
		t.Fatalf("want one delete for %s, got %+v", entID, deltas)
	}
}

// The safety margin excludes rows whose commit timestamp is above now-margin and
// includes them once now advances past it.
func TestEmuPollSafetyMargin(t *testing.T) {
	sc := newEmuDB(t)
	ctx := context.Background()
	entID := uuid.NewString()
	commitTs := upsertEnterprise(t, sc, entID, false, false)

	margin := 10 * time.Second
	p := NewPollingPuller(sc, time.Millisecond, margin)

	// now just after commit: ceiling = now-margin < commitTs → excluded.
	p.now = func() time.Time { return commitTs.Add(time.Second) }
	deltas, err := p.pollTable(ctx, TableEnterprises, time.Time{}, p.now().Add(-margin))
	if err != nil {
		t.Fatalf("poll (excluded): %v", err)
	}
	if len(deltas) != 0 {
		t.Fatalf("row within safety margin should be excluded, got %+v", deltas)
	}

	// now well past commit+margin: ceiling > commitTs → included.
	p.now = func() time.Time { return commitTs.Add(margin + time.Second) }
	deltas, err = p.pollTable(ctx, TableEnterprises, time.Time{}, p.now().Add(-margin))
	if err != nil {
		t.Fatalf("poll (included): %v", err)
	}
	if len(deltas) != 1 {
		t.Fatalf("row past safety margin should be included, got %+v", deltas)
	}
}

func TestEmuWatermarkRoundTrip(t *testing.T) {
	sc := newEmuDB(t)
	ctx := context.Background()

	const group = "jennah-test-region"
	wms, err := ReadWatermarks(ctx, sc, group)
	if err != nil {
		t.Fatalf("read empty watermarks: %v", err)
	}
	for _, tbl := range Tables {
		if !wms[tbl].IsZero() {
			t.Fatalf("unset watermark for %s should be zero, got %v", tbl, wms[tbl])
		}
	}

	want := time.Date(2026, 7, 20, 1, 2, 3, 0, time.UTC)
	if err := WriteWatermark(ctx, sc, group, TableApiKeys, want); err != nil {
		t.Fatalf("write watermark: %v", err)
	}
	wms, err = ReadWatermarks(ctx, sc, group)
	if err != nil {
		t.Fatalf("read watermarks: %v", err)
	}
	if !wms[TableApiKeys].Equal(want) {
		t.Fatalf("watermark = %v, want %v", wms[TableApiKeys], want)
	}
}

// Two hedge groups (one per deployment region) checkpoint the same table
// independently: each reads back only its own position, so one region's progress
// can never move another region's resume point (fix-cache-watermark-per-group).
func TestEmuWatermarkPerGroup(t *testing.T) {
	sc := newEmuDB(t)
	ctx := context.Background()
	const groupA, groupB = "jennah-region-a", "jennah-region-b"

	wantA := time.Date(2026, 10, 12, 1, 0, 0, 0, time.UTC)
	wantB := time.Date(2026, 10, 12, 0, 30, 0, 0, time.UTC) // B is BEHIND A
	if err := WriteWatermark(ctx, sc, groupA, TableAgentDirectory, wantA); err != nil {
		t.Fatalf("write A: %v", err)
	}
	if err := WriteWatermark(ctx, sc, groupB, TableAgentDirectory, wantB); err != nil {
		t.Fatalf("write B: %v", err)
	}

	a, err := ReadWatermarks(ctx, sc, groupA)
	if err != nil {
		t.Fatalf("read A: %v", err)
	}
	b, err := ReadWatermarks(ctx, sc, groupB)
	if err != nil {
		t.Fatalf("read B: %v", err)
	}
	if !a[TableAgentDirectory].Equal(wantA) {
		t.Fatalf("group A watermark = %v, want %v", a[TableAgentDirectory], wantA)
	}
	// The defect this guards: B resuming from A's (later) position would skip
	// every change in (wantB, wantA] that B never broadcast.
	if !b[TableAgentDirectory].Equal(wantB) {
		t.Fatalf("group B watermark = %v, want its own %v (not group A's)", b[TableAgentDirectory], wantB)
	}

	// Advancing A again leaves B untouched.
	if err := WriteWatermark(ctx, sc, groupA, TableAgentDirectory, wantA.Add(time.Hour)); err != nil {
		t.Fatalf("advance A: %v", err)
	}
	b, err = ReadWatermarks(ctx, sc, groupB)
	if err != nil {
		t.Fatalf("re-read B: %v", err)
	}
	if !b[TableAgentDirectory].Equal(wantB) {
		t.Fatalf("advancing group A moved group B to %v", b[TableAgentDirectory])
	}
}

// A group with no checkpoint of its own starts from the beginning, even when
// another group holds rows: adopting them would skip changes this group never
// broadcast.
func TestEmuWatermarkNewGroupStartsAtZero(t *testing.T) {
	sc := newEmuDB(t)
	ctx := context.Background()
	ts := time.Date(2026, 10, 12, 1, 0, 0, 0, time.UTC)
	if err := WriteWatermark(ctx, sc, "jennah-region-a", TableEnterprises, ts); err != nil {
		t.Fatalf("write other group: %v", err)
	}

	wms, err := ReadWatermarks(ctx, sc, "jennah-region-new")
	if err != nil {
		t.Fatalf("read new group: %v", err)
	}
	for _, tbl := range Tables {
		if !wms[tbl].IsZero() {
			t.Fatalf("new group's %s watermark = %v, want zero", tbl, wms[tbl])
		}
	}
}

// An empty group name is refused on both read and write rather than forming a
// shared key every unnamed group would collide on.
func TestEmuWatermarkEmptyGroupRefused(t *testing.T) {
	sc := newEmuDB(t)
	ctx := context.Background()
	if _, err := ReadWatermarks(ctx, sc, ""); !errors.Is(err, ErrNoWatermarkGroup) {
		t.Fatalf("read with empty group: err = %v, want ErrNoWatermarkGroup", err)
	}
	if err := WriteWatermark(ctx, sc, "", TableApiKeys, time.Now()); !errors.Is(err, ErrNoWatermarkGroup) {
		t.Fatalf("write with empty group: err = %v, want ErrNoWatermarkGroup", err)
	}
}

// LoadAll loads live rows and excludes tombstoned ones (bootstrap + self-heal).
func TestEmuLoadAllExcludesTombstones(t *testing.T) {
	sc := newEmuDB(t)
	live := uuid.NewString()
	dead := uuid.NewString()
	upsertEnterprise(t, sc, live, true, false)
	upsertEnterprise(t, sc, dead, true, true)

	c := New()
	if err := c.LoadAll(context.Background(), sc); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if _, ok := c.LookupEnterprise(live); !ok {
		t.Fatal("live enterprise missing after LoadAll")
	}
	if _, ok := c.LookupEnterprise(dead); ok {
		t.Fatal("tombstoned enterprise should be excluded by LoadAll")
	}
}

// Failover: after the first leader polls and checkpoints the watermark, a second
// leader resuming from that watermark re-emits nothing already seen and picks up
// only rows committed afterwards (no gap, no duplicate effect).
func TestEmuFailoverResume(t *testing.T) {
	sc := newEmuDB(t)
	ctx := context.Background()
	e1 := uuid.NewString()
	upsertEnterprise(t, sc, e1, true, false)

	p := NewPollingPuller(sc, time.Millisecond, 0)
	batch1, err := p.pollTable(ctx, TableEnterprises, time.Time{}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("poll 1: %v", err)
	}
	if len(batch1) != 1 {
		t.Fatalf("want 1 delta first poll, got %d", len(batch1))
	}
	wm := MaxCommitTsByTable(batch1)[TableEnterprises]
	const group = "jennah-test-region"
	if err := WriteWatermark(ctx, sc, group, TableEnterprises, wm); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}

	// A new row commits, then a "new leader" resumes from the checkpoint.
	e2 := uuid.NewString()
	upsertEnterprise(t, sc, e2, true, false)

	resume, err := ReadWatermarks(ctx, sc, group)
	if err != nil {
		t.Fatalf("resume read: %v", err)
	}
	batch2, err := p.pollTable(ctx, TableEnterprises, resume[TableEnterprises], time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("poll 2: %v", err)
	}
	if len(batch2) != 1 || batch2[0].Key != e2 {
		t.Fatalf("resume must yield only the new row %s, got %+v", e2, batch2)
	}
}

// Self-heal: a follower that misses a broadcast (delta never applied) converges
// on the next full reload from Spanner.
func TestEmuSelfHealConvergence(t *testing.T) {
	sc := newEmuDB(t)
	entID := uuid.NewString()
	upsertEnterprise(t, sc, entID, true, false)

	c := New()
	// Simulate a dropped broadcast: the delta for entID is never Apply'd.
	if _, ok := c.LookupEnterprise(entID); ok {
		t.Fatal("precondition: entID should be absent before reload")
	}
	// Self-heal reload converges it.
	if err := c.LoadAll(context.Background(), sc); err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if _, ok := c.LookupEnterprise(entID); !ok {
		t.Fatal("self-heal reload did not converge the missed row")
	}
}

// GCTombstones reaps rows tombstoned before the cutoff and keeps newer ones.
func TestEmuGCTombstones(t *testing.T) {
	sc := newEmuDB(t)
	ctx := context.Background()
	old := uuid.NewString()
	commitTs := upsertEnterprise(t, sc, old, true, true) // tombstoned now

	// Cutoff after the tombstone → reaped.
	n, err := GCTombstones(ctx, sc, commitTs.Add(time.Hour))
	if err != nil {
		t.Fatalf("gc: %v", err)
	}
	if n < 1 {
		t.Fatalf("want at least 1 row reaped, got %d", n)
	}
	row, err := sc.Single().ReadRow(ctx, "Enterprises", spanner.Key{old}, []string{"EnterpriseId"})
	if err == nil {
		t.Fatalf("tombstoned row should be gone after GC, still present: %v", row)
	}
}

// The dataset directory's poll carries CreatedAt — the dataset's GENERATION.
//
// This guards the pair that must agree: datasetDirCols (what the poll SELECTs) and
// scanDatasetDir (what it decodes into a Row). They were originally written without
// CreatedAt, which left the cached placement unable to say WHICH occupant of a
// reclaimable dataset id it described. A caller that keys a cached per-dataset answer
// on the generation gets a zero value from every cached row and silently caches under
// it, so the omission is invisible from the cache's own behavior — only a test that
// reads a real row back through the real scan catches it.
func TestEmuPollDatasetDirCarriesCreatedAt(t *testing.T) {
	sc := newEmuDB(t)
	ctx := context.Background()
	entID, dsID := uuid.NewString(), "ds-"+uuid.NewString()

	commitTs, err := sc.Apply(ctx, []*spanner.Mutation{
		spanner.InsertOrUpdateMap("DatasetDirectory", map[string]any{
			"EnterpriseId": entID,
			"DatasetId":    dsID,
			"Location":     "ap-northeast-1",
			"Database":     "projects/p/instances/i/databases/db0001",
			"Status":       "ACTIVE",
			"CreatedAt":    spanner.CommitTimestamp,
			"UpdatedAt":    spanner.CommitTimestamp,
		}),
	})
	if err != nil {
		t.Fatalf("insert dataset directory row: %v", err)
	}

	p := NewPollingPuller(sc, time.Millisecond, 0) // no safety margin for the test
	deltas, err := p.pollTable(ctx, TableDatasetDirectory, time.Time{}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("poll dataset directory: %v", err)
	}
	// Located by key rather than asserting a count: the emulator database is shared
	// with whatever else the suite wrote, so a count would be incidental.
	want := DatasetKey(entID, dsID)
	var got *Delta
	for i := range deltas {
		if deltas[i].Key == want {
			got = &deltas[i]
			break
		}
	}
	if got == nil {
		t.Fatalf("no delta for %s among %d deltas", want, len(deltas))
	}
	if got.Op != OpUpsert {
		t.Fatalf("Op = %v, want upsert", got.Op)
	}
	if got.Row.CreatedAt.IsZero() {
		t.Fatal("delta lost CreatedAt: the cached placement cannot identify which dataset generation it describes")
	}
	if !got.Row.CreatedAt.Equal(commitTs) {
		t.Fatalf("Row.CreatedAt = %v, want the row's commit timestamp %v", got.Row.CreatedAt, commitTs)
	}
	// The placement fields the column set already carried must not have shifted when
	// CreatedAt was inserted into the middle of it — a mis-ordered Columns() scan
	// decodes silently into the wrong fields.
	if got.Row.Location != "ap-northeast-1" || got.Row.Status != "ACTIVE" {
		t.Fatalf("placement fields decoded wrongly: %+v", got.Row)
	}
	if got.Row.Database != "projects/p/instances/i/databases/db0001" {
		t.Fatalf("Row.Database = %q, decoded wrongly", got.Row.Database)
	}
}
