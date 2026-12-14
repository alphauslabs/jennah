// Package redact is the seam through which caller-supplied content passes before
// the platform renders it into something that leaves the building.
//
// IT CONTAINS NO DETECTOR, AND NONE IS PLANNED. `add-secrets-redaction` was the change
// that would have supplied one (a betterleaks-backed engine with a per-enterprise
// redact / reject / off policy). It was withdrawn on 2026-08-14; see the
// `drop-secrets-redaction` change for the grounds and for what a future detector would
// cost. Do not "fix" this by adding a pattern set here. A second, weaker matcher is the
// parallel implementation the withdrawn change existed to avoid, and it would make the
// mail path look protected while covering a fraction of what a maintained rule set
// covers. Wiring a real engine behind this interface is a change, with a decision
// behind it, not a drive-by.
//
// So what ships is the SHAPE and not the substance: an interface, a no-op
// implementation, and a required argument at the call sites that matter. The value of
// that is not protection, since None{} protects nothing. It is that the egress path
// has one named place a detector goes, that no call site can quietly bypass it, and
// that turning scrubbing off is a visible act rather than an omission. That shape is
// what the `email-delivery` capability's seam requirement is written against.
//
// WHY AN EGRESS SCRUB WOULD NOT BE REDUNDANT with a write-path one, if either existed.
// This outlived the change it was written for, because it constrains any future
// detector wired here:
//
//   - A storage policy is the enterprise's choice about THEIR OWN database, and `off`
//     is a legitimate setting. That choice cannot extend to what the platform puts in
//     an envelope and hands to a third party: an approval can name an external
//     approver outside the enterprise entirely. Whatever is wired here MUST NOT be
//     selected by a storage-side switch.
//   - Approval content never passes through `memory:commit`, so a write-path detector
//     would never see it.
//
// Today, and until some future change decides otherwise, an approval payload reaches
// an approver's mailbox exactly as the agent wrote it. That is the documented
// contract, not a gap: `docs/docs/approvals.md` says so to callers, and the
// `email-delivery` disclosure requirement is what obliges it to keep saying so.
package redact

// Scrubber masks likely credentials in caller-supplied text.
//
// The interface is the point of this package. The only implementation is None, and
// no change owns supplying another; an implementation that masks something would make
// the interface mean what its name says.
type Scrubber interface {
	// Scrub returns the text with any detected credential replaced by a mask, and
	// how many replacements were made.
	//
	// It MUST NOT return an error. A detector failure must not be able to block an
	// approval — a human waiting to be asked something is not served by a mail path
	// that refuses to render — and a partial scrub is never a reason to fall back to
	// mailing the unscrubbed original.
	Scrub(s string) (masked string, n int)
}

// None passes text through untouched.
//
// It exists so that "this path does not scrub" is something a caller has to WRITE
// DOWN. A nil interface or an absent parameter would mean the same thing while
// looking like nothing at all; this is greppable, and `grep -rn "redact.None"` is
// both the current inventory of what the platform does not filter and the list a
// future detector would have to work through.
type None struct{}

var _ Scrubber = None{}

func (None) Scrub(s string) (string, int) { return s, 0 }
