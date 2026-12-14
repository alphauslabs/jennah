package agentstore

import (
	"context"
	"errors"
	"testing"

	"github.com/alphauslabs/jennah/pkg/cpcache"
)

// fix-directory-read-your-writes — a completed write is never contradicted by a
// negative directory answer or by a listing.
//
// WHY THE ASSERTIONS ARE ABOUT READ MODES. The bug only manifests when a replica
// lags, and the emulator serves every read from one process, so it cannot reproduce
// the failure at all: a naive "insert then read" test passes both before and after
// the fix and proves nothing. What IS observable, and is exactly the fix, is the read
// PATTERN — one weak read when the row is found, a weak read plus one strong
// confirmation when it is not. The onDirectoryRead seam records that, and these tests
// assert it against real Spanner reads on the emulator.
//
// The live reproduction is `jennah dp-smoke`'s subtree-selector step, which lists a
// probe agent microseconds after inserting it and fails intermittently on a
// leader-remote MIG. It must pass unmodified after this change.

// recordModes attaches the seam and returns the accumulating slice of read modes.
func recordModes(s *Store) *[]readMode {
	var got []readMode
	s.onDirectoryRead = func(m readMode) { got = append(got, m) }
	return &got
}

func modeNames(ms []readMode) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.String())
	}
	return out
}

func seedAgent(t *testing.T, s *Store, dbPath, ent, id string) {
	t.Helper()
	if err := s.InsertAgent(context.Background(), dbPath, &Agent{
		EnterpriseID: ent, AgentInstanceID: id, AgentName: "read-mode", Region: "us-central-1", Status: StatusActive,
	}); err != nil {
		t.Fatalf("InsertAgent(%s): %v", id, err)
	}
}

// A lookup that FINDS the agent issues exactly one weak read: the hot path pays
// nothing for the confirmation, because a found row's region is fixed at spawn and
// cannot be stale in a way that misroutes.
func TestEmuFoundLookupIssuesOneWeakRead(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	seedAgent(t, s, dbPath, entA, "found-agent")

	got := recordModes(s)
	a, err := s.GetAgent(ctx, entA, "found-agent")
	if err != nil {
		t.Fatalf("GetAgent: %v", err)
	}
	if a.AgentInstanceID != "found-agent" {
		t.Fatalf("resolved %q, want found-agent", a.AgentInstanceID)
	}
	if len(*got) != 1 || (*got)[0] != readWeak {
		t.Errorf("read modes = %v, want exactly [weak] — a found lookup must not pay for a confirmation", modeNames(*got))
	}
}

// A lookup that finds NOTHING confirms the absence with one strong read before
// reporting it. This is the fix: before it, a spawn the platform had acknowledged
// could be reported as not found for up to readMaxStaleness.
func TestEmuAbsentLookupConfirmsWithStrongRead(t *testing.T) {
	s, _ := newEmulatorStore(t)
	ctx := context.Background()

	got := recordModes(s)
	_, err := s.GetAgent(ctx, entA, "no-such-agent")
	if !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("GetAgent = %v, want ErrAgentNotFound", err)
	}
	if len(*got) != 2 || (*got)[0] != readWeak || (*got)[1] != readStrong {
		t.Errorf("read modes = %v, want [weak strong] — an absence must be confirmed authoritatively before it is reported", modeNames(*got))
	}
}

// A TOMBSTONE is confirmed too, not just an absent row. InsertAgent resurrects a
// tombstoned id by writing DeletedAt=NULL, so a weak read can return a tombstone for
// an agent that is live again — the same stale negative wearing a different shape.
func TestEmuTombstonedLookupConfirmsWithStrongRead(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	seedAgent(t, s, dbPath, entA, "doomed")
	if _, err := s.DestroyAgent(ctx, dbPath, entA, "doomed"); err != nil {
		t.Fatalf("DestroyAgent: %v", err)
	}

	got := recordModes(s)
	_, err := s.GetAgent(ctx, entA, "doomed")
	if !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("GetAgent on a tombstone = %v, want ErrAgentNotFound", err)
	}
	if len(*got) != 2 || (*got)[0] != readWeak || (*got)[1] != readStrong {
		t.Errorf("read modes = %v, want [weak strong] — a tombstone can be stale too", modeNames(*got))
	}

	// And confirmation must not RESURRECT it: the authoritative read finds the same
	// tombstone, so a destroyed agent stays destroyed.
	if _, err := s.GetAgent(ctx, entA, "doomed"); !errors.Is(err, ErrAgentNotFound) {
		t.Errorf("a confirmed tombstone resolved as live: %v", err)
	}
}

