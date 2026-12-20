package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/extension"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/token"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// heldApprovals is the approvals store and the requester in one.
type heldApprovals struct {
	mu      sync.Mutex
	now     func() time.Time
	list    []*approvals.GatewayApproval // oldest first
	digests map[string]string            // approval ID -> digest
	asked   []ApprovalRequest
	uses    int

	lookupErr, askErr, useErr error
}

func (h *heldApprovals) Get(_ context.Context, ent, id string) (*approvals.GetResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lookupErr != nil {
		return nil, h.lookupErr
	}
	for _, a := range h.list {
		if a.EnterpriseID == ent && a.ApprovalID == id {
			return &approvals.GetResult{Approval: a.Approval}, nil
		}
	}
	return nil, approvals.ErrNotFound
}

func (h *heldApprovals) LatestByGatewayAction(_ context.Context, ent, digest string) (*approvals.GatewayApproval, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lookupErr != nil {
		return nil, h.lookupErr
	}
	for _, a := range slices.Backward(h.list) {
		if a.EnterpriseID == ent && h.digests[a.ApprovalID] == digest {
			c := *a
			return &c, nil
		}
	}
	return nil, nil
}

func (h *heldApprovals) UseGatewayApproval(_ context.Context, ent, id, digest string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.useErr != nil {
		return h.useErr
	}
	for _, a := range h.list {
		if a.EnterpriseID == ent && a.ApprovalID == id && h.digests[id] == digest {
			if err := approvals.CheckGatewayUse(a.Status, a.ExpiresAt, a.UsedAt, h.now()); err != nil {
				return err
			}
			h.uses++
			a.UsedAt = h.now()
			return nil
		}
	}
	return approvals.ErrNotFound
}

func (h *heldApprovals) RequestApproval(_ context.Context, req ApprovalRequest) (*approvals.Approval, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.askErr != nil {
		return nil, h.askErr
	}
	h.asked = append(h.asked, req)
	a := &approvals.Approval{
		EnterpriseID: req.Caller.EnterpriseID, ApprovalID: fmt.Sprintf("apr-%d", len(h.asked)),
		RequestKey: approvals.GatewayRequestKeyPrefix + req.Digest, Status: approvals.StatusPending,
		Quorum: req.Terms.Quorum, ExpiresAt: h.now().Add(req.Terms.TTL),
	}
	h.list = append(h.list, &approvals.GatewayApproval{Approval: a})
	h.digests[a.ApprovalID] = req.Digest
	return a, nil
}

func (h *heldApprovals) decide(id, st string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, a := range h.list {
		if a.ApprovalID == id {
			a.Status = st
		}
	}
}

func (h *heldApprovals) count() (asked, uses int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.asked), h.uses
}

const holdKeyA, holdKeyB = "jennah_sk_hold_a", "jennah_sk_hold_b"

// holdEnv is a gateway that holds refund:* tools and opus models for Dana.
type holdEnv struct {
	t     *testing.T
	srv   *Server
	held  *heldApprovals
	store *memGatewayStore
	audit *recordingAuditSink
	now   time.Time
}

func newHoldEnv(t *testing.T, change func(*Config)) *holdEnv {
	t.Helper()
	e := &holdEnv{t: t, store: newMemGatewayStore(), audit: &recordingAuditSink{}, now: time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)}
	clock := func() time.Time { return e.now }
	e.held = &heldApprovals{now: clock, digests: map[string]string{}}
	keys := &fakeKeys{byHash: map[string]*authstore.ResolvedAPIKey{}, roles: map[string]string{"ent-1/user-1": authstore.RoleAdmin}}
	for id, raw := range map[string]string{"key-a": holdKeyA, "key-b": holdKeyB} {
		keys.byHash[token.HashAPIKey(raw)] = &authstore.ResolvedAPIKey{KeyID: id, EnterpriseID: "ent-1", CreatedByUserID: "user-1", Tier: "paid"}
	}
	e.store.policies["ent-1"] = []gatewaystore.Policy{
		{EnterpriseID: "ent-1", PolicyID: "forbidden", Enabled: true, Effect: gatewaystore.EffectDeny, MCPTools: []string{"refund:forbidden"}},
		e.policy("refunds", func(p *gatewaystore.Policy) { p.MCPTools = []string{"refund:*"} }),
		e.policy("opus", func(p *gatewaystore.Policy) { p.Models = []string{"*opus*"} }),
		e.policy("nobody", func(p *gatewaystore.Policy) {
			p.MCPTools = []string{"wire:*"}
			p.Approval = gatewaystore.ApprovalTerms{}
		}),
	}
	ext := extension.NewRegistry()
	_ = ext.RegisterAuditSink(e.audit)
	cfg := Config{
		Policy: PolicySet{DefaultEffect: EffectAllow}, Keys: keys, Roles: keys, Store: e.store, Extensions: ext,
		Approvals: e.held, Requester: e.held, Signer: testSigner(t), Now: clock,
	}
	if change != nil {
		change(&cfg)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	e.srv = srv
	return e
}

