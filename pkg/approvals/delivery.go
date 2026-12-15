package approvals

import (
	"context"
	"fmt"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/golang/glog"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

// Delivery retry policy. Attempts are bounded because a bad address retried
// forever is how a sending domain's reputation dies; the backoff is exponential
// because the transient failure this exists for is provider throttling.
const (
	MaxDeliveryAttempts = 6
	deliveryBackoffBase = 30 * time.Second
	deliveryBackoffMax  = 4 * time.Hour
)

// deliveryClaimHold is how long a claim keeps a row from every other sender
// (fix-delivery-double-send). It must exceed the longest time a claimed attempt can
// take, which is the service's send budget (2 minutes) plus the outcome write plus
// clock skew between nodes: DeliverAfter is written from one node's clock and
// compared with another's. Holding for the retry backoff instead (30 seconds on a
// first attempt) let a second sweeper send a row a slow batch had not reached yet.
const deliveryClaimHold = 5 * time.Minute

// claimUntil is the DeliverAfter a claim made at now writes. It is truncated to
// what a Spanner TIMESTAMP keeps, so ReleaseClaims can compare it with the stored
// value exactly.
func claimUntil(now time.Time) time.Time {
	return now.Add(deliveryClaimHold).Truncate(time.Microsecond)
}

// backoffFor returns the delay before attempt n+1 (n = attempts already made).
func backoffFor(attempts int64) time.Duration {
	d := deliveryBackoffBase
	for i := int64(0); i < attempts && d < deliveryBackoffMax; i++ {
		d *= 2
	}
	if d > deliveryBackoffMax {
		d = deliveryBackoffMax
	}
	return d
}

// Delivery is one message the platform owes an approver, with everything needed to
// render it. The RawToken is minted by the claim that produced this item — see
// ClaimDeliveries.
type Delivery struct {
	EnterpriseID string
	ApprovalID   string
	ApproverID   string
	Email        string
	Attempts     int64

	// RawToken is a freshly minted capability token for this approver, empty when
	// the approval requires an authenticated decider (no token is ever issued) .
	RawToken string

	// ClaimedUntil is the DeliverAfter the claim wrote. While the row still holds
	// it, the claim is this sender's; ReleaseClaims checks it before giving the row
	// back.
	ClaimedUntil time.Time

	Approval *Approval
}

// ClaimDeliveries takes up to limit messages that are owed, mints a fresh token for
// each, and hands them back for sending.
//
// WHY IT MINTS RATHER THAN READS. The raw token is not recoverable — only its hash
// is stored — so a sweep on a node that never held the original cannot re-render
// the link. Each claim therefore issues an ADDITIONAL token (see mintToken). Any
// token already in a mailbox stays usable; the approver's single decision is
// enforced on their row, not on a token count.
//
// THE CLAIM IS A WRITE TO THE WORK MARKER. Each claimed row has its DeliverAfter
// pushed forward by deliveryClaimHold and its attempt count incremented in the
// claiming transaction, so a second sweeper running concurrently on another node
// sees the row as not-yet-due and skips it for as long as this attempt can take.
// There is no lock to leak: if this process dies before sending, the row simply
// comes due again when the hold ends. The attempt's outcome, not the claim,
// schedules a retry (MarkFailed), or gives back a claim never attempted
// (ReleaseClaims).
//
// It also drops obligations whose approval is no longer pending — cancelled,
// decided, or expired — by clearing the marker without sending. That is one rule
// covering every terminal route, rather than each terminal path remembering to
// clean up after itself.
func (s *Store) ClaimDeliveries(ctx context.Context, limit int) ([]*Delivery, error) {
	if limit <= 0 {
		limit = 50
	}
	now := s.clock()

	var out []*Delivery
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		out = nil

		// The sweep index is NULL_FILTERED on DeliverAfter, so this scans only
		// outstanding work — at steady state, nothing. It is deliberately
		// CROSS-ENTERPRISE: "what mail is owed" is not a per-tenant question, and the
		// row it finds names its own enterprise.
		//
		// The second hint is emulator-only and is IGNORED BY PRODUCTION SPANNER. The
		// emulator refuses to answer a query from a NULL_FILTERED index unless told
		// the filtered-out NULLs cannot matter. Here they provably cannot: the
		// predicate is `DeliverAfter <= @now`, which is never true of a NULL, so the
		// rows the index omits are exactly the rows the query excludes.
		iter := txn.Query(ctx, spanner.Statement{
			SQL: `SELECT EnterpriseId, ApprovalId, ApproverId, Email, DeliveryAttempts
			      FROM ApprovalApprovers@{FORCE_INDEX=ApproversPendingDelivery,spanner_emulator.disable_query_null_filtered_index_check=true}
			      WHERE DeliverAfter <= @now AND TokenSpentAt IS NULL
			      ORDER BY DeliverAfter
			      LIMIT @lim`,
			Params: map[string]any{"now": now, "lim": int64(limit)},
		})
		var err error
		out, err = claimRows(ctx, txn, iter, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(out) > 0 {
		glog.Infof("[spanner] Approvals.ClaimDeliveries claimed=%d", len(out))
	}
	return out, nil
}

// ClaimApproval is ClaimDeliveries scoped to one approval and the given approvers:
// the claim a resend makes for the rows it just re-armed (fix-resend-claim-scope).
//
// It is NOT the sweep's question. The sweep's claim takes the platform's oldest due
// rows, so a resend using it sent whatever older mail was owed (another enterprise's,
// another approval's, an approver the resend did not name) in place of the approval a
// human asked to resend.
//
// It still requires the row to be due. A sweep that claimed a re-armed row between
// the re-arm and this call has already pushed its DeliverAfter forward by the claim
// hold, so the row is skipped here and the approver is not sent a second message.
func (s *Store) ClaimApproval(ctx context.Context, enterpriseID, approvalID string, approverIDs []string) ([]*Delivery, error) {
	if len(approverIDs) == 0 {
		return nil, nil
	}
	now := s.clock()

	var out []*Delivery
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		out = nil
		// A primary-key prefix read on (EnterpriseId, ApprovalId, ApproverId).
		iter := txn.Query(ctx, spanner.Statement{
			SQL: `SELECT EnterpriseId, ApprovalId, ApproverId, Email, DeliveryAttempts
			      FROM ApprovalApprovers
			      WHERE EnterpriseId = @e AND ApprovalId = @a AND ApproverId IN UNNEST(@ids)
			        AND DeliverAfter <= @now AND TokenSpentAt IS NULL`,
			Params: map[string]any{"e": enterpriseID, "a": approvalID, "ids": approverIDs, "now": now},
		})
		var err error
		out, err = claimRows(ctx, txn, iter, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	glog.Infof("[spanner] Approvals.ClaimApproval ent=%s id=%s claimed=%d", enterpriseID, approvalID, len(out))
	return out, nil
}

// claimRows is the per-row claim shared by ClaimDeliveries and ClaimApproval, which
// differ only in which rows they select. iter yields (EnterpriseId, ApprovalId,
// ApproverId, Email, DeliveryAttempts) for rows already known to be due; it is
// stopped here.
func claimRows(ctx context.Context, txn *spanner.ReadWriteTransaction, iter *spanner.RowIterator, now time.Time) ([]*Delivery, error) {
	defer iter.Stop()

	type claim struct {
		entID, approvalID, approverID, email string
		attempts                             int64
	}
	var claims []claim
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, err
		}
		var c claim
		if err := row.Columns(&c.entID, &c.approvalID, &c.approverID, &c.email, &c.attempts); err != nil {
			return nil, err
		}
		claims = append(claims, c)
	}

	var out []*Delivery
	var ms []*spanner.Mutation
	for _, c := range claims {
		a, err := readApproval(ctx, txn, c.entID, c.approvalID)
		if err != nil {
			return nil, err
		}
		// No longer worth sending: cancelled, decided, or past its deadline.
		// Clearing the marker is the whole cleanup: the row leaves the sweep
		// index and the obligation is discharged without a message.
		if a == nil || a.EffectiveStatus(now) != StatusPending {
			ms = append(ms, spanner.UpdateMap("ApprovalApprovers", map[string]any{
				"EnterpriseId": c.entID,
				"ApprovalId":   c.approvalID,
				"ApproverId":   c.approverID,
				"DeliverAfter": spanner.NullTime{},
			}))
			continue
		}

		d := &Delivery{
			EnterpriseID: c.entID,
			ApprovalID:   c.approvalID,
			ApproverID:   c.approverID,
			Email:        c.email,
			Attempts:     c.attempts,
			ClaimedUntil: claimUntil(now),
			Approval:     a,
		}
		if !a.RequireAuthenticatedDecider {
			raw, mut, err := mintToken(c.entID, c.approvalID, c.approverID, a.ExpiresAt)
			if err != nil {
				return nil, err
			}
			d.RawToken = raw
			ms = append(ms, mut)
		}

		// Hold the row for the claim and count the attempt in the SAME write that
		// claims it. A concurrent sweeper now sees it as not due until the hold
		// ends; the attempt's outcome then sets what comes next.
		ms = append(ms, spanner.UpdateMap("ApprovalApprovers", map[string]any{
			"EnterpriseId":     c.entID,
			"ApprovalId":       c.approvalID,
			"ApproverId":       c.approverID,
			"DeliveryAttempts": c.attempts + 1,
			"LastAttemptAt":    now,
			"DeliverAfter":     d.ClaimedUntil,
		}), sendRow(c.entID, c.approvalID, c.approverID, c.attempts+1))
		out = append(out, d)
	}
	if len(ms) == 0 {
		return out, nil
	}
	return out, txn.BufferWrite(ms)
}

// MarkDelivered records that a provider accepted the message, discharging the
// obligation.
//
// Clearing DeliverAfter is what removes the row from the sweep index, which is why
// the index is empty at steady state. It is a conditional write only in the sense
// that it names a specific row — two nodes marking the same delivery delivered is
// idempotent, and that is the right behaviour for a retry that succeeded twice.
func (s *Store) MarkDelivered(ctx context.Context, enterpriseID, approvalID, approverID string) error {
	_, err := s.sc.Apply(ctx, []*spanner.Mutation{
		spanner.UpdateMap("ApprovalApprovers", map[string]any{
			"EnterpriseId":      enterpriseID,
			"ApprovalId":        approvalID,
			"ApproverId":        approverID,
			"DeliveryState":     DeliveryDelivered,
			"LastDeliveryError": spanner.NullString{},
			"DeliverAfter":      spanner.NullTime{},
		}),
	})
	return err
}

// DeliveryFailure says why an attempt failed, in the terms the stored reason is
// chosen by. The caller classifies; MarkFailed picks the text.
type DeliveryFailure int

const (
	// FailureRender: the message could not be built. A platform defect that a
	// resend cannot fix.
	FailureRender DeliveryFailure = iota
	// FailureRecipient: the provider permanently refused the destination address.
	FailureRecipient
	// FailurePlatform: the provider permanently refused the platform's own
	// sending (its identity, its account, a resource it named).
	FailurePlatform
	// FailureTransient: the same message might succeed later; the sweep retries
	// it until MaxDeliveryAttempts.
	FailureTransient
	// FailureUnconfigured: outbound email is not configured on this deployment.
	// Approvers can still review and decide the request in the console.
	FailureUnconfigured
)

// deliveryReason is the stored, reader-facing text for a failure. It is served
// to anyone who can read the approval, so it names no provider, no config key
// and no internal operation (fix-approval-delivery-error-text); the raw error
// goes to the log in MarkFailed.
func deliveryReason(kind DeliveryFailure, terminal bool) string {
	switch kind {
	case FailureRender:
		return "The approval email could not be prepared because of a problem on the platform's side. Contact support; resending will not help until it is fixed."
	case FailureRecipient:
		return "The mail provider did not accept this address. Check the address, or name a different approver."
	case FailurePlatform:
		return "The platform could not send email because of a problem on its side. Contact support."
	case FailureUnconfigured:
		return "Outbound email is not configured on this deployment. Approvers can still review and decide this request in the console."
	}
	if terminal {
		return fmt.Sprintf("Email delivery kept failing temporarily and was stopped after %d attempts. Resend to try again.", MaxDeliveryAttempts)
	}
	return "Email delivery failed temporarily and will be retried automatically."
}

// MarkFailed records a failed attempt.
//
// kind decides whether the obligation stays owed. A transient failure leaves the
// row PENDING and schedules the retry: DeliverAfter becomes now plus the backoff
// for attempts, the count before this attempt (0 for the inline attempt at
// creation). Any other kind, or exhausting the attempt bound, ends it terminally
// as FAILED with a reason RETAINED and the marker cleared.
//
// A row already DELIVERED is left as it is (fix-delivery-double-send). A provider
// accepting a message is a fact, and a failure reported afterwards by another
// attempt at the same obligation must not tell a reader the approver was never
// reached, nor arm a retry of a message they already have.
//
// The retained reason is the point of the whole delivery-state feature: someone
// looking at a stalled approval needs to see that the address was refused, not
// an approver who merely appears not to have answered. It is the reader-facing
// text for kind, never cause itself; cause is logged here, at Warning, which is
// the one place the provider's detail is kept.
func (s *Store) MarkFailed(ctx context.Context, enterpriseID, approvalID, approverID string, attempts int64, kind DeliveryFailure, cause error) error {
	transient := kind == FailureTransient
	terminal := !transient || attempts+1 >= MaxDeliveryAttempts
	now := s.clock()

	row := map[string]any{
		"EnterpriseId":      enterpriseID,
		"ApprovalId":        approvalID,
		"ApproverId":        approverID,
		"LastDeliveryError": deliveryReason(kind, terminal),
	}
	if terminal {
		row["DeliveryState"] = DeliveryFailed
		// No further attempt without an explicit resend, which re-arms the marker.
		row["DeliverAfter"] = spanner.NullTime{}
	} else {
		row["DeliverAfter"] = now.Add(backoffFor(attempts))
	}
	glog.Warningf("[spanner] Approvals.MarkFailed ent=%s id=%s approver=%s attempts=%d kind=%d terminal=%t: %v",
		enterpriseID, approvalID, approverID, attempts+1, kind, terminal, cause)

	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		r, err := txn.ReadRow(ctx, "ApprovalApprovers", spanner.Key{enterpriseID, approvalID, approverID}, []string{"DeliveryState"})
		if err != nil {
			return err
		}
		var state spanner.NullString
		if err := r.Columns(&state); err != nil {
			return err
		}
		if state.Valid && state.StringVal == DeliveryDelivered {
			glog.Infof("[spanner] Approvals.MarkFailed ent=%s id=%s approver=%s: already DELIVERED, failure not recorded",
				enterpriseID, approvalID, approverID)
			return nil
		}
		return txn.BufferWrite([]*spanner.Mutation{spanner.UpdateMap("ApprovalApprovers", row)})
	})
	return err
}

