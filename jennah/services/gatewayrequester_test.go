package services

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/spanner"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/token"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"

	"github.com/alphauslabs/jennah/internal/pgtest"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/approvals"
	approvalspg "github.com/alphauslabs/jennah/pkg/approvals/postgres"
	"github.com/alphauslabs/jennah/pkg/authctx"
	authpg "github.com/alphauslabs/jennah/pkg/authstore/postgres"
	"github.com/alphauslabs/jennah/pkg/gateway"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/mailer"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// requesterEnv is one enterprise with one member, over either database.
type requesterEnv struct {
	data  *app.Data
	mail  *mailer.Capture
	ent   string
	user  string
	email string
}

func eachRequesterStore(t *testing.T, run func(t *testing.T, e *requesterEnv)) {
	t.Run("spanner", func(t *testing.T) {
		f := newApprovalService(t, context.Background())
		if _, err := f.svc.appdata.SpannerClient.Apply(context.Background(), []*spanner.Mutation{spanner.InsertMap("Enterprises", map[string]any{
			"EnterpriseId": f.entID, "RootUserId": f.userID, "CreatedAt": spanner.CommitTimestamp,
		})}); err != nil {
			t.Fatal(err)
		}
		// The database is shared, and other tests count what a sweep sends.
		t.Cleanup(func() {
			if _, err := f.svc.appdata.SpannerClient.ReadWriteTransaction(context.Background(), func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
				_, err := txn.Update(ctx, spanner.Statement{
					SQL:    `UPDATE ApprovalApprovers SET DeliverAfter = NULL WHERE EnterpriseId = @ent`,
					Params: map[string]any{"ent": f.entID},
				})
				return err
			}); err != nil {
				t.Errorf("drop unsent messages: %v", err)
			}
		})
		run(t, &requesterEnv{data: f.svc.appdata, mail: f.mail, ent: f.entID, user: f.userID, email: f.email})
	})
	t.Run("postgres", func(t *testing.T) {
		pool := pgtest.Open(t, append(append([]string{}, authpg.ControlPlaneDDL...), approvalspg.ControlPlaneDDL...)...)
		e := &requesterEnv{mail: mailer.NewCapture(), ent: uuid.NewString(), user: "u-" + uuid.NewString(), email: uniqEmail("approver")}
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO users (user_id, primary_email) VALUES ($1, $2)`, []any{e.user, e.email}},
			{`INSERT INTO enterprises (enterprise_id, root_user_id) VALUES ($1, $2)`, []any{e.ent, e.user}},
			{`INSERT INTO memberships (enterprise_id, user_id, role) VALUES ($1, $2, 'member')`, []any{e.ent, e.user}},
		} {
			if _, err := pool.Exec(context.Background(), q.sql, q.args...); err != nil {
				t.Fatal(err)
			}
		}
		e.data = &app.Data{
			AuthStore: authpg.New(pool), ApprovalStore: approvalspg.New(pool), Mailer: e.mail,
			Config: app.Config{Mail: &app.MailConfig{Sender: app.MailSenderLog, ConsoleApprovalURL: "https://console.example/approvals"}},
		}
		run(t, e)
	})
}

// request is a held refund from an API key that has no approval permission.
func (e *requesterEnv) request(digest string) gateway.ApprovalRequest {
	return gateway.ApprovalRequest{
		Caller:   &authctx.Identity{UserID: e.user, EnterpriseID: e.ent, ViaAPIKey: true, APIKeyID: "k-1", Tier: "trial"},
		PolicyID: "refunds",
		Terms:    gatewaystore.ApprovalTerms{Approvers: []string{e.email}, Quorum: approvals.QuorumAll, TTL: 2 * time.Hour},
		Digest:   digest,
		Host:     "mcp.example", Path: "/mcp/refunds", Tool: "refund:create",
		Arguments: json.RawMessage(`{"order_id":"9012","amount_cents":4200000}`),
	}
}

func (e *requesterEnv) start(t *testing.T, workers, queue int) *GatewayApprovals {
	t.Helper()
	g := newGatewayApprovals(context.Background(), e.data, workers, queue)
	t.Cleanup(g.Close)
	return g
}

func (e *requesterEnv) ask(t *testing.T, g *GatewayApprovals, req gateway.ApprovalRequest) *approvals.Approval {
	t.Helper()
	a, err := g.RequestApproval(context.Background(), req)
	if err != nil {
		t.Fatalf("RequestApproval: %v", err)
	}
	return a
}

func (e *requesterEnv) stored(t *testing.T, id string) *approvals.Approval {
	t.Helper()
	got, err := e.data.ApprovalStore.Get(context.Background(), e.ent, id)
	if err != nil {
		t.Fatal(err)
	}
	return got.Approval
}

// wantDelivery waits for the approver's row to reach state.
func (e *requesterEnv) wantDelivery(t *testing.T, id, state string) {
	t.Helper()
	var got string
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if got = e.stored(t, id).Approvers[0].DeliveryState; got == state {
			return
		}
	}
	t.Fatalf("delivery of %s = %s, want %s", id, got, state)
}

// wantDue waits for the message to be given back, ready for the sweep.
func (e *requesterEnv) wantDue(t *testing.T, id string) {
	t.Helper()
	var ap *approvals.Approver
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		ap = e.stored(t, id).Approvers[0]
		if ap.DeliveryState == approvals.DeliveryPending && !ap.DeliverAfter.IsZero() && !ap.DeliverAfter.After(time.Now()) {
			return
		}
	}
	t.Fatalf("message of %s = {%s, due %v}, want pending and due now", id, ap.DeliveryState, ap.DeliverAfter)
}

func (e *requesterEnv) messagesTo(email string) (out []mailer.Message) {
	for _, m := range e.mail.Sent() {
		if strings.Contains(m.To, email) {
			out = append(out, m)
		}
	}
	return out
}

func TestGatewayApprovalRequest(t *testing.T) {
	eachRequesterStore(t, func(t *testing.T, e *requesterEnv) {
		g := e.start(t, 1, 8)
		digest := uuid.NewString()
		id := e.ask(t, g, e.request(digest)).ApprovalID
		e.wantDelivery(t, id, approvals.DeliveryDelivered)

		a := e.stored(t, id)
		if a.Title != "Approve tool call: refund:create" || !strings.Contains(a.Summary, `"refunds"`) ||
			a.Kind != approvals.KindApproval || a.Quorum != approvals.QuorumAll || a.OnExpire != approvals.OnExpireExpire ||
			a.CreatedByKeyID != "k-1" || a.CreatedByUserID != "" || !a.FromGateway() {
			t.Errorf("stored approval = %+v", a)
		}
		if left := time.Until(a.ExpiresAt); left > 2*time.Hour || left < 2*time.Hour-time.Minute {
			t.Errorf("deadline is in %v, want 2h", left)
		}
		var payload map[string]map[string]any
		if err := json.Unmarshal([]byte(a.PayloadJSON), &payload); err != nil {
			t.Fatal(err)
		}
		act := payload["gateway_action"]
		args, _ := act["arguments"].(map[string]any)
		if act["host"] != "mcp.example" || act["path"] != "/mcp/refunds" || act["tool"] != "refund:create" || args["order_id"] != "9012" {
			t.Errorf("payload = %s", a.PayloadJSON)
		}
		mails := e.messagesTo(e.email)
		if len(mails) != 1 || !strings.Contains(mails[0].Text, `"amount_cents": 4200000`) || !strings.Contains(mails[0].Text, "refund:create") {
			t.Fatalf("emails = %+v, want one with the exact arguments", mails)
		}

		latest, err := e.data.ApprovalStore.LatestByGatewayAction(context.Background(), e.ent, digest)
		if err != nil || latest == nil || latest.ApprovalID != id {
			t.Fatalf("latest = %+v, %v", latest, err)
		}
		if again := e.ask(t, g, e.request(digest)); again.ApprovalID != id {
			t.Errorf("the same request created %s, want %s", again.ApprovalID, id)
		}

		next := e.request(digest)
		next.PreviousID = id
		next.Caller = &authctx.Identity{UserID: e.user, EnterpriseID: e.ent, Tier: "trial"}
		second := e.stored(t, e.ask(t, g, next).ApprovalID)
		if second.ApprovalID == id || second.CreatedByUserID != e.user || second.CreatedByKeyID != "" {
			t.Errorf("after a previous approval: %+v", second)
		}
	})
}

func TestGatewayApprovalRequestNobodyToAsk(t *testing.T) {
	eachRequesterStore(t, func(t *testing.T, e *requesterEnv) {
		g := e.start(t, 1, 8)
		guest := uniqEmail("guest")
		if _, err := e.data.ApprovalStore.AddAllowlistEntry(context.Background(), e.ent, approvals.AllowlistEmail, guest, e.user); err != nil {
			t.Fatal(err)
		}
		to := func(emails ...string) gateway.ApprovalRequest {
			r := e.request(uuid.NewString())
			r.Terms.Approvers = emails
			return r
		}
		for name, r := range map[string]gateway.ApprovalRequest{
			"no approvers":               to(),
			"unknown address":            to(e.email, "stranger@nowhere.example"),
			"guest on a plan without it": to(guest),
		} {
			if _, err := g.RequestApproval(context.Background(), r); !errors.Is(err, gateway.ErrApprovalNotConfigured) {
				t.Errorf("%s: err = %v, want ErrApprovalNotConfigured", name, err)
			}
			if latest, err := e.data.ApprovalStore.LatestByGatewayAction(context.Background(), e.ent, r.Digest); err != nil || latest != nil {
				t.Errorf("%s: stored %+v, %v", name, latest, err)
			}
		}

		// A self-hosted server has no plans, but its gateway still reads the trial
		// tier of a new enterprise from the key.
		e.data.Unmetered = true
		defer func() { e.data.Unmetered = false }()
		e.ask(t, g, to(guest))
	})
	g := newGatewayApprovals(context.Background(), &app.Data{}, 1, 1)
	defer g.Close()
	e := &requesterEnv{ent: "e", user: "u", email: "dana@acme.example"}
	if _, err := g.RequestApproval(context.Background(), e.request("d")); !errors.Is(err, gateway.ErrApprovalNotConfigured) {
		t.Errorf("without an approvals store: err = %v", err)
	}
}

// fullStore is at every ceiling. Creating in it panics.
type fullStore struct{ approvals.Backend }

func (fullStore) CountPending(context.Context, string) (int64, error) { return 1 << 40, nil }
func (fullStore) CountNotificationsThisMonth(context.Context, string) (int64, error) {
	return 1 << 40, nil
}

func TestGatewayApprovalRequestChecksCeilingsFirst(t *testing.T) {
	setCeilingEnforced(t, true)
	g := newGatewayApprovals(context.Background(), &app.Data{ApprovalStore: fullStore{}}, 1, 1)
	defer g.Close()
	e := &requesterEnv{ent: "e", user: "u", email: "dana@acme.example"}
	if _, err := g.RequestApproval(context.Background(), e.request("d")); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("at the ceiling: err = %v, want ResourceExhausted", err)
	}
}

// Replicas can receive the same call together, each client writing it its own way.
func TestGatewayApprovalRequestConcurrent(t *testing.T) {
	eachRequesterStore(t, func(t *testing.T, e *requesterEnv) {
		g := e.start(t, 2, 8)
		digest := uuid.NewString()
		ids := make([]string, 12)
		var wg sync.WaitGroup
		for i := range ids {
			wg.Go(func() {
				r := e.request(digest)
				if i%2 == 1 {
					r.Arguments = json.RawMessage(`{"amount_cents":4200000.0, "order_id":"9012"}`)
				}
				a, err := g.RequestApproval(context.Background(), r)
				if err != nil {
					t.Errorf("request %d: %v", i, err)
					return
				}
				ids[i] = a.ApprovalID
			})
		}
		wg.Wait()
		for i, id := range ids {
			if id != ids[0] {
				t.Errorf("request %d got approval %q, want %q", i, id, ids[0])
			}
		}
		e.wantDelivery(t, ids[0], approvals.DeliveryDelivered)
		if n := len(e.messagesTo(e.email)); n != 1 {
			t.Errorf("%d emails, want 1", n)
		}
	})
}

// gatedSender holds each send until released, then records it.
type gatedSender struct {
	*mailer.Capture
	started chan struct{}
	release chan struct{}
}

func (g *gatedSender) Send(ctx context.Context, m mailer.Message) error {
	g.started <- struct{}{}
	select {
	case <-g.release:
		return g.Capture.Send(ctx, m)
	case <-ctx.Done():
		return mailer.Transientf("test", ctx.Err())
	}
}

func TestGatewayApprovalDeliveryRunsInTheBackground(t *testing.T) {
	eachRequesterStore(t, func(t *testing.T, e *requesterEnv) {
		slow := &gatedSender{Capture: e.mail, started: make(chan struct{}, 8), release: make(chan struct{})}
		e.data.Mailer = slow
		g := e.start(t, 1, 1)

		sending := e.ask(t, g, e.request(uuid.NewString())).ApprovalID
		<-slow.started
		queued := e.ask(t, g, e.request(uuid.NewString())).ApprovalID
		overflow := e.ask(t, g, e.request(uuid.NewString())).ApprovalID
		e.wantDue(t, overflow)
		if ap := e.stored(t, queued).Approvers[0]; !ap.DeliverAfter.After(time.Now()) {
			t.Errorf("the queued message is due at %v, so the sweep would send it too", ap.DeliverAfter)
		}

		close(slow.release)
		e.wantDelivery(t, sending, approvals.DeliveryDelivered)
		e.wantDelivery(t, queued, approvals.DeliveryDelivered)
		(&ApprovalSweeper{svc: &approvalService{appdata: e.data}}).Sweep(context.Background())
		e.wantDelivery(t, overflow, approvals.DeliveryDelivered)
		if n := len(e.messagesTo(e.email)); n != 3 {
			t.Errorf("%d emails for 3 approvals", n)
		}
	})
}

func TestGatewayApprovalCloseReleasesMessages(t *testing.T) {
	eachRequesterStore(t, func(t *testing.T, e *requesterEnv) {
		slow := &gatedSender{Capture: e.mail, started: make(chan struct{}, 8), release: make(chan struct{})}
		e.data.Mailer = slow
		g := e.start(t, 1, 4)
		e.ask(t, g, e.request(uuid.NewString()))
		<-slow.started
		queued := e.ask(t, g, e.request(uuid.NewString())).ApprovalID

		g.Close()
		g.Close()
		e.wantDue(t, queued)
		e.wantDue(t, e.ask(t, g, e.request(uuid.NewString())).ApprovalID)
		if n := len(e.messagesTo(e.email)); n != 0 {
			t.Errorf("%d emails after Close", n)
		}
	})
}

// A batch that cannot finish within its claim belongs to the sweep.
func TestGatewayApprovalLateBatchIsReleased(t *testing.T) {
	eachRequesterStore(t, func(t *testing.T, e *requesterEnv) {
		withSendTiming(t, time.Hour, time.Second)
		g := e.start(t, 1, 4)
		e.wantDue(t, e.ask(t, g, e.request(uuid.NewString())).ApprovalID)
		g.Close() // before the timing is restored
		if n := len(e.messagesTo(e.email)); n != 0 {
			t.Errorf("%d emails, want 0", n)
		}
	})
}

func TestPrettyJSONShowsHiddenCharacters(t *testing.T) {
	got := prettyJSON(`{"to":"acct\u202e9012\u200b","tag":"\udb40\udc41","name":"山田　太郎 é"}`)
	for _, want := range []string{`acct\u202e9012\u200b`, `\udb40\udc41`, "山田　太郎 é"} {
		if !strings.Contains(got, want) {
			t.Errorf("prettyJSON = %s, want it to contain %s", got, want)
		}
	}
	var v map[string]string
	if err := json.Unmarshal([]byte(got), &v); err != nil || v["to"] != "acct\u202e9012\u200b" {
		t.Errorf("escaped text no longer decodes to the same value: %v, %v", v, err)
	}
}

// Two replicas share the stores: an agent's call is held, a person approves it from
// the email, and exactly one repeat is admitted.
func TestGatewayHeldCallEndToEnd(t *testing.T) {
	eachRequesterStore(t, func(t *testing.T, e *requesterEnv) {
		ctx := context.Background()
		raw := "jennah_sk_" + uuid.NewString()
		key, err := e.data.AuthStore.CreateAPIKey(ctx, authstore.CreateAPIKeyInput{
			EnterpriseID: e.ent, CreatedByUserID: e.user, Label: "refund bot", Last4: "a1b2", KeyHash: token.HashAPIKey(raw),
		})
		if err != nil {
			t.Fatal(err)
		}
		replica := func() *gateway.Server {
			srv, err := gateway.NewServer(gateway.Config{
				Policy: gateway.PolicySet{DefaultEffect: gateway.EffectAllow, Rules: []gateway.Rule{{
					ID: "refunds", Effect: gateway.EffectAllow, MCPTools: []string{"refund:*"}, RequireApproval: true,
					Approval: gatewaystore.ApprovalTerms{Approvers: []string{e.email}, Quorum: approvals.QuorumAnyOne, TTL: time.Hour},
				}}},
				Keys: e.data.AuthStore, Roles: e.data.AuthStore, Approvals: e.data.ApprovalStore, Requester: e.start(t, 1, 8),
				MaxApprovalRequestsPerHour: 60,
			})
			if err != nil {
				t.Fatal(err)
			}
			return srv
		}
		replicas := []*gateway.Server{replica(), replica()}
		call := func(i int, args string) (admitted bool, body string) {
			resp, err := replicas[i%2].Check(ctx, &authv3.CheckRequest{Attributes: &authv3.AttributeContext{Request: &authv3.AttributeContext_Request{
				Http: &authv3.AttributeContext_HttpRequest{
					Method: "POST", Host: "mcp.example", Path: "/mcp", Headers: map[string]string{"authorization": "Bearer " + raw},
					RawBody: []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"refund:create","arguments":` + args + `}}`),
				},
			}}})
			if err != nil {
				t.Error(err)
				return false, ""
			}
			return resp.GetStatus().GetCode() == int32(codes.OK), resp.GetDeniedResponse().GetBody()
		}
		many := func(n int, args string) (admitted int, bodies []string) {
			var mu sync.Mutex
			var wg sync.WaitGroup
			for i := range n {
				wg.Go(func() {
					ok, body := call(i, args)
					mu.Lock()
					defer mu.Unlock()
					if ok {
						admitted++
					} else {
						bodies = append(bodies, body)
					}
				})
			}
			wg.Wait()
			return admitted, bodies
		}

		const args = `{"order_id":"9012","amount_cents":4200000}`
		if n, bodies := many(8, args); n != 0 || len(slices.Compact(bodies)) != 1 || !strings.Contains(bodies[0], "approval_pending") {
			t.Fatalf("first calls: %d admitted, %v; want one shared pending approval", n, bodies)
		}
		var pending struct {
			Result struct {
				Meta map[string]struct {
					ID string `json:"approval_id"`
				} `json:"_meta"`
			} `json:"result"`
		}
		_, body := call(0, args)
		if err := json.Unmarshal([]byte(body), &pending); err != nil {
			t.Fatal(err)
		}
		id := pending.Result.Meta["jennah/approval"].ID
		e.wantDelivery(t, id, approvals.DeliveryDelivered)
		mails := e.messagesTo(e.email)
		if len(mails) != 1 || !strings.Contains(mails[0].Text, "refund bot") || !strings.Contains(mails[0].Text, `"amount_cents": 4200000`) {
			t.Fatalf("emails = %+v, want one naming the key and the amount", mails)
		}
		if a := e.stored(t, id); a.CreatedByKeyID != key.KeyID {
			t.Errorf("created by key %q, want %q", a.CreatedByKeyID, key.KeyID)
		}

		_, link, _ := strings.Cut(mails[0].Text, "#t=")
		if _, err := (&approvalService{appdata: e.data}).SubmitApprovalDecision(ctx, &approvalpb.SubmitApprovalDecisionRequest{
			Token: strings.Fields(link)[0], Decision: approvalpb.DecisionValue_DECISION_VALUE_APPROVE,
		}); err != nil {
			t.Fatal(err)
		}
		if ok, _ := call(0, `{"order_id":"9012","amount_cents":4200001}`); ok {
			t.Fatal("another amount was admitted")
		}
		if n, _ := many(12, `{"amount_cents":4.2e6, "order_id":"9012"}`); n != 1 {
			t.Fatalf("%d calls admitted by one approval, want 1", n)
		}
		if a := e.stored(t, id); a.Status != approvals.StatusApproved {
			t.Errorf("status after use = %s", a.Status)
		}
		if ok, body := call(1, args); ok || !strings.Contains(body, "approval_pending") || strings.Contains(body, id) {
			t.Errorf("a later call: admitted=%v %s, want a new approval", ok, body)
		}
	})
}