func (e *holdEnv) policy(id string, set func(*gatewaystore.Policy)) gatewaystore.Policy {
	p := gatewaystore.Policy{
		EnterpriseID: "ent-1", PolicyID: id, Enabled: true, Effect: gatewaystore.EffectAllow, RequireApproval: true,
		Approval: gatewaystore.ApprovalTerms{Approvers: []string{"dana@acme.example"}, Quorum: approvals.QuorumAnyOne, TTL: time.Hour},
	}
	set(&p)
	return p
}

// setPolicy replaces the refunds policy.
func (e *holdEnv) setPolicy(set func(*gatewaystore.Policy)) {
	e.store.mu.Lock()
	defer e.store.mu.Unlock()
	set(&e.store.policies["ent-1"][1])
	e.srv.InvalidateEnterprise("ent-1")
}

type sent struct {
	key, host, path, tool, args, id string
	header                          map[string]string
}

func (e *holdEnv) call(s sent) *authv3.CheckResponse {
	e.t.Helper()
	def := func(v *string, d string) {
		if *v == "" {
			*v = d
		}
	}
	def(&s.key, holdKeyA)
	def(&s.host, "mcp.example")
	def(&s.path, "/mcp")
	def(&s.tool, "refund:create")
	def(&s.id, `7`)
	body := `{"jsonrpc":"2.0","method":"tools/call"`
	if s.id != "none" {
		body += `,"id":` + s.id
	}
	body += `,"params":{"name":"` + s.tool + `"`
	if s.args != "" {
		body += `,"arguments":` + s.args
	}
	h := map[string]string{"authorization": "Bearer " + s.key}
	for k, v := range s.header {
		h[k] = v
	}
	req := makeCheckReq("POST", s.path, h, body+"}}")
	req.GetAttributes().GetRequest().GetHttp().Host = s.host
	return e.check(req)
}

func (e *holdEnv) check(req *authv3.CheckRequest) *authv3.CheckResponse {
	e.t.Helper()
	resp, err := e.srv.Check(context.Background(), req)
	if err != nil {
		e.t.Fatalf("Check: %v", err)
	}
	return resp
}

func admitted(r *authv3.CheckResponse) bool { return r.GetStatus().GetCode() == int32(codes.OK) }

type approvalMeta struct {
	Reason     string `json:"reason"`
	PolicyID   string `json:"policy_id"`
	ApprovalID string `json:"approval_id"`
	ExpiresAt  string `json:"expires_at"`
}

// result reads a held call's answer as an MCP client does.
func (e *holdEnv) result(r *authv3.CheckResponse) (text string, meta approvalMeta) {
	e.t.Helper()
	d := r.GetDeniedResponse()
	if admitted(r) || d.GetStatus().GetCode() != typev3.StatusCode_OK || headerMap(d.GetHeaders())["content-type"] != "application/json" {
		e.t.Fatalf("response = %+v, want a stopped call answered with HTTP 200 and JSON", r)
	}
	if r.GetDynamicMetadata() != nil {
		e.t.Fatal("a held call carries dynamic metadata, so its span would be recorded as allowed")
	}
	msg, err := jsonrpc.DecodeMessage([]byte(d.GetBody()))
	if err != nil {
		e.t.Fatalf("decode %s: %v", d.GetBody(), err)
	}
	var res mcp.CallToolResult
	if err := json.Unmarshal(msg.(*jsonrpc.Response).Result, &res); err != nil || !res.IsError || len(res.Content) != 1 {
		e.t.Fatalf("result of %s = %+v, %v", d.GetBody(), res, err)
	}
	b, _ := json.Marshal(res.Meta["jennah/approval"])
	if err := json.Unmarshal(b, &meta); err != nil {
		e.t.Fatal(err)
	}
	return res.Content[0].(*mcp.TextContent).Text, meta
}