// ReleaseClaims gives back claims this sender did not attempt, making each row due
// now so the next pass sends it instead of waiting out the hold
// (fix-delivery-double-send). It returns how many rows it released.
//
// A row is released only while it still holds this claim (DeliverAfter equal to
// the claim's ClaimedUntil). Anything else means the row has moved on (delivered,
// failed, discharged, or claimed again by another sender after this hold ended),
// and releasing it would undo someone else's state.
//
// The claim's attempt count and its ApprovalSends row are kept: the send row is
// keyed by its commit timestamp, which the claim does not return, and the case is
// rare (a batch that outran its send budget). A row released again and again
// reaches the attempt bound and fails terminally with the usual reason.
func (s *Store) ReleaseClaims(ctx context.Context, claims []*Delivery) (int, error) {
	if len(claims) == 0 {
		return 0, nil
	}
	now := s.clock()

	var n int
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		n = 0
		var ms []*spanner.Mutation
		for _, d := range claims {
			r, err := txn.ReadRow(ctx, "ApprovalApprovers", spanner.Key{d.EnterpriseID, d.ApprovalID, d.ApproverID}, []string{"DeliverAfter"})
			if spanner.ErrCode(err) == codes.NotFound {
				continue
			}
			if err != nil {
				return err
			}
			var after spanner.NullTime
			if err := r.Columns(&after); err != nil {
				return err
			}
			if !after.Valid || !after.Time.Equal(d.ClaimedUntil) {
				continue
			}
			ms = append(ms, spanner.UpdateMap("ApprovalApprovers", map[string]any{
				"EnterpriseId": d.EnterpriseID,
				"ApprovalId":   d.ApprovalID,
				"ApproverId":   d.ApproverID,
				"DeliverAfter": now,
			}))
			n++
		}
		if len(ms) == 0 {
			return nil
		}
		return txn.BufferWrite(ms)
	})
	if err != nil {
		return 0, err
	}
	glog.Infof("[spanner] Approvals.ReleaseClaims claims=%d released=%d", len(claims), n)
	return n, nil
}

