package agentstore

import (
	"context"
	"errors"
	"testing"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/cpcache"
)

// add-memory-scopes phase 2: the scope kind.
//
// AgentInstances was already a generic scope root; this phase makes the kind
// explicit and admits a second one. What the tests below pin is not the column's
// existence but the three ways a kind can be WRONG: inherited from a previous
// occupant of a reclaimed id, invented for a row that predates the column, or
// disagreeing between the authoritative row and the directory projection that
// authorization actually reads.
//
// No subject scope is reachable through any public route yet (the /v1/scopes
// surface needs the proto), so these drive the store directly, which is also the
// only way to write a row with a NULL kind.

// mustSpawnKind inserts a scope of an explicit kind through the real write path.
func mustSpawnKind(t *testing.T, s *Store, dbPath, entID, scopeID, kind string) {
	t.Helper()
	a := &Agent{
		EnterpriseID:    entID,
		AgentInstanceID: scopeID,
		AgentName:       scopeID,
		Region:          "us-east-1",
		Status:          StatusActive,
		Kind:            kind,
	}
	if err := s.InsertAgent(context.Background(), dbPath, a); err != nil {
		t.Fatalf("InsertAgent(%s, kind=%s): %v", scopeID, kind, err)
	}
}

// dataPlaneKind reads the AUTHORITATIVE kind: the data-plane AgentInstances row,
// not the directory projection. Returns "" for a NULL column.
func dataPlaneKind(t *testing.T, s *Store, dbPath, entID, scopeID string) string {
	t.Helper()
	ctx := context.Background()
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		t.Fatalf("data-plane client: %v", err)
	}
	row, err := dp.Single().ReadRow(ctx, "AgentInstances", spanner.Key{entID, scopeID}, []string{"ScopeKind"})
	if err != nil {
		t.Fatalf("read AgentInstances(%s): %v", scopeID, err)
	}
	var kind spanner.NullString
	if err := row.Columns(&kind); err != nil {
		t.Fatalf("scan ScopeKind: %v", err)
	}
	return kind.StringVal
}

// directoryKind reads the kind out of the control-plane directory row directly,
// bypassing ScopeKindOf so a NULL is observable as "".
func directoryKind(t *testing.T, s *Store, entID, scopeID string) string {
	t.Helper()
	ctx := context.Background()
	row, err := s.cp.Single().ReadRow(ctx, "AgentDirectory", spanner.Key{entID, scopeID}, []string{"ScopeKind"})
	if err != nil {
		t.Fatalf("read AgentDirectory(%s): %v", scopeID, err)
	}
	var kind spanner.NullString
	if err := row.Columns(&kind); err != nil {
		t.Fatalf("scan ScopeKind: %v", err)
	}
	return kind.StringVal
}

// ScopeKindOf owns the empty-means-agent default so it has one definition rather
// than one per call site. A row written before the column has exactly one correct
// kind, because nothing but an agent could have been created before the kind existed.
func TestScopeKindOfDefaultsToAgent(t *testing.T) {
	if got := ScopeKindOf(""); got != ScopeKindAgent {
		t.Errorf("ScopeKindOf(%q) = %q, want %q", "", got, ScopeKindAgent)
	}
	if got := ScopeKindOf(ScopeKindSubject); got != ScopeKindSubject {
		t.Errorf("ScopeKindOf(%q) = %q, want it unchanged", ScopeKindSubject, got)
	}
	if !ValidScopeKind(ScopeKindAgent) || !ValidScopeKind(ScopeKindSubject) {
		t.Error("both defined kinds must validate")
	}
	if ValidScopeKind("") || ValidScopeKind("Agent") || ValidScopeKind("user") {
		t.Error("ValidScopeKind must reject anything but the two defined kinds; it gates caller input")
	}
}

