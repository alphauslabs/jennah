package services

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"github.com/alphauslabs/jennah/internal/spannertest"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/mailer"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Handler-level coverage of the approval surface: the rules that live in the
// service rather than the store, and the ones that are only observable on the wire.
//
//	SPANNER_EMULATOR_HOST=localhost:9010 TEST_SPANNER_DB=... go test ./jennah/services/ -run Approval
//
// NO TEST HERE MAKES AN EXTERNAL REQUEST. The mailer is always the in-memory
// capture implementation, which is not merely faster: a test that could reach a
// real provider is a test that can email a real person from a laptop.

type approvalFixture struct {
	svc     *approvalService
	store   *approvals.Store
	mail    *mailer.Capture
	entID   string
	userID  string
	email   string
	otherID string
}

func newApprovalService(t *testing.T, ctx context.Context) *approvalFixture {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping emulator handler test")
	}
	db := os.Getenv("TEST_SPANNER_DB")
	if db == "" {
		t.Skip("TEST_SPANNER_DB not set; skipping emulator handler test")
	}
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	stmts := append(append([]string{}, authstore.DDL...), approvals.ControlPlaneDDL...)
	if err := spannertest.ApplyDDL(ctx, admin, db, stmts); err != nil {
		t.Fatal(err)
	}
	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sc.Close)

	capture := mailer.NewCapture()
	f := &approvalFixture{
		store:   approvals.New(sc),
		mail:    capture,
		entID:   uuid.NewString(),
		userID:  "u-" + uuid.NewString(),
		otherID: "u-" + uuid.NewString(),
		email:   uniqEmail("approver"),
	}
	f.svc = &approvalService{appdata: &app.Data{
		SpannerClient: sc,
		AuthStore:     authstore.New(sc),
		ApprovalStore: f.store,
		Mailer:        capture,
		Config: app.Config{Mail: &app.MailConfig{
			Sender:             app.MailSenderLog,
			ConsoleApprovalURL: "https://console.example/approvals",
		}},
	}}

	// A member to address, plus a second account that is NOT an approver.
	if _, err := sc.Apply(ctx, []*spanner.Mutation{
		spanner.InsertOrUpdateMap("Users", map[string]any{
			"UserId": f.userID, "PrimaryEmail": f.email, "EmailVerified": true,
			"CreatedAt": spanner.CommitTimestamp,
		}),
		spanner.InsertOrUpdateMap("Memberships", map[string]any{
			"UserId": f.userID, "EnterpriseId": f.entID, "Role": "member",
			"CreatedAt": spanner.CommitTimestamp,
		}),
		spanner.InsertOrUpdateMap("Users", map[string]any{
			"UserId": f.otherID, "PrimaryEmail": uniqEmail("bystander"), "EmailVerified": true,
			"CreatedAt": spanner.CommitTimestamp,
		}),
		spanner.InsertOrUpdateMap("Memberships", map[string]any{
			"UserId": f.otherID, "EnterpriseId": f.entID, "Role": "admin",
			"CreatedAt": spanner.CommitTimestamp,
		}),
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

// keyCtx is an API-key principal: the normal creator of an approval, and the one
// caller that may never decide one. It carries what an agent's key is granted, the
// permission to raise approvals and to read them back, which the reads check in
// the handler.
func (f *approvalFixture) keyCtx() context.Context {
	ctx := authz.WithPermissions(context.Background(),
		authz.NewSet(authz.ApprovalRequestsCreate, authz.ApprovalRequestsRead))
	return authctx.With(ctx, &authctx.Identity{
		UserID: f.userID, EnterpriseID: f.entID, ViaAPIKey: true, Tier: "trial",
	})
}

// userCtx is the listed approver, signed in.
func (f *approvalFixture) userCtx() context.Context {
	return authctx.With(context.Background(), &authctx.Identity{
		UserID: f.userID, EnterpriseID: f.entID, Email: f.email, Provider: "google", Tier: "trial",
	})
}

// bystanderCtx is an enterprise ADMIN who is not an approver on the request.
func (f *approvalFixture) bystanderCtx() context.Context {
	return authctx.With(context.Background(), &authctx.Identity{
		UserID: f.otherID, EnterpriseID: f.entID, Provider: "google", Tier: "trial",
	})
}

func (f *approvalFixture) create(t *testing.T, key string) *approvalpb.Approval {
	t.Helper()
	res, err := f.svc.CreateApproval(f.keyCtx(), &approvalpb.CreateApprovalRequest{
		RequestKey: key,
		Title:      "Refund order 1234",
		Summary:    "Customer asked for a full refund.",
		Approvers:  []*approvalpb.ApproverSpec{{Email: f.email}},
		Quorum:     approvalpb.Quorum_QUORUM_ANY_ONE,
		TtlSeconds: 3600,
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}
	return res.GetApproval()
}

// liveToken pulls the capability token out of the CAPTURED message, which is the
// only place it exists — no API response carries it. That is the point: a test that
// could get the token from a response would be asserting against a leak.
func (f *approvalFixture) liveToken(t *testing.T) string {
	t.Helper()
	m, ok := f.mail.Last()
	if !ok {
		t.Fatal("no message was captured; nothing was sent")
	}
	const marker = "#t="
	i := strings.Index(m.Text, marker)
	if i < 0 {
		t.Fatalf("captured message carries no fragment link:\n%s", m.Text)
	}
	rest := m.Text[i+len(marker):]
	if j := strings.IndexAny(rest, "\n \t"); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

// A KEY MAY RAISE A REQUEST AND MAY NEVER SATISFY IT — with or without a valid
// token. This is the invariant the whole feature rests on, and it is enforced in
// the handler rather than the store, so only a handler test can see it.
func TestApprovalKeyCannotDecide(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)
	f.create(t, "k-key-cannot-decide")
	tok := f.liveToken(t)

	// Holding a perfectly valid token changes nothing.
	_, err := f.svc.SubmitApprovalDecision(f.keyCtx(), &approvalpb.SubmitApprovalDecisionRequest{
		Token:    tok,
		Decision: approvalpb.DecisionValue_DECISION_VALUE_APPROVE,
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("key decide with a valid token = %v, want PermissionDenied", err)
	}
	// Nor may a key even RENDER one: a service principal does not stand in for a
	// human, mirroring the refusal of invitation acceptance by a key.
	if _, err := f.svc.DescribeApprovalByToken(f.keyCtx(), &approvalpb.DescribeApprovalByTokenRequest{
		Token: tok,
	}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("key describe = %v, want PermissionDenied", err)
	}

	// The same token, presented by the human it was minted for, works — proving the
	// refusal above was about the CALLER and not about a bad token.
	if _, err := f.svc.SubmitApprovalDecision(context.Background(), &approvalpb.SubmitApprovalDecisionRequest{
		Token:    tok,
		Decision: approvalpb.DecisionValue_DECISION_VALUE_APPROVE,
	}); err != nil {
		t.Fatalf("the same token from an unauthenticated human failed: %v", err)
	}
}

// An enterprise ADMIN who is not a listed approver cannot decide. Administering an
// enterprise is not being the person a question was addressed to.
func TestApprovalNonApproverAdminCannotDecide(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)
	a := f.create(t, "k-bystander")

	_, err := f.svc.SubmitApprovalDecision(f.bystanderCtx(), &approvalpb.SubmitApprovalDecisionRequest{
		ApprovalId: a.GetApprovalId(),
		Decision:   approvalpb.DecisionValue_DECISION_VALUE_APPROVE,
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("admin decide = %v, want PermissionDenied", err)
	}
	// The listed approver can.
	if _, err := f.svc.SubmitApprovalDecision(f.userCtx(), &approvalpb.SubmitApprovalDecisionRequest{
		ApprovalId: a.GetApprovalId(),
		Decision:   approvalpb.DecisionValue_DECISION_VALUE_APPROVE,
	}); err != nil {
		t.Fatalf("listed approver decide: %v", err)
	}
}

// A LISTED APPROVER READS WHAT WAS ADDRESSED TO THEM WITHOUT A GRANT, and nobody
// else does. The approver and the bystander both hold no approval permission; only
// the approver is on the request. A refusal is identical for an approval the caller
// is not on and one that does not exist, so it reveals nothing.
func TestApprovalListedApproverReadsWithoutPermission(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)
	a := f.create(t, "k-approver-reads")

	// The approver: Get, Wait, and a List narrowed to their queue.
	if _, err := f.svc.GetApproval(f.userCtx(), &approvalpb.GetApprovalRequest{ApprovalId: a.GetApprovalId()}); err != nil {
		t.Fatalf("approver get: %v", err)
	}
	if _, err := f.svc.WaitApproval(f.userCtx(), &approvalpb.WaitApprovalRequest{
		ApprovalId: a.GetApprovalId(), TimeoutSeconds: 1,
	}); err != nil {
		t.Fatalf("approver wait: %v", err)
	}
	list, err := f.svc.ListApprovals(f.userCtx(), &approvalpb.ListApprovalsRequest{PageSize: 50})
	if err != nil {
		t.Fatalf("approver list: %v", err)
	}
	if len(list.GetApprovals()) != 1 || list.GetApprovals()[0].GetApprovalId() != a.GetApprovalId() {
		t.Errorf("approver list = %v, want exactly their approval", list.GetApprovals())
	}

	// The bystander (an admin, but holding no approval permission here).
	for name, id := range map[string]string{"not on it": a.GetApprovalId(), "absent": "no-such-approval"} {
		_, err := f.svc.GetApproval(f.bystanderCtx(), &approvalpb.GetApprovalRequest{ApprovalId: id})
		if status.Code(err) != codes.PermissionDenied {
			t.Errorf("bystander get (%s) = %v, want PermissionDenied", name, err)
		}
		_, err = f.svc.WaitApproval(f.bystanderCtx(), &approvalpb.WaitApprovalRequest{ApprovalId: id, TimeoutSeconds: 1})
		if status.Code(err) != codes.PermissionDenied {
			t.Errorf("bystander wait (%s) = %v, want PermissionDenied", name, err)
		}
	}
	blist, err := f.svc.ListApprovals(f.bystanderCtx(), &approvalpb.ListApprovalsRequest{PageSize: 50})
	if err != nil {
		t.Fatalf("bystander list: %v", err)
	}
	if n := len(blist.GetApprovals()); n != 0 {
		t.Errorf("bystander list returned %d approval(s), want none: it lists only their own queue", n)
	}

	// The permission widens a non-approver to read it.
	reader := authz.WithPermissions(f.bystanderCtx(), authz.NewSet(authz.ApprovalRequestsRead))
	if _, err := f.svc.GetApproval(reader, &approvalpb.GetApprovalRequest{ApprovalId: a.GetApprovalId()}); err != nil {
		t.Errorf("holder of requests:read get: %v", err)
	}
	if _, err := f.svc.GetApproval(reader, &approvalpb.GetApprovalRequest{ApprovalId: "no-such-approval"}); status.Code(err) != codes.NotFound {
		t.Errorf("holder of requests:read get (absent) = %v, want NotFound", err)
	}
}

// A KEY WITHOUT requests:read IS REFUSED every read, and never borrows its
// creator's queue: its identity carries the creator's user id, and here the
// creator IS the listed approver.
func TestApprovalKeyWithoutReadIsRefused(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)
	a := f.create(t, "k-key-no-read")

	bare := authctx.With(context.Background(), &authctx.Identity{
		UserID: f.userID, EnterpriseID: f.entID, ViaAPIKey: true, Tier: "trial",
	})
	if _, err := f.svc.GetApproval(bare, &approvalpb.GetApprovalRequest{ApprovalId: a.GetApprovalId()}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("key get = %v, want PermissionDenied", err)
	}
	if _, err := f.svc.WaitApproval(bare, &approvalpb.WaitApprovalRequest{ApprovalId: a.GetApprovalId(), TimeoutSeconds: 1}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("key wait = %v, want PermissionDenied", err)
	}
	if _, err := f.svc.ListApprovals(bare, &approvalpb.ListApprovalsRequest{PageSize: 50}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("key list = %v, want PermissionDenied", err)
	}
}

// NO RESPONSE ON ANY READ PATH CARRIES A TOKEN. Asserted over the serialized
// protos, not field by field: a leak would most likely arrive as a NEW field
// somebody added, which a field-by-field check would not notice.
func TestApprovalResponsesCarryNoToken(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)
	a := f.create(t, "k-hygiene")
	tok := f.liveToken(t)

	got, err := f.svc.GetApproval(f.keyCtx(), &approvalpb.GetApprovalRequest{ApprovalId: a.GetApprovalId()})
	if err != nil {
		t.Fatalf("GetApproval: %v", err)
	}
	list, err := f.svc.ListApprovals(f.keyCtx(), &approvalpb.ListApprovalsRequest{PageSize: 50})
	if err != nil {
		t.Fatalf("ListApprovals: %v", err)
	}
	desc, err := f.svc.DescribeApprovalByToken(context.Background(), &approvalpb.DescribeApprovalByTokenRequest{Token: tok})
	if err != nil {
		t.Fatalf("DescribeApprovalByToken: %v", err)
	}

	for name, b := range map[string][]byte{
		"CreateApproval":          mustJSON(t, a),
		"GetApproval":             mustJSON(t, got),
		"ListApprovals":           mustJSON(t, list),
		"DescribeApprovalByToken": mustJSON(t, desc),
	} {
		if strings.Contains(string(b), tok) {
			t.Errorf("%s response carries the raw token", name)
		}
		// Nor the reserved prefix at all: a truncated or transformed token is still
		// a token that escaped.
		if strings.Contains(string(b), "jennah_apr_") {
			t.Errorf("%s response carries something shaped like an approval token", name)
		}
	}

	// And describing spends nothing, however many times it is called — the property
	// that makes a mail scanner's prefetch harmless.
	for i := 0; i < 3; i++ {
		d, err := f.svc.DescribeApprovalByToken(context.Background(), &approvalpb.DescribeApprovalByTokenRequest{Token: tok})
		if err != nil {
			t.Fatalf("describe #%d: %v", i, err)
		}
		if !d.GetDecidable() {
			t.Errorf("describe #%d reports the token as no longer decidable", i)
		}
	}
}

// A REPLAY SENDS NO SECOND MESSAGE. The store proves it mints no second token; this
// proves the handler does not put one on the wire either, which is the fact a
// customer would notice.
func TestApprovalReplaySendsNoSecondMail(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)

	req := &approvalpb.CreateApprovalRequest{
		RequestKey: "k-no-second-mail",
		Title:      "Refund order 1234",
		Approvers:  []*approvalpb.ApproverSpec{{Email: f.email}},
		Quorum:     approvalpb.Quorum_QUORUM_ANY_ONE,
		TtlSeconds: 3600,
	}
	first, err := f.svc.CreateApproval(f.keyCtx(), req)
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}
	if f.mail.Count() != 1 {
		t.Fatalf("a creation sent %d message(s), want 1", f.mail.Count())
	}

	second, err := f.svc.CreateApproval(f.keyCtx(), req)
	if err != nil {
		t.Fatalf("replayed CreateApproval: %v", err)
	}
	if !second.GetAlreadyExisted() {
		t.Error("replay did not report already_existed")
	}
	if second.GetApproval().GetApprovalId() != first.GetApproval().GetApprovalId() {
		t.Error("replay produced a different approval")
	}
	if f.mail.Count() != 1 {
		t.Errorf("after a replay %d message(s) were sent, want still 1", f.mail.Count())
	}
}