// Resend re-arms delivery for the approvers of a still-pending approval, returning
// the rows to send.
//
// approverID narrows it to one approver; empty re-arms every approver who has not
// decided — including one whose delivery terminally FAILED, because a resend is the
// explicit operator act that says "try again anyway".
//
// It does NOT reset the attempt history: the count and the last error are what an
// operator uses to see that this address has been failing, and a resend that wiped
// them would hide the problem it was called to work around.
//
// The tokens come back through ClaimApproval, which mints them, so a resend
// invalidates nothing. The copy already in the approver's mailbox keeps working,
// and whichever copy they act on first spends their one decision.
func (s *Store) Resend(ctx context.Context, enterpriseID, approvalID, approverID string) ([]*Approver, error) {
	now := s.clock()
	var out []*Approver
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		out = nil

		a, err := readApproval(ctx, txn, enterpriseID, approvalID)
		if err != nil {
			return err
		}
		if a == nil {
			return ErrNotFound
		}
		if a.EffectiveStatus(now) != StatusPending {
			// Re-sending a link for a decided or expired approval would mail
			// somebody an invitation to act on something already settled.
			return ErrNotPending
		}

		approvers, err := readApprovers(ctx, txn, enterpriseID, approvalID)
		if err != nil {
			return err
		}
		var ms []*spanner.Mutation
		for _, ap := range approvers {
			if approverID != "" && ap.ApproverID != approverID {
				continue
			}
			if ap.Decided() {
				// Nothing to ask someone who has already answered.
				continue
			}
			ms = append(ms, spanner.UpdateMap("ApprovalApprovers", map[string]any{
				"EnterpriseId": enterpriseID,
				"ApprovalId":   approvalID,
				"ApproverId":   ap.ApproverID,
				// Due immediately. The attempt count and last error are left alone
				// on purpose.
				"DeliverAfter":  now,
				"DeliveryState": DeliveryPending,
			}))
			ap.DeliverAfter = now
			ap.DeliveryState = DeliveryPending
			out = append(out, ap)
		}
		if approverID != "" && len(out) == 0 {
			return ErrNotFound
		}
		if len(ms) == 0 {
			return nil
		}
		return txn.BufferWrite(ms)
	})
	if err != nil {
		return nil, err
	}
	glog.Infof("[spanner] Approvals.Resend ent=%s id=%s approver=%q re-armed=%d",
		enterpriseID, approvalID, approverID, len(out))
	return out, nil
}

