// Package approvals is the control-plane record of a question put to a human: who
// was asked, what they were shown, what they answered, and when the request stops
// being answerable.
//
// WHY THIS IS CONTROL PLANE. The deciding request arrives on the global endpoint
// carrying no tenant and no region context — it is a click from a mailbox, not an
// SDK call with a token. A regional home would mean resolving the region FROM THE
// TOKEN before we know the token is real, and would fragment the audit trail across
// databases. Nothing in the feature joins agent memory, so the data plane buys
// nothing and costs a resolution step on every decision.
//
// WHAT THE ROWS ARE FOR. Four tables and one pointer table, each with one job:
//
//	Approvals          the question, its rule, its deadline, its terminal status
//	ApprovalApprovers  one row per human asked — AND that row IS the outbox
//	ApprovalDecisions  append-only; what was answered, by whom, on what evidence
//	ApprovalTokens     hash -> (approval, approver), because a click has no tenant
//	ApproverAllowlist  which non-members this enterprise's agents may mail at all
//
// TENANCY. EnterpriseId leads every key except ApprovalTokens, which is keyed by
// token hash for the same reason ApiKeys is: the presenter carries no tenant
// context, so there is nothing to clamp on the way in. That table is a PURE
// POINTER — every authority decision re-reads the ApprovalApprovers row it points
// at, under that row's enterprise, so a stale or forged pointer grants nothing on
// its own.
package approvals

import "cloud.google.com/go/spanner"

