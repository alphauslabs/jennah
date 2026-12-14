// Package cognition forms agent memory from raw conversation: it extracts
// candidate facts and relationships from submitted turns with a language model,
// recalls what the workspace already holds near each candidate, decides per
// candidate whether it is new, a revision, or already known, and translates those
// decisions into ONE memory commit.
//
// IT IS A CLIENT OF THE MEMORY SUBSTRATE, NOT A SECOND WAY INTO IT. This is the
// package's defining constraint and the reason it exists as its own package rather
// than as helpers inside the memory service. Everything it reads and writes goes
// through the same clamped paths a caller's own `memory:query` and `memory:commit`
// take, with the request's own identity: it holds no privileged store path, no
// exemption from the (EnterpriseId, AgentInstanceId) clamp, and no way to reach a
// workspace other than the route's. The platform keeps exactly ONE auditable
// isolation boundary, and formation does not add a second.
//
// Concretely, that means this package MUST NOT acquire a direct agentstore write
// path of its own. A static check enforces it, in the spirit of the tenancy scan
// and TestGraphStmtAlwaysClamped: the guarantee is worth a test, not a comment.
//
// EVERYTHING THE MODEL EMITS IS UNTRUSTED. The extractor reads caller-supplied
// conversation text, which an agent's end users can put anything into, including
// instructions aimed at the extractor. Three mitigations stack, and the order
// matters: the response schema has no field for a tenant, a workspace, or a clamp
// column, so the model is structurally unable to name one; every value that clears
// the schema is validated against the same rules the equivalent caller-supplied
// value faces on a commit; and the clamp is applied by the gateway from the token
// and the route regardless of anything the model said.
//
// What remains after all three is that whoever controls the conversation can cause
// FALSE MEMORIES in the workspace that conversation belongs to. That is not a
// tenancy breach and it is not fixable in general: it is inherent to letting a
// model decide what to remember. The answer is auditability rather than prevention:
// the receipt records every decision, and the turns are stored alongside the memory
// they produced.
//
// A FORMATION IS ANCHORED IN WHEN ITS CONVERSATION TOOK PLACE, not in when it ran.
// The request may declare that instant; absent one, it is the receipt time, which is
// what the platform assumed before the field existed. The instant is the valid-time
// start of what a declared formation writes and the boundary of every revision it
// makes, so memory formed from an old conversation is valid from when the
// conversation happened rather than from ingest.
//
// It is also what makes a REVISION decidable. A revision retires the memory it
// names, and deciding that one statement replaces another requires knowing which is
// later. Reconciliation is shown the instant and each recalled memory's valid-time
// start, and the commit stage independently refuses a revision that would retire a
// memory newer than the conversation: a transcript recounting history states an
// OLDER fact, and treating it as a revision would retire the current one while
// reporting success. That refusal is a rejected candidate on the receipt, never a
// decision quietly reinterpreted, on the same principle as the paragraph above.
package cognition