// ClaimExpiries takes up to limit approvals whose deadline has passed and
// materializes their terminal status.
//
// IT DECIDES NOTHING. Every read and every decision already applies expiry against
// its own clock, so an approval is terminal at its deadline whether or not this ever
// runs. What this does is bookkeeping: flip the stored Status so listings and
// exports agree with what reads already report, and clear the sweep marker so the
// row leaves the index.
//
// Clearing the marker in the same write that flips the status is what makes
// concurrent sweepers safe: the second one finds nothing to do.
func (s *Store) ClaimExpiries(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		limit = 100
	}
	now := s.clock()

	var n int
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		n = 0
		iter := txn.Query(ctx, spanner.Statement{
			SQL: `SELECT EnterpriseId, ApprovalId, Status, OnExpire
			      FROM Approvals@{FORCE_INDEX=ApprovalsPendingExpiry,spanner_emulator.disable_query_null_filtered_index_check=true}
			      WHERE ExpirySweepAt <= @now
			      ORDER BY ExpirySweepAt
			      LIMIT @lim`,
			Params: map[string]any{"now": now, "lim": int64(limit)},
		})
		defer iter.Stop()

		var ms []*spanner.Mutation
		for {
			row, err := iter.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				return err
			}
			var entID, approvalID, status, onExpire string
			if err := row.Columns(&entID, &approvalID, &status, &onExpire); err != nil {
				return err
			}
			update := map[string]any{
				"EnterpriseId":  entID,
				"ApprovalId":    approvalID,
				"ExpirySweepAt": spanner.NullTime{},
			}
			// A row that reached a terminal status by some other route between the
			// index read and here keeps that status: this pass never overwrites a
			// recorded human decision with an expiry.
			if status == StatusPending {
				update["Status"] = TerminalOnExpiry(onExpire)
				update["DecidedAt"] = spanner.CommitTimestamp
			}
			ms = append(ms, spanner.UpdateMap("Approvals", update))
			n++
		}
		if len(ms) == 0 {
			return nil
		}
		return txn.BufferWrite(ms)
	})
	if err != nil {
		return 0, err
	}
	if n > 0 {
		glog.Infof("[spanner] Approvals.ClaimExpiries materialized=%d", n)
	}
	return n, nil
}
