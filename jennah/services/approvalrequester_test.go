package services

import (
	"context"
	"strings"
	"testing"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/structpb"
)

func uniqKey(prefix string) string { return prefix + "-" + uuid.NewString() }

func mustStruct(t *testing.T, m map[string]any) *structpb.Struct {
	t.Helper()
	s, err := structpb.NewStruct(m)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// keyIDCtx is an API-key principal whose identity carries the key's own id, as
// the auth interceptor sets it.
func (f *approvalFixture) keyIDCtx(keyID string) context.Context {
	ctx := authz.WithPermissions(context.Background(),
		authz.NewSet(authz.ApprovalRequestsCreate, authz.ApprovalRequestsRead))
	return authctx.With(ctx, &authctx.Identity{
		UserID: f.userID, EnterpriseID: f.entID, ViaAPIKey: true, APIKeyID: keyID, Tier: "trial",
	})
}

// memberCtx is a member signed in with an access token who may raise approvals.
func (f *approvalFixture) memberCtx() context.Context {
	ctx := authz.WithPermissions(context.Background(),
		authz.NewSet(authz.ApprovalRequestsCreate, authz.ApprovalRequestsRead))
	return authctx.With(ctx, &authctx.Identity{
		UserID: f.otherID, EnterpriseID: f.entID, Provider: "google", Tier: "trial",
	})
}

func (f *approvalFixture) createAs(t *testing.T, ctx context.Context, key string) *approvalpb.Approval {
	t.Helper()
	res, err := f.svc.CreateApproval(ctx, &approvalpb.CreateApprovalRequest{
		RequestKey: key,
		Title:      "Raise a spend cap",
		Summary:    "Raise the ceiling.",
		Payload:    mustStruct(t, map[string]any{"change": "5.30 -> 7.00"}),
		Approvers:  []*approvalpb.ApproverSpec{{Email: f.email}},
		Quorum:     approvalpb.Quorum_QUORUM_ANY_ONE,
		TtlSeconds: 3600,
	})
	if err != nil {
		t.Fatalf("CreateApproval: %v", err)
	}
	return res.GetApproval()
}

// An approval records the key that created it, not the key's creator; a member's
// approval records the member (improve-approval-email, task 0.1).
func TestApprovalRecordsTheCreatingKey(t *testing.T) {
	f := newApprovalService(t, context.Background())
	a := f.createAs(t, f.keyIDCtx("k-123"), uniqKey("creator-key"))
	if a.GetCreatedByKeyId() != "k-123" || a.GetCreatedByUserId() != "" {
		t.Fatalf("key-created: key=%q user=%q, want k-123 and empty", a.GetCreatedByKeyId(), a.GetCreatedByUserId())
	}
	m := f.createAs(t, f.memberCtx(), uniqKey("creator-member"))
	if m.GetCreatedByUserId() != f.otherID || m.GetCreatedByKeyId() != "" {
		t.Fatalf("member-created: key=%q user=%q, want empty and %s", m.GetCreatedByKeyId(), m.GetCreatedByUserId(), f.otherID)
	}
}

// firstLine is the opening of the last captured approval email.
func (f *approvalFixture) firstLine(t *testing.T) string {
	t.Helper()
	m, ok := f.mail.Last()
	if !ok {
		t.Fatal("no message was captured")
	}
	return strings.SplitN(m.Text, "\n", 2)[0]
}

// The email names who asked: the key, an older row's key creator, the member, or
// nobody when nothing is found (improve-approval-email, task 2.1).
func TestApprovalEmailNamesTheRequester(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)
	k, err := f.svc.appdata.AuthStore.CreateAPIKey(ctx, authstore.CreateAPIKeyInput{
		EnterpriseID: f.entID, CreatedByUserID: f.userID, Label: "guardrail e2e writer",
		Last4: "a1b2", KeyHash: "hash-" + uuid.NewString(),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"key", f.keyIDCtx(k.KeyID), " asks you to approve a request from its API key guardrail e2e writer (ending a1b2)."},
		// An identity without the key id records the key's creator, as approvals
		// created before this change did.
		{"older row", f.keyIDCtx(""), " asks you to approve a request from an API key created by " + f.email + "."},
		{"deleted key", f.keyIDCtx("k-gone-" + uuid.NewString()), " asks you to approve a request."},
		// The fixture's member was given a "bystander-<uuid>@x.com" email.
		{"member", f.memberCtx(), "@x.com."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.createAs(t, tc.ctx, uniqKey("requester-"+tc.name))
			got := f.firstLine(t)
			if !strings.HasSuffix(got, tc.want) {
				t.Fatalf("opening = %q, want it to end %q", got, tc.want)
			}
			if tc.name == "member" && !strings.Contains(got, " asks you to approve a request from bystander-") {
				t.Fatalf("member opening should name the member's email: %q", got)
			}
		})
	}
}

// The email shows the payload as written: "->" in text, "-&gt;" in HTML, never a
// JSON escape. What the API returns is unchanged (improve-approval-email, task 2.2).
func TestApprovalEmailShowsThePayloadAsWritten(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)
	f.createAs(t, f.keyIDCtx("k-payload"), uniqKey("payload"))
	m, ok := f.mail.Last()
	if !ok {
		t.Fatal("no message was captured")
	}
	if !strings.Contains(m.Text, `"change": "5.30 -> 7.00"`) || strings.Contains(m.Text, `\u003e`) {
		t.Fatalf("text part payload:\n%s", m.Text)
	}
	if !strings.Contains(m.HTML, "5.30 -&gt; 7.00") || strings.Contains(m.HTML, `\u003e`) {
		t.Fatalf("html part payload:\n%s", m.HTML)
	}
	desc, err := f.svc.DescribeApprovalByToken(context.Background(), &approvalpb.DescribeApprovalByTokenRequest{Token: f.liveToken(t)})
	if err != nil {
		t.Fatal(err)
	}
	if got := desc.GetPayload().GetFields()["change"].GetStringValue(); got != "5.30 -> 7.00" {
		t.Fatalf("describe payload = %q", got)
	}
}

func TestPrettyJSONKeepsHTMLCharacters(t *testing.T) {
	got := prettyJSON(`{"a":"x < y && y > z"}`)
	if got != "{\n  \"a\": \"x < y && y > z\"\n}" {
		t.Fatalf("prettyJSON = %q", got)
	}
	if prettyJSON("not json") != "not json" || prettyJSON("  ") != "" {
		t.Fatal("non-JSON and empty input should pass through as before")
	}
}
