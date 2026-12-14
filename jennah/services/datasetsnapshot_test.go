package services

import (
	"strings"
	"testing"
	"time"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fix-dataset-read-snapshot §2 and §1 — ONE instant across a query's sections,
// and a staleness setting judged before it reaches the backend.
//
// The property under test is not "a bound is passed through" but that the
// sections of one query CANNOT observe different instants. Two independent
// single-use reads carrying the same bound land on two timestamps — max staleness
// and exact staleness both resolve per read — so uniformity has to come from
// pinning later reads to the instant the first resolved to. These checks are what
// keep that from silently regressing to two reads that merely land close together.

// A first read takes the caller's bound verbatim; every later read is pinned to
// the instant the first one resolved to.
func TestReadSnapshotPinsLaterSections(t *testing.T) {
	lead := time.Date(2026, 8, 4, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		bound dsstore.ReadStaleness
	}{
		{"strong", dsstore.StrongRead()},
		{"max staleness", dsstore.MaxStaleness(10 * time.Second)},
		{"exact staleness", dsstore.ExactStaleness(10 * time.Second)},
		{"read timestamp", dsstore.ReadTimestamp(lead)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := &readSnapshot{bound: tc.bound}

			b, err := snap.next()
			if err != nil {
				t.Fatalf("the leading read was refused a bound: %v", err)
			}
			if b != tc.bound {
				t.Errorf("leading read bound = %+v, want the caller's %+v verbatim", b, tc.bound)
			}
			snap.observe(lead)

			// The second section, and a third — add-app-datastore-graph adds one to
			// this same envelope, and it must inherit the pin rather than resolve its
			// own instant.
			want := dsstore.ReadTimestamp(lead)
			for i, section := range []string{"second", "third"} {
				b, err := snap.next()
				if err != nil {
					t.Fatalf("the %s read was refused a bound: %v", section, err)
				}
				if b.IsStrong() {
					t.Fatalf("the %s read was handed no bound, so it would resolve its own instant", section)
				}
				if b != want {
					t.Errorf("the %s read bound = %+v, want %+v (the leading read's instant)", section, b, want)
				}
				// A later section reports its own instant too; the pin must not drift.
				snap.observe(lead.Add(time.Duration(i+1) * time.Second))
			}
			if !snap.instant().Equal(lead) {
				t.Errorf("instant() = %v, want the leading read's %v — the reported timestamp must describe every section", snap.instant(), lead)
			}
		})
	}
}

// A leading read that reports no instant leaves nothing to pin to, so the next
// section is refused rather than issued unpinned. A caller cannot tell silently
// skewed sections from a consistent result, so the platform must not serve them.
func TestReadSnapshotRefusesWhenNoInstantEstablished(t *testing.T) {
	snap := &readSnapshot{bound: dsstore.MaxStaleness(time.Second)}
	if _, err := snap.next(); err != nil {
		t.Fatalf("the leading read was refused a bound: %v", err)
	}
	snap.observe(time.Time{}) // the read happened but reported no timestamp

	if _, err := snap.next(); err == nil {
		t.Fatal("a second section was handed a bound with no instant to pin to, which would serve two snapshots as one")
	}
	if !snap.instant().IsZero() {
		t.Errorf("instant() = %v, want zero so the response reports no timestamp it cannot stand behind", snap.instant())
	}
}

// A single-section query is unchanged: it reports the instant its one read
// resolved to, and a read that reports none is still served.
func TestReadSnapshotSingleSectionUnchanged(t *testing.T) {
	ts := time.Date(2026, 8, 4, 10, 0, 0, 0, time.UTC)
	snap := &readSnapshot{}
	if b, err := snap.next(); err != nil || !b.IsStrong() {
		t.Fatalf("next() = (%+v, %v), want an unbounded strong read and no error", b, err)
	}
	snap.observe(ts)
	if !snap.instant().Equal(ts) {
		t.Errorf("instant() = %v, want %v", snap.instant(), ts)
	}

	none := &readSnapshot{}
	if _, err := none.next(); err != nil {
		t.Fatalf("next() errored on a first read: %v", err)
	}
	none.observe(time.Time{})
	if !none.instant().IsZero() {
		t.Error("a read reporting no timestamp produced an instant")
	}
}