// The kind is written to BOTH rows in one creation act: the authoritative
// data-plane row and the directory projection authorization reads.
func TestEmuScopeKindIsWrittenToBothRows(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()

	mustSpawnKind(t, s, dbPath, entA, "subj-alice", ScopeKindSubject)
	mustSpawnKind(t, s, dbPath, entA, "work-bot", ScopeKindAgent)

	if got := dataPlaneKind(t, s, dbPath, entA, "subj-alice"); got != ScopeKindSubject {
		t.Errorf("authoritative kind = %q, want %q", got, ScopeKindSubject)
	}
	if got := directoryKind(t, s, entA, "subj-alice"); got != ScopeKindSubject {
		t.Errorf("directory kind = %q, want %q; the projection must be written with the region pin", got, ScopeKindSubject)
	}
	got, err := s.GetAgent(ctx, entA, "subj-alice")
	if err != nil {
		t.Fatalf("GetAgent: %v", err)
	}
	if got.Kind != ScopeKindSubject {
		t.Errorf("resolved kind = %q, want %q", got.Kind, ScopeKindSubject)
	}

	// An unset kind on the way in is an agent, so every caller that predates the
	// field keeps writing what it always wrote.
	mustSpawnKind(t, s, dbPath, entA, "legacy-caller", "")
	if got := dataPlaneKind(t, s, dbPath, entA, "legacy-caller"); got != ScopeKindAgent {
		t.Errorf("kind for a caller that set none = %q, want %q", got, ScopeKindAgent)
	}
}

// A scope whose rows predate the column resolves as an agent and behaves exactly as
// it did before the column existed. This is what lets the column land ahead of the
// binaries that read it, and it is the only case a default is defensible for.
func TestEmuScopeWrittenBeforeTheKindResolvesAsAgent(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()

	// Write both rows with the kind column untouched, which is exactly the shape a
	// pre-migration spawn left behind. InsertAgent can no longer produce it.
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		t.Fatalf("data-plane client: %v", err)
	}
	if _, err := dp.Apply(ctx, []*spanner.Mutation{spanner.Insert("AgentInstances",
		[]string{"EnterpriseId", "AgentInstanceId", "AgentName", "Status", "CreatedAt"},
		[]any{entA, "ancient", "ancient", StatusActive, spanner.CommitTimestamp})}); err != nil {
		t.Fatalf("seed data-plane row: %v", err)
	}
	ts, err := s.cp.Apply(ctx, []*spanner.Mutation{spanner.InsertMap("AgentDirectory", map[string]any{
		"EnterpriseId":    entA,
		"AgentInstanceId": "ancient",
		"AgentName":       "ancient",
		"Region":          "us-east-1",
		"Status":          StatusActive,
		"CreatedAt":       spanner.CommitTimestamp,
		"UpdatedAt":       spanner.CommitTimestamp,
	})})
	if err != nil {
		t.Fatalf("seed directory row: %v", err)
	}
	_ = ts

	if got := directoryKind(t, s, entA, "ancient"); got != "" {
		t.Fatalf("seeded directory kind = %q, want NULL; the test premise is a row with no kind", got)
	}

	a, err := s.GetAgent(ctx, entA, "ancient")
	if err != nil {
		t.Fatalf("GetAgent on a pre-kind row: %v", err)
	}
	if a.Kind != ScopeKindAgent {
		t.Errorf("pre-kind scope resolved kind %q, want %q", a.Kind, ScopeKindAgent)
	}

	// And it still answers an agent-kind listing: IFNULL is what makes a NULL row
	// match the filter, so an existing workspace does not vanish from its own list.
	list, _, err := s.ListAgents(ctx, entA, 50, "", blanketGrants(), ScopeKindAgent)
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	if !listedAgent(list, "ancient") {
		t.Error("a scope written before the kind existed dropped out of the agent listing")
	}
}