// A CRASH AFTER COMMIT STILL DELIVERS. The inline send is a latency optimization;
// the obligation is a committed column, so the sweep is what makes the notification
// guaranteed rather than best-effort.
//
// The crash is simulated the only honest way available: the inline attempt fails,
// leaving exactly the state a process death would leave — an approval committed and
// a message owed.
func TestApprovalSweepDeliversWhatTheInlineAttemptMissed(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)

	f.mail.FailWith(func(mailer.Message) error {
		return mailer.Transientf("test", errors.New("provider unreachable"))
	})
	a := f.create(t, "k-crash")
	if f.mail.Count() != 0 {
		t.Fatalf("a failed send was recorded as sent (%d)", f.mail.Count())
	}
	got, err := f.svc.GetApproval(f.keyCtx(), &approvalpb.GetApprovalRequest{ApprovalId: a.GetApprovalId()})
	if err != nil {
		t.Fatalf("GetApproval: %v", err)
	}
	if got.GetApproval().GetStatus() != approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING {
		t.Errorf("a failed notification changed the approval status to %v", got.GetApproval().GetStatus())
	}
	if st := got.GetApproval().GetApprovers()[0].GetDeliveryState(); st != approvalpb.DeliveryState_DELIVERY_STATE_PENDING {
		t.Errorf("delivery state = %v, want PENDING (still owed)", st)
	}

	// The provider recovers, and the sweep delivers without anyone retrying.
	//
	// Creation armed the row as claimed by the inline attempt, so the sweep could
	// not send it while that attempt was in flight (fix-delivery-double-send). The
	// attempt's temporary failure then scheduled the retry backoff from the
	// failure, the same as a failed sweep attempt: before it, the sweep takes
	// nothing; past it, the sweep delivers.
	f.mail.FailWith(nil)
	sweeper := &ApprovalSweeper{svc: f.svc}
	if res := sweeper.Sweep(ctx); f.mail.Count() != 0 {
		t.Fatalf("the sweep sent %d message(s) before the backoff (delivered=%d)", f.mail.Count(), res.Delivered)
	}
	// Past the first retry backoff (30 seconds).
	later := time.Now().Add(time.Minute)
	f.store.SetClock(func() time.Time { return later })
	res := sweeper.Sweep(ctx)
	if res.Delivered == 0 {
		t.Fatal("the sweep delivered nothing that the inline attempt had missed")
	}
	if f.mail.Count() != 1 {
		t.Fatalf("the sweep sent %d message(s), want 1", f.mail.Count())
	}
	if got := f.mail.To(f.email); len(got) != 1 {
		t.Errorf("the approver received %d messages, want 1", len(got))
	}

	after, err := f.svc.GetApproval(f.keyCtx(), &approvalpb.GetApprovalRequest{ApprovalId: a.GetApprovalId()})
	if err != nil {
		t.Fatalf("GetApproval: %v", err)
	}
	if st := after.GetApproval().GetApprovers()[0].GetDeliveryState(); st != approvalpb.DeliveryState_DELIVERY_STATE_DELIVERED {
		t.Errorf("delivery state = %v after the sweep, want DELIVERED", st)
	}
}