// ControlPlaneDDL is the approvals schema in MainDB, applied by `jennah migrate`
// alongside the auth schema, the agent directory, the dataset directory, and the
// lifecycle journal. Additive and idempotent: every statement is IF NOT EXISTS, so
// re-running changes nothing and the DDL is safe to apply ahead of the code.
var ControlPlaneDDL = []string{
	// Approvals is the request itself.
	//
	// STATUS IS THE OUTCOME. There is deliberately no separate Outcome column
	// (design D2 sketched one): APPROVED and REJECTED are a human's answer, EXPIRED
	// and CANCELLED are its absence, and a second column recording the same fact is
	// a second thing that can disagree with the first. Where the DISTINCTION between
	// "a human rejected this" and "the deadline rejected it" matters, the decision
	// children answer it exactly — a REJECTED approval with no ApprovalDecisions row
	// was resolved by expiry under OnExpire='DENY'.
	//
	// EXPIRESAT IS APP-SIDE, not a commit timestamp: it is computed as commit + ttl
	// by the creating transaction, and a deadline is a value the caller reasons
	// about rather than an event the database observed.
	//
	// REQUIREDAPPROVALS IS STORED, NOT DERIVED. 1 for ANY_ONE, len(approvers) for
	// ALL, assigned once at creation and immutable after. The decision path compares
	// recorded approvals against THIS COLUMN and never re-derives a threshold from
	// the rule name, which is what makes N-of-M a later change's new input rather
	// than a migration — and what keeps a node that predates a rule from resolving
	// an approval written by one that does not.
	//
	// APPROVALSRECORDED is a display counter, and it is REWRITTEN FROM THE COUNT
	// rather than incremented: the decision transaction counts the interleaved
	// ApprovalDecisions rows (a cheap child range read it is already doing) and
	// writes the result. So the rows stay the single authority and the column can
	// never drift into being one; it exists only so a listing can show progress
	// without a child read per approval.
	//
	// NOTIFYRUNID/NOTIFYSIGNALNAME are recorded and INTERPRETED BY NOTHING. They
	// exist so a later durable-execution capability can deliver a decision as a run
	// signal without a change to stored state.
	//
	// EXPIRYSWEEPAT is the "this approval still owes an expiry materialization"
	// marker: set to ExpiresAt at creation and cleared the moment the approval
	// becomes terminal by any route. It is a separate column from ExpiresAt because
	// it is a work queue, not a deadline — see ApprovalsPendingExpiry below.
	`CREATE TABLE IF NOT EXISTS Approvals (
		EnterpriseId               STRING(64)  NOT NULL,
		ApprovalId                 STRING(64)  NOT NULL,
		AgentId                    STRING(128),
		RequestKey                 STRING(128) NOT NULL,
		ContentDigest              STRING(64)  NOT NULL,
		Title                      STRING(256) NOT NULL,
		Summary                    STRING(MAX),
		PayloadJson                STRING(MAX),
		Quorum                     STRING(16)  NOT NULL,
		RequiredApprovals          INT64       NOT NULL,
		ApprovalsRecorded          INT64       NOT NULL,
		RequireDistinctApprover    BOOL        NOT NULL,
		RequireAuthenticatedDecider BOOL       NOT NULL,
		RecordToMemory             BOOL        NOT NULL,
		Status                     STRING(16)  NOT NULL,
		DecidedAt                  TIMESTAMP   OPTIONS (allow_commit_timestamp=true),
		CreatedByUserId            STRING(64),
		CreatedByKeyId             STRING(64),
		CreatedAt                  TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		ExpiresAt                  TIMESTAMP   NOT NULL,
		OnExpire                   STRING(16)  NOT NULL,
		ExpirySweepAt              TIMESTAMP,
		NotifyRunId                STRING(128),
		NotifySignalName           STRING(128),
	) PRIMARY KEY (EnterpriseId, ApprovalId)`,

	// ApprovalsByRequestKey is the idempotency guarantee, and UNIQUE is doing the
	// real work: two concurrent creates carrying one request key cannot both commit,
	// so the platform cannot mint two approvals — or email an approver twice — for
	// one logical request. A replay resolves here and hands back the first approval.
	//
	// AGENTID PARTICIPATES because a request key is unique per enterprise AND agent,
	// which is what lets two agents in one enterprise use the same natural key
	// ("refund-1234") without colliding. It is nullable, and NULL is a legitimate
	// scope (an approval about no agent) — hence a plain UNIQUE index rather than
	// NULL_FILTERED, so agent-less approvals are covered by the constraint too.
	// Spanner treats NULLs as equal for uniqueness, which is exactly what is wanted:
	// one enterprise, no agent, one key, one approval.
	`CREATE UNIQUE INDEX IF NOT EXISTS ApprovalsByRequestKey
		ON Approvals (EnterpriseId, AgentId, RequestKey)`,

	// ApprovalsByEnterpriseStatus serves both listing shapes: the enterprise's
	// approvals newest-first, and the same filtered to one status ("what is still
	// pending"). CreatedAt DESC is the keyset paging order.
	`CREATE INDEX IF NOT EXISTS ApprovalsByEnterpriseStatus
		ON Approvals (EnterpriseId, Status, CreatedAt DESC)`,

	// ApprovalsByEnterpriseDecided serves the settlement walk (add-approval-list-
	// filters): an enterprise's settled approvals in the order their settlement was
	// recorded, resumed from a (DecidedAt, ApprovalId) position.
	//
	// NULL_FILTERED ON THE SETTLEMENT TIME. DecidedAt is NULL while an approval is
	// pending and is written once, as a commit timestamp, by every terminal
	// transition, so this index holds only settled approvals and each gets its one
	// entry when it settles. ApprovalId is in the base key and so in this index's
	// key, which orders ties: one ClaimExpiries pass settles many rows at a single
	// commit timestamp.
	//
	// STORING the three filter columns lets agent, request key prefix, and status
	// filter inside the index scan before the base-table join, so a poll costs the
	// settlements since its position, not the table.
	`CREATE NULL_FILTERED INDEX IF NOT EXISTS ApprovalsByEnterpriseDecided
		ON Approvals (EnterpriseId, DecidedAt) STORING (AgentId, RequestKey, Status)`,

	// ApprovalsPendingExpiry is the expiry sweep's read path.
	//
	// NULL_FILTERED ON A WORK MARKER, not on the deadline itself. ExpirySweepAt is
	// non-NULL only while an approval is PENDING and still owes a materialization;
	// every terminal transition clears it. So at steady state this index holds only
	// approvals awaiting their deadline, and once they are resolved it empties —
	// the sweep's scan cost tracks OUTSTANDING WORK rather than table size, and
	// there is no growing tail of decided approvals to skip past forever.
	//
	// GLOBAL, not enterprise-led: the sweep asks "what has expired anywhere", which
	// spans tenants by nature, and an EnterpriseId-led index could not answer it
	// without a scan per enterprise.
	//
	// Correctness does NOT depend on this sweep. Expiry is evaluated at read and
	// re-checked inside the decision transaction; the sweep only materializes the
	// terminal status and drives notification. A sweep that never runs makes no
	// approval decidable past its deadline.
	`CREATE NULL_FILTERED INDEX IF NOT EXISTS ApprovalsPendingExpiry
		ON Approvals (ExpirySweepAt)`,

	// ApprovalApprovers is one human asked, AND IT IS THE OUTBOX. The obligation to
	// send is these columns, written by the same transaction that creates the
	// approval — so there is no dual write to lose, no enqueue that can fail after
	// commit, and a crash between committing the approval and sending the mail
	// leaves the message owed rather than forgotten.
	//
	// A separate Outbox table was considered and rejected: the approver row already
	// IS the per-recipient record, and two rows for one obligation is state that can
	// diverge.
	//
	// THERE IS NO TokenHash COLUMN HERE, and its absence is deliberate. Tokens live
	// in ApprovalTokens, which is the sole hash→approver mapping, and one approver
	// may have SEVERAL live rows there: a delivery retry or a resend mints an
	// additional token rather than re-rendering the original, because hash-only
	// storage means no node can recover a token it did not mint. A column naming
	// "the" token would become a second authority that disagrees with that table the
	// moment a message is resent.
	//
	// TOKENSPENTAT is what makes the credential single-use, and it is one column for
	// the one thing that is genuinely singular — the approver's decision. It and the
	// decision row are written by the SAME transaction, so an approver whose token is
	// spent but who has not decided is not a state this schema can reach, and every
	// other token outstanding for that approver is dead the instant it is set.
	//
	// DELIVERAFTER is the delivery sweep's work marker, on the same NULL_FILTERED
	// principle as ExpirySweepAt: set when delivery is owed (at creation, on a
	// retry-worthy failure, and on resend), cleared on success or terminal failure.
	// LASTDELIVERYERROR is retained after a terminal FAILED, because the whole
	// reason per-recipient state is surfaced is so an operator can tell "has not
	// answered" from "was never reached" — and act on the reason.
	`CREATE TABLE IF NOT EXISTS ApprovalApprovers (
		EnterpriseId      STRING(64)  NOT NULL,
		ApprovalId        STRING(64)  NOT NULL,
		ApproverId        STRING(64)  NOT NULL,
		Email             STRING(320) NOT NULL,
		UserId            STRING(64),
		IsExternal        BOOL        NOT NULL,
		Channel           STRING(16)  NOT NULL,
		TokenSpentAt      TIMESTAMP   OPTIONS (allow_commit_timestamp=true),
		DeliveryState     STRING(16)  NOT NULL,
		DeliveryAttempts  INT64       NOT NULL,
		LastDeliveryError STRING(MAX),
		LastAttemptAt     TIMESTAMP,
		DeliverAfter      TIMESTAMP,
		CreatedAt         TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (EnterpriseId, ApprovalId, ApproverId),
	  INTERLEAVE IN PARENT Approvals ON DELETE CASCADE`,

	// ApproversPendingDelivery is the delivery sweep's read path — every message
	// owed, across every tenant, in one range read. Empty at steady state for the
	// same reason ApprovalsPendingExpiry is: the marker is cleared when the work
	// finishes, whether it finished by delivering or by failing terminally.
	//
	// It carries no tenant prefix on purpose: a dispatcher asks "what mail is owed",
	// which is not a per-enterprise question, and the row it finds names its own
	// enterprise.
	`CREATE NULL_FILTERED INDEX IF NOT EXISTS ApproversPendingDelivery
		ON ApprovalApprovers (DeliverAfter)`,

	// ApproversByUser answers "what is waiting on ME" — the console's approvals
	// inbox, which a member reads with no permission at all because it returns only
	// what was addressed to them. NULL_FILTERED on UserId so external approvers
	// (who have no user id, and no inbox to render) stay out of the index entirely.
	//
	// DeliveryState is the second key so an operator view can find, per user, the
	// notifications that never reached them.
	`CREATE NULL_FILTERED INDEX IF NOT EXISTS ApproversByUser
		ON ApprovalApprovers (UserId, DeliveryState)`,

	// ApprovalDecisions is the audit trail: append-only, and append-only in the
	// strong sense that no API updates or deletes a row here for any caller at any
	// permission level.
	//
	// SEENDIGEST is what makes the record answer a compliance question. It is a
	// digest of the content AS RENDERED to this approver, so the trail establishes
	// that the human was shown the request this digest covers — not merely that they
	// approved an identifier. It is a different digest from Approvals.ContentDigest,
	// which covers what the REQUESTER asked for and exists to catch a replayed
	// request key carrying a changed question. Both exist because they answer
	// different questions.
	//
	// VIATOKEN records the origin: the difference between "someone with access to
	// that mailbox" and "that person, signed in". SOURCEIP and USERAGENT are the
	// weakest evidence here and are recorded anyway — they are the only thing that
	// distinguishes a decision from an approver's own device from one made from
	// somewhere they have never been.
	`CREATE TABLE IF NOT EXISTS ApprovalDecisions (
		EnterpriseId STRING(64)  NOT NULL,
		ApprovalId   STRING(64)  NOT NULL,
		DecisionId   STRING(64)  NOT NULL,
		ApproverId   STRING(64)  NOT NULL,
		Decision     STRING(16)  NOT NULL,
		Comment      STRING(MAX),
		DecidedAt    TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		ActorUserId  STRING(64),
		ViaToken     BOOL        NOT NULL,
		SourceIp     STRING(64),
		UserAgent    STRING(512),
		SeenDigest   STRING(64),
	) PRIMARY KEY (EnterpriseId, ApprovalId, DecisionId),
	  INTERLEAVE IN PARENT Approvals ON DELETE CASCADE`,

	// ApprovalTokens resolves a presented token to the approver row it was minted
	// for. UN-INTERLEAVED AND KEYED BY HASH ALONE, because the click that presents
	// it arrives with no tenant context and no region hint — the same shape, and the
	// same reason, as ApiKeysByHash.
	//
	// MANY-TO-ONE: several rows may name one approver. A delivery retry or a resend
	// mints an ADDITIONAL token rather than re-rendering the original, because
	// hash-only storage means a sweep on another node cannot recover a value it
	// never held. That is safe precisely because this table grants nothing on its
	// own — single use is enforced by TokenSpentAt on the approver row, so the first
	// copy acted on spends the approver's one decision and every sibling token
	// resolves to an approver who has already decided.
	//
	// A PURE POINTER. Resolution reads the ApprovalApprovers row it names and
	// re-reads the parent approval's status and deadline inside the decision
	// transaction, so a stale pointer costs a wasted read rather than an
	// unauthorized decision. ExpiresAt is carried here only so an obviously-dead
	// token can be refused without a second read.
	//
	// Rows are NOT deleted when a token is spent: the approver row is the authority,
	// and keeping the pointer means a spent token resolves to "already decided"
	// rather than to a bare miss — which matters because a miss costs the
	// confirm-the-negative authoritative re-read.
	// CreatedAt makes this table the platform's notification LOG as well as its
	// token index: one row is minted per message that carries a link, at creation
	// and again on every retry or resend, so counting rows in a window counts
	// messages sent in that window. That is what the monthly notification ceiling
	// reads, and it needs no second table to drift out of step with this one.
	`CREATE TABLE IF NOT EXISTS ApprovalTokens (
		TokenHash    STRING(64) NOT NULL,
		EnterpriseId STRING(64) NOT NULL,
		ApprovalId   STRING(64) NOT NULL,
		ApproverId   STRING(64) NOT NULL,
		ExpiresAt    TIMESTAMP  NOT NULL,
		CreatedAt    TIMESTAMP  OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (TokenHash)`,

	// The notification ceiling's read path: "how many messages has this enterprise
	// sent since the start of the month". A range read over one enterprise's recent
	// rows, not a scan of the table.
	`CREATE INDEX IF NOT EXISTS ApprovalTokensByEnterprise
		ON ApprovalTokens (EnterpriseId, CreatedAt DESC)`,

	// ApproverAllowlist is the answer to "who may this enterprise's agents email at
	// all". Members are NOT listed here and need no entry — they are addressable by
	// virtue of membership. This table exists only for non-members, and it is
	// management-class to edit: an API key can never add a row, because an agent
	// that can widen the set of people the platform will mail on its behalf turns
	// the platform into an unbranded phishing channel.
	//
	// Kind is 'EMAIL' or 'DOMAIN'; Value is the lower-cased address or the bare
	// domain. AddedByUserId is never empty, and that is the invariant the whole
	// mechanism rests on: every widening has a human's name on it.
	`CREATE TABLE IF NOT EXISTS ApproverAllowlist (
		EnterpriseId  STRING(64)  NOT NULL,
		EntryId       STRING(64)  NOT NULL,
		Kind          STRING(16)  NOT NULL,
		Value         STRING(320) NOT NULL,
		AddedByUserId STRING(64)  NOT NULL,
		CreatedAt     TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (EnterpriseId, EntryId)`,

	// Addressing checks a candidate address against the allowlist on the creation
	// path, by (enterprise, kind, value) — an exact-address probe and a domain probe,
	// both point lookups. UNIQUE additionally makes adding the same entry twice a
	// detectable no-op rather than a second row to remove later.
	`CREATE UNIQUE INDEX IF NOT EXISTS ApproverAllowlistByValue
		ON ApproverAllowlist (EnterpriseId, Kind, Value)`,

	// ApprovalSends is one row per notification the platform claimed to send
	// (add-free-tier, design D6e), and the notification ceiling counts it. It exists
	// because the ceiling used to count ApprovalTokens, on the principle that one
	// token mint is one message, and an approval requiring an authenticated decider
	// mints no token: its messages were never counted.
	//
	// A row is written in the same transaction that claims a send: the creation
	// transaction for the first message, and the delivery claim for every retry and
	// resend (a resend only re-arms the approver; its claim is the send). For a
	// link-decided approval those are exactly the transactions that mint a token, so
	// every message counted before is counted the same, and only the link-less ones
	// are added. Kept 45 days: the ceiling reads the calendar month.
	`CREATE TABLE IF NOT EXISTS ApprovalSends (
		EnterpriseId STRING(64) NOT NULL,
		SentAt       TIMESTAMP  NOT NULL OPTIONS (allow_commit_timestamp=true),
		ApprovalId   STRING(64) NOT NULL,
		ApproverId   STRING(64) NOT NULL,
		Attempt      INT64      NOT NULL,
	) PRIMARY KEY (EnterpriseId, SentAt DESC, ApprovalId, ApproverId, Attempt),
	  ROW DELETION POLICY (OLDER_THAN(SentAt, INTERVAL 45 DAY))`,

	// Questions (add-approval-questions). An approval is of a KIND, 'APPROVAL' or
	// 'QUESTION'. A NULL Kind is a row written before kinds existed, and the reader
	// maps it to 'APPROVAL' because that is what every such row is (design D3), not
	// by inference from any other column.
	//
	// KIND AND QUORUM ARE CHECKED AS A PAIR (design D2). A question stores
	// Quorum='FIRST_ANSWER', and an approval stores 'ANY_ONE' or 'ALL'; any other
	// pair is unresolvable on read and refused on decide. Neither column is derived
	// from the other. Storing the question rule as the quorum is also the rollback
	// guard: a node that predates questions refuses a decision against a rule it
	// does not recognize, so it can never record "approved" on a question.
	//
	// QUESTIONJSON is the choices and flags as created: read whole, never queried,
	// and immutable, so it is one JSON value rather than child rows.
	`ALTER TABLE Approvals ADD COLUMN IF NOT EXISTS Kind STRING(16)`,
	`ALTER TABLE Approvals ADD COLUMN IF NOT EXISTS QuestionJson STRING(MAX)`,

	// ANSWERJSON is set on the decision row of an ANSWER: the selected ids, their
	// labels as offered at answer time, and the free text. The labels are copied in
	// so the audit row reads on its own. The approval's answer on reads is built
	// from this row; there is no copy on Approvals to disagree with it.
	`ALTER TABLE ApprovalDecisions ADD COLUMN IF NOT EXISTS AnswerJson STRING(MAX)`,

	// Approvals the gateway created for a held call. The digest says which call,
	// and the used time that it was admitted: one approval admits one call. The used
	// time is separate from Status, which readers treat as final once APPROVED.
	`ALTER TABLE Approvals ADD COLUMN IF NOT EXISTS GatewayActionDigest STRING(64)`,
	`ALTER TABLE Approvals ADD COLUMN IF NOT EXISTS GatewayUsedAt TIMESTAMP`,
	`CREATE NULL_FILTERED INDEX IF NOT EXISTS ApprovalsByGatewayAction
		ON Approvals (EnterpriseId, GatewayActionDigest, CreatedAt DESC)`,
}

// sendRow records one claimed notification send (see ApprovalSends).
func sendRow(enterpriseID, approvalID, approverID string, attempt int64) *spanner.Mutation {
	return spanner.Insert("ApprovalSends",
		[]string{"EnterpriseId", "SentAt", "ApprovalId", "ApproverId", "Attempt"},
		[]any{enterpriseID, spanner.CommitTimestamp, approvalID, approverID, attempt})
}