// On a deployment configured with no staleness bound the first read is already
// authoritative, so confirming it would be a second identical read.
func TestEmuStrongByDefaultIssuesOneRead(t *testing.T) {
	s, _ := newEmulatorStore(t)
	ctx := context.Background()
	s.SetReadMaxStaleness(0)

	got := recordModes(s)
	if _, err := s.GetAgent(ctx, entA, "no-such-agent"); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("GetAgent = %v, want ErrAgentNotFound", err)
	}
	if len(*got) != 1 {
		t.Errorf("read modes = %v, want exactly one read — with no bound configured there is nothing to confirm", modeNames(*got))
	}
}

// A CACHE HIT touches Spanner not at all. This is the assertion that makes the
// whole design affordable: the steady-state routing path is a cache hit, so neither
// the weak read nor its confirmation is on it.
func TestEmuCacheHitIssuesNoRead(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	seedAgent(t, s, dbPath, entA, "cached-agent")

	s.UseCache(cpcache.New())
	// Populate through the live path, which caches what it read.
	if _, err := s.GetAgent(ctx, entA, "cached-agent"); err != nil {
		t.Fatalf("populating GetAgent: %v", err)
	}

	got := recordModes(s)
	a, err := s.GetAgent(ctx, entA, "cached-agent")
	if err != nil {
		t.Fatalf("GetAgent on a cached entry: %v", err)
	}
	if a.Region != "us-central-1" {
		t.Errorf("cached entry resolved region %q, want us-central-1", a.Region)
	}
	if len(*got) != 0 {
		t.Errorf("read modes = %v, want none — a cache hit must not read Spanner at all", modeNames(*got))
	}
}

// The listing reads strongly, so it reflects the caller's own completed writes.
// A listing cannot use the confirm-the-negative structure: a set short by one row is
// indistinguishable from a correct one.
func TestEmuListAgentsReadsStrongly(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	seedAgent(t, s, dbPath, entA, "listed-agent")

	got := recordModes(s)
	list, _, err := s.ListAgents(ctx, entA, 50, "", blanketGrants(), ScopeKindAgent)
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	if len(*got) != 1 || (*got)[0] != readStrong {
		t.Errorf("read modes = %v, want exactly [strong]", modeNames(*got))
	}
	if !listedAgent(list, "listed-agent") {
		t.Error("a just-inserted agent is missing from the listing")
	}
}

// A destroyed agent leaves the listing at once rather than lingering for a bound.
func TestEmuListAgentsOmitsJustDestroyedAgent(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	seedAgent(t, s, dbPath, entA, "transient")
	if _, err := s.DestroyAgent(ctx, dbPath, entA, "transient"); err != nil {
		t.Fatalf("DestroyAgent: %v", err)
	}

	list, _, err := s.ListAgents(ctx, entA, 50, "", blanketGrants(), ScopeKindAgent)
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	if listedAgent(list, "transient") {
		t.Error("a destroyed agent is still listed; the listing is not reflecting the completed tombstone")
	}
}

// Spawn then immediately resolve and list, the sequence `agent-workspace` promises
// works. This passes on the emulator BEFORE the fix as well — one process cannot lag
// behind itself — so it is a regression guard, not a reproduction. The reproduction
// is dp-smoke's selector step against a leader-remote MIG.
func TestEmuSpawnThenUseResolvesAndLists(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	seedAgent(t, s, dbPath, entA, "fresh.agent-01")

	if _, err := s.GetAgent(ctx, entA, "fresh.agent-01"); err != nil {
		t.Fatalf("a freshly spawned agent did not resolve: %v", err)
	}
	list, _, err := s.ListAgents(ctx, entA, 50, "", blanketGrants(), ScopeKindAgent)
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	if !listedAgent(list, "fresh.agent-01") {
		t.Error("a freshly spawned agent is absent from the listing")
	}
}

func listedAgent(list []*Agent, id string) bool {
	for _, a := range list {
		if a.AgentInstanceID == id {
			return true
		}
	}
	return false
}