// THE SHARP ONE. Immutability is a property of a scope, not of an identifier: a
// destroyed scope's directory row is tombstoned rather than removed, and InsertAgent
// resurrects it with InsertOrUpdateMap, which writes only the columns it names. Drop
// ScopeKind from that map and a reclaimed id keeps the PREVIOUS occupant's kind,
// so authorization would evaluate the caller's agent selectors against a subject
// scope. The test is a destroy/re-create ACROSS kinds; a same-kind re-create proves
// nothing.
func TestEmuReclaimedIdDoesNotInheritThePreviousScopesKind(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()

	mustSpawnKind(t, s, dbPath, entA, "recycled", ScopeKindAgent)
	if _, err := s.DestroyAgent(ctx, dbPath, entA, "recycled"); err != nil {
		t.Fatalf("DestroyAgent: %v", err)
	}
	mustSpawnKind(t, s, dbPath, entA, "recycled", ScopeKindSubject)

	authoritative := dataPlaneKind(t, s, dbPath, entA, "recycled")
	projected := directoryKind(t, s, entA, "recycled")
	if authoritative != ScopeKindSubject {
		t.Errorf("authoritative kind after reclaim = %q, want %q", authoritative, ScopeKindSubject)
	}
	if projected != ScopeKindSubject {
		t.Errorf("directory kind after reclaim = %q, want %q; the resurrect map dropped ScopeKind, "+
			"so the id inherited the destroyed scope's kind", projected, ScopeKindSubject)
	}
	if authoritative != projected {
		t.Errorf("authoritative %q and directory %q disagree; authorization reads the directory", authoritative, projected)
	}
	a, err := s.GetAgent(ctx, entA, "recycled")
	if err != nil {
		t.Fatalf("GetAgent after reclaim: %v", err)
	}
	if a.Kind != ScopeKindSubject {
		t.Errorf("resolved kind after reclaim = %q, want %q", a.Kind, ScopeKindSubject)
	}
}

// One identifier space across both kinds, enforced by the primary key of the
// authoritative row rather than by a lookup that could race. An id therefore names
// at most one scope of at most one kind, and the same mechanism is what makes kind
// immutable, since the only writer of the column refuses to run against a live id.
func TestEmuIdentifierSpaceIsSharedAndKindIsImmutable(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()

	mustSpawnKind(t, s, dbPath, entA, "taken", ScopeKindAgent)

	err := s.InsertAgent(ctx, dbPath, &Agent{
		EnterpriseID: entA, AgentInstanceID: "taken", AgentName: "taken", Region: "us-east-1",
		Status: StatusActive, Kind: ScopeKindSubject,
	})
	if !errors.Is(err, ErrAgentExists) {
		t.Fatalf("creating a subject over a live agent id = %v, want ErrAgentExists", err)
	}
	if got := dataPlaneKind(t, s, dbPath, entA, "taken"); got != ScopeKindAgent {
		t.Errorf("kind after a refused re-create = %q, want %q; a refused create must not rewrite the kind", got, ScopeKindAgent)
	}
	if got := directoryKind(t, s, entA, "taken"); got != ScopeKindAgent {
		t.Errorf("directory kind after a refused re-create = %q, want %q", got, ScopeKindAgent)
	}

	// The conflict is symmetric: the key does not care which kind arrived first.
	mustSpawnKind(t, s, dbPath, entA, "spoken-for", ScopeKindSubject)
	if err := s.InsertAgent(ctx, dbPath, &Agent{
		EnterpriseID: entA, AgentInstanceID: "spoken-for", AgentName: "spoken-for", Region: "us-east-1",
		Status: StatusActive, Kind: ScopeKindAgent,
	}); !errors.Is(err, ErrAgentExists) {
		t.Fatalf("creating an agent over a live subject id = %v, want ErrAgentExists", err)
	}

	// A different enterprise is a different identifier space entirely.
	mustSpawnKind(t, s, dbPath, entB, "taken", ScopeKindSubject)
	if got := dataPlaneKind(t, s, dbPath, entB, "taken"); got != ScopeKindSubject {
		t.Errorf("same id under another enterprise = %q, want %q", got, ScopeKindSubject)
	}
}