func (e *holdEnv) wantHeld(r *authv3.CheckResponse, reason, approvalID string) {
	e.t.Helper()
	text, meta := e.result(r)
	if meta.Reason != reason || meta.ApprovalID != approvalID || !strings.HasPrefix(text, "Not executed: ") || !strings.Contains(text, approvalID) {
		e.t.Fatalf("held with %+v %q, want %s for %q", meta, text, reason, approvalID)
	}
}

func (e *holdEnv) wantAdmitted(r *authv3.CheckResponse) {
	e.t.Helper()
	if !admitted(r) {
		e.t.Fatalf("held: %s", r.GetDeniedResponse().GetBody())
	}
}

func (e *holdEnv) wantCounts(asked, uses int) {
	e.t.Helper()
	if a, u := e.held.count(); a != asked || u != uses {
		e.t.Fatalf("asked %d and used %d approvals, want %d and %d", a, u, asked, uses)
	}
}

func TestHeldCallIsAdmittedOnceAfterApproval(t *testing.T) {
	e := newHoldEnv(t, nil)
	refund := sent{args: `{"a":1,"b":100}`}
	r := e.call(refund)
	text, meta := e.result(r)
	if meta != (approvalMeta{ReasonApprovalPending, "refunds", "apr-1", "2026-12-18T10:00:00Z"}) ||
		!strings.Contains(text, "Repeat this exact call") || !strings.Contains(text, "2026-12-18T10:00:00Z") {
		t.Fatalf("first call: %+v %q", meta, text)
	}
	ask := e.held.asked[0]
	if ask.Caller.APIKeyID != "key-a" || ask.PolicyID != "refunds" || ask.PreviousID != "" || ask.Host != "mcp.example" ||
		ask.Path != "/mcp" || ask.Tool != "refund:create" || string(ask.Arguments) != refund.args || !slices.Equal(ask.Terms.Approvers, []string{"dana@acme.example"}) {
		t.Fatalf("asked %+v", ask)
	}
	for range 10 {
		e.wantHeld(e.call(refund), ReasonApprovalPending, "apr-1")
	}
	e.wantCounts(1, 0)

	e.held.decide("apr-1", approvals.StatusApproved)
	e.wantAdmitted(e.call(sent{args: `{ "b": 1e2, "a": 1.0 }`, id: `"another"`}))
	e.wantCounts(1, 1)
	e.wantHeld(e.call(refund), ReasonApprovalPending, "apr-2")
	if prev := e.held.asked[1].PreviousID; prev != "apr-1" {
		t.Errorf("the second request follows %q, want apr-1", prev)
	}
}

func TestApprovalCoversOnlyItsCall(t *testing.T) {
	e := newHoldEnv(t, nil)
	base := sent{args: `{"amount":4200}`}
	e.call(base)
	e.held.decide("apr-1", approvals.StatusApproved)
	jwt, err := e.srv.cfg.Signer.Mint("user-1", "a@example.com", "oidc", "ent-1", "paid", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]sent{
		"another amount":        {args: `{"amount":4200000}`},
		"a string for a number": {args: `{"amount":"4200"}`},
		"no arguments":          {},
		"another key":           {args: base.args, key: holdKeyB},
		"the key's own creator": {args: base.args, key: jwt},
		"another tool":          {args: base.args, tool: "refund:cancel"},
		"another path":          {args: base.args, path: "/mcp/production"},
		"another host":          {args: base.args, host: "other.example"},
		"another, naming apr-1": {args: `{"amount":9}`, header: map[string]string{HeaderApprovalID: "apr-1"}},
	} {
		if _, meta := e.result(e.call(s)); meta.Reason != ReasonApprovalPending || meta.ApprovalID == "apr-1" {
			t.Errorf("%s: %+v, want a new approval", name, meta)
		}
	}
	e.wantCounts(10, 0)

	e.setPolicy(func(p *gatewaystore.Policy) { p.Approval.Approvers = []string{"lee@acme.example"} })
	e.call(base)
	if got := e.held.asked[10].Terms.Approvers; !slices.Equal(got, []string{"lee@acme.example"}) {
		t.Errorf("after the approvers changed, asked %v", got)
	}
	e.setPolicy(func(p *gatewaystore.Policy) { p.Approval.Approvers = []string{"dana@acme.example"} })
	e.wantAdmitted(e.call(sent{args: base.args, path: "/mcp?session=2"}))
}

