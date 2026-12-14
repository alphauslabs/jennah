package dsstore

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"google.golang.org/grpc/codes"
)

// add-commit-idempotency §3 — the commit-key table against real Spanner. Spike 1.1
// settled that a row deletion policy is declarable this way; these tests hold the
// shipped DDL to it and cover the two properties a unit test cannot reach: that the
// table is invisible to every tenant surface, and that teardown really takes its
// rows with it.

// provisionCommitKeys applies the shipped provisioning path to the emulator
// database, which doubles as the data plane here (newEmuStore resolves every
// database path to one client).
func provisionCommitKeys(t *testing.T, s *Store, retentionDays int) {
	t.Helper()
	if err := s.EnsureDataPlaneCommitKeys(context.Background(), emuDBPath(), retentionDays); err != nil {
		t.Fatalf("provision commit keys: %v", err)
	}
}

// writeCommitKey plants a key record the way a keyed commit will (§4), so §3 can be
// tested before the write path exists.
func writeCommitKey(t *testing.T, s *Store, ent, ds, key string) {
	t.Helper()
	client, err := s.dataPlane(context.Background(), emuDBPath())
	if err != nil {
		t.Fatalf("data-plane client: %v", err)
	}
	if _, err := client.Apply(context.Background(), []*spanner.Mutation{
		spanner.Insert(CommitKeysTable,
			[]string{"EnterpriseId", "DatasetId", "IdempotencyKey", "Fingerprint", "CommitTimestamp"},
			[]any{ent, ds, key, "fp", spanner.CommitTimestamp}),
	}); err != nil {
		t.Fatalf("write commit key %s: %v", key, err)
	}
}

// commitKeyExists reports whether a key record is readable.
func commitKeyExists(t *testing.T, s *Store, ent, ds, key string) bool {
	t.Helper()
	client, err := s.dataPlane(context.Background(), emuDBPath())
	if err != nil {
		t.Fatalf("data-plane client: %v", err)
	}
	_, err = client.Single().ReadRow(context.Background(), CommitKeysTable,
		spanner.Key{ent, ds, key}, []string{"IdempotencyKey"})
	if err != nil {
		if spanner.ErrCode(err) == codes.NotFound {
			return false
		}
		t.Fatalf("read commit key %s: %v", key, err)
	}
	return true
}

// §3.2 — the shipped DDL applies to a database that already holds the platform
// schema, a rerun is idempotent, and a changed retention value actually retunes the
// policy rather than being silently ignored.
func TestEmuCommitKeysProvisioningIsIdempotentAndRetunes(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()

	provisionCommitKeys(t, s, 1)
	// A migrate rerun with the same value must be a no-op, not an error: `jennah
	// migrate` is run repeatedly by design.
	provisionCommitKeys(t, s, 1)

	policy := func() string {
		client, err := s.dataPlane(ctx, emuDBPath())
		if err != nil {
			t.Fatalf("data-plane client: %v", err)
		}
		it := client.Single().Query(ctx, spanner.Statement{
			SQL: `SELECT ROW_DELETION_POLICY_EXPRESSION FROM INFORMATION_SCHEMA.TABLES
			      WHERE TABLE_SCHEMA = '' AND TABLE_NAME = @t`,
			Params: map[string]any{"t": CommitKeysTable},
		})
		defer it.Stop()
		row, err := it.Next()
		if err != nil {
			t.Skipf("INFORMATION_SCHEMA has no row deletion policy column here: %v", err)
		}
		var expr spanner.NullString
		if err := row.Columns(&expr); err != nil {
			t.Fatalf("scan policy: %v", err)
		}
		return expr.StringVal
	}

	before := policy()
	if before == "" {
		t.Fatal("the table was provisioned with NO row deletion policy; retention would never be enforced")
	}
	t.Logf("policy at 1 day: %s", before)

	// The retune. This is the assertion that matters: CREATE TABLE IF NOT EXISTS
	// keeps the old policy, so without the unconditional REPLACE the configured
	// window and the deployed window would diverge on every existing database.
	provisionCommitKeys(t, s, 5)
	after := policy()
	if after == before {
		t.Errorf("the policy did not change when retention went 1 -> 5 days (still %q); a config change would be silently ignored", after)
	}
	t.Logf("policy at 5 days: %s", after)
}