// Both resolution paths report the same kind for the same scope: the cache stores
// the column as-is and the reader applies the default, so a cache hit and a Spanner
// fall-through cannot disagree. This is the property that lets authorization pick a
// namespace with no data-plane read.
func TestEmuCachedAndLiveScopeKindAgree(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawnKind(t, s, dbPath, entA, "subj-cached", ScopeKindSubject)

	live, err := s.GetAgent(ctx, entA, "subj-cached")
	if err != nil {
		t.Fatalf("GetAgent (live): %v", err)
	}

	s.UseCache(cpcache.New())
	if _, err := s.GetAgent(ctx, entA, "subj-cached"); err != nil { // populates
		t.Fatalf("populating GetAgent: %v", err)
	}
	got := recordModes(s)
	cached, err := s.GetAgent(ctx, entA, "subj-cached")
	if err != nil {
		t.Fatalf("GetAgent (cached): %v", err)
	}
	if len(*got) != 0 {
		t.Errorf("read modes = %v, want none; the kind must resolve from the cache", modeNames(*got))
	}
	if cached.Kind != live.Kind || cached.Kind != ScopeKindSubject {
		t.Errorf("cached kind %q, live kind %q, want both %q", cached.Kind, live.Kind, ScopeKindSubject)
	}
}

// An enterprise holding both kinds returns an UNCHANGED agent listing: an existing
// caller's results cannot change because subject scopes came into existence. The
// same statement answers the other two filters, so there is one listing rather than
// one per surface.
func TestEmuAgentListingExcludesSubjectScopes(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()

	mustSpawnKind(t, s, dbPath, entA, "bot-one", ScopeKindAgent)
	mustSpawnKind(t, s, dbPath, entA, "bot-two", ScopeKindAgent)
	mustSpawnKind(t, s, dbPath, entA, "subj-one", ScopeKindSubject)

	agents, _, err := s.ListAgents(ctx, entA, 50, "", blanketGrants(), ScopeKindAgent)
	if err != nil {
		t.Fatalf("ListAgents(agent): %v", err)
	}
	if len(agents) != 2 || !listedAgent(agents, "bot-one") || !listedAgent(agents, "bot-two") {
		t.Errorf("agent listing = %v, want exactly the two workspaces", ids(agents))
	}
	if listedAgent(agents, "subj-one") {
		t.Error("a subject scope appeared in the agent listing")
	}

	subjects, _, err := s.ListAgents(ctx, entA, 50, "", blanketGrants(), ScopeKindSubject)
	if err != nil {
		t.Fatalf("ListAgents(subject): %v", err)
	}
	if len(subjects) != 1 || !listedAgent(subjects, "subj-one") {
		t.Errorf("subject listing = %v, want exactly subj-one", ids(subjects))
	}
	if subjects[0].Kind != ScopeKindSubject {
		t.Errorf("listed kind = %q, want %q; a client must not have to infer it from the id", subjects[0].Kind, ScopeKindSubject)
	}

	both, _, err := s.ListAgents(ctx, entA, 50, "", blanketGrants(), "")
	if err != nil {
		t.Fatalf("ListAgents(unfiltered): %v", err)
	}
	if len(both) != 3 {
		t.Errorf("unfiltered listing returned %d scopes, want 3", len(both))
	}
}

// A freshly created SUBJECT scope is usable on the caller's very next request, and
// its region pin comes back with it. The confirm-the-negative structure that makes
// this true is kind-agnostic (it is one directory read path), so what this pins is
// that a subject scope inherits it rather than needing a second implementation.
//
// The read PATTERN is the assertion, for the reason directoryread_test.go gives:
// the emulator serves every read from one process, so it cannot manufacture the
// lagging replica that makes a stale negative observable.
func TestEmuFreshSubjectScopeResolvesWithItsRegionPin(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()

	got := recordModes(s)
	// The absence BEFORE creation is confirmed authoritatively, not trusted.
	if _, err := s.GetAgent(ctx, entA, "subj-fresh"); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("GetAgent before creation = %v, want ErrAgentNotFound", err)
	}
	if len(*got) != 2 || (*got)[0] != readWeak || (*got)[1] != readStrong {
		t.Errorf("read modes = %v, want [weak strong]; a subject scope's absence must be confirmed too", modeNames(*got))
	}

	mustSpawnKind(t, s, dbPath, entA, "subj-fresh", ScopeKindSubject)
	a, err := s.GetAgent(ctx, entA, "subj-fresh")
	if err != nil {
		t.Fatalf("GetAgent immediately after creating a subject scope: %v", err)
	}
	if a.Region != "us-east-1" {
		t.Errorf("subject scope region = %q, want us-east-1; the pin is recorded with the kind", a.Region)
	}
	if a.Kind != ScopeKindSubject {
		t.Errorf("kind = %q, want %q", a.Kind, ScopeKindSubject)
	}
}