// A key may not edit the approver allowlist, which is what stops an agent widening
// the set of people the platform will mail on its behalf.
func TestApprovalKeyCannotEditAllowlist(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)

	_, err := f.svc.AddApprover(f.keyCtx(), &approvalpb.AddApproverRequest{
		Kind:  approvalpb.AllowlistKind_ALLOWLIST_KIND_DOMAIN,
		Value: "partner.example",
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("key AddApprover = %v, want PermissionDenied", err)
	}
	if _, err := f.svc.RemoveApprover(f.keyCtx(), &approvalpb.RemoveApproverRequest{EntryId: "whatever"}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("key RemoveApprover = %v, want PermissionDenied", err)
	}

	// A human administrator can, and the entry records who did it.
	added, err := f.svc.AddApprover(f.bystanderCtx(), &approvalpb.AddApproverRequest{
		Kind:  approvalpb.AllowlistKind_ALLOWLIST_KIND_DOMAIN,
		Value: "partner.example",
	})
	if err != nil {
		t.Fatalf("admin AddApprover: %v", err)
	}
	if added.GetEntry().GetAddedByUserId() != f.otherID {
		t.Errorf("entry attributed to %q, want the human who added it", added.GetEntry().GetAddedByUserId())
	}
}

// An unaddressable approver refuses the WHOLE creation: nothing recorded, nothing
// sent to anybody in the request, and the error names the address so an operator
// can fix the allowlist.
func TestApprovalUnaddressableApproverRefusesEverything(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)

	_, err := f.svc.CreateApproval(f.keyCtx(), &approvalpb.CreateApprovalRequest{
		RequestKey: "k-unaddressable",
		Title:      "Refund order 1234",
		Approvers: []*approvalpb.ApproverSpec{
			{Email: f.email},                   // a member: fine on its own
			{Email: "outside@partner.example"}, // not addressable
		},
		Quorum:     approvalpb.Quorum_QUORUM_ANY_ONE,
		TtlSeconds: 3600,
	})
	if err == nil {
		t.Fatal("CreateApproval succeeded with an unaddressable approver")
	}
	if !strings.Contains(err.Error(), "outside@partner.example") {
		t.Errorf("the error does not name the refused address: %v", err)
	}
	if f.mail.Count() != 0 {
		t.Errorf("%d message(s) were sent for a refused creation", f.mail.Count())
	}
	list, lerr := f.svc.ListApprovals(f.keyCtx(), &approvalpb.ListApprovalsRequest{PageSize: 50})
	if lerr != nil {
		t.Fatalf("ListApprovals: %v", lerr)
	}
	if len(list.GetApprovals()) != 0 {
		t.Errorf("a refused creation left %d approval(s) behind", len(list.GetApprovals()))
	}
}