func TestApprovedCallIsAdmittedOnceConcurrently(t *testing.T) {
	e := newHoldEnv(t, nil)
	e.call(sent{})
	e.held.decide("apr-1", approvals.StatusApproved)
	latest := make(chan *authv3.CheckResponse, 20)
	for range cap(latest) {
		go func() { latest <- e.call(sent{}) }()
	}
	ok := 0
	for range cap(latest) {
		r := <-latest
		if admitted(r) {
			ok++
		} else if _, meta := e.result(r); meta.Reason != ReasonApprovalUsed && meta.Reason != ReasonApprovalPending {
			t.Errorf("a competing call was held with %+v", meta)
		}
	}
	if ok != 1 {
		t.Fatalf("%d calls admitted, want 1", ok)
	}
	if got := e.admissions(); len(got) != 1 {
		t.Fatalf("%d admission events, want one for the admitted call", len(got))
	}

	// Losing the race asks nobody.
	e = newHoldEnv(t, nil)
	e.call(sent{})
	e.held.decide("apr-1", approvals.StatusApproved)
	e.held.useErr = approvals.ErrAlreadyUsed
	e.wantHeld(e.call(sent{}), ReasonApprovalUsed, "apr-1")
	e.wantCounts(1, 0)
}

func TestRefusedCallIsNotAskedAgainBeforeItsDeadline(t *testing.T) {
	for _, st := range []string{approvals.StatusRejected, approvals.StatusCancelled} {
		e := newHoldEnv(t, nil)
		e.call(sent{})
		e.held.decide("apr-1", st)
		e.now = e.now.Add(59 * time.Minute)
		e.wantHeld(e.call(sent{}), ReasonApprovalRejected, "apr-1")
		e.now = e.now.Add(time.Minute)
		e.wantHeld(e.call(sent{}), ReasonApprovalPending, "apr-2")
	}
	for _, st := range []string{approvals.StatusPending, approvals.StatusApproved, approvals.StatusExpired} {
		e := newHoldEnv(t, nil)
		e.call(sent{})
		e.held.decide("apr-1", st)
		e.now = e.now.Add(time.Hour)
		e.wantHeld(e.call(sent{}), ReasonApprovalPending, "apr-2")
	}
}

func TestOtherChecksRunBeforeAnyoneIsAsked(t *testing.T) {
	status := func(r *authv3.CheckResponse) typev3.StatusCode { return r.GetDeniedResponse().GetStatus().GetCode() }
	e := newHoldEnv(t, nil)
	if got := status(e.call(sent{tool: "refund:forbidden"})); got != typev3.StatusCode_Forbidden {
		t.Errorf("deny policy: %v", got)
	}
	e.wantCounts(0, 0)
	e.call(sent{})
	e.held.decide("apr-1", approvals.StatusApproved)
	e.store.mu.Lock()
	e.store.budgets["ent-1"] = []gatewaystore.BudgetWithUsage{{
		Budget: gatewaystore.Budget{EnterpriseID: "ent-1", BudgetID: "b", Enabled: true, ScopeKind: gatewaystore.ScopeEnterprise, Period: "daily", MaxTokens: 10},
		Usage:  gatewaystore.BudgetUsage{TotalTokens: 10},
	}}
	e.store.mu.Unlock()
	e.srv.InvalidateEnterprise("ent-1")
	for _, args := range []string{"", `{"new":1}`} {
		if got := status(e.call(sent{args: args})); got != typev3.StatusCode_TooManyRequests {
			t.Errorf("budget exhausted: %v", got)
		}
	}
	e.wantCounts(1, 0)
}

