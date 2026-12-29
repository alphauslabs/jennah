package authstore

// DDL is the ordered set of CREATE statements for the control-plane auth schema
// in MainDB, applied by `jennah migrate`. Every statement uses IF NOT EXISTS so
// re-running is safe. Conventions follow notes/jennah-arch.md: PascalCase
// names, STRING(64) ids, and TIMESTAMP with allow_commit_timestamp for CreatedAt.
var DDL = []string{
	`CREATE TABLE IF NOT EXISTS Users (
		UserId        STRING(64) NOT NULL,
		PrimaryEmail  STRING(320),
		EmailVerified BOOL NOT NULL,
		DisplayName   STRING(256),
		CreatedAt     TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (UserId)`,

	`CREATE TABLE IF NOT EXISTS UserIdentities (
		Provider      STRING(32) NOT NULL,
		ProviderUid   STRING(128) NOT NULL,
		UserId        STRING(64) NOT NULL,
		Email         STRING(320),
		EmailVerified BOOL NOT NULL,
		CreatedAt     TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (Provider, ProviderUid)`,

	`CREATE INDEX IF NOT EXISTS UserIdentitiesByUser ON UserIdentities (UserId)`,

	// VerifiedDomain stores the lowercased provider-asserted organization domain
	// (Google Workspace `hd` claim in v1), refreshed on every sign-in and cleared
	// to NULL whenever the claim is absent or does not match the email domain.
	`ALTER TABLE UserIdentities ADD COLUMN IF NOT EXISTS VerifiedDomain STRING(255)`,

	`CREATE TABLE IF NOT EXISTS Enterprises (
		EnterpriseId STRING(64) NOT NULL,
		Name         STRING(256),
		RootUserId   STRING(64) NOT NULL,
		CreatedAt    TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (EnterpriseId)`,

	// TrialEndsAt is the enterprise's immutable trial deadline (creation +
	// TrialDuration), stamped at signup. Nullable and added separately so the
	// column applies additively to existing databases; pre-existing rows are
	// backfilled once at migrate time (see BackfillTrialEndsAt). The data-plane
	// interceptor never reads this column — trial state travels in the token.
	`ALTER TABLE Enterprises ADD COLUMN IF NOT EXISTS TrialEndsAt TIMESTAMP`,

	// Tier is the enterprise's pricing/entitlement tier (see internal/entitlements
	// for the catalog). Every entitlement decision in the data plane derives from
	// this one string, so it is the single control-plane fact billing owns. Added
	// separately and nullable so it applies additively to existing databases;
	// pre-existing rows are backfilled once at migrate time to "trial", which is
	// what every identity site hardcoded before this column existed (see
	// BackfillTier), and the signup path stamps "trial" at insert. Like
	// TrialEndsAt, the data-plane interceptor never reads this column — the tier
	// travels in the access token (and is joined into the API-key resolution).
	`ALTER TABLE Enterprises ADD COLUMN IF NOT EXISTS Tier STRING(MAX)`,

	// Tier provenance. The platform derives every entitlement from the Tier string
	// and is indifferent to how it was set — which is what keeps billing separable,
	// but also means any source can write it. With two providers (direct billing
	// alongside a cloud marketplace listing) two independent event streams could
	// write the same enterprise's tier with no way to tell which is authoritative,
	// so a stale notification from a dead subscription would silently clobber a live
	// one.
	//
	// TierSource records which source currently OWNS this enterprise's tier; only
	// that source may write it (see SetTier). NULL/empty means platform-owned, which
	// is what a trial enterprise is — so the first paid subscription from any source
	// acquires ownership rather than contending for it. TierOrderingToken is the
	// ordering token of the last applied write; a write whose token is not strictly
	// greater is a replay or an out-of-order delivery and is rejected.
	`ALTER TABLE Enterprises ADD COLUMN IF NOT EXISTS TierSource STRING(MAX)`,
	`ALTER TABLE Enterprises ADD COLUMN IF NOT EXISTS TierOrderingToken INT64`,

	// AccessTokensInvalidBefore is the enterprise-scoped access-token invalidation
	// watermark. Because the access token carries the tier and is verified with no
	// DB lookup, a tier change is otherwise invisible until the token expires — and
	// a customer who just paid and is still blocked files a support ticket. Every
	// tier change stamps this column; the auth interceptor rejects an access token
	// for this enterprise issued before it, so the client's normal refresh-token
	// exchange mints one carrying the new tier.
	//
	// Scoped deliberately: it is per-enterprise, so a user's sessions in their OTHER
	// enterprises are untouched, and it says nothing about refresh Sessions, so no
	// one has to sign in again.
	`ALTER TABLE Enterprises ADD COLUMN IF NOT EXISTS AccessTokensInvalidBefore TIMESTAMP`,

	// GatewayPlanEndedAt is when a tier change last took the agent gateway away
	// from this enterprise (gateway-in-trial): SetTier sets it on a change from a
	// tier that includes the gateway to one that does not, and clears it on a
	// change to one that does. A trial's own end writes nothing, since TrialEndsAt
	// records it. A metered server refuses the enterprise's gateway traffic
	// entitlements.GatewayGrace after it (or after TrialEndsAt when it is NULL).
	// Nullable and added separately so it applies additively.
	`ALTER TABLE Enterprises ADD COLUMN IF NOT EXISTS GatewayPlanEndedAt TIMESTAMP`,

	// LexicalEnabledAt is when this enterprise adopted the lexical retrieval channel
	// (add-hybrid-retrieval). NULL means not adopted, which is every enterprise until
	// one is deliberately enabled.
	//
	// It is HERE, alongside the other operational per-enterprise facts, and NOT a
	// tier entitlement. internal/entitlements has two enforcement points, a
	// capability bool the entitlemw interceptor turns into a method-level
	// PermissionDenied, and a numeric ceiling clamped inside a handler, and adoption
	// is neither: it is a write-time stamp on every chunk row plus a read-time gate on
	// the lexical channel. A tier grant is also the wrong instrument, because the
	// intended end state is "on for everyone once measurement justifies it", and a
	// pricing lever cannot reach that state while still being one.
	//
	// A TIMESTAMP rather than a BOOL: the readiness gate has to reason about whether
	// the search index has caught up with an enterprise's chunks, which needs an
	// instant to compare against rather than a flag. Setting it back to NULL is the
	// withdrawal path, and returns the enterprise to zero standing lexical cost.
	//
	// It is cached through cpcache's existing Enterprises entry because the commit
	// path reads it on EVERY chunk write. The cache's staleness window leaves a few
	// chunks unmarked right after an enable; the enable backfill covers exactly those
	// rows, so the window closes itself rather than needing a stronger read. A stale
	// marker costs storage, never a wrong answer, because the read path gates on this
	// column independently of what any chunk row says.
	`ALTER TABLE Enterprises ADD COLUMN IF NOT EXISTS LexicalEnabledAt TIMESTAMP`,

	// LexicalReadyAt is when the enterprise's stored chunks were verified fully
	// indexed, so the lexical channel may actually be SERVED for it. NULL means not
	// ready, which includes an enterprise that is enabled but still being backfilled.
	//
	// TWO COLUMNS, NOT ONE, and the split is forced by the enable sequence rather than
	// being a refinement. LexicalEnabledAt has to be set BEFORE the backfill runs,
	// because it is what the commit path reads to decide whether to mark a new chunk,
	// and anything committed between the sweep and the column write would otherwise
	// land unmarked forever. But the index is partial for the whole duration of that
	// sweep, and a lexical channel served from a partial index ranks over a subset of
	// the slice and silently returns fewer results than the slice holds. That is the
	// non-truncation failure the index's partitioning exists to prevent, arriving by a
	// different route, and the spec forbids it outright.
	//
	// So: LexicalEnabledAt gates WRITES (start marking now), LexicalReadyAt gates
	// READS (start serving once there is nothing left unmarked). One column could not
	// do both without either losing chunks or serving a partial index.
	//
	// It is set by `jennah lexical-enable` only after it has counted zero unmarked
	// chunks in EVERY configured region, and cleared whenever adoption is withdrawn,
	// so it can never outlive the enablement it describes.
	`ALTER TABLE Enterprises ADD COLUMN IF NOT EXISTS LexicalReadyAt TIMESTAMP`,

	// UpdatedAt/DeletedAt back the control-plane cache's polling puller
	// (add-controlplane-cache). UpdatedAt is a commit-timestamp stamped on every
	// write so the leader can poll `WHERE UpdatedAt > watermark`; DeletedAt is a
	// nullable tombstone so a deletion is visible to the poller as an update
	// (emitting a delete delta) rather than the row silently disappearing. Both
	// are added additively (existing rows backfilled once at migrate time).
	`ALTER TABLE Enterprises ADD COLUMN IF NOT EXISTS UpdatedAt TIMESTAMP OPTIONS (allow_commit_timestamp=true)`,
	`ALTER TABLE Enterprises ADD COLUMN IF NOT EXISTS DeletedAt TIMESTAMP`,
	// LastActiveAt (add-free-tier) is when the enterprise was last active: any
	// authenticated request under it, a sign-in, or a switch to it. The dormancy
	// sweeper reads it. Written at a coalesced rate and never together with
	// UpdatedAt, so the control-plane cache poller never sees it. NULL means "not yet
	// observed", which the sweeper treats as active now, never as dormant.
	`ALTER TABLE Enterprises ADD COLUMN IF NOT EXISTS LastActiveAt TIMESTAMP`,

	`CREATE TABLE IF NOT EXISTS Memberships (
		UserId       STRING(64) NOT NULL,
		EnterpriseId STRING(64) NOT NULL,
		Role         STRING(16) NOT NULL,
		CreatedAt    TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (UserId, EnterpriseId)`,

	`CREATE INDEX IF NOT EXISTS MembershipsByEnterprise ON Memberships (EnterpriseId)`,

	// Role holds either a built-in role name (root|admin|member) or, once RBAC
	// custom roles are assignable, a custom role's RoleId (a uuid). The original
	// STRING(16) fit the built-in names but not a uuid, so widen it to STRING(64).
	// Widening a STRING column is allowed and re-issuing the same ALTER is a no-op,
	// so this stays safe to run on every migrate (ALTER COLUMN has no IF NOT EXISTS).
	`ALTER TABLE Memberships ALTER COLUMN Role STRING(64) NOT NULL`,

	// UpdatedAt/DeletedAt feed the control-plane cache poller so the RBAC hot path
	// resolves a caller's role from cache. UpdatedAt is a commit-timestamp bumped on
	// every membership write (create/role-change/remove) so `WHERE UpdatedAt >
	// watermark` sees it; DeletedAt is a nullable tombstone — RemoveMember and the
	// enterprise-teardown cascade set it (rather than hard-deleting) so the poller
	// emits a delete delta and followers evict the cached membership (a removed
	// member loses access promptly). Every membership read filters DeletedAt IS NULL.
	`ALTER TABLE Memberships ADD COLUMN IF NOT EXISTS UpdatedAt TIMESTAMP OPTIONS (allow_commit_timestamp=true)`,
	`ALTER TABLE Memberships ADD COLUMN IF NOT EXISTS DeletedAt TIMESTAMP`,

	// IsRoot + MembershipsSingleRoot make the single-root invariant — "at every
	// observable instant an enterprise has exactly one root" — a schema fact rather
	// than a convention the writers happen to uphold. The marker is TRUE only for a
	// live root and NULL otherwise, so the NULL_FILTERED index holds exactly one entry
	// per enterprise-with-a-root and UNIQUE rejects a second at commit time.
	//
	// The DeletedAt term is required, not belt-and-braces: memberships are soft-deleted
	// (see above) and the enterprise-teardown cascade tombstones the root row along with
	// the rest, so a marker keyed on Role alone would keep indexing dead roots and
	// reject a tombstone-then-replace sequence for *satisfying* the invariant.
	//
	// This is a backstop, not the enforcement point. The membership/transfer paths keep
	// their in-transaction checks and stay the first line of defense; every legitimate
	// caller is rejected there with a meaningful error long before Spanner sees this.
	// Root transfer passes because it demotes and promotes in a single commit — the
	// index is evaluated once, with both role rows already swapped, so the transient
	// two-root state is never observable. A writer that split that swap across two
	// transactions would (correctly) fail here.
	//
	// Ordering matters: this must follow the DeletedAt ALTER it references.
	`ALTER TABLE Memberships ADD COLUMN IF NOT EXISTS IsRoot BOOL AS (IF(Role = 'root' AND DeletedAt IS NULL, TRUE, NULL)) STORED`,
	`CREATE UNIQUE NULL_FILTERED INDEX IF NOT EXISTS MembershipsSingleRoot ON Memberships (EnterpriseId, IsRoot)`,

	// Roles backs RBAC custom, enterprise-scoped roles: a named subset of the
	// permission catalog an enterprise defines for least-privilege delegation.
	// Built-in roles (root/admin/member) are code-defined and NEVER stored here.
	// Permissions is the role's explicit grant set (concrete "group.resource:action"
	// strings — wildcards are rejected before write). Name is a human handle unique
	// within the enterprise (enforced by RolesByName); Memberships.Role references a
	// custom role by its stable RoleId, not its Name, so a rename doesn't reassign.
	// UpdatedAt is a commit-timestamp bumped on every write. Rows are hard-deleted
	// (DeleteRole), which frees the Name for reuse; the resolver reads roles live.
	// DeletedAt is a nullable tombstone: DeleteRole sets it (and mangles Name to
	// free the unique name) rather than hard-deleting, so the control-plane cache
	// poller emits a delete delta. Every role read filters DeletedAt IS NULL.
	`CREATE TABLE IF NOT EXISTS Roles (
		EnterpriseId STRING(64) NOT NULL,
		RoleId       STRING(64) NOT NULL,
		Name         STRING(64) NOT NULL,
		Permissions  ARRAY<STRING(64)>,
		CreatedAt    TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		UpdatedAt    TIMESTAMP OPTIONS (allow_commit_timestamp=true),
		DeletedAt    TIMESTAMP,
	) PRIMARY KEY (EnterpriseId, RoleId)`,

	// A role Name is unique within its enterprise: CreateRole/UpdateRole rely on
	// this to reject a duplicate (and a name colliding with a built-in is rejected
	// in code before write).
	`CREATE UNIQUE INDEX IF NOT EXISTS RolesByName ON Roles (EnterpriseId, Name)`,

	// AgentSelectors is the role's AGENT reach (add-agent-access-control), the
	// orthogonal half of Permissions above: Permissions says what kind of operation
	// holders may perform, these say on which agents. Values are agent selectors —
	// an exact AgentInstanceId, a "prefix.*" subtree (the separator is '.', never
	// '/', because AgentInstanceId binds as a single REST path segment), or "*" for
	// every agent in the enterprise. Granting "*" requires agent.access:manage.
	//
	// A NULL/empty array means holders reach NO agent, and that default is the
	// point of the feature: the built-in member role carries the same empty reach
	// in code, so someone who just accepted an invitation holds agent.memory:read
	// yet can open no agent until a role carrying selectors is assigned. Width is
	// 128 to match AgentInstanceId (a selector is an id, an id prefix, or "*").
	//
	// Roles that existed at the 2026-08-01 cutover were backfilled to ['*'] once,
	// so no member lost access at deploy. That backfill was removed
	// (fix-agent-selector-backfill): NULL now means "no agent reach", always.
	`ALTER TABLE Roles ADD COLUMN IF NOT EXISTS AgentSelectors ARRAY<STRING(128)>`,

	// DatasetSelectors is the role's DATASET reach (add-app-datastore) — the same
	// mechanism as AgentSelectors above, in a second namespace matched against
	// DatasetId. Same grammar, same width (a DatasetId reuses the agent-id shape so
	// selectors stay writable), same NULL/empty = reaches NOTHING default. Granting
	// "*" requires datastore.access:manage, not agent.access:manage: the namespaces
	// are independent, so neither permission confers authority over the other's
	// selectors.
	//
	// Unlike AgentSelectors, this column is DELIBERATELY NOT BACKFILLED. That
	// backfill existed to preserve reach that predated the selector layer; there is
	// no pre-existing dataset reach to preserve, because no dataset exists before
	// this change. Backfilling '*' here would silently hand blanket dataset reach to
	// every custom role and live key in the fleet — precisely the escalation
	// default-deny exists to prevent. A NULL here is the correct, safe answer.
	`ALTER TABLE Roles ADD COLUMN IF NOT EXISTS DatasetSelectors ARRAY<STRING(128)>`,

	// SubjectSelectors is the role's SUBJECT reach (add-memory-scopes), the third
	// namespace and the analog of the two above, matched against a subject-kind
	// memory scope's id. Same grammar, same width (both scope kinds share one
	// identifier space, so a selector written for one is shaped like a selector for
	// the other), same NULL/empty = reaches NOTHING default. Granting "*" requires
	// agent.subjects:manage, which neither of the other two access permissions
	// confers.
	//
	// NOT BACKFILLED, for the reason DatasetSelectors is not: there is no
	// pre-existing subject reach to preserve, because no subject scope exists before
	// this change. Backfilling '*' would hand every custom role and live key blanket
	// reach over the enterprise's per-person memory, which is the most sensitive
	// thing the platform stores and the one an erasure obligation attaches to. A NULL
	// here is the correct, safe answer, and it is what makes this rollout need no
	// migration grant at all.
	`ALTER TABLE Roles ADD COLUMN IF NOT EXISTS SubjectSelectors ARRAY<STRING(128)>`,

	// Invitations backs the explicit enterprise-invite flow: a root/admin invites
	// a person by Email into EnterpriseId with a granted Role (admin|member); the
	// invite is bound to a single-use token whose sha256 hash is the only thing
	// stored (TokenHash), never the raw value — matching Sessions/ApiKeys. Email is
	// an addressing/display label, not a credential: a grant happens only when the
	// invitee accepts while signed in (see AcceptInvitation), never by email match.
	// Status moves pending -> accepted|revoked; AcceptedByUserId/AcceptedAt record
	// who consumed it. ExpiresAt is an app-side timestamp (needs no commit-ts).
	`CREATE TABLE IF NOT EXISTS Invitations (
		InvitationId     STRING(64) NOT NULL,
		EnterpriseId     STRING(64) NOT NULL,
		Email            STRING(320) NOT NULL,
		Role             STRING(16) NOT NULL,
		TokenHash        STRING(64) NOT NULL,
		InvitedByUserId  STRING(64) NOT NULL,
		Status           STRING(16) NOT NULL,
		CreatedAt        TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		ExpiresAt        TIMESTAMP NOT NULL,
		AcceptedByUserId STRING(64),
		AcceptedAt       TIMESTAMP,
	) PRIMARY KEY (InvitationId)`,

	// Accept resolves an invite by the presented token's hash in one hit.
	`CREATE UNIQUE INDEX IF NOT EXISTS InvitationsByTokenHash ON Invitations (TokenHash)`,

	// Listing an enterprise's invites and the transactional pending-uniqueness
	// check on (EnterpriseId, Email) both read by enterprise.
	`CREATE INDEX IF NOT EXISTS InvitationsByEnterprise ON Invitations (EnterpriseId)`,

	`CREATE TABLE IF NOT EXISTS Sessions (
		TokenHash    STRING(64) NOT NULL,
		UserId       STRING(64) NOT NULL,
		EnterpriseId STRING(64) NOT NULL,
		CreatedAt    TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		ExpiresAt    TIMESTAMP NOT NULL,
		RevokedAt    TIMESTAMP,
	) PRIMARY KEY (TokenHash)`,

	`CREATE INDEX IF NOT EXISTS SessionsByUser ON Sessions (UserId)`,

	`CREATE TABLE IF NOT EXISTS OAuthState (
		StateId   STRING(64) NOT NULL,
		Payload   BYTES(MAX) NOT NULL,
		CreatedAt TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		ExpiresAt TIMESTAMP NOT NULL,
	) PRIMARY KEY (StateId)`,

	// DeviceGrants backs the jennah-hosted CLI device-login flow (RFC 8628-style):
	// the CLI polls by the secret DeviceCode; the user approves in a browser by the
	// short UserCode. Unlike OAuthState it is pollable (read without delete) and
	// mutable (pending -> approved), so it is its own table. Tokens are aesgcm-
	// sealed (AAD-bound to DeviceCode) and set only on approval.
	`CREATE TABLE IF NOT EXISTS DeviceGrants (
		DeviceCode STRING(64) NOT NULL,
		UserCode   STRING(16) NOT NULL,
		Provider   STRING(32),
		Status     STRING(16) NOT NULL,
		Tokens     BYTES(MAX),
		CreatedAt  TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		ExpiresAt  TIMESTAMP NOT NULL,
	) PRIMARY KEY (DeviceCode)`,

	`CREATE INDEX IF NOT EXISTS DeviceGrantsByUserCode ON DeviceGrants (UserCode)`,

	// ApiKeys backs the opaque, enterprise-scoped API-key credential (prefix
	// "jennah_sk_"): a long-lived, non-interactive credential for agents/CI. Like
	// Sessions, only the sha256 hash is stored (KeyHash), never the raw secret;
	// Last4 is a non-secret display fragment (last 4 chars) for listings. A key
	// resolves to a member-equivalent service principal scoped to EnterpriseId.
	// ExpiresAt/RevokedAt are nullable (NULL = non-expiring / active) and written
	// as app-side timestamps, so they need no allow_commit_timestamp; LastUsedAt
	// is a best-effort, out-of-band touch.
	`CREATE TABLE IF NOT EXISTS ApiKeys (
		KeyId           STRING(64) NOT NULL,
		KeyHash         STRING(64) NOT NULL,
		EnterpriseId    STRING(64) NOT NULL,
		CreatedByUserId STRING(64) NOT NULL,
		Label           STRING(256),
		Last4           STRING(16),
		CreatedAt       TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		LastUsedAt      TIMESTAMP,
		ExpiresAt       TIMESTAMP,
		RevokedAt       TIMESTAMP,
	) PRIMARY KEY (KeyId)`,

	// The per-request validation lookup is by KeyHash. UNIQUE enforces no hash
	// collision; STORING the fields ResolveAPIKey needs lets the hot path read
	// the whole key row from the index in one hit (the only extra read is the
	// enterprise's trial deadline, which is per-enterprise, not per-key).
	`CREATE UNIQUE INDEX IF NOT EXISTS ApiKeysByHash ON ApiKeys (KeyHash)
		STORING (EnterpriseId, CreatedByUserId, ExpiresAt, RevokedAt)`,

	`CREATE INDEX IF NOT EXISTS ApiKeysByEnterprise ON ApiKeys (EnterpriseId)`,

	// UpdatedAt/DeletedAt feed the control-plane cache poller — see the matching
	// note on Enterprises above. RevokeAPIKey is already a soft state (RevokedAt),
	// so a revoked key still exists as a row whose UpdatedAt bump propagates the
	// RevokedAt; DeletedAt marks a key removed outright (enterprise teardown) so
	// the poller emits a delete delta and followers evict the cached entry.
	`ALTER TABLE ApiKeys ADD COLUMN IF NOT EXISTS UpdatedAt TIMESTAMP OPTIONS (allow_commit_timestamp=true)`,
	`ALTER TABLE ApiKeys ADD COLUMN IF NOT EXISTS DeletedAt TIMESTAMP`,

	// Scopes is the RBAC permission scope set a key authenticates with — a subset
	// of the catalog fixed at creation (management-class permissions are barred),
	// stored as explicit "group.resource:action" strings. A NULL/empty array means
	// the key carries no explicit scope and resolves to the member-equivalent
	// default (see internal/authz.DefaultAPIKeyScopes), preserving pre-RBAC keys.
	// Added additively; the read/write plumbing (and adding Scopes to the
	// ApiKeysByHash STORING set + the control-plane cache row) lands with the RBAC
	// API-key RPC surface, since no RPC can set a non-default scope until then.
	`ALTER TABLE ApiKeys ADD COLUMN IF NOT EXISTS Scopes ARRAY<STRING(64)>`,

	// AgentSelectors is the key's AGENT reach (add-agent-access-control): the
	// second, orthogonal half of authorization. Scopes above says what kind of
	// operation the key may perform; these say on which agents, as agent selectors
	// (an exact AgentInstanceId, a "prefix.*" subtree, or "*" for the whole
	// enterprise). A NULL/empty array means the key reaches NO agent — unlike
	// Scopes, an absent value is NOT a member-equivalent default, because a key is
	// a service principal in its own right and never borrows the selectors of the
	// user who created it. That matters concretely: a key's effective permissions
	// are its Scopes, which can never include a management-class permission, so a
	// key can never hold agent.access:manage and therefore never qualifies for the
	// selector-check exemption — even one minted by a root or admin.
	//
	// Keys that existed at the 2026-08-01 cutover were backfilled to ['*'] once,
	// so no live credential lost reach at deploy. That backfill was removed
	// (fix-agent-selector-backfill): NULL now means "no agent reach", always.
	`ALTER TABLE ApiKeys ADD COLUMN IF NOT EXISTS AgentSelectors ARRAY<STRING(128)>`,

	// DatasetSelectors is the key's DATASET reach (add-app-datastore), the dataset
	// namespace's exact analog of AgentSelectors above — including the rule that an
	// absent value is NOT a default but "reaches no dataset", so an unscoped key
	// carrying the widened member-equivalent default (which now includes
	// datastore.data:read/write) still reaches nothing until a selector is set.
	//
	// This is what a "per-project key" is: a key whose DatasetSelectors names one
	// dataset. There is no bespoke DatasetId column on this table, deliberately —
	// that would be a second, weaker scoping mechanism beside a general one
	// (single-valued, keys-only, no containment rule, no way to scope a role).
	//
	// Not backfilled, for the reason given on Roles.DatasetSelectors.
	`ALTER TABLE ApiKeys ADD COLUMN IF NOT EXISTS DatasetSelectors ARRAY<STRING(128)>`,

	// SubjectSelectors is the key's SUBJECT reach (add-memory-scopes), the third
	// namespace and the analog of the two above, matched against a subject-kind
	// memory scope's id. Same grammar, same width (both scope kinds share one
	// identifier space, so a selector written for one is shaped like a selector for
	// the other), same NULL/empty = reaches NOTHING default. Granting "*" requires
	// agent.subjects:manage, which neither of the other two access permissions
	// confers.
	//
	// NOT BACKFILLED, for the reason DatasetSelectors is not: there is no
	// pre-existing subject reach to preserve, because no subject scope exists before
	// this change. Backfilling '*' would hand every custom role and live key blanket
	// reach over the enterprise's per-person memory, which is the most sensitive
	// thing the platform stores and the one an erasure obligation attaches to. A NULL
	// here is the correct, safe answer, and it is what makes this rollout need no
	// migration grant at all.
	`ALTER TABLE ApiKeys ADD COLUMN IF NOT EXISTS SubjectSelectors ARRAY<STRING(128)>`,

	// --- Billing (add-aws-marketplace-billing) ---
	//
	// BillingSubscriptions is an external subscription as its own record, keyed by
	// (Source, SubscriptionId) so the table is provider-neutral: a Stripe adapter
	// adds rows with a different Source rather than a second table.
	//
	// EnterpriseId is NULLABLE on purpose, and that is the load-bearing part of the
	// design. AWS bills a buyer from contract creation, not from registration, and
	// the entitlement event can arrive before the buyer has a jennah account at
	// all — so an unbound subscription is a normal, persistent state (a support
	// queue), never an error. Binding is what applies the tier.
	//
	// For AWS Marketplace, SubscriptionId is the agreement's LicenseArn. It is the
	// identity because one AWS account can hold SEVERAL simultaneous agreements for
	// the same product under Concurrent Agreements, so the buyer's account id
	// (AccountRef) identifies a customer, never a purchase. LegacyCustomerId holds
	// the deprecated CustomerIdentifier, which AWS does not populate for new
	// integrations — it is recorded so the row is not lossy if some offer type
	// still sets it, and no code path may depend on it being non-empty.
	//
	// OrderingToken is the last ordering token applied through authstore.SetTier
	// for this subscription (the authoritative-read timestamp in epoch nanos), kept
	// here as well so a stale replay is detectable per subscription and not only
	// per enterprise.
	//
	// State: unbound | active | pending_verification | needs_attention | cancelled.
	// The two non-obvious ones exist because an absence of entitlements is
	// ambiguous and a presence we cannot interpret is not a cancellation —
	// pending_verification is the D12 grace band, needs_attention is an unmapped
	// dimension or a quantity above one. Both hold the tier where it is.
	`CREATE TABLE IF NOT EXISTS BillingSubscriptions (
		Source           STRING(32) NOT NULL,
		SubscriptionId   STRING(512) NOT NULL,
		AccountRef       STRING(64),
		LegacyCustomerId STRING(256),
		ProductRef       STRING(64) NOT NULL,
		EnterpriseId     STRING(64),
		ResolvedTier     STRING(32),
		Quantity         INT64,
		OrderingToken    INT64,
		ExpiresAt        TIMESTAMP,
		State            STRING(32) NOT NULL,
		LastReadAt       TIMESTAMP,
		BoundAt          TIMESTAMP,
		BoundByUserId    STRING(64),
		CreatedAt        TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		UpdatedAt        TIMESTAMP OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (Source, SubscriptionId)`,

	// An enterprise may legitimately hold MORE than one subscription (a second team
	// buying separately, an early re-purchase, a channel-partner offer alongside a
	// direct one), so this is not unique — and the effective tier is the
	// highest-ranked across them. NULL_FILTERED keeps the unbound rows, which are
	// never looked up this way, out of the index entirely.
	`CREATE NULL_FILTERED INDEX IF NOT EXISTS BillingSubscriptionsByEnterprise
		ON BillingSubscriptions (EnterpriseId)`,

	// Serves both operational sweeps: the near-expiry reconcile band (State
	// 'active' or 'pending_verification' with ExpiresAt inside the window — the
	// band every monthly customer crosses each cycle) and the unbound-subscription
	// listing, which is small by definition because it is a support queue.
	`CREATE INDEX IF NOT EXISTS BillingSubscriptionsByStateAndExpiry
		ON BillingSubscriptions (State, ExpiresAt)`,

	// Activity bounds and the usage-reporting watermark (add-marketplace-overage-
	// metering). Usage is reported only for hours inside [ActiveFrom, EndedAt), so
	// overage used on another product before this subscription became active is
	// never billed against it.
	//
	// ActiveFrom is the first time the subscription became active while bound, and
	// EndedAt the time it moved to cancelled. Both are written once by the apply
	// path and never by a later read. Pre-existing active rows are backfilled from
	// BoundAt at migrate time (see BackfillBillingActivity).
	//
	// LastComputedHour is the start of the last hour the reporter has computed for
	// this subscription. It is the scan floor, not just a bookmark: the reporter
	// never looks before it, so it is initialized to the migration hour for rows
	// already active (no history is reported) and to the hour before ActiveFrom on
	// a later activation (the activation hour is reported). Only the reporter moves
	// it after that, inside the transaction that writes the hour's report row.
	`ALTER TABLE BillingSubscriptions ADD COLUMN IF NOT EXISTS ActiveFrom TIMESTAMP`,
	`ALTER TABLE BillingSubscriptions ADD COLUMN IF NOT EXISTS EndedAt TIMESTAMP`,
	`ALTER TABLE BillingSubscriptions ADD COLUMN IF NOT EXISTS LastComputedHour TIMESTAMP`,

	// BillingUsageReports is the outbox of hourly usage reports: one row per
	// computed hour of the billed subscription, written BEFORE anything is sent.
	// The key is the hour itself, so computing an hour twice (a restart, or a
	// second reporter during a leader handover) can never produce a second report.
	// The watermark advance in the same transaction is the primary guard, and the
	// key is the backstop if the two ever disagree.
	//
	// Every computed hour has a row, including an hour with nothing to bill, which
	// is State 'none'. Without it "no row" could not tell a computed zero hour from
	// one never computed.
	//
	// EndUnits is the enterprise's cumulative formation units for the month at the
	// end of the hour. The next hour starts from it, so each hour reads only its own
	// usage rather than the month to date.
	//
	// AllowanceUnits is the allowance the hour's overage was measured against, so a
	// billed hour can be traced to its arithmetic. It is also where the final hour of
	// a cancelled subscription takes its allowance from, because cancellation clears
	// the subscription's resolved tier.
	//
	// ProductRef is the product the record is sent under (one product per call), and
	// RecordTime the record's timestamp: the later of HourStart and the
	// subscription's ActiveFrom, because the provider refuses usage dated before the
	// agreement was active and one such record fails the whole batch.
	//
	// State: pending | sent | unbilled | none. pending moves to sent or unbilled and
	// never back. none and unbilled are terminal: an unbilled hour is never resent
	// or folded into a later one, so every failure bills less, never twice.
	`CREATE TABLE IF NOT EXISTS BillingUsageReports (
		Source           STRING(32) NOT NULL,
		SubscriptionId   STRING(512) NOT NULL,
		Dimension        STRING(64) NOT NULL,
		HourStart        TIMESTAMP NOT NULL,
		EnterpriseId     STRING(64) NOT NULL,
		AccountRef       STRING(64),
		ProductRef       STRING(64) NOT NULL,
		RecordTime       TIMESTAMP NOT NULL,
		Quantity         INT64 NOT NULL,
		EndUnits         INT64 NOT NULL,
		AllowanceUnits   INT64 NOT NULL,
		State            STRING(16) NOT NULL,
		Attempts         INT64 NOT NULL,
		LastError        STRING(MAX),
		MeteringRecordId STRING(256),
		CreatedAt        TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		SentAt           TIMESTAMP,
	) PRIMARY KEY (Source, SubscriptionId, Dimension, HourStart)`,

	// The sender's work queue: pending rows, oldest hour first.
	`CREATE INDEX IF NOT EXISTS BillingUsageReportsByStateAndHour
		ON BillingUsageReports (State, HourStart)`,

	// An enterprise's previous hour (the next hour's start units come from its
	// EndUnits), and the operator read by enterprise.
	`CREATE INDEX IF NOT EXISTS BillingUsageReportsByEnterprise
		ON BillingUsageReports (EnterpriseId, HourStart)`,

	// The enterprise's formation overage multiple, in halves: 4 means 2x the tier's
	// overage unit band. NULL means the default (entitlements.DefaultOverageMultipleHalves,
	// 0x / opt-in), so the default can move without rewriting rows. Integers keep validation and
	// SQL free of float equality, and half steps are as fine as the console offers.
	// The range is 0 to 20, enforced where it is written.
	`ALTER TABLE Enterprises ADD COLUMN IF NOT EXISTS OverageMultipleHalves INT64`,

	// OverageCapChanges records every change to OverageMultipleHalves: who made it,
	// from what, to what, and when. Raising the multiple commits the enterprise to
	// more spend, so each change is attributable to a signed-in root or
	// administrator. Written in the same transaction as the change itself.
	`CREATE TABLE IF NOT EXISTS OverageCapChanges (
		EnterpriseId STRING(64) NOT NULL,
		ChangedAt    TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		UserId       STRING(64) NOT NULL,
		OldHalves    INT64,
		NewHalves    INT64 NOT NULL,
	) PRIMARY KEY (EnterpriseId, ChangedAt)`,

	// BillingEvents is the durable, de-duplicated record of every provider
	// notification, appended BEFORE any state change so a crash between the append
	// and the apply redelivers rather than loses. (Source, EventId) is the dedupe
	// key: delivery is at-least-once, so a duplicate short-circuits here.
	//
	// Payload is retained verbatim and is never parsed for entitlement content — an
	// event identifies which license changed, not what it changed to, so the tier
	// always comes from an authoritative re-read. The payload exists for support
	// and audit.
	//
	// SubscriptionId may be empty: an event can arrive for an agreement that has no
	// record yet, and that event is retained rather than discarded precisely
	// because it is evidence of revenue the system has not caught up with.
	`CREATE TABLE IF NOT EXISTS BillingEvents (
		Source         STRING(32) NOT NULL,
		EventId        STRING(256) NOT NULL,
		EventType      STRING(128),
		SubscriptionId STRING(512),
		Payload        STRING(MAX),
		ReceivedAt     TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		ProcessedAt    TIMESTAMP,
		Outcome        STRING(64),
	) PRIMARY KEY (Source, EventId)`,

	// Per-subscription history in order of receipt, for the operator surface.
	`CREATE INDEX IF NOT EXISTS BillingEventsBySubscription
		ON BillingEvents (Source, SubscriptionId, ReceivedAt)`,

	// CustomerRef is the provider's CUSTOMER identifier, recorded alongside the
	// subscription identity because a notification may carry only one of the two.
	//
	// AWS Marketplace's SNS notifications carry `customer-identifier` and no
	// LicenseArn (confirmed against production, 2026-07-31), so every event was
	// landing with a NULL SubscriptionId and became unreachable from the
	// per-subscription history an operator investigates — the payloads were kept
	// but orphaned. Events are recorded BEFORE resolution, deliberately, so the
	// only identifier available at write time is whichever one the payload had;
	// storing both is what makes the record findable either way.
	`ALTER TABLE BillingEvents ADD COLUMN IF NOT EXISTS CustomerRef STRING(256)`,
	`CREATE NULL_FILTERED INDEX IF NOT EXISTS BillingEventsByCustomer
		ON BillingEvents (Source, CustomerRef, ReceivedAt)`,

	// BillingRegistrations holds the short-lived, single-use handles minted when a
	// registration token is resolved but the buyer has not yet signed in. Only the
	// sha256 hash is stored, matching Sessions/ApiKeys/Invitations: a database read
	// must not yield a usable handle.
	//
	// The handle is a bearer capability — whoever presents it attaches that
	// subscription to THEIR active enterprise — because AWS gives us no proof of the
	// buyer's jennah identity. ConsumedByUserId/ConsumedByEnterpriseId are what make
	// a mis-bind attributable and therefore repairable by an operator.
	`CREATE TABLE IF NOT EXISTS BillingRegistrations (
		HandleHash             STRING(64) NOT NULL,
		Source                 STRING(32) NOT NULL,
		SubscriptionId         STRING(512) NOT NULL,
		CreatedAt              TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		ExpiresAt              TIMESTAMP NOT NULL,
		ConsumedAt             TIMESTAMP,
		ConsumedByUserId       STRING(64),
		ConsumedByEnterpriseId STRING(64),
	) PRIMARY KEY (HandleHash)`,

	// Memory vocabularies (add-memory-ontology): the entity classes and relation
	// types formed memory is classified against, per enterprise and optionally per
	// scope.
	//
	// ScopeId = '' IS THE ENTERPRISE-LEVEL DEFAULT. It cannot collide with a scope
	// override because a scope identifier naming a real scope is non-empty by
	// construction, so the empty string is a value the scope-creation path can never
	// produce. This is why there is no Level discriminator column: the key already
	// makes the distinction unambiguously, and a discriminator would cost a wider
	// key or a second lookup to say what '' already says.
	//
	// Vocabulary is a DOCUMENT rather than normalized Classes/Relations/Signatures
	// tables. It is read whole, written whole, and replaced wholesale, it is tens of
	// entries rather than thousands, and nothing ever asks about one class in
	// isolation. A document makes replacement atomic by construction and resolution
	// one row read. (The schema catalog is normalized for the opposite reason: it
	// resolves ONE logical identifier at a time against a large set.)
	//
	// The absent/empty/present trichotomy falls out of storage with no extra column:
	//
	//   no row                  -> absent  -> inherit (enterprise row, may also be absent)
	//   row, classes non-empty  -> present -> use it, REPLACING the enterprise vocabulary
	//   row, classes empty      -> empty   -> classification explicitly off for this scope
	//
	// So an EMPTY declaration writes a row and a removal deletes one, and the two are
	// different outcomes.
	//
	// Removal is a HARD delete, and there is NO DeletedAt tombstone. This table is
	// deliberately outside cpcache (design D10), so nothing polls it for deletions
	// and a tombstone would be a row nobody ever collects -- the collection problem
	// AgentDirectory and DatasetDirectory already have. The timestamps are operator
	// bookkeeping, not cache watermarks; they carry allow_commit_timestamp because
	// the commit instant is the honest answer for "when was this declared", not
	// because anything polls them.
	`CREATE TABLE IF NOT EXISTS MemoryVocabularies (
		EnterpriseId STRING(64) NOT NULL,
		ScopeId      STRING(128) NOT NULL,
		Vocabulary   JSON,
		CreatedAt    TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		UpdatedAt    TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (EnterpriseId, ScopeId)`,

	// BYO formation models (add-byo-formation-model). An enterprise on a paid plan
	// may run memory formation on a model it owns: Bedrock in its AWS account, or
	// Vertex in its GCP project. None of these tables holds a secret; every value is
	// an identifier the customer already shares with whoever administers their
	// account.
	//
	// FormationModelSetup is what the platform ISSUES before a model can be set, per
	// enterprise and provider: for bedrock the external ID the customer writes into
	// their role's trust policy, for vertex the email of the service account the
	// platform created for this enterprise. Generated once and never changed while
	// the enterprise exists (design D4): a customer's trust policy names the value,
	// and changing it would silently revoke the access they granted.
	`CREATE TABLE IF NOT EXISTS FormationModelSetup (
		EnterpriseId        STRING(64) NOT NULL,
		Provider            STRING(16) NOT NULL,
		ExternalId          STRING(128),
		ServiceAccountEmail STRING(256),
		CreatedAt           TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (EnterpriseId, Provider)`,

	// FormationModels is the enterprise's one BYO model, absent when it has none.
	//
	// READ STRONGLY ON EVERY FORMATION, by primary key, and deliberately outside
	// cpcache (design D6): a stale "no row" would run a formation on the platform's
	// model after the enterprise set its own, which is exactly the silent fallback
	// this feature forbids.
	//
	// Version changes on every set and is never reused after a remove (it continues
	// from FormationModelChanges), so a model the serving process built for an
	// earlier configuration is never used for a later one.
	//
	// ExternalId and ServiceAccountEmail are COPIED from FormationModelSetup when the
	// model is set, so a formation needs this one read and not two. Safe to copy
	// because the setup values never change once issued.
	`CREATE TABLE IF NOT EXISTS FormationModels (
		EnterpriseId        STRING(64) NOT NULL,
		Provider            STRING(16) NOT NULL,
		ExternalId          STRING(128),
		ServiceAccountEmail STRING(256),
		RoleArn         STRING(2048),
		AwsRegion       STRING(32),
		VertexProject   STRING(64),
		VertexLocation  STRING(64),
		Model           STRING(512) NOT NULL,
		ThinkingLevel   STRING(16),
		MaxOutputTokens INT64,
		Version         INT64 NOT NULL,
		UpdatedAt       TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		UpdatedBy       STRING(64) NOT NULL,
	) PRIMARY KEY (EnterpriseId)`,

	// FormationModelChanges records every set and remove: who, when, and what the
	// model became (a remove records the version it removed). Written in the same
	// transaction as the change, like OverageCapChanges, because choosing which
	// model reads every conversation the enterprise forms is a decision an
	// administrator must be attributable for.
	`CREATE TABLE IF NOT EXISTS FormationModelChanges (
		EnterpriseId    STRING(64) NOT NULL,
		ChangedAt       TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		UserId          STRING(64) NOT NULL,
		Action          STRING(16) NOT NULL,
		Version         INT64 NOT NULL,
		Provider        STRING(16),
		RoleArn         STRING(2048),
		AwsRegion       STRING(32),
		VertexProject   STRING(64),
		VertexLocation  STRING(64),
		Model           STRING(512),
		ThinkingLevel   STRING(16),
		MaxOutputTokens INT64,
	) PRIMARY KEY (EnterpriseId, ChangedAt DESC)`,

	// Claude API formation models (add-byo-anthropic-formation-model), the one BYO
	// provider whose credential is a customer secret. THE KEY IS NOT HERE, and must
	// never be: it is held in Secret Manager, one secret per enterprise, and these
	// columns hold only what names it.
	//
	// AnthropicSecretVersion is the FULL NAME OF A NUMBERED VERSION
	// (projects/P/secrets/S/versions/N), never `latest`: the row then names exactly
	// the key a formation uses, so a rotation whose row write failed never takes
	// effect, and a formation that strongly reads the new row reads the new key.
	// AnthropicKeyHint is the key's last four characters, the only part of it any
	// read returns. InferenceGeo is where the Claude API runs inference, sent on
	// every call when set.
	`ALTER TABLE FormationModels ADD COLUMN IF NOT EXISTS AnthropicSecretVersion STRING(512)`,
	`ALTER TABLE FormationModels ADD COLUMN IF NOT EXISTS AnthropicKeyHint STRING(8)`,
	`ALTER TABLE FormationModels ADD COLUMN IF NOT EXISTS InferenceGeo STRING(32)`,
	// The audit records the hint and the geography, so a rotation is attributable
	// to who made it and which key it installed, without recording the key.
	`ALTER TABLE FormationModelChanges ADD COLUMN IF NOT EXISTS AnthropicKeyHint STRING(8)`,
	`ALTER TABLE FormationModelChanges ADD COLUMN IF NOT EXISTS InferenceGeo STRING(32)`,

	// OpenAI-compatible formation models (agentgateway, vLLM, SGLang, Ollama, or
	// OpenAI). The optional API key is sealed at rest with AES-256-GCM (base64url)
	// bound to the enterprise ID; only the last four characters (OpenAIKeyHint)
	// are exposed on reads or recorded in FormationModelChanges.
	`ALTER TABLE FormationModels ADD COLUMN IF NOT EXISTS OpenAIBaseUrl STRING(1024)`,
	`ALTER TABLE FormationModels ADD COLUMN IF NOT EXISTS OpenAISealedKey STRING(2048)`,
	`ALTER TABLE FormationModels ADD COLUMN IF NOT EXISTS OpenAIKeyHint STRING(8)`,
	`ALTER TABLE FormationModelChanges ADD COLUMN IF NOT EXISTS OpenAIBaseUrl STRING(1024)`,
	`ALTER TABLE FormationModelChanges ADD COLUMN IF NOT EXISTS OpenAIKeyHint STRING(8)`,

	// RippleOrgs maps a Ripple org (MSP) to the one jennah enterprise its users
	// sign in to (add-ripple-login). The primary key on RippleOrgId is what makes
	// two racing first sign-ins from the same org produce one enterprise: the
	// loser's insert aborts and its retry reads the winner's row.
	`CREATE TABLE IF NOT EXISTS RippleOrgs (
		RippleOrgId  STRING(64) NOT NULL,
		EnterpriseId STRING(64) NOT NULL,
		CreatedAt    TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (RippleOrgId)`,

	// RippleLoginAttempts counts failed Ripple sign-ins per key in a fixed
	// window, so jennah stops relaying before Ripple's own 5-in-30-minutes
	// lockout, consistently across MIG instances. Key is "u:<sha256 of the
	// lowercased username>" or "ip:<client address>": usernames are not stored.
	// The TTL only garbage-collects; window expiry is enforced in code.
	`CREATE TABLE IF NOT EXISTS RippleLoginAttempts (
		Key         STRING(128) NOT NULL,
		Failures    INT64 NOT NULL,
		WindowStart TIMESTAMP NOT NULL,
	) PRIMARY KEY (Key),
	  ROW DELETION POLICY (OLDER_THAN(WindowStart, INTERVAL 1 DAY))`,

	// BundleGrants record what Alphaus provides an enterprise under a contract
	// made outside jennah, such as managed agents included with a Ripple
	// contract (add-ripple-bundle-grant). Written only by operator commands;
	// rows are revoked, never deleted, so the history stays reviewable.
	// AlertedSteps records which expiry alerts went out (30d, 7d, lapsed).
	`CREATE TABLE IF NOT EXISTS BundleGrants (
		EnterpriseId STRING(64) NOT NULL,
		GrantId      STRING(64) NOT NULL,
		GrantName    STRING(64) NOT NULL,
		Source       STRING(64) NOT NULL,
		ContractRef  STRING(256) NOT NULL,
		StartsAt     TIMESTAMP NOT NULL,
		EndsAt       TIMESTAMP NOT NULL,
		TierSet      STRING(32),
		GrantedBy    STRING(256) NOT NULL,
		Reason       STRING(MAX) NOT NULL,
		RevokedAt    TIMESTAMP OPTIONS (allow_commit_timestamp=true),
		RevokedBy    STRING(256),
		RevokeReason STRING(MAX),
		AlertedSteps ARRAY<STRING(16)> NOT NULL,
		CreatedAt    TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (EnterpriseId, GrantId)`,

	// RotatedAt marks when a refresh session was first rotated so parallel
	// refreshes with the replaced token can succeed for authstore.RotationGrace
	// (30s) without deleting the row immediately.
	`ALTER TABLE Sessions ADD COLUMN IF NOT EXISTS RotatedAt TIMESTAMP`,

	// --- MCP OAuth 2.1 authorization server (add-mcp-oauth) ---

	// OAuthClients stores RFC 7591 dynamically registered clients and cached
	// Client ID Metadata Document (CIMD) clients. ClientId is STRING(512) to
	// accommodate HTTPS metadata URLs.
	`CREATE TABLE IF NOT EXISTS OAuthClients (
		ClientId         STRING(512) NOT NULL,
		ClientSecretHash STRING(64),
		ClientName       STRING(256),
		ClientUri        STRING(2048),
		RedirectUris     ARRAY<STRING(2048)>,
		TokenAuthMethod  STRING(64) NOT NULL,
		IsCIMD           BOOL NOT NULL,
		CreatedAt        TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		LastUsedAt       TIMESTAMP,
	) PRIMARY KEY (ClientId)`,

	// OAuthAuthRequests stores short-lived pending authorization requests and
	// single-use authorization codes (hashed with SHA-256).
	`CREATE TABLE IF NOT EXISTS OAuthAuthRequests (
		RequestId           STRING(64) NOT NULL,
		ClientId            STRING(512) NOT NULL,
		RedirectUri         STRING(2048) NOT NULL,
		CodeChallenge       STRING(256) NOT NULL,
		CodeChallengeMethod STRING(16) NOT NULL,
		State               STRING(2048),
		Resource            STRING(2048),
		Scope               STRING(2048),
		CodeHash            STRING(64),
		GrantId             STRING(64),
		ExpiresAt           TIMESTAMP NOT NULL,
		ConsumedAt          TIMESTAMP,
		CreatedAt           TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (RequestId)`,

	`CREATE UNIQUE NULL_FILTERED INDEX IF NOT EXISTS OAuthAuthRequestsByCodeHash
		ON OAuthAuthRequests (CodeHash)`,

	// OAuthGrants stores user-consented delegated grants binding an MCP client
	// to an enterprise, permission bounds, selector reach, and pinned write targets.
	`CREATE TABLE IF NOT EXISTS OAuthGrants (
		GrantId            STRING(64) NOT NULL,
		UserId             STRING(64) NOT NULL,
		EnterpriseId       STRING(64) NOT NULL,
		ClientId           STRING(512) NOT NULL,
		ClientName         STRING(256),
		Scopes             ARRAY<STRING(64)>,
		AgentSelectors     ARRAY<STRING(128)>,
		DatasetSelectors   ARRAY<STRING(128)>,
		SubjectSelectors   ARRAY<STRING(128)>,
		MemoryScope        STRING(128),
		Approvers          ARRAY<STRING(320)>,
		Quorum             STRING(16),
		ApprovalTTLSeconds INT64,
		Resource           STRING(2048),
		CreatedAt          TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		LastUsedAt         TIMESTAMP,
		RevokedAt          TIMESTAMP,
	) PRIMARY KEY (GrantId)`,

	`CREATE INDEX IF NOT EXISTS OAuthGrantsByUserEnterprise
		ON OAuthGrants (UserId, EnterpriseId)`,

	`CREATE INDEX IF NOT EXISTS OAuthGrantsByEnterprise
		ON OAuthGrants (EnterpriseId)`,

	`CREATE INDEX IF NOT EXISTS OAuthGrantsByClient
		ON OAuthGrants (ClientId)`,

	// OAuthTokens stores SHA-256 hashes of opaque jennah_oat_ access tokens and
	// jennah_ort_ rotating refresh tokens.
	`CREATE TABLE IF NOT EXISTS OAuthTokens (
		TokenHash STRING(64) NOT NULL,
		GrantId   STRING(64) NOT NULL,
		Kind      STRING(16) NOT NULL,
		FamilyId  STRING(64) NOT NULL,
		ExpiresAt TIMESTAMP NOT NULL,
		RotatedAt TIMESTAMP,
		RevokedAt TIMESTAMP,
		CreatedAt TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (TokenHash)`,

	`CREATE INDEX IF NOT EXISTS OAuthTokensByGrant
		ON OAuthTokens (GrantId)`,

	`CREATE INDEX IF NOT EXISTS OAuthTokensByFamily
		ON OAuthTokens (FamilyId)`,

	// --- Verified email domains for explicit domain team join (add-domain-team-join) ---

	// EnterpriseDomains stores DNS-TXT-verifiable email domains owned by an
	// enterprise. Many-to-1 by design: there is no global unique index on Domain,
	// so multiple enterprises may independently verify the same domain.
	`CREATE TABLE IF NOT EXISTS EnterpriseDomains (
		DomainId          STRING(64) NOT NULL,
		EnterpriseId      STRING(64) NOT NULL,
		Domain            STRING(255) NOT NULL,
		Status            STRING(16) NOT NULL,
		VerificationToken STRING(128) NOT NULL,
		CreatedByUserId   STRING(64) NOT NULL,
		VerifiedAt        TIMESTAMP,
		CreatedAt         TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
		UpdatedAt         TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp=true),
	) PRIMARY KEY (DomainId)`,

	`CREATE UNIQUE INDEX IF NOT EXISTS EnterpriseDomainsByEnterpriseDomain
		ON EnterpriseDomains (EnterpriseId, Domain)`,

	`CREATE INDEX IF NOT EXISTS EnterpriseDomainsByDomain
		ON EnterpriseDomains (Domain)`,
}