// A spawn that failed between the two planes leaves a scope whose kind does not
// RESOLVE, and that is fail-closed rather than a gap: the request naming it is
// refused instead of being defaulted to an agent.
//
// The stranded state is reproduced rather than injected: the store has no seam for
// failing the directory write, and what matters is the state a failure leaves, not
// the mechanics of arriving at it. InsertAgent rolls the data-plane row back
// best-effort; this is the shape when even that rollback fails.
func TestEmuStrandedScopeDoesNotResolveToADefaultKind(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()

	mustSpawnKind(t, s, dbPath, entA, "stranded", ScopeKindSubject)
	// Drop the directory row, leaving the authoritative data-plane row behind.
	if _, err := s.cp.Apply(ctx, []*spanner.Mutation{
		spanner.Delete("AgentDirectory", spanner.Key{entA, "stranded"})}); err != nil {
		t.Fatalf("strand the scope: %v", err)
	}

	if _, err := s.GetAgent(ctx, entA, "stranded"); !errors.Is(err, ErrAgentNotFound) {
		t.Errorf("GetAgent on a stranded scope = %v, want ErrAgentNotFound; an unresolvable kind must "+
			"refuse the request, never resolve as an agent", err)
	}
	list, _, err := s.ListAgents(ctx, entA, 50, "", blanketGrants(), ScopeKindAgent)
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	if listedAgent(list, "stranded") {
		t.Error("a stranded subject scope appeared in the agent listing")
	}
}

// ids renders a listing for a failure message.
func ids(as []*Agent) []string {
	out := make([]string, 0, len(as))
	for _, a := range as {
		out = append(out, a.AgentInstanceID)
	}
	return out
}

// fix-scope-listing-namespace: the listing resolves the governing namespace PER ROW
// from that row's kind.
//
// The listing is the one selector-enforcement point outside aclmw, and it was the
// last place that matched every row against a single namespace's grants. Both
// directions were wrong at once, which is why the cases below come in pairs: agent
// reach must not reveal a subject scope, and subject reach must reveal one without
// any agent reach at all.
//
// Every id here is deliberately shaped so that an AGENT selector covers the subject
// scope SYNTACTICALLY ("subj.*" is a perfectly legal agent-namespace subtree, and it
// matches "subj.alice"). That is the whole trap: the grammar is namespace-invariant,
// so a selector cannot tell you which namespace it was granted in, and only the
// row's kind can decide which grant applies to it.

// grantsFor builds a grant from per-namespace selector strings. An absent namespace
// is the empty set, which is default-deny in that namespace.
func grantsFor(t *testing.T, agentSels, subjectSels []string) authz.SelectorGrants {
	t.Helper()
	byNS := map[authz.Namespace]authz.SelectorSet{}
	if len(agentSels) > 0 {
		set, err := authz.ParseSelectorSet(authz.NamespaceAgent, agentSels)
		if err != nil {
			t.Fatalf("test setup: agent selectors %v: %v", agentSels, err)
		}
		byNS[authz.NamespaceAgent] = set
	}
	if len(subjectSels) > 0 {
		set, err := authz.ParseSelectorSet(authz.NamespaceSubject, subjectSels)
		if err != nil {
			t.Fatalf("test setup: subject selectors %v: %v", subjectSels, err)
		}
		byNS[authz.NamespaceSubject] = set
	}
	return authz.NewSelectorGrants(byNS)
}