func TestHeldCallStoreFailures(t *testing.T) {
	boom := errors.New("connection refused")
	for name, fail := range map[string]func(*heldApprovals){
		"lookup": func(h *heldApprovals) { h.lookupErr = boom },
		"ask":    func(h *heldApprovals) { h.askErr = boom },
		"use":    func(h *heldApprovals) { h.useErr = boom },
	} {
		e := newHoldEnv(t, nil)
		if name == "use" {
			e.call(sent{})
			e.held.decide("apr-1", approvals.StatusApproved)
		}
		fail(e.held)
		r := e.call(sent{})
		if admitted(r) || r.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_ServiceUnavailable ||
			strings.Contains(r.GetDeniedResponse().GetBody(), boom.Error()) {
			t.Errorf("%s: %+v, want 503 without the cause", name, r)
		}
	}
}

func TestHeldCallNobodyToAsk(t *testing.T) {
	e := newHoldEnv(t, nil)
	e.wantHeld(e.call(sent{tool: "wire:send"}), ReasonApprovalNotConfigured, "")
	e.held.askErr = fmt.Errorf("%w: dana left", ErrApprovalNotConfigured)
	e.wantHeld(e.call(sent{}), ReasonApprovalNotConfigured, "")
	e.held.askErr = status.Error(codes.ResourceExhausted, "limit")
	e.wantHeld(e.call(sent{}), ReasonApprovalRateLimited, "")
	e = newHoldEnv(t, func(c *Config) { c.Requester = nil })
	e.wantHeld(e.call(sent{}), ReasonApprovalNotConfigured, "")
}

func TestHeldCallThatCannotBeShown(t *testing.T) {
	e := newHoldEnv(t, nil)
	for _, args := range []string{`{"refund":{"amount":42,"amount":42000}}`, `[1]`, `{"order_id":9007199254740993}`} {
		e.wantHeld(e.call(sent{args: args}), ReasonActionUnbindable, "")
		e.wantAdmitted(e.call(sent{tool: "memory:query", args: args}))
	}
	if text, _ := e.result(e.call(sent{args: `{"order_id":9007199254740993}`})); !strings.Contains(text, "send it as a string") {
		t.Errorf("message = %q", text)
	}
	e.wantCounts(0, 0)
}

func TestHeldCallID(t *testing.T) {
	e := newHoldEnv(t, nil)
	for _, id := range []string{`7`, `-3`, `0`, `"7"`, `"a<b>&\u00e9"`, `123456789012345678901234567890`} {
		body := e.call(sent{id: id}).GetDeniedResponse().GetBody()
		var got struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal([]byte(body), &got); err != nil || string(got.ID) != id {
			t.Errorf("id %s came back as %s (%v)", id, got.ID, err)
		}
	}
	e.wantCounts(1, 0)
	e.held.decide("apr-1", approvals.StatusApproved)
	for _, id := range []string{`none`, `null`, `1.5`, `7.0`, `1e2`, `true`, `{}`, `[1]`, `"\ud800"`} {
		r := e.call(sent{id: id})
		if admitted(r) || r.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_BadRequest {
			t.Errorf("id %s: %+v, want 400", id, r)
		}
	}
	e.wantCounts(1, 0)
}

func TestHeldCallSentAsMetadata(t *testing.T) {
	e := newHoldEnv(t, nil)
	send := func(tool string) *authv3.CheckResponse {
		req := makeCheckReq("POST", "/mcp", map[string]string{"authorization": "Bearer " + holdKeyA}, "")
		facts, err := structpb.NewStruct(map[string]any{"body": "object", "model": "", "jsonrpc": "2.0", "method": "tools/call", "tool": tool})
		if err != nil {
			t.Fatal(err)
		}
		req.Attributes.ContextExtensions = map[string]string{requestSourceKey: requestSourceMetadata}
		req.Attributes.MetadataContext = &corev3.Metadata{FilterMetadata: map[string]*structpb.Struct{requestFactsKey: facts}}
		return e.check(req)
	}
	r := send("refund:create")
	if d := r.GetDeniedResponse(); admitted(r) || d.GetStatus().GetCode() != typev3.StatusCode_BadRequest || !strings.Contains(d.GetBody(), "includeRequestBody") {
		t.Errorf("held: %+v, want 400 naming the setting", r)
	}
	e.wantCounts(0, 0)
	e.wantAdmitted(send("memory:query"))
}