// Staleness is judged against the window the platform can serve, BEFORE any read,
// so a bound outside it is refused in the platform's own terms rather than
// relayed as a backend storage error naming internals the caller cannot act on.
func TestToStalenessRefusesOutsideTheServableWindow(t *testing.T) {
	now := time.Date(2026, 8, 4, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		in    *datastorepb.ReadStaleness
		names string // the refusal must name the window, or say what is wrong
	}{
		{
			"max staleness beyond the window",
			&datastorepb.ReadStaleness{Mode: &datastorepb.ReadStaleness_MaxStaleness{
				MaxStaleness: durationpb.New(datasetReadWindow + time.Minute)}},
			datasetReadWindow.String(),
		},
		{
			"exact staleness beyond the window",
			&datastorepb.ReadStaleness{Mode: &datastorepb.ReadStaleness_ExactStaleness{
				ExactStaleness: durationpb.New(2 * datasetReadWindow)}},
			datasetReadWindow.String(),
		},
		{
			"read timestamp older than the window",
			&datastorepb.ReadStaleness{Mode: &datastorepb.ReadStaleness_ReadTimestamp{
				ReadTimestamp: timestamppb.New(now.Add(-datasetReadWindow - time.Minute))}},
			datasetReadWindow.String(),
		},
		{
			"negative max staleness",
			&datastorepb.ReadStaleness{Mode: &datastorepb.ReadStaleness_MaxStaleness{
				MaxStaleness: durationpb.New(-time.Second)}},
			"negative",
		},
		{
			"negative exact staleness",
			&datastorepb.ReadStaleness{Mode: &datastorepb.ReadStaleness_ExactStaleness{
				ExactStaleness: durationpb.New(-time.Hour)}},
			"negative",
		},
		{
			"read timestamp beyond the skew allowance",
			&datastorepb.ReadStaleness{Mode: &datastorepb.ReadStaleness_ReadTimestamp{
				ReadTimestamp: timestamppb.New(now.Add(datasetReadSkew + time.Second))}},
			"future",
		},
		{
			"a mode-less staleness",
			&datastorepb.ReadStaleness{},
			"names no mode",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := toStaleness(tc.in, now)
			if err == nil {
				t.Fatal("an unservable staleness setting was accepted, so it would fail later inside Spanner")
			}
			if !got.IsStrong() {
				t.Error("a refused setting still reported a usable bound")
			}
			if !strings.Contains(err.Error(), tc.names) {
				t.Errorf("refusal %q does not mention %q, so a caller cannot correct the request", err, tc.names)
			}
			// The refusal is the platform's own, not a relayed backend error.
			if strings.Contains(strings.ToLower(err.Error()), "spanner") {
				t.Errorf("refusal %q names the backend", err)
			}
		})
	}
}

// The settings the platform can serve are served, including the one that makes a
// paginated walk stable: a timestamp the platform itself reported earlier.
func TestToStalenessAcceptsServableSettings(t *testing.T) {
	now := time.Date(2026, 8, 4, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		in   *datastorepb.ReadStaleness
		want dsstore.ReadStaleness
	}{
		{
			"a bound inside the window",
			&datastorepb.ReadStaleness{Mode: &datastorepb.ReadStaleness_MaxStaleness{
				MaxStaleness: durationpb.New(15 * time.Second)}},
			dsstore.MaxStaleness(15 * time.Second),
		},
		{
			"a zero bound keeps its own meaning",
			&datastorepb.ReadStaleness{Mode: &datastorepb.ReadStaleness_MaxStaleness{
				MaxStaleness: durationpb.New(0)}},
			dsstore.MaxStaleness(0),
		},
		{
			"a zero exact staleness keeps its own meaning",
			&datastorepb.ReadStaleness{Mode: &datastorepb.ReadStaleness_ExactStaleness{
				ExactStaleness: durationpb.New(0)}},
			dsstore.ExactStaleness(0),
		},
		{
			"a timestamp just inside the window",
			&datastorepb.ReadStaleness{Mode: &datastorepb.ReadStaleness_ReadTimestamp{
				ReadTimestamp: timestamppb.New(now.Add(-datasetReadWindow + time.Minute))}},
			dsstore.ReadTimestamp(now.Add(-datasetReadWindow + time.Minute)),
		},
		{
			"a timestamp within the skew allowance",
			&datastorepb.ReadStaleness{Mode: &datastorepb.ReadStaleness_ReadTimestamp{
				ReadTimestamp: timestamppb.New(now.Add(datasetReadSkew / 2))}},
			dsstore.ReadTimestamp(now.Add(datasetReadSkew / 2)),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := toStaleness(tc.in, now)
			if err != nil {
				t.Fatalf("a servable staleness setting was refused: %v", err)
			}
			if got.IsStrong() {
				t.Fatal("an accepted setting reported no bound, so the read would be strong")
			}
			if got != tc.want {
				t.Errorf("bound = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Absent staleness is the default and does not enter validation: a strong,
// externally consistent read, expressed by carrying no bound at all.
func TestToStalenessAbsentReadsStrongly(t *testing.T) {
	got, err := toStaleness(nil, time.Date(2026, 8, 4, 10, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("an absent staleness was refused: %v", err)
	}
	if !got.IsStrong() {
		t.Error("an absent staleness produced a bound; the default must be a strong read")
	}
}

// The ceiling has to stay below the backing database's version_retention_period,
// which this platform never sets and which is therefore Spanner's one-hour
// default. A ceiling at or above it would relay a storage error instead of
// refusing, which is the whole failure this constant exists to prevent.
func TestDatasetReadWindowStaysInsideRetention(t *testing.T) {
	const spannerDefaultRetention = time.Hour
	if datasetReadWindow >= spannerDefaultRetention {
		t.Fatalf("datasetReadWindow = %v, which is not inside Spanner's default retention of %v; "+
			"raising it requires raising version_retention_period in the DDL first",
			datasetReadWindow, spannerDefaultRetention)
	}
	if datasetReadSkew <= 0 {
		t.Errorf("datasetReadSkew = %v, want a positive clock-skew allowance", datasetReadSkew)
	}
}