// §3.2 — a key row round-trips, and CommitTimestamp really is written by the commit.
// The column is the TTL anchor, so a row that could not carry a commit timestamp
// would have no retention behavior at all.
func TestEmuCommitKeyRowRoundTrips(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	mustInsert(t, s, "e1", "acme.prod")

	before := time.Now().UTC().Add(-time.Minute)
	writeCommitKey(t, s, "e1", "acme.prod", "k-1")

	client, err := s.dataPlane(ctx, emuDBPath())
	if err != nil {
		t.Fatalf("data-plane client: %v", err)
	}
	row, err := client.Single().ReadRow(ctx, CommitKeysTable,
		spanner.Key{"e1", "acme.prod", "k-1"}, []string{"CommitTimestamp", "Fingerprint"})
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var ts time.Time
	var fp string
	if err := row.Columns(&ts, &fp); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if !ts.After(before) {
		t.Errorf("CommitTimestamp = %s, expected the commit's own timestamp (after %s)", ts, before)
	}
	if fp != "fp" {
		t.Errorf("Fingerprint = %q, want %q", fp, "fp")
	}
}

// §3.3 — INVISIBLE TO EVERY TENANT SURFACE. The table lives in the same default
// schema as tenant tables, so invisibility is a property to enforce rather than one
// the layout provides.
func TestEmuCommitKeysAreInvisibleToTenantSurfaces(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	d := teardownFixture(t, s, "e1", "acme.prod", 1)
	writeCommitKey(t, s, "e1", "acme.prod", "k-1")

	// Absent from the catalog, and therefore from GetSchema — which is built from
	// exactly this listing (jennah/services/schema.go), so the catalog is the only
	// place this has to hold.
	tables, err := s.ListTables(ctx, "e1", "acme.prod")
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	for _, tbl := range tables {
		if tbl.LogicalName == CommitKeysTable || tbl.PhysicalName == CommitKeysTable {
			t.Errorf("the catalog lists the platform's commit-key table: %+v", tbl)
		}
	}
	if len(tables) != 1 {
		t.Fatalf("catalog holds %d tables, want just the fixture's", len(tables))
	}
	res := NewResolver(tables)

	// Unreachable through data:query, with the SAME answer an unknown table gets.
	// The assertion is equality once the echoed name is normalized away: each error
	// quotes the name the CALLER asked for, which discloses nothing, but any further
	// difference — a distinct sentinel, an "exists but is not yours", a mention of
	// the platform — would tell a caller this database holds a table it may not read.
	_, _, errPlatform := s.QueryData(ctx, d.Database, "e1", "acme.prod", res,
		&Query{Table: CommitKeysTable}, StrongRead())
	_, _, errUnknown := s.QueryData(ctx, d.Database, "e1", "acme.prod", res,
		&Query{Table: "no_such_table"}, StrongRead())
	if !errors.Is(errPlatform, ErrTableNotFound) {
		t.Fatalf("querying %s returned %v, want ErrTableNotFound", CommitKeysTable, errPlatform)
	}
	if !errors.Is(errUnknown, ErrTableNotFound) {
		t.Fatalf("querying an unknown table returned %v, want ErrTableNotFound", errUnknown)
	}
	normalized := strings.Replace(errPlatform.Error(), CommitKeysTable, "no_such_table", 1)
	if normalized != errUnknown.Error() {
		t.Errorf("the errors differ beyond the echoed name, so the platform table is distinguishable from a name that does not exist:\n platform: %v\n unknown:  %v",
			errPlatform, errUnknown)
	}

	// The record itself is still there — invisible, not absent.
	if !commitKeyExists(t, s, "e1", "acme.prod", "k-1") {
		t.Error("the commit-key record is missing; this test would prove nothing")
	}
}