func TestApprovalRequestLimit(t *testing.T) {
	e := newHoldEnv(t, func(c *Config) { c.MaxApprovalRequestsPerHour = 3 })
	vary := func(i int, key string) *authv3.CheckResponse {
		return e.call(sent{args: fmt.Sprintf(`{"i":%d}`, i), key: key})
	}
	for i := range 1000 {
		_, meta := e.result(vary(i, holdKeyA))
		if want := i < 3; (meta.Reason == ReasonApprovalPending) != want || (meta.Reason == ReasonApprovalRateLimited) == want {
			t.Fatalf("call %d: %+v", i, meta)
		}
		e.now = e.now.Add(time.Second)
	}
	e.wantCounts(3, 0)
	e.wantHeld(vary(1, holdKeyA), ReasonApprovalPending, "apr-2")
	e.held.decide("apr-1", approvals.StatusApproved)
	e.wantAdmitted(vary(0, holdKeyA))
	e.wantHeld(vary(5000, holdKeyB), ReasonApprovalPending, "apr-4")
	e.now = e.now.Add(time.Hour - 1000*time.Second)
	e.wantHeld(vary(5000, holdKeyA), ReasonApprovalPending, "apr-5")
	e.wantHeld(vary(5001, holdKeyA), ReasonApprovalRateLimited, "")

	e = newHoldEnv(t, nil)
	for i := range 200 {
		vary(i, holdKeyA)
	}
	e.wantCounts(200, 0)
}

func TestHeldModelRequestNeedsAnApprovalFromThePolicysApprovers(t *testing.T) {
	e := newHoldEnv(t, nil)
	add := func(id, st, quorum string, expires time.Duration, emails ...string) {
		a := &approvals.Approval{EnterpriseID: "ent-1", ApprovalID: id, RequestKey: "mine", Status: st, Quorum: quorum, ExpiresAt: e.now.Add(expires)}
		for _, m := range emails {
			a.Approvers = append(a.Approvers, &approvals.Approver{Email: m})
		}
		e.held.list = append(e.held.list, &approvals.GatewayApproval{Approval: a})
	}
	const dana, anyOne = "dana@acme.example", approvals.QuorumAnyOne
	add("good", approvals.StatusApproved, anyOne, time.Hour, dana)
	add("other", approvals.StatusApproved, anyOne, time.Hour, "lee@acme.example")
	add("more", approvals.StatusApproved, anyOne, time.Hour, dana, "lee@acme.example")
	add("quorum", approvals.StatusApproved, approvals.QuorumAll, time.Hour, dana)
	add("pending", approvals.StatusPending, anyOne, time.Hour, dana)
	add("rejected", approvals.StatusRejected, anyOne, time.Hour, dana)
	add("expired", approvals.StatusApproved, anyOne, 0, dana)
	add("tool", approvals.StatusApproved, anyOne, time.Hour, dana)
	e.held.list[len(e.held.list)-1].RequestKey = approvals.GatewayRequestKeyPrefix + "x"

	send := func(approvalID string) *authv3.CheckResponse {
		return e.check(makeCheckReq("POST", "/v1/messages", map[string]string{"authorization": "Bearer " + holdKeyA, HeaderApprovalID: approvalID}, `{"model":"claude-opus-5-5"}`))
	}
	for id, reason := range map[string]string{
		"": ReasonApprovalMissing, "unknown": ReasonApprovalMissing, "other": ReasonApprovalMismatch, "more": ReasonApprovalMismatch,
		"quorum": ReasonApprovalMismatch, "tool": ReasonApprovalMismatch, "pending": ReasonApprovalPending,
		"rejected": ReasonApprovalRejected, "expired": ReasonApprovalExpired,
	} {
		r := send(id)
		d := r.GetDeniedResponse()
		var body struct{ Error struct{ Type, Reason string } }
		if err := json.Unmarshal([]byte(d.GetBody()), &body); err != nil {
			t.Fatal(err)
		}
		if admitted(r) || d.GetStatus().GetCode() != typev3.StatusCode_Forbidden || body.Error.Type != "approval_required" ||
			body.Error.Reason != reason || headerMap(d.GetHeaders())[HeaderApprovalRequired] != "true" {
			t.Errorf("%q: %+v, want 403 %s", id, r, reason)
		}
	}
	e.wantAdmitted(send("good"))
	e.wantAdmitted(send("good"))

	// A policy without approvers takes anyone's, but never a tool call's.
	e.store.policies["ent-1"][2].Approval = gatewaystore.ApprovalTerms{}
	e.srv.InvalidateEnterprise("ent-1")
	e.wantAdmitted(send("other"))
	if admitted(send("tool")) {
		t.Error("a tool call's approval admitted a model request")
	}
	e.held.lookupErr = errors.New("down")
	if got := send("good").GetDeniedResponse().GetStatus().GetCode(); got != typev3.StatusCode_ServiceUnavailable {
		t.Errorf("store failure: %v, want 503", got)
	}
}

