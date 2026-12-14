// Memory-scope helpers for the console: the rules about a scope's KIND, the
// caller-facing reading of a refused creation, and the id grammar a creation form
// pre-validates. Framework-neutral (no "server-only"), no React, so a server page,
// a client component and a test all read the same rules.
//
// NOT to be confused with ./scopes.ts, which is about API-key permission SCOPES (a
// key's permission set). Two unrelated meanings of one word arrived from two
// directions: the platform calls a memory scope a "scope", and OAuth-style
// permission bundles are also "scopes". Everything here says memory or subject.
//
// The backend is the authority for all of it. These mirror it so a form can present
// the choice honestly and reject a typo without a round trip; they are never the
// only check.

// ScopeKind is the wire enum for a memory scope's kind, mirrored here so a
// framework-neutral module can talk about kinds without importing the server-only
// transport.
export type ScopeKind = "SCOPE_KIND_AGENT" | "SCOPE_KIND_SUBJECT";

// scopeKindOf normalizes a raw wire kind.
//
// An absent or unrecognized value resolves to AGENT, matching the platform exactly:
// a directory row written before the kind column existed resolves as agent kind
// there (agentstore.ScopeKindOf), because no scope of any other kind could have
// existed before the kind did. So an omitted field describes an agent workspace,
// not an unknown third state, and inventing a third state here would put a value on
// screen the platform cannot produce.
export function scopeKindOf(raw: unknown): ScopeKind {
  return raw === "SCOPE_KIND_SUBJECT" ? "SCOPE_KIND_SUBJECT" : "SCOPE_KIND_AGENT";
}

// isSubject is the predicate the views branch on, so the string comparison lives in
// one place.
export function isSubject(kind: ScopeKind): boolean {
  return kind === "SCOPE_KIND_SUBJECT";
}

// scopeKindLabel is how a kind is written in the UI.
export function scopeKindLabel(kind: ScopeKind): string {
  return isSubject(kind) ? "Subject" : "Agent";
}

// MAX_SCOPE_ID_LEN mirrors authz.MaxAgentIDLen, which governs a scope id of either
// kind: one validator on the backend for both kinds, so one here too.
export const MAX_SCOPE_ID_LEN = 128;

// SCOPE_ID_RE mirrors authz.IsValidResourceID. The charset is load-bearing rather
// than cosmetic: "." is the selector hierarchy separator, so an id able to carry a
// selector metacharacter could be crafted to collide with a pattern and widen
// access, and "/" is excluded because the id binds as a single REST path segment.
const SCOPE_ID_RE = /^[a-z0-9]([a-z0-9._-]*[a-z0-9])?$/;

// validateScopeId returns null when s is a usable scope id, or a human-readable
// reason it is not. This is the id of a scope being CREATED, not a selector, so no
// wildcard form is allowed.
export function validateScopeId(s: string): string | null {
  if (!s) return "Scope ID cannot be empty.";
  if (s.length > MAX_SCOPE_ID_LEN) {
    return `Scope ID cannot exceed ${MAX_SCOPE_ID_LEN} characters.`;
  }
  if (!SCOPE_ID_RE.test(s)) {
    return 'Scope ID must be lowercase letters, digits, ".", "_" or "-", starting and ending with a letter or digit.';
  }
  return null;
}

// createScopeFailure reads a refused creation back to the caller.
//
// The three refusals mean genuinely different things and each has a different next
// step, which is why this is a mapping and not one generic message:
//
//   409 the id is already in use. Both kinds share ONE identifier space per
//       enterprise, so the scope holding it may be an agent workspace, and saying
//       "invalid id" here would send someone off to fix a perfectly good id.
//   403 no selector the caller holds covers the id IN THE REQUESTED KIND'S
//       NAMESPACE. Subject reach is granted separately from agent reach and is empty
//       by default on every role and key, so this is the expected refusal for a
//       caller who has never been granted any, and the message has to name the
//       namespace rather than talk about access in general.
//   400 the id or the region is not acceptable to the platform.
//
// The platform's own message is passed through as `detail` where there is one; this
// supplies the sentence that says what to do about it.
export function createScopeFailure(status: number, kind: ScopeKind): string {
  const noun = isSubject(kind) ? "subject scope" : "agent workspace";
  switch (status) {
    case 409:
      return (
        `That ID is already in use. Agent workspaces and subject scopes share ` +
        `one ID space across the enterprise.`
      );
    case 403:
      return isSubject(kind)
        ? `You do not have subject reach covering that ID. Subject reach is configured ` +
          `separately in the subject namespace and is not granted by default.`
        : `You do not have agent reach covering this ID.`;
    case 400:
      return `Could not create the ${noun}. Please check the ID and region.`;
    default:
      return `Could not create the ${noun}.`;
  }
}

// --- refusing a NAMED scope ---

// namedScopeRefusal maps the platform's refusal of an operation on a scope the caller
// NAMED onto the answer this console gives the browser, or null when the status is not
// a refusal of that kind and the caller should fall through to its own handling.
//
// It exists because the platform distinguishes two cases the console must not: asked
// for a scope that exists but is unreachable it answers 403, and for one that does not
// exist it answers 404. Forwarding both verbatim turns this route into an existence
// oracle, and for a SUBJECT scope the identifier is a person, so the question it
// answers for free is "is this person known to this enterprise". The platform leaking
// it is a separate defect (`agent-access-selectors` forbids "an error that
// distinguishes 'not visible to you' from 'does not exist'"); the console cannot fix
// that, but it must not pass it on.
//
// So this collapses 403 into the 404, which is the direction that discloses nothing:
// a caller who may not reach a scope learns exactly what a caller naming a typo does.
//
// The cost is accepted knowingly. A 403 can also mean the caller reaches the scope but
// lacks the PERMISSION for the verb, and that case is now reported as not-found. It is
// not a case the console's own flow produces, because both surfaces gate on the
// capability before offering the operation: the listing and detail page require
// `agent.agents:read` before any point read, and the destroy control renders only with
// `agent.agents:delete`. A direct API caller can reach it, and mildly misreading their
// refusal is worth more than leaving the oracle open.
//
// Every verb addressing a named scope must use this, not just the read. An oracle
// closed on GET and left open on DELETE is not closed: the prober simply changes verb.
export function namedScopeRefusal(
  platformStatus: number,
): { status: number; error: string } | null {
  if (platformStatus === 404 || platformStatus === 403) {
    return { status: 404, error: "not_found" };
  }
  return null;
}

