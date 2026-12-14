package approvals

import (
	"context"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/pagetoken"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-approval-list-filters: the request key prefix filter and the settlement
// walk (decided_after, resume token). Design D2 to D4 and D9.
//
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./internal/approvals/ -run TestEmuListFilters -v

// listIDs runs one List call and returns the approval ids it listed.
func listIDs(t *testing.T, s *Store, f ListFilter, pageSize int32, tok string) ([]string, *ListPage) {
	t.Helper()
	page, err := s.List(context.Background(), entA, f, pageSize, tok)
	if err != nil {
		t.Fatalf("List(%+v, %d, %q): %v", f, pageSize, tok, err)
	}
	var ids []string
	for _, it := range page.Items {
		ids = append(ids, it.Approval.ApprovalID)
	}
	return ids, page
}

// walkSettlements follows next_page_token to the end of one poll and returns every
// id listed and the resume token of the last page.
func walkSettlements(t *testing.T, s *Store, f ListFilter, pageSize int32, tok string) ([]string, string) {
	t.Helper()
	var all []string
	for pages := 0; ; pages++ {
		if pages > 1000 {
			t.Fatalf("settlement walk at page size %d did not end", pageSize)
		}
		ids, page := listIDs(t, s, f, pageSize, tok)
		all = append(all, ids...)
		if page.Resume == "" {
			t.Fatalf("settlement-order page carried no resume token (page %d)", pages)
		}
		if page.Next == "" {
			return all, page.Resume
		}
		if page.Next != page.Resume {
			t.Errorf("next_page_token %q != resume_token %q", page.Next, page.Resume)
		}
		tok = page.Next
	}
}

func mustCreate(t *testing.T, s *Store, in CreateInput) string {
	t.Helper()
	res, err := s.Create(context.Background(), in)
	if err != nil {
		t.Fatalf("create %s: %v", in.RequestKey, err)
	}
	return res.Approval.ApprovalID
}

// settle cancels an approval, which records its settlement time, and returns that
// time.
func settle(t *testing.T, s *Store, id string) time.Time {
	t.Helper()
	ctx := context.Background()
	if _, err := s.Cancel(ctx, entA, id); err != nil {
		t.Fatalf("cancel %s: %v", id, err)
	}
	g, err := s.Get(ctx, entA, id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	if g.Approval.DecidedAt.IsZero() {
		t.Fatalf("cancel of %s recorded no settlement time", id)
	}
	return g.Approval.DecidedAt
}

func wantIDs(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: got %v, want %v", what, got, want)
	}
}

func wantInvalidToken(t *testing.T, what string, err error) {
	t.Helper()
	if status.Code(err) != codes.InvalidArgument || status.Convert(err).Message() != pagetoken.Message {
		t.Errorf("%s: got %v, want InvalidArgument with pagetoken.Message", what, err)
	}
}

func TestEmuListFiltersPrefix(t *testing.T) {
	s := newEmulatorStore(t)
	seedMember(t, s, entA, "u-a", "a@acme.example")

	q1 := mustCreate(t, s, baseInput(entA, "prism-q-1", "a@acme.example"))
	q2 := mustCreate(t, s, baseInput(entA, "prism-q-2", "a@acme.example"))
	mustCreate(t, s, baseInput(entA, "refund-7", "a@acme.example"))
	agentIn := baseInput(entA, "prism-q-3", "a@acme.example")
	agentIn.AgentID = "agent-9"
	q3 := mustCreate(t, s, agentIn)

	ids, _ := listIDs(t, s, ListFilter{RequestKeyPrefix: "prism-q-"}, 50, "")
	wantIDs(t, "prefix", sortedByCreation(t, s, ids), sortedByCreation(t, s, []string{q1, q2, q3})...)

	ids, _ = listIDs(t, s, ListFilter{RequestKeyPrefix: "Prism-"}, 50, "")
	wantIDs(t, "case-sensitive prefix", ids)

	ids, _ = listIDs(t, s, ListFilter{RequestKeyPrefix: "prism-q-", AgentID: "agent-9"}, 50, "")
	wantIDs(t, "prefix with agent", ids, q3)

	settle(t, s, q1)
	ids, _ = listIDs(t, s, ListFilter{RequestKeyPrefix: "prism-q-", Status: StatusCancelled}, 50, "")
	wantIDs(t, "prefix with status", ids, q1)

	// The prefix composes with the settlement walk too.
	ids, _ = walkSettlements(t, s, ListFilter{RequestKeyPrefix: "prism-q-", DecidedAfter: time.Now().Add(-time.Hour)}, 50, "")
	wantIDs(t, "prefix in settlement order", ids, q1)
}

// sortedByCreation orders ids newest first, as the newest-first listing does, so a
// comparison does not depend on creation timestamps the test cannot control.
func sortedByCreation(t *testing.T, s *Store, ids []string) []string {
	t.Helper()
	type row struct {
		id string
		at time.Time
	}
	var rows []row
	for _, id := range ids {
		g, err := s.Get(context.Background(), entA, id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		rows = append(rows, row{id, g.Approval.CreatedAt})
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].at.Equal(rows[j].at) {
			return rows[i].at.After(rows[j].at)
		}
		return rows[i].id < rows[j].id
	})
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.id
	}
	return out
}

