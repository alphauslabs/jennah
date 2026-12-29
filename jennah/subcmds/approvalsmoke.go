package subcmds

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/jennah/params"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/mailer"
	"github.com/alphauslabs/jennah/pkg/mailer/templates"
	"github.com/alphauslabs/jennah/pkg/redact"
	"github.com/alphauslabs/jennah/pkg/token"
	yaml "github.com/goccy/go-yaml"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

// ApprovalSmokeCmd exercises the HUMAN-APPROVAL path end to end against the live
// control-plane database resolved from --config: it creates a request, resolves the
// capability token the way the emailed link would, renders the notification,
// describes the request read-only, decides it, and then proves the decision is
// terminal, that a second decision is refused, and that the audit row carries what
// the approver was shown.
//
// It talks to the store layer directly — the same code the RPC handlers call — so
// it proves the real Spanner instance, the real indexes, and the real transactions
// work without needing a deployed server or an access token.
//
//	jennah approval-smoke --config /etc/jennah/config.yaml
//
// WHY THIS AND NOT JUST THE EMULATOR TESTS. The emulator settles most of the
// surface and is where the detailed cases live. Two things only a real instance can
// answer, and both are load-bearing here. First, whether the UNIQUE request-key
// index and the two NULL_FILTERED sweep indexes behave on real Spanner as they do
// on the emulator — the emulator has needed an explicit hint to answer a query from
// a NULL_FILTERED index at all, which is exactly the kind of divergence worth
// checking against the thing that will actually serve it. Second, whether token
// resolution's weak-then-confirm read works against genuine replicas: the emulator
// serves every read from one process, so it can prove the read PATTERN but never
// that a freshly created approval's link resolves across a real staleness window.
//
// It is destructive only within the throwaway enterprise slice it creates, and
// removes everything on the way out unless --keep.
func ApprovalSmokeCmd() *cobra.Command {
	var keep bool

	cmd := &cobra.Command{
		Use:   "approval-smoke",
		Short: "End-to-end human-approval smoke test against the live control plane from --config",
		Long: `Create an approval, resolve its capability token, render the notification,
describe it read-only, decide it, then prove the outcome is terminal, a second
decision is refused, and the audit record holds what the approver was shown.

Then ask a question: describe it by token, prove approving it and naming a choice
it never offered are both refused without spending the link, answer it, and read
the answer back from the approval the way a waiting caller receives it.

Then bind a gateway-held approval: resolve it by action digest, prove use is
refused before approval, approve it, prove use succeeds once with the matching
digest, and prove a second use is refused.

Talks to the store layer directly (same as the RPC handlers) against mainDB.
Run where ADC can reach the control-plane instance.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := context.Background()
			if params.Config == "" {
				return fmt.Errorf("--config is required")
			}
			b, err := os.ReadFile(params.Config)
			if err != nil {
				return fmt.Errorf("read config %q: %w", params.Config, err)
			}
			var cfg app.Config
			if err := yaml.Unmarshal(b, &cfg); err != nil {
				return fmt.Errorf("parse config: %w", err)
			}
			if cfg.MainDB() == "" {
				return fmt.Errorf("mainDB missing from config")
			}

			sc, err := spanner.NewClient(ctx, cfg.MainDB())
			if err != nil {
				return fmt.Errorf("control-plane client: %w", err)
			}
			defer sc.Close()

			sm := &approvalSmoke{ctx: ctx, sc: sc, cfg: cfg, keep: keep}
			sm.store = approvals.New(sc)
			// THE DEPLOYMENT'S OWN READ MODE, resolved exactly as run.go resolves it.
			// Without it the store keeps no staleness bound, every read is strong, and
			// the confirm-the-negative path this smoke exists partly to exercise never
			// executes — a green run that covered nothing.
			sm.store.SetReadMaxStaleness(cfg.ResolveCacheParams().ReadMaxStaleness)

			defer sm.cleanup()
			return sm.run()
		},
	}
	cmd.Flags().SortFlags = false
	cmd.Flags().BoolVar(&keep, "keep", false, "Leave the throwaway enterprise slice in place for inspection")
	return cmd
}

type approvalSmoke struct {
	ctx   context.Context
	sc    *spanner.Client
	cfg   app.Config
	store *approvals.Store
	keep  bool

	entID      string
	userID     string
	email      string
	approvalID string
	questionID string
	gatewayID  string
}

func (s *approvalSmoke) step(n int, format string, args ...any) {
	fmt.Printf("approval-smoke [%d] %s\n", n, fmt.Sprintf(format, args...))
}

// smokeFail wraps a step failure. Named distinctly because dp-smoke already owns
// `fail` in this package.
func smokeFail(what string, err error) error {
	return fmt.Errorf("approval-smoke: %s: %w", what, err)
}

func (s *approvalSmoke) run() error {
	s.entID = uuid.NewString()
	s.userID = "smoke-" + uuid.NewString()
	s.email = fmt.Sprintf("approver-%s@smoke.invalid", uuid.NewString()[:8])

	// A throwaway member, because approver addressing resolves against real
	// Memberships and Users rows. Using ".invalid" (RFC 2606) guarantees the address
	// can never route anywhere if a future change made this send for real.
	s.step(1, "seeding throwaway enterprise %s with member %s", s.entID, s.email)
	if _, err := s.sc.Apply(s.ctx, []*spanner.Mutation{
		spanner.InsertMap("Users", map[string]any{
			"UserId": s.userID, "PrimaryEmail": s.email, "EmailVerified": true,
			"CreatedAt": spanner.CommitTimestamp,
		}),
		spanner.InsertMap("Memberships", map[string]any{
			"UserId": s.userID, "EnterpriseId": s.entID, "Role": "member",
			"CreatedAt": spanner.CommitTimestamp,
		}),
	}); err != nil {
		return smokeFail("seed member", err)
	}

	// --- create ---
	requestKey := "smoke-" + uuid.NewString()
	in := approvals.CreateInput{
		EnterpriseID: s.entID,
		RequestKey:   requestKey,
		Title:        "approval-smoke: refund order 1234",
		Summary:      "Raised by `jennah approval-smoke`. Safe to ignore.",
		PayloadJSON:  `{"amount":4200,"currency":"USD"}`,
		Approvers:    []approvals.ApproverInput{{Email: s.email}},
		Quorum:       approvals.QuorumAnyOne,
		TTL:          time.Hour,
		OnExpire:     approvals.OnExpireDeny,
		// A key-authenticated creation, which is the normal case: an agent raises
		// the request and a human answers it.
		CreatedByKeyID:         "approval-smoke",
		AllowExternalApprovers: false,
	}
	res, err := s.store.Create(s.ctx, in)
	if err != nil {
		return smokeFail("create", err)
	}
	s.approvalID = res.Approval.ApprovalID
	if len(res.Tokens) != 1 {
		return smokeFail("create", fmt.Errorf("got %d token(s), want 1", len(res.Tokens)))
	}
	rawToken := res.Tokens[0].Raw
	if !strings.HasPrefix(rawToken, token.ApprovalTokenPrefix) {
		return smokeFail("create", fmt.Errorf("token does not carry the reserved prefix"))
	}
	s.step(2, "created approval %s (required=%d, expires=%s)",
		s.approvalID, res.Approval.RequiredApprovals, res.Approval.ExpiresAt.UTC().Format(time.RFC3339))

	// --- idempotency ---
	replay, err := s.store.Create(s.ctx, in)
	if err != nil {
		return smokeFail("replay create", err)
	}
	if !replay.AlreadyExisted || replay.Approval.ApprovalID != s.approvalID {
		return smokeFail("replay create", fmt.Errorf("replay produced %s (existed=%t), want the original",
			replay.Approval.ApprovalID, replay.AlreadyExisted))
	}
	if len(replay.Tokens) != 0 {
		return smokeFail("replay create", fmt.Errorf("replay minted %d token(s); it must mint none", len(replay.Tokens)))
	}
	changed := in
	changed.Title = "approval-smoke: a different question"
	if _, err := s.store.Create(s.ctx, changed); !errors.Is(err, approvals.ErrRequestKeyConflict) {
		return smokeFail("replay with changed content", fmt.Errorf("got %v, want ErrRequestKeyConflict", err))
	}
	s.step(3, "replay returned the original and minted nothing; changed content was refused")

	// --- render ---
	//
	// The real template, through the real seam, so a broken notification surfaces
	// here rather than in a customer's inbox. Captured rather than sent: a smoke
	// test must never put mail on the wire.
	capture := mailer.NewCapture()
	consoleURL := "https://console.invalid/approvals"
	if s.cfg.Mail != nil && s.cfg.Mail.ConsoleApprovalURL != "" {
		consoleURL = s.cfg.Mail.ConsoleApprovalURL
	}
	msg, err := templates.ApprovalRequest{
		EnterpriseName:    "approval-smoke",
		ApprovalID:        s.approvalID,
		Title:             res.Approval.Title,
		Summary:           res.Approval.Summary,
		Payload:           res.Approval.PayloadJSON,
		ApproverEmail:     s.email,
		ExpiresAt:         res.Approval.ExpiresAt,
		OnExpireDenies:    true,
		RequiredApprovals: 1,
		TotalApprovers:    1,
		ConsoleURL:        consoleURL,
		Token:             rawToken,
	}.Render(redact.None{})
	if err != nil {
		return smokeFail("render notification", err)
	}
	if err := capture.Send(s.ctx, msg); err != nil {
		return smokeFail("capture send", err)
	}
	// THE CENTRAL SECURITY PROPERTY: the token reaches the body only inside the URL
	// fragment. Anywhere else and it lands in an access log or a referrer header.
	link := consoleURL + "#t=" + rawToken
	if !strings.Contains(msg.Text, link) {
		return smokeFail("render notification", fmt.Errorf("the text body does not carry the fragment link"))
	}
	if strings.Contains(msg.Text, "?t="+rawToken) || strings.Contains(msg.HTML, "?t="+rawToken) {
		return smokeFail("render notification", fmt.Errorf("the token appears in a query string"))
	}
	s.step(4, "notification rendered (%dB text, %dB html); token is fragment-only", len(msg.Text), len(msg.HTML))

	// --- describe, repeatedly ---
	//
	// A mail scanner fetches every URL in a message. Describing must therefore be
	// free of side effects, and proving that means doing it more than once.
	for i := 0; i < 3; i++ {
		d, err := s.store.DescribeByToken(s.ctx, rawToken)
		if err != nil {
			return smokeFail("describe", err)
		}
		if !d.Decidable || d.Approver.Decided() {
			return smokeFail("describe", fmt.Errorf("read #%d reports decidable=%t decided=%t", i, d.Decidable, d.Approver.Decided()))
		}
		if d.EffectiveStatus != approvals.StatusPending {
			return smokeFail("describe", fmt.Errorf("read #%d reports status %s", i, d.EffectiveStatus))
		}
	}
	s.step(5, "described 3x by token: nothing spent, status unchanged")

	// --- token hygiene ---
	//
	// No read path may return a token value. The stored form is a hash, so a leak
	// here would mean a bug in a projection rather than in storage — which is
	// exactly the kind of thing that survives a code review and not a grep.
	got, err := s.store.Get(s.ctx, s.entID, s.approvalID)
	if err != nil {
		return smokeFail("get", err)
	}
	if strings.Contains(fmt.Sprintf("%+v", got), rawToken) {
		return smokeFail("token hygiene", fmt.Errorf("a read response carries the raw token"))
	}
	s.step(6, "read response carries no token value")

	// --- decide ---
	dec, err := s.store.Decide(s.ctx, approvals.DecideInput{
		RawToken:   rawToken,
		Decision:   approvals.DecisionApprove,
		Comment:    "approved by approval-smoke",
		SeenDigest: "smoke-digest",
		SourceIP:   "203.0.113.7",
		UserAgent:  "jennah-approval-smoke",
	})
	if err != nil {
		return smokeFail("decide", err)
	}
	if dec.Status != approvals.StatusApproved || !dec.Terminal {
		return smokeFail("decide", fmt.Errorf("status=%s terminal=%t, want APPROVED true", dec.Status, dec.Terminal))
	}
	s.step(7, "decided: %s", dec.Status)

	// --- immutability ---
	//
	// Both directions: a repeat of the SAME answer and an opposing one. The first is
	// the one a naive implementation gets wrong, because "it already says approved"
	// looks like success.
	if _, err := s.store.Decide(s.ctx, approvals.DecideInput{
		RawToken: rawToken, Decision: approvals.DecisionApprove,
	}); !errors.Is(err, approvals.ErrAlreadyDecided) {
		return smokeFail("repeat decide", fmt.Errorf("got %v, want ErrAlreadyDecided", err))
	}
	if _, err := s.store.Decide(s.ctx, approvals.DecideInput{
		RawToken: rawToken, Decision: approvals.DecisionReject,
	}); !errors.Is(err, approvals.ErrAlreadyDecided) {
		return smokeFail("late flip", fmt.Errorf("got %v, want ErrAlreadyDecided", err))
	}
	s.step(8, "second and opposing decisions refused as already-decided")

	// --- audit ---
	after, err := s.store.Get(s.ctx, s.entID, s.approvalID)
	if err != nil {
		return smokeFail("get after decide", err)
	}
	if after.EffectiveStatus != approvals.StatusApproved {
		return smokeFail("audit", fmt.Errorf("status is %s after the decision", after.EffectiveStatus))
	}
	if len(after.Decisions) != 1 {
		return smokeFail("audit", fmt.Errorf("%d decision row(s), want exactly 1", len(after.Decisions)))
	}
	d := after.Decisions[0]
	switch {
	case !d.ViaToken:
		return smokeFail("audit", fmt.Errorf("row does not record the token origin"))
	case d.SeenDigest != "smoke-digest":
		return smokeFail("audit", fmt.Errorf("row lost the rendered digest"))
	case d.SourceIP != "203.0.113.7" || d.UserAgent != "jennah-approval-smoke":
		return smokeFail("audit", fmt.Errorf("row lost the submission origin: ip=%q ua=%q", d.SourceIP, d.UserAgent))
	case d.DecidedAt.IsZero():
		return smokeFail("audit", fmt.Errorf("row has no decision timestamp"))
	}
	s.step(9, "audit row: approver=%s via_token=%t digest=%s at=%s",
		d.ApproverID, d.ViaToken, d.SeenDigest, d.DecidedAt.UTC().Format(time.RFC3339))

	// --- steady state ---
	//
	// A terminal approval owes the sweeps nothing. If it does, both NULL_FILTERED
	// indexes grow forever and the sweep gets slower for the life of the deployment
	// — a regression that would never announce itself.
	claims, err := s.store.ClaimDeliveries(s.ctx, 10)
	if err != nil {
		return smokeFail("claim deliveries", err)
	}
	for _, c := range claims {
		if c.ApprovalID == s.approvalID {
			return smokeFail("steady state", fmt.Errorf("a decided approval is still owed a message"))
		}
	}
	if err := s.assertNoWorkOwed(); err != nil {
		return err
	}
	s.step(10, "decided approval owes no delivery and no expiry materialization")

	if err := s.runQuestion(); err != nil {
		return err
	}
	if err := s.runGateway(); err != nil {
		return err
	}

	fmt.Printf("approval-smoke: PASS (enterprise=%s approval=%s question=%s gateway=%s)\n", s.entID, s.approvalID, s.questionID, s.gatewayID)
	return nil
}

// runQuestion is the question path (add-approval-questions): the stored kind and
// rule, the describe a decision page renders from, the refusals that must leave
// the link spendable, the answer, and the answer on the approval a waiting caller
// reads. WaitApproval returns exactly what Get returns, so Get is the read here.
func (s *approvalSmoke) runQuestion() error {
	in := approvals.CreateInput{
		EnterpriseID: s.entID,
		RequestKey:   "smoke-q-" + uuid.NewString(),
		Kind:         approvals.KindQuestion,
		Question: &approvals.Question{
			Choices: []approvals.Choice{
				{ID: "canary", Label: "Canary first", Description: "5% of traffic for an hour"},
				{ID: "all", Label: "All at once"},
			},
			AllowFreeText: true,
		},
		Title:                  "approval-smoke: which rollout plan?",
		Summary:                "Asked by `jennah approval-smoke`. Safe to ignore.",
		Approvers:              []approvals.ApproverInput{{Email: s.email}},
		TTL:                    time.Hour,
		CreatedByKeyID:         "approval-smoke",
		AllowExternalApprovers: false,
	}
	res, err := s.store.Create(s.ctx, in)
	if err != nil {
		return smokeFail("ask", err)
	}
	s.questionID = res.Approval.ApprovalID
	if len(res.Tokens) != 1 {
		return smokeFail("ask", fmt.Errorf("got %d token(s), want 1", len(res.Tokens)))
	}
	rawToken := res.Tokens[0].Raw
	got, err := s.store.Get(s.ctx, s.entID, s.questionID)
	if err != nil {
		return smokeFail("ask read-back", err)
	}
	q := got.Approval
	if q.Kind != approvals.KindQuestion || q.Quorum != approvals.QuorumFirstAnswer ||
		q.OnExpire != approvals.OnExpireExpire || q.RequiredApprovals != 1 {
		return smokeFail("ask read-back", fmt.Errorf("stored kind=%s quorum=%s on_expire=%s required=%d",
			q.Kind, q.Quorum, q.OnExpire, q.RequiredApprovals))
	}
	if q.Question == nil || len(q.Question.Choices) != 2 || q.Question.Choices[0].ID != "canary" {
		return smokeFail("ask read-back", fmt.Errorf("question read back as %+v", q.Question))
	}
	s.step(11, "asked question %s (rule=%s on_expire=%s, %d choices)",
		s.questionID, q.Quorum, q.OnExpire, len(q.Question.Choices))

	d, err := s.store.DescribeByToken(s.ctx, rawToken)
	if err != nil {
		return smokeFail("describe question", err)
	}
	if d.Approval.Kind != approvals.KindQuestion || d.Approval.Question == nil || !d.Decidable {
		return smokeFail("describe question", fmt.Errorf("kind=%s question=%v decidable=%t",
			d.Approval.Kind, d.Approval.Question, d.Decidable))
	}
	s.step(12, "described by token: kind=%s, choices shown, decidable", d.Approval.Kind)

	// Neither refusal may spend the link: the person must still be able to answer.
	if _, err := s.store.Decide(s.ctx, approvals.DecideInput{RawToken: rawToken, Decision: approvals.DecisionApprove}); !errors.Is(err, approvals.ErrInvalidRequest) {
		return smokeFail("approve a question", fmt.Errorf("got %v, want a refusal", err))
	}
	if _, err := s.store.Decide(s.ctx, approvals.DecideInput{
		RawToken: rawToken, Decision: approvals.DecisionAnswer,
		Answer: &approvals.Answer{ChoiceIDs: []string{"nope"}},
	}); !errors.Is(err, approvals.ErrInvalidRequest) {
		return smokeFail("unoffered choice", fmt.Errorf("got %v, want a refusal", err))
	}
	if d, err := s.store.DescribeByToken(s.ctx, rawToken); err != nil || !d.Decidable || d.Approver.Decided() {
		return smokeFail("after refusals", fmt.Errorf("link no longer usable (err=%v)", err))
	}
	s.step(13, "approve and an unoffered choice refused; the link is still usable")

	dec, err := s.store.Decide(s.ctx, approvals.DecideInput{
		RawToken: rawToken, Decision: approvals.DecisionAnswer,
		Answer:     &approvals.Answer{ChoiceIDs: []string{"canary"}, Text: "smoke answer"},
		SeenDigest: "smoke-q-digest",
	})
	if err != nil {
		return smokeFail("answer", err)
	}
	if dec.Status != approvals.StatusAnswered || !dec.Terminal {
		return smokeFail("answer", fmt.Errorf("status=%s terminal=%t, want ANSWERED true", dec.Status, dec.Terminal))
	}
	s.step(14, "answered: %s", dec.Status)

	if _, err := s.store.Decide(s.ctx, approvals.DecideInput{RawToken: rawToken, Decision: approvals.DecisionReject}); !errors.Is(err, approvals.ErrAlreadyDecided) {
		return smokeFail("decline after answer", fmt.Errorf("got %v, want ErrAlreadyDecided", err))
	}
	s.step(15, "a later decline is refused as already-decided")

	after, err := s.store.Get(s.ctx, s.entID, s.questionID)
	if err != nil {
		return smokeFail("read answer", err)
	}
	ans := after.Approval.Answer
	switch {
	case after.EffectiveStatus != approvals.StatusAnswered:
		return smokeFail("read answer", fmt.Errorf("status is %s", after.EffectiveStatus))
	case ans == nil:
		return smokeFail("read answer", fmt.Errorf("the approval carries no answer"))
	case strings.Join(ans.ChoiceIDs, ",") != "canary" || strings.Join(ans.ChoiceLabels, ",") != "Canary first":
		return smokeFail("read answer", fmt.Errorf("answer choices %v / %v", ans.ChoiceIDs, ans.ChoiceLabels))
	case ans.Text != "smoke answer" || ans.ApproverID == "" || ans.AnsweredAt.IsZero():
		return smokeFail("read answer", fmt.Errorf("answer %+v", ans))
	case len(after.Decisions) != 1 || after.Decisions[0].Answer == nil || after.Decisions[0].SeenDigest != "smoke-q-digest":
		return smokeFail("read answer", fmt.Errorf("decision rows %+v", after.Decisions))
	}
	s.step(16, "read back: %s (%s) %q, by %s", ans.ChoiceLabels[0], ans.ChoiceIDs[0], ans.Text, ans.ApproverID)

	if err := s.assertNoWorkOwedFor(s.questionID); err != nil {
		return err
	}
	s.step(17, "answered question owes no delivery and no expiry materialization")
	return nil
}

// runGateway exercises gateway-approval binding: creating with the reserved
// prefix and digest, lookup by action digest, refusal before approval, wrong
// digest refusal, single-use admission, and steady-state sweep markers.
func (s *approvalSmoke) runGateway() error {
	sum := sha256.Sum256([]byte("approval-smoke:" + s.entID))
	digest := hex.EncodeToString(sum[:])
	otherSum := sha256.Sum256([]byte("approval-smoke-other:" + s.entID))
	otherDigest := hex.EncodeToString(otherSum[:])

	in := approvals.CreateInput{
		EnterpriseID:           s.entID,
		RequestKey:             approvals.GatewayRequestKeyPrefix + "smoke-" + uuid.NewString(),
		GatewayActionDigest:    digest,
		Title:                  "approval-smoke: authorize gateway tool call",
		Summary:                "Raised by `jennah approval-smoke`. Safe to ignore.",
		Approvers:              []approvals.ApproverInput{{Email: s.email}},
		Quorum:                 approvals.QuorumAnyOne,
		OnExpire:               approvals.OnExpireExpire,
		TTL:                    time.Hour,
		CreatedByKeyID:         "approval-smoke",
		AllowExternalApprovers: false,
	}
	res, err := s.store.Create(s.ctx, in)
	if err != nil {
		return smokeFail("gateway create", err)
	}
	s.gatewayID = res.Approval.ApprovalID
	if !res.Approval.FromGateway() {
		return smokeFail("gateway create", fmt.Errorf("approval %s does not report FromGateway()=true", s.gatewayID))
	}
	if len(res.Tokens) != 1 {
		return smokeFail("gateway create", fmt.Errorf("got %d token(s), want 1", len(res.Tokens)))
	}
	latest, err := s.store.LatestByGatewayAction(s.ctx, s.entID, digest)
	if err != nil {
		return smokeFail("gateway latest (pending)", err)
	}
	if latest == nil || latest.ApprovalID != s.gatewayID || !latest.UsedAt.IsZero() || latest.Status != approvals.StatusPending {
		return smokeFail("gateway latest (pending)", fmt.Errorf("got %+v, want pending unused %s", latest, s.gatewayID))
	}
	if err := s.store.UseGatewayApproval(s.ctx, s.entID, s.gatewayID, digest); !errors.Is(err, approvals.ErrNotApproved) {
		return smokeFail("gateway use before approve", fmt.Errorf("got %v, want ErrNotApproved", err))
	}
	s.step(18, "created gateway approval %s (pending, unused, use refused before approval)", s.gatewayID)

	if _, err := s.store.Decide(s.ctx, approvals.DecideInput{
		RawToken: res.Tokens[0].Raw,
		Decision: approvals.DecisionApprove,
		Comment:  "approved by approval-smoke",
	}); err != nil {
		return smokeFail("gateway decide", err)
	}
	if err := s.store.UseGatewayApproval(s.ctx, s.entID, s.gatewayID, otherDigest); !errors.Is(err, approvals.ErrNotFound) {
		return smokeFail("gateway use wrong digest", fmt.Errorf("got %v, want ErrNotFound", err))
	}
	if err := s.store.UseGatewayApproval(s.ctx, s.entID, s.gatewayID, digest); err != nil {
		return smokeFail("gateway use", err)
	}
	if err := s.store.UseGatewayApproval(s.ctx, s.entID, s.gatewayID, digest); !errors.Is(err, approvals.ErrAlreadyUsed) {
		return smokeFail("gateway second use", fmt.Errorf("got %v, want ErrAlreadyUsed", err))
	}
	after, err := s.store.LatestByGatewayAction(s.ctx, s.entID, digest)
	if err != nil {
		return smokeFail("gateway latest (used)", err)
	}
	if after == nil || after.UsedAt.IsZero() || after.Status != approvals.StatusApproved {
		return smokeFail("gateway latest (used)", fmt.Errorf("got %+v, want approved and used", after))
	}
	s.step(19, "gateway approval admitted once, wrong digest and reuse refused, used_at=%s",
		after.UsedAt.UTC().Format(time.RFC3339))

	if err := s.assertNoWorkOwedFor(s.gatewayID); err != nil {
		return err
	}
	s.step(20, "used gateway approval owes no delivery and no expiry materialization")
	return nil
}

// assertNoWorkOwed checks that this smoke's own approval has cleared both sweep
// markers. Scoped to this approval rather than the whole table, because a real
// deployment legitimately has other work in flight.
func (s *approvalSmoke) assertNoWorkOwed() error {
	return s.assertNoWorkOwedFor(s.approvalID)
}

func (s *approvalSmoke) assertNoWorkOwedFor(approvalID string) error {
	txn := s.sc.Single()
	defer txn.Close()
	iter := txn.Query(s.ctx, spanner.Statement{
		SQL: `SELECT
		        (SELECT COUNT(*) FROM Approvals
		          WHERE EnterpriseId = @ent AND ApprovalId = @id AND ExpirySweepAt IS NOT NULL),
		        (SELECT COUNT(*) FROM ApprovalApprovers
		          WHERE EnterpriseId = @ent AND ApprovalId = @id AND DeliverAfter IS NOT NULL)`,
		Params: map[string]any{"ent": s.entID, "id": approvalID},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		return smokeFail("steady state probe", err)
	}
	var expiry, delivery int64
	if err := row.Columns(&expiry, &delivery); err != nil {
		return smokeFail("steady state probe", err)
	}
	if expiry != 0 || delivery != 0 {
		return smokeFail("steady state", fmt.Errorf("markers still set: expiry=%d delivery=%d", expiry, delivery))
	}
	return nil
}

// cleanup removes the throwaway slice. Best-effort and never fatal: a smoke run
// that passed but could not tidy up should say so, not report failure.
func (s *approvalSmoke) cleanup() {
	if s.keep {
		fmt.Printf("approval-smoke: --keep set; leaving enterprise=%s approval=%s question=%s gateway=%s in place\n", s.entID, s.approvalID, s.questionID, s.gatewayID)
		return
	}
	if s.entID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var ms []*spanner.Mutation
	// ApprovalTokens is un-interleaved, so it does not cascade with the approval:
	// delete its rows by hand, or the smoke leaves live token pointers behind.
	for _, approvalID := range []string{s.approvalID, s.questionID, s.gatewayID} {
		if approvalID == "" {
			continue
		}
		txn := s.sc.Single()
		iter := txn.Query(ctx, spanner.Statement{
			SQL:    `SELECT TokenHash FROM ApprovalTokens WHERE EnterpriseId = @ent AND ApprovalId = @id`,
			Params: map[string]any{"ent": s.entID, "id": approvalID},
		})
		for {
			row, err := iter.Next()
			if err != nil {
				break
			}
			var h string
			if err := row.Columns(&h); err == nil {
				ms = append(ms, spanner.Delete("ApprovalTokens", spanner.Key{h}))
			}
		}
		iter.Stop()
		txn.Close()
		// Deleting the parent cascades to the interleaved approver and decision rows.
		ms = append(ms, spanner.Delete("Approvals", spanner.Key{s.entID, approvalID}))
	}
	ms = append(ms,
		spanner.Delete("Memberships", spanner.Key{s.userID, s.entID}),
		spanner.Delete("Users", spanner.Key{s.userID}),
	)
	if _, err := s.sc.Apply(ctx, ms); err != nil {
		fmt.Printf("approval-smoke: cleanup failed (enterprise=%s): %v\n", s.entID, err)
		return
	}
	fmt.Printf("approval-smoke: cleaned up enterprise=%s\n", s.entID)
}