// seedMixedDirectory writes a directory holding both kinds, interleaved in id order
// so a paged walk crosses from one kind to the other inside a page. It returns the
// agent ids and the subject ids it wrote.
func seedMixedDirectory(t *testing.T, s *Store, dbPath string) (agents, subjects []string) {
	t.Helper()
	agents = []string{"ag.bot-01", "ag.bot-02", "shared.one"}
	subjects = []string{"subj.alice", "subj.bob", "shared.two"}
	for _, id := range agents {
		mustSpawnKind(t, s, dbPath, entA, id, ScopeKindAgent)
	}
	for _, id := range subjects {
		mustSpawnKind(t, s, dbPath, entA, id, ScopeKindSubject)
	}
	return agents, subjects
}

// listAllKinds walks the unfiltered listing to exhaustion at page size 2, so every
// assertion below also proves the keyset walk terminates and repeats nothing.
func listAllKinds(t *testing.T, s *Store, grants authz.SelectorGrants) []string {
	t.Helper()
	ctx := context.Background()
	var got []string
	seen := map[string]bool{}
	token := ""
	for i := 0; ; i++ {
		page, next, err := s.ListAgents(ctx, entA, 2, token, grants, "")
		if err != nil {
			t.Fatalf("ListAgents: %v", err)
		}
		for _, a := range page {
			if seen[a.AgentInstanceID] {
				t.Fatalf("id %s returned twice by a keyset walk", a.AgentInstanceID)
			}
			seen[a.AgentInstanceID] = true
			got = append(got, a.AgentInstanceID)
		}
		if next == "" {
			return got
		}
		token = next
		if i > 20 {
			t.Fatal("pagination did not terminate")
		}
	}
}

func eqIDs(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

// Subject reach alone lists subject scopes, and no agent workspace. Before the fix
// this returned an EMPTY page: the store short-circuited on an empty agent set
// whatever else the caller held, so the credential the subject namespace exists for
// saw an empty world.
func TestEmuListScopesSubjectReachAloneListsSubjects(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	_, subjects := seedMixedDirectory(t, s, dbPath)
	_ = subjects

	got := listAllKinds(t, s, grantsFor(t, nil, []string{"subj.*"}))
	eqIDs(t, got, []string{"subj.alice", "subj.bob"})
}

// The over-disclosure half: an AGENT-namespace selector that syntactically covers a
// subject scope's id reveals nothing about it. Neither does blanket agent reach,
// which is the shape every root and admin holds and the one that made this defect
// invisible in a live run.
func TestEmuListScopesAgentReachRevealsNoSubject(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	agents, _ := seedMixedDirectory(t, s, dbPath)
	_ = agents

	// A subtree granted in the AGENT namespace, matching subject ids exactly.
	got := listAllKinds(t, s, grantsFor(t, []string{"subj.*"}, nil))
	if len(got) != 0 {
		t.Errorf("agent reach over %q listed %v; a syntactic match in the wrong namespace must decide nothing",
			"subj.*", got)
	}

	// Blanket agent reach: every agent workspace, no subject scope.
	got = listAllKinds(t, s, authz.AgentGrants(authz.NewSelectorSet(authz.BlanketSelector)))
	eqIDs(t, got, []string{"ag.bot-01", "ag.bot-02", "shared.one"})
}

// Reach in both namespaces returns each kind's matches, each decided by its own
// namespace. The ids are chosen so a union-of-both-sets implementation (the naive
// "fix") returns four rows where the correct answer is two.
func TestEmuListScopesResolvesEachRowInItsOwnNamespace(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	seedMixedDirectory(t, s, dbPath)

	// "shared.*" in the agent namespace, "subj.*" in the subject namespace. A folded
	// union would also return subj.* as agents and shared.two as a subject.
	got := listAllKinds(t, s, grantsFor(t, []string{"shared.*"}, []string{"subj.*"}))
	eqIDs(t, got, []string{"shared.one", "subj.alice", "subj.bob"})

	// The exact-id form of the same property, one row per namespace.
	got = listAllKinds(t, s, grantsFor(t, []string{"ag.bot-01"}, []string{"subj.bob"}))
	eqIDs(t, got, []string{"ag.bot-01", "subj.bob"})
}

// A row written before the ScopeKind column existed resolves as AGENT kind in the
// SELECTOR predicate, not merely in the kind filter. The two read the same IFNULL
// from the same bound parameter for exactly this reason: if the predicate saw a NULL
// as neither kind, a legacy workspace would fall through both branches and become
// invisible to every caller, including root.
func TestEmuListScopesNullKindRowIsAgentInTheSelectorPredicate(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()

	// The pre-migration shape: both rows written without the kind column.
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		t.Fatalf("data-plane client: %v", err)
	}
	if _, err := dp.Apply(ctx, []*spanner.Mutation{spanner.Insert("AgentInstances",
		[]string{"EnterpriseId", "AgentInstanceId", "AgentName", "Status", "CreatedAt"},
		[]any{entA, "legacy.bot", "legacy.bot", StatusActive, spanner.CommitTimestamp})}); err != nil {
		t.Fatalf("seed data-plane row: %v", err)
	}
	if _, err := s.cp.Apply(ctx, []*spanner.Mutation{spanner.InsertMap("AgentDirectory", map[string]any{
		"EnterpriseId":    entA,
		"AgentInstanceId": "legacy.bot",
		"AgentName":       "legacy.bot",
		"Region":          "us-east-1",
		"Status":          StatusActive,
		"CreatedAt":       spanner.CommitTimestamp,
		"UpdatedAt":       spanner.CommitTimestamp,
	})}); err != nil {
		t.Fatalf("seed directory row: %v", err)
	}
	if got := directoryKind(t, s, entA, "legacy.bot"); got != "" {
		t.Fatalf("seeded directory kind = %q, want NULL; the test premise is a row with no kind", got)
	}

	// Agent reach lists it, through the agent branch of the predicate.
	got := listAllKinds(t, s, grantsFor(t, []string{"legacy.*"}, nil))
	eqIDs(t, got, []string{"legacy.bot"})

	// Subject reach over the same id lists nothing: a NULL kind is an agent, so the
	// subject branch cannot claim it.
	got = listAllKinds(t, s, grantsFor(t, nil, []string{"legacy.*"}))
	if len(got) != 0 {
		t.Errorf("subject reach listed %v; a row with no kind is an agent, not a subject", got)
	}
}