func TestEmuListFiltersSettlementOrder(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")
	start := time.Now().Add(-time.Hour)

	a := mustCreate(t, s, baseInput(entA, "so-a", "a@acme.example"))
	b := mustCreate(t, s, baseInput(entA, "so-b", "a@acme.example"))
	mustCreate(t, s, baseInput(entA, "so-pending", "a@acme.example"))

	// Created A then B; settled B then A. Settlement order lists B first.
	bAt := settle(t, s, b)
	settle(t, s, a)

	ids, _ := walkSettlements(t, s, ListFilter{DecidedAfter: start}, 50, "")
	wantIDs(t, "settlement order, pending excluded", ids, b, a)

	ids, _ = walkSettlements(t, s, ListFilter{DecidedAfter: bAt}, 50, "")
	wantIDs(t, "decided_after is exclusive", ids, a)

	// A terminal status filter narrows the walk.
	r := mustCreate(t, s, baseInput(entA, "so-rejected", "a@acme.example"))
	g, err := s.Get(ctx, entA, r)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if _, err := s.Decide(ctx, DecideInput{
		EnterpriseID: entA, ApprovalID: r, ActorUserID: g.Approval.Approvers[0].UserID, Decision: DecisionReject,
	}); err != nil {
		t.Fatalf("reject: %v", err)
	}
	ids, _ = walkSettlements(t, s, ListFilter{DecidedAfter: start, Status: StatusRejected}, 50, "")
	wantIDs(t, "status narrows the walk", ids, r)
}

func TestEmuListFiltersTieAcrossPages(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")
	start := time.Now().Add(-time.Hour)

	// More than the 200-row page maximum, all expired by one ClaimExpiries call,
	// so all share one settlement time.
	const n = 201
	want := map[string]bool{}
	for i := range n {
		want[mustCreate(t, s, baseInput(entA, "tie-"+strconv.Itoa(i), "a@acme.example"))] = true
	}
	s.SetClock(func() time.Time { return time.Now().Add(2 * time.Hour) })
	if got, err := s.ClaimExpiries(ctx, 500); err != nil || got != n {
		t.Fatalf("ClaimExpiries = %d, %v; want %d in one call", got, err, n)
	}

	for _, size := range []int32{1, 200} {
		ids, _ := walkSettlements(t, s, ListFilter{DecidedAfter: start}, size, "")
		seen := map[string]int{}
		for _, id := range ids {
			seen[id]++
		}
		for id := range want {
			if seen[id] != 1 {
				t.Errorf("page size %d: approval %s listed %d times, want once", size, id, seen[id])
			}
		}
		if len(ids) != n {
			t.Errorf("page size %d: listed %d, want %d", size, len(ids), n)
		}
	}
}

func TestEmuListFiltersResume(t *testing.T) {
	s := newEmulatorStore(t)
	seedMember(t, s, entA, "u-a", "a@acme.example")
	start := time.Now().Add(-time.Hour)

	x := mustCreate(t, s, baseInput(entA, "rs-x", "a@acme.example"))
	z := mustCreate(t, s, baseInput(entA, "rs-z", "a@acme.example"))
	xAt := settle(t, s, x)

	ids, resume := walkSettlements(t, s, ListFilter{DecidedAfter: start}, 50, "")
	wantIDs(t, "first poll", ids, x)

	// Nothing settled since: an empty poll that keeps the position.
	ids, again := walkSettlements(t, s, ListFilter{}, 50, resume)
	wantIDs(t, "empty resumed poll", ids)

	settle(t, s, z)
	// The resume token alone selects settlement order, and returns only Z.
	ids, _ = walkSettlements(t, s, ListFilter{}, 50, again)
	wantIDs(t, "resume after a new settlement", ids, z)

	// An empty FIRST poll stays exclusive of decided_after: X settled exactly at
	// xAt and must not come back through the token that poll returned.
	y := mustCreate(t, s, baseInput(entA, "rs-y", "a@acme.example"))
	ids, emptyFirst := walkSettlements(t, s, ListFilter{DecidedAfter: xAt, Status: StatusRejected}, 50, "")
	wantIDs(t, "empty first poll", ids)
	ids, _ = walkSettlements(t, s, ListFilter{}, 50, emptyFirst)
	for _, id := range ids {
		if id == x {
			t.Error("the approval settled exactly at decided_after came back through an empty first poll's token")
		}
	}
	settle(t, s, y)
	ids, _ = walkSettlements(t, s, ListFilter{}, 50, emptyFirst)
	if len(ids) == 0 || ids[len(ids)-1] != y {
		t.Errorf("a later settlement was not returned after an empty first poll: %v", ids)
	}
}