func TestHeldCallIsRecordedAsADenialWithoutArguments(t *testing.T) {
	e := newHoldEnv(t, nil)
	e.call(sent{args: `{"card":"s3cret-argument"}`})
	e.call(sent{id: "none", args: `{"card":"s3cret-argument"}`})

	// The proxy's span of the first call: HTTP 200, and none of Jennah's attributes.
	rec := NewOTLPReceiver(OTLPConfig{Auth: NewGatewayAuthenticator(GatewayAuthConfig{SharedSecret: "s"}), Store: e.store, Now: func() time.Time { return e.now }})
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(HeaderGatewaySecret, "s"))
	if _, err := rec.Export(ctx, &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{
		TraceId: []byte{1}, SpanId: []byte{2},
		Attributes: []*commonpb.KeyValue{intAttr("http.response.status_code", 200), strAttr("http.request.method", "POST"), strAttr("url.path", "/mcp")},
	}}}}}}}); err != nil {
		t.Fatal(err)
	}

	e.srv.Close() // drains the denials
	if len(e.store.events) != 2 {
		t.Fatalf("%d events, want one for each held call: %+v", len(e.store.events), e.store.events)
	}
	for i, want := range []struct {
		reason string
		status int32
	}{{ReasonApprovalPending, 403}, {ReasonCallIDInvalid, 400}} {
		ev := e.store.events[i]
		if ev.Outcome != gatewaystore.OutcomeDeny || ev.Reason != want.reason || ev.HTTPStatus != want.status || ev.MCPTool != "refund:create" || ev.PolicyID != "refunds" {
			t.Errorf("event %d = %+v", i, ev)
		}
	}
	for _, v := range []any{e.store.events, e.audit.events} {
		if strings.Contains(fmt.Sprintf("%+v", v), "s3cret") {
			t.Errorf("the arguments were recorded: %+v", v)
		}
	}
}

// admissions returns the events ext_authz recorded for approvals admitting calls,
// after draining its queue.
func (e *holdEnv) admissions() []gatewaystore.Event {
	e.t.Helper()
	e.srv.Close()
	var out []gatewaystore.Event
	for _, ev := range e.store.events {
		if strings.HasPrefix(ev.Reason, gatewaystore.AdmissionReasonPrefix) {
			out = append(out, ev)
		}
	}
	return out
}

func TestAdmittedToolCallIsRecordedWithItsApproval(t *testing.T) {
	e := newHoldEnv(t, nil)
	refund := sent{args: `{"card":"s3cret-argument"}`}
	e.wantHeld(e.call(refund), ReasonApprovalPending, "apr-1")
	e.held.decide("apr-1", approvals.StatusApproved)
	e.wantAdmitted(e.call(refund))
	// Not admitted: a new approval is asked for, then a refused one holds it.
	e.wantHeld(e.call(refund), ReasonApprovalPending, "apr-2")
	e.held.decide("apr-2", approvals.StatusRejected)
	e.wantHeld(e.call(refund), ReasonApprovalRejected, "apr-2")

	got := e.admissions()
	if len(got) != 1 {
		t.Fatalf("%d admission events, want 1: %+v", len(got), e.store.events)
	}
	ev := got[0]
	if ev.Outcome != gatewaystore.OutcomeAllow || ev.Reason != "approval_admitted apr-1" || ev.HTTPStatus != 0 ||
		ev.MCPTool != "refund:create" || ev.MCPMethod != methodToolsCall || ev.PolicyID != "refunds" || ev.KeyID != "key-a" ||
		ev.InputTokens != 0 || ev.OutputTokens != 0 || ev.USDMicros != 0 || ev.PricingStatus != gatewaystore.PricingNotApplicable {
		t.Errorf("admission event = %+v", ev)
	}
	if strings.Contains(fmt.Sprintf("%+v", e.store.events), "s3cret") {
		t.Errorf("the arguments were recorded: %+v", e.store.events)
	}
	if len(e.store.events) != 4 {
		t.Errorf("%d events, want 3 held calls and 1 admission: %+v", len(e.store.events), e.store.events)
	}
}