// §3.4 — THE RECLAIM CYCLE. A dataset id taken back must not inherit its
// predecessor's keys: the first commit of the new dataset would be answered from a
// record describing a commit against data that no longer exists.
func TestEmuCommitKeysDoNotSurviveAReclaimedDatasetID(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)

	d := teardownFixture(t, s, "e1", "acme.prod", 2)
	writeCommitKey(t, s, "e1", "acme.prod", "shared-key")
	if !commitKeyExists(t, s, "e1", "acme.prod", "shared-key") {
		t.Fatal("fixture did not record the key")
	}

	if _, _, err := s.DropDatasetTables(ctx, d); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if commitKeyExists(t, s, "e1", "acme.prod", "shared-key") {
		t.Fatal("teardown left the dataset's commit key behind")
	}

	// Take the id back and use the SAME key. It must be writable, which is what
	// "commits normally rather than being answered from the previous dataset's
	// record" reduces to at this layer.
	if err := s.TombstoneDataset(ctx, "e1", "acme.prod"); err != nil {
		t.Fatalf("tombstone: %v", err)
	}
	if err := s.InsertDataset(ctx, &Dataset{
		EnterpriseID: "e1", DatasetID: "acme.prod", DisplayName: "reborn",
		Location: "regional-us-central1", Database: "db0001", Status: StatusActive,
	}); err != nil {
		t.Fatalf("re-create: %v", err)
	}
	declareNotes(t, s, "e1", "acme.prod", 1)
	writeCommitKey(t, s, "e1", "acme.prod", "shared-key")
	if !commitKeyExists(t, s, "e1", "acme.prod", "shared-key") {
		t.Error("the reclaimed dataset could not record the same key")
	}
}

// §3.4 — a RESUMED teardown must still purge. Teardown drops tables, then purges the
// catalog, and the two are not one atomic act; a run interrupted after the catalog
// purge re-enters with zero declared tables and takes the early return. So the key
// purge has to happen before that return, or an interrupted teardown leaves the keys
// behind permanently — which is the state a reclaimed dataset id then inherits.
//
// The fixture below is that state directly: key records present, catalog empty.
func TestEmuCommitKeysArePurgedForADatasetWithNoTables(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	mustInsert(t, s, "e1", "empty.ds")
	writeCommitKey(t, s, "e1", "empty.ds", "k-1")

	d, err := s.GetDataset(ctx, "e1", "empty.ds")
	if err != nil {
		t.Fatalf("get dataset: %v", err)
	}
	d.Database = emuDBPath()
	dropped, rows, err := s.DropDatasetTables(ctx, d)
	if err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if dropped != 0 || len(rows) != 0 {
		t.Fatalf("teardown reported %d tables / %v rows for a dataset with none", dropped, rows)
	}
	if commitKeyExists(t, s, "e1", "empty.ds", "k-1") {
		t.Error("teardown skipped the commit-key purge for a dataset with no declared tables")
	}
}

// §3.4 — a database that has not been provisioned for commit idempotency must not
// fail teardown. Provisioning is an operator step, so a dataset can predate it, and
// refusing the erasure over an absent platform table would block a caller's deletion
// for a reason that has nothing to do with their data.
func TestEmuTeardownSurvivesAnUnprovisionedCommitKeyTable(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	// Deliberately NOT provisioned.
	d := teardownFixture(t, s, "e1", "acme.prod", 1)

	if _, _, err := s.DropDatasetTables(ctx, d); err != nil {
		t.Fatalf("teardown failed with no commit-key table present: %v", err)
	}
	tables, err := s.ListTables(ctx, "e1", "acme.prod")
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	if len(tables) != 0 {
		t.Errorf("catalog still holds %d table(s); the teardown did not complete", len(tables))
	}
}