// The captured message is the real rendered notification, and the token reaches it
// only through the URL fragment.
func TestApprovalNotificationIsRenderedAndFragmentOnly(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)
	a := f.create(t, "k-rendered")
	tok := f.liveToken(t)

	m, ok := f.mail.Last()
	if !ok {
		t.Fatal("nothing captured")
	}
	if m.To != f.email {
		t.Errorf("message addressed to %q, want %q", m.To, f.email)
	}
	if !strings.Contains(m.Subject, "Refund order 1234") {
		t.Errorf("subject does not carry the title: %q", m.Subject)
	}
	if !strings.Contains(m.Text, a.GetApprovalId()) {
		t.Error("body does not carry the approval id an approver would quote for help")
	}
	if strings.Contains(m.Text, "?t="+tok) || strings.Contains(m.HTML, "?t="+tok) {
		t.Error("the token appears in a query string")
	}
	if !strings.Contains(m.Text, "#t="+tok) {
		t.Error("the token does not appear in the fragment")
	}
}

// mustJSON serializes a response the way the gateway would, so the token check
// below looks at everything the wire would carry rather than at the fields the test
// author remembered to name.
func mustJSON(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := protojson.Marshal(m)
	if err != nil {
		t.Fatalf("marshal %T: %v", m, err)
	}
	return b
}