// No reach in either namespace is an empty, exhausted page and not an error. This is
// what a freshly invited member holds, and the short-circuit that serves it is now
// conditioned on BOTH namespaces being empty rather than on the agent one.
func TestEmuListScopesNoReachInEitherNamespaceIsAnEmptyPage(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	seedMixedDirectory(t, s, dbPath)

	page, next, err := s.ListAgents(ctx, entA, 50, "", authz.SelectorGrants{}, "")
	if err != nil || len(page) != 0 || next != "" {
		t.Fatalf("no reach: page=%v next=%q err=%v, want an empty exhausted page", ids(page), next, err)
	}
}

// The kind filter narrows the rows; it never changes which namespace governs them.
// A caller holding only agent reach and asking for subject scopes gets nothing,
// rather than the subject scopes their agent selectors happen to match.
func TestEmuListScopesKindFilterDoesNotChangeTheGoverningNamespace(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	seedMixedDirectory(t, s, dbPath)

	page, _, err := s.ListAgents(ctx, entA, 50, "", grantsFor(t, []string{"subj.*"}, nil), ScopeKindSubject)
	if err != nil {
		t.Fatalf("ListAgents(kind=subject): %v", err)
	}
	if len(page) != 0 {
		t.Errorf("agent reach asking for subject scopes listed %v; the kind filter is not a namespace switch", ids(page))
	}

	// And the mirror: subject reach asking for agent scopes.
	page, _, err = s.ListAgents(ctx, entA, 50, "", grantsFor(t, nil, []string{"ag.*"}), ScopeKindAgent)
	if err != nil {
		t.Fatalf("ListAgents(kind=agent): %v", err)
	}
	if len(page) != 0 {
		t.Errorf("subject reach asking for agent workspaces listed %v", ids(page))
	}
}