func TestAdmissionOnAPresentedApprovalIsRecorded(t *testing.T) {
	e := newHoldEnv(t, nil)
	a := &approvals.Approval{EnterpriseID: "ent-1", ApprovalID: "good", RequestKey: "mine", Status: approvals.StatusApproved,
		Quorum: approvals.QuorumAnyOne, ExpiresAt: e.now.Add(time.Hour), Approvers: []*approvals.Approver{{Email: "dana@acme.example"}}}
	e.held.list = append(e.held.list, &approvals.GatewayApproval{Approval: a})
	send := func(approvalID string) *authv3.CheckResponse {
		return e.check(makeCheckReq("POST", "/v1/messages", map[string]string{"authorization": "Bearer " + holdKeyA, HeaderApprovalID: approvalID}, `{"model":"claude-opus-5-5"}`))
	}
	e.wantAdmitted(send("good"))
	if admitted(send("unknown")) {
		t.Fatal("an unknown approval admitted a request")
	}

	got := e.admissions()
	if len(got) != 1 || got[0].Reason != "approval_admitted good" || got[0].Model != "claude-opus-5-5" || got[0].PolicyID != "opus" {
		t.Fatalf("admission events = %+v", got)
	}
}

func TestTimeLeftDoesNotNeedAClock(t *testing.T) {
	now := time.Date(2026, 12, 17, 18, 0, 0, 0, time.UTC)
	for left, want := range map[time.Duration]string{
		10 * time.Second:              "another 0 minutes (until 2026-12-17T18:00:10Z)",
		time.Minute:                   "another 1 minute (until 2026-12-17T18:01:00Z)",
		time.Hour - time.Second:       "another 60 minutes (until 2026-12-17T18:59:59Z)",
		72*time.Hour - time.Second:    "another 72 hours (until 2026-12-20T17:59:59Z)",
		30*24*time.Hour - time.Second: "another 30 days (until 2027-01-16T17:59:59Z)",
	} {
		if got := timeLeft(&approvals.Approval{ExpiresAt: now.Add(left)}, now); got != want {
			t.Errorf("%v = %q, want %q", left, got, want)
		}
	}
}

func TestHeldCallStoreFailuresStayFailClosedInAllowMode(t *testing.T) {
	boom := errors.New("connection refused")
	for name, fail := range map[string]func(*heldApprovals){
		"lookup": func(h *heldApprovals) { h.lookupErr = boom },
		"ask":    func(h *heldApprovals) { h.askErr = boom },
		"use":    func(h *heldApprovals) { h.useErr = boom },
	} {
		e := newHoldEnv(t, func(c *Config) {
			c.FailureMode = FailureModeAllow
		})
		if name == "use" {
			e.call(sent{})
			e.held.decide("apr-1", approvals.StatusApproved)
		}
		fail(e.held)
		r := e.call(sent{})
		if admitted(r) || r.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_ServiceUnavailable ||
			strings.Contains(r.GetDeniedResponse().GetBody(), boom.Error()) {
			t.Errorf("%s in allow mode: %+v, want 503 without the cause", name, r)
		}
	}

	// Even when the gateway policy store also fails in allow mode, a static
	// operatorEnforced requireApproval rule still runs checkApproval and fails closed.
	e := newHoldEnv(t, func(c *Config) {
		c.FailureMode = FailureModeAllow
		c.Policy = PolicySet{
			DefaultEffect: EffectAllow,
			Rules: []Rule{
				{
					ID:               "static-refunds",
					Effect:           EffectAllow,
					MCPTools:         []string{"refund:*"},
					RequireApproval:  true,
					Approval:         gatewaystore.ApprovalTerms{Approvers: []string{"dana@acme.example"}, Quorum: approvals.QuorumAnyOne, TTL: time.Hour},
					OperatorEnforced: true,
				},
			},
		}
	})
	e.store.mu.Lock()
	e.store.listErr = boom
	e.store.mu.Unlock()
	e.held.lookupErr = boom
	r := e.call(sent{})
	if admitted(r) || r.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_ServiceUnavailable {
		t.Fatalf("static requireApproval with both stores down in allow mode: %+v, want 503", r)
	}
}