// --- destruction copy ---
//
// Destroying a scope erases every memory row beneath it in one transaction with no
// undo. The three sentences below are the whole caller-facing account of that, and
// they live here rather than inside a component for two reasons: one destruction
// control serves both kinds, so the kind-dependent wording has to be a value rather
// than a branch in JSX; and this is copy whose accuracy is a platform property, so it
// belongs somewhere a test can read it.

// erasureScope describes WHAT a destruction removes. Identical for both kinds,
// because the cascade is identical: the scope row and everything interleaved beneath
// it, in one transaction.
export function erasureScope(kind: ScopeKind): string {
  const noun = isSubject(kind) ? "subject" : "workspace";
  return (
    `Permanently deletes this ${noun} and every memory row beneath it (execution logs, ` +
    `vector chunks, and graph nodes and edges) in one transaction. There is no undo.`
  );
}

// erasureLimit states what a destruction does NOT reach, and returns null where there
// is nothing to add.
//
// For a SUBJECT this is the sentence that has to be on the surface rather than only in
// the documentation. A subject scope exists so that everything the platform holds
// about one entity has one place to be erased from, and someone answering a
// right-to-be-forgotten request from this control needs to know its limit BEFORE they
// use it as their answer: an agent workspace that independently recorded something
// about the same subject is untouched by this, because that memory belongs to the
// workspace's scope and not to the subject's.
//
// It says "subject" rather than "person" on purpose. A subject is any durable entity
// (an end user, a customer account, a team), and asserting personhood here would be
// wrong for the others while adding nothing for the one case where it holds: what
// makes the sentence matter is that the erasure is INCOMPLETE, not who it is about.
//
// For an AGENT there is no equivalent, and inventing a symmetrical caveat would be
// noise: nobody destroys a workspace as a compliance act.
export function erasureLimit(kind: ScopeKind): string | null {
  if (!isSubject(kind)) return null;
  return (
    `This erases memory held in this subject scope. It does not reach memory an ` +
    `agent workspace recorded separately about the same subject, which remains in ` +
    `that workspace.`
  );
}

// erasureGate explains what the typed-id box is for, and what it is NOT for.
//
// The identification of a destruction's target is the READ-BACK the detail page
// renders from the platform's own response (kind, region, creation instant). Retyping
// an identifier the caller already had proves nothing: the mistake being guarded
// against is a wrong identifier that exists, and retyping it repeats the mistake
// exactly. So the box is an arming gate, and this sentence keeps it from reading as
// the check.
export function erasureGate(kind: ScopeKind): string {
  const noun = isSubject(kind) ? "subject" : "agent";
  const fields = isSubject(kind)
    ? "kind, region and creation date"
    : "region and creation date";
  return (
    `Verify the ${fields} above match the ${noun} to delete. Typing the ID ` +
    `only unlocks the button; it cannot tell you if this is the right ${noun}.`
  );
}

// erasureUnavailable is what a destruction says when the platform refused it with a
// not-found, which since `namedScopeRefusal` covers four situations at once: the scope
// is already gone, it never existed, the caller cannot reach it, or the caller lacks
// the permission for the verb.
//
// It exists because the alternative is a lie. This outcome used to be read as "already
// gone, which is the outcome that was asked for" and rendered as a receipt, and that
// was defensible only while the platform's 403 arrived separately. Now that an
// unreachable scope is deliberately indistinguishable from an absent one, a receipt
// here would attest an erasure to someone whose delete was REFUSED, and the commit
// instant being the platform's only attestation is the whole reason this panel exists.
//
// It names both readings rather than guessing, exactly as the identifier lookup does,
// and it does not claim the memory is gone: for the caller who was refused, it is not.
export function erasureUnavailable(kind: ScopeKind): string {
  const noun = isSubject(kind) ? "subject" : "agent workspace";
  return (
    `No ${noun} with that ID is accessible, so nothing was erased. It may already ` +
    `have been deleted, or your account may not reach it.`
  );
}

// erasureReceipt is what the platform attests to after a destruction: the instant it
// committed, and nothing else.
//
// It reports NO counts, and the omission is deliberate rather than a gap to fill in
// later. The platform makes no itemised erasure claim on any surface
// (drop-erasure-counts), so there is nothing to render, and a figure the console
// assembled itself (from a listing it read earlier, say) would read as
// platform-attested evidence of an erasure the platform never attested to. `at` is
// pre-formatted by the caller, which owns the reader's locale.
export function erasureReceipt(kind: ScopeKind, at: string): string {
  const noun = isSubject(kind) ? "subject" : "workspace";
  if (!at) {
    // The receipt arrived without a timestamp. Say what is known rather than
    // printing an empty instant or inventing "just now": the commit time IS the
    // attestation, so its absence is worth being plain about.
    return `The ${noun} and its memory were erased. The platform reported no commit instant.`;
  }
  return `The ${noun} and its memory were erased at ${at}.`;
}