func TestEmuListFiltersExpiryAppearsWhenRecorded(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")
	start := time.Now().Add(-time.Hour)

	lapsed := mustCreate(t, s, baseInput(entA, "ex-lapsed", "a@acme.example"))
	other := mustCreate(t, s, baseInput(entA, "ex-other", "a@acme.example"))
	// Past its deadline, unswept: still stored PENDING with no settlement time.
	past := time.Now().Add(-time.Minute)
	if _, err := s.sc.Apply(ctx, []*spanner.Mutation{spanner.Update("Approvals",
		[]string{"EnterpriseId", "ApprovalId", "ExpiresAt", "ExpirySweepAt"},
		[]any{entA, lapsed, past, past})}); err != nil {
		t.Fatalf("lapse: %v", err)
	}
	// A settlement after the deadline puts the poller's position between the
	// deadline and the sweep.
	settle(t, s, other)

	ids, resume := walkSettlements(t, s, ListFilter{DecidedAfter: start}, 50, "")
	wantIDs(t, "before the sweep", ids, other)

	if got, err := s.ClaimExpiries(ctx, 10); err != nil || got != 1 {
		t.Fatalf("ClaimExpiries = %d, %v; want 1", got, err)
	}
	ids, page := listIDs(t, s, ListFilter{}, 50, resume)
	wantIDs(t, "after the sweep", ids, lapsed)
	if len(page.Items) == 1 && page.Items[0].EffectiveStatus != TerminalOnExpiry(OnExpireDeny) {
		t.Errorf("lapsed approval listed as %s, want its expiry status", page.Items[0].EffectiveStatus)
	}
}

func TestEmuListFiltersTokens(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")
	start := time.Now().Add(-time.Hour)

	var created []string
	for i := range 3 {
		created = append(created, mustCreate(t, s, baseInput(entA, "tk-"+strconv.Itoa(i), "a@acme.example")))
	}
	settle(t, s, created[0])
	settle(t, s, created[1])

	// A newest-first token in the pre-change format still resumes newest first.
	newest := sortedByCreation(t, s, created)
	g, err := s.Get(ctx, entA, newest[0])
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	legacy := pagetoken.Encode([]byte(g.Approval.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + newest[0]))
	ids, page := listIDs(t, s, ListFilter{}, 50, legacy)
	wantIDs(t, "pre-change token resumes newest first", ids, newest[1:]...)
	if page.Resume != "" {
		t.Errorf("newest-first page carried resume token %q", page.Resume)
	}

	// A newest-first token in settlement order is refused.
	_, err = s.List(ctx, entA, ListFilter{DecidedAfter: start}, 50, legacy)
	wantInvalidToken(t, "newest-first token with decided_after", err)

	// A settlement token on a PENDING listing is refused.
	_, resume := walkSettlements(t, s, ListFilter{DecidedAfter: start}, 1, "")
	_, err = s.List(ctx, entA, ListFilter{Status: StatusPending}, 50, resume)
	wantInvalidToken(t, "settlement token with PENDING", err)

	// Malformed settlement tokens are refused.
	for name, raw := range map[string]string{
		"bad time":    "d|notatime|" + created[0],
		"two parts":   "d|" + time.Now().UTC().Format(time.RFC3339Nano),
		"wrong tag":   "x|" + time.Now().UTC().Format(time.RFC3339Nano) + "|" + created[0],
		"empty parts": "d||",
	} {
		_, err = s.List(ctx, entA, ListFilter{}, 50, pagetoken.Encode([]byte(raw)))
		wantInvalidToken(t, name, err)
	}
}

// The settlement walk lists the same approvers and answer a Get returns, so the
// nested arrays cannot regress in this mode (batch-approval-reads).
func TestEmuListFiltersSettlementShape(t *testing.T) {
	s := newEmulatorStore(t)
	ids, _ := seedReadFixtures(t, s)
	settledIDs := map[string]bool{ids[1]: true, ids[2]: true} // the rejected approval and the answered question

	page, err := s.List(context.Background(), entA, ListFilter{DecidedAfter: time.Now().Add(-time.Hour)}, 50, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(page.Items) != len(settledIDs) {
		t.Fatalf("listed %d settled approvals, want %d", len(page.Items), len(settledIDs))
	}
	for _, it := range page.Items {
		id := it.Approval.ApprovalID
		if !settledIDs[id] {
			t.Errorf("listed %s, which is not settled", id)
			continue
		}
		ref := referenceGet(t, s, entA, id)
		want := &ListItem{Approval: ref.Approval, EffectiveStatus: ref.EffectiveStatus}
		if !reflect.DeepEqual(it, want) {
			t.Errorf("settlement-order item %s differs from Get\n got: %+v\nwant: %+v", id, it.Approval, want.Approval)
		}
		if id == ids[2] && it.Approval.Answer == nil {
			t.Error("the answered question was listed without its answer")
		}
	}
}

// The settlement start position (decided_after, "~") relies on every approval id
// sorting below "~". Ids are UUIDs; this pins that.
func TestApprovalIDsSortBelowTilde(t *testing.T) {
	for range 1000 {
		id := newID()
		if strings.IndexFunc(id, func(r rune) bool { return r >= '~' }) >= 0 {
			t.Fatalf("approval id %q has a byte at or above '~'", id)
		}
	}
}
