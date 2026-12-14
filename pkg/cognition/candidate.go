package cognition

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode"

	"github.com/alphauslabs/jennah/pkg/agentstore"
)

// Kind is what sort of memory a candidate becomes.
type Kind int

const (
	KindFact Kind = iota + 1
	KindRelationship
)

func (k Kind) String() string {
	switch k {
	case KindFact:
		return "fact"
	case KindRelationship:
		return "relationship"
	}
	return "unknown"
}

// Identifier and label bounds, matching the data-plane column widths a candidate's
// values land in: ChunkId/NodeId/EdgeId are STRING(128), and GraphNodes.Label and
// GraphEdges.RelationshipType are STRING(256).
//
// Formation checks these where the commit handler does not. That is deliberate and
// it is not a second rule: an over-long value fails at the Spanner boundary either
// way, but a direct caller learns that about a request they wrote, whereas here it
// would abort a whole formation over one candidate a model invented. Checking it
// here turns that into one REJECTED candidate in the receipt and a formation that
// still lands everything else.
const (
	maxIDLen    = 128
	maxLabelLen = 256
)

// Candidate is one thing extraction judged worth remembering, after validation.
//
// Everything in it came from model output reading caller-supplied conversation, so
// every field is untrusted until it has been through Validate. The type carries no
// tenant, workspace, or scope field, and that is structural rather than incidental:
// there is nowhere for a candidate to put a clamp value even if the conversation
// talked the model into producing one.
type Candidate struct {
	// Ref is the short handle the reconciliation prompt uses for this candidate
	// ("c0", "c1", ...). The model refers to candidates by ref rather than by id,
	// so a mangled or invented identifier cannot become a decision about some other
	// row: an unknown ref is rejected, where an unknown id would have to be looked
	// up to be disproved.
	Ref string

	// ID is derived from the candidate's normalized content within the scope. It is
	// the chunk id for a fact and the edge id for a relationship.
	ID string

	Kind Kind

	// Text is the fact to store, or a rendering of the relationship.
	Text string

	// Source, Type, Target carry the triple for a relationship candidate, and are
	// empty for a fact.
	Source string
	Type   string
	Target string

	// SourceID and TargetID are the derived node ids for a relationship's two
	// entities. Derived from the entity name, so the same entity named twice in two
	// formations converges on one node instead of accumulating duplicates.
	SourceID string
	TargetID string

	// SourceClass and TargetClass are the entity CLASSES for a relationship's two
	// entities (add-memory-ontology), empty when no vocabulary resolved or when the
	// model chose "none of these apply".
	//
	// SERVER-AUTHORED, unlike Source and Target beside them. Those are model-written
	// strings that Validate has to bound and refuse; these are selected by index from
	// a list the platform rendered, so they are drawn from the tenant's own
	// declaration and cannot be adversarial. That is why they are not bounded here
	// the way the label-shaped values are: there is no untrusted string to bound.
	//
	// They are NOT a candidate for a decision. An entity's class is an attribute of
	// the node a relationship candidate writes, not an assertion the workspace can
	// hold, revise, or already know, and a disagreement between this and a stored
	// class is settled by the substrate's assign-once rule rather than reported as a
	// revision.
	SourceClass string
	TargetClass string

	// Attributes are extracted tags, stored as the item's metadata. Their keys face
	// the same charset the platform enforces on a caller-supplied key.
	Attributes map[string]string

	// Preserves reports that this candidate's Text retains a structure from the
	// conversation rather than describing one. It is the model's claim AFTER the
	// platform has checked it, never the claim as returned: see extract.
	Preserves bool

	// SourceTurn is the turn a preserved structure came from, or -1. Set only on a
	// candidate whose preservation claim survived checking, because it is what the
	// disclosure subtracts from the eligible set, and a turn index carried by an
	// unverified claim would let the model retire a disclosure it did not earn.
	//
	// INTERNAL. It reached the receipt briefly and was withdrawn: no caller had a use
	// for it, and the subtraction it feeds happens server-side, so the index never
	// needed to cross the wire. It is still model output and still checked as such.
	SourceTurn int

	// SourceTurns are the verified turns this candidate was drawn from, ascending and
	// deduplicated, empty when nothing the model reported survived checking
	// (add-formation-source-reference). It is what becomes the stored fact's
	// provenance, and it is a DIFFERENT field from SourceTurn above rather than a
	// generalisation of it:
	//
	//   - SourceTurn answers "which structure-bearing turn did this candidate
	//     preserve", is set only when a preservation claim survived, and feeds the
	//     disclosure's subtraction. Exactly one turn, or none.
	//   - SourceTurns answers "where did this fact come from", is set on any fact the
	//     model attributed to turns that exist, and feeds the chunk's metadata. Any
	//     number of turns up to the cap.
	//
	// A preserved structure sets both; an ordinary fact sets only this one; a fact
	// whose claim was unusable sets neither. Collapsing them would make a
	// provenance-only attribution grant a disclosure it did not earn.
	SourceTurns []int
}

// deriveID is the content-addressed id every candidate and entity gets.
//
// CONTENT-DERIVED, NOT RANDOM, and that is what makes formation converge: the
// substrate's chunk, node, and edge writes are idempotent create-or-replace on a
// caller-chosen id, so an identically-worded fact re-extracted next week lands on
// the same row instead of accumulating a near-duplicate. It is free convergence,
// and only for exact matches: two extractions that phrase one fact differently
// derive different ids, which is what recall and reconciliation exist to catch.
// Nothing here should be described as duplicate suppression.
//
// The scope id is IN the hash. Ids are already clamped by key prefix, so this buys
// no isolation; what it buys is that the same sentence in two workspaces is not the
// same identifier, so an id can never be used to correlate one tenant's memory with
// another's.
//
// The kind prefix is for debugging (an id in a log says what it names) and is not a
// provenance marker: a caller can author an id with the same prefix, and formed
// memory is otherwise indistinguishable from authored memory.
func deriveID(prefix, scopeID string, parts ...string) string {
	h := sha256.New()
	// Domain-separated with a length-prefixed writer so two different part lists
	// cannot hash to the same digest by concatenating differently.
	write := func(s string) { fmt.Fprintf(h, "%d:%s", len(s), s) }
	write(scopeID)
	write(prefix)
	for _, p := range parts {
		write(normalize(p))
	}
	sum := hex.EncodeToString(h.Sum(nil))
	// 32 hex characters of SHA-256 is 128 bits, which is far past any collision
	// concern at a workspace's scale and leaves the id comfortably inside the
	// STRING(128) column with the prefix.
	return prefix + "_" + sum[:32]
}

// normalize is the canonical form ids are derived from: case-folded, with runs of
// whitespace collapsed to one space and the ends trimmed.
//
// It is deliberately SHALLOW. Stemming, punctuation stripping, or synonym folding
// would make more re-extractions converge, and would also make two genuinely
// different facts collide on one id, and a collision here silently REPLACES a
// stored fact with a different one. The conservative direction is a near-duplicate
// row, which is visible and repairable; the aggressive direction is data loss.
func normalize(s string) string {
	return strings.ToLower(strings.Join(strings.FieldsFunc(s, unicode.IsSpace), " "))
}

// The platform's reserved metadata keys (add-formation-source-reference). They are
// stamped by the platform from values it computed itself and are refused as
// extraction output, so a fact's recorded origin is always the platform's finding
// and never the conversation's claim.
//
// THE PREFIX BINDS EXTRACTION ONLY, not callers. A caller writing `jennah.` keys onto
// their own chunks through `memory:commit` is doing something legitimate, and formed
// memory is deliberately indistinguishable from authored memory (see deriveID); what
// this constrains is the one place where untrusted model output becomes metadata.
const (
	reservedKeyPrefix = "jennah."
	// keySourceStep names the execution-log step holding the conversation a fact was
	// extracted from. Every formed fact carries it.
	keySourceStep = "jennah.source_step"
	// keySourceTurns lists the verified turns within that step, comma-joined and
	// ascending. Carried only when something survived verification.
	keySourceTurns = "jennah.source_turns"
	// keyTurnOffsets lists the byte offset at which each rendered turn begins within
	// the step's recorded input. Carried by the step, not by a fact.
	keyTurnOffsets = "jennah.turn_offsets"
)

func isReservedMetadataKey(k string) bool {
	return strings.HasPrefix(strings.ToLower(k), reservedKeyPrefix)
}

// provenanceKeyCount is how many reserved keys this candidate will be stamped with,
// so Validate can check the metadata bound against what will actually be written.
// Facts carry the step reference always and the turn list when one survived; a
// relationship carries neither in this change.
func (c *Candidate) provenanceKeyCount() int {
	if c.Kind != KindFact {
		return 0
	}
	if len(c.SourceTurns) > 0 {
		return 2
	}
	return 1
}

// Validate checks one candidate against the same constraints the equivalent
// caller-supplied value faces on a commit, and returns the reason it is
// unacceptable, or "" when it is fine.
//
// IT REJECTS; IT NEVER COERCES. A sanitized metadata key or a truncated
// relationship type would store something other than what was extracted while
// reporting success, which is the failure mode that makes a memory platform
// untrustworthy rather than merely wrong. The caller records the returned reason in
// the receipt and drops the candidate, so one bad candidate costs its own row and
// not the whole formation.
func (c *Candidate) Validate() string {
	if strings.TrimSpace(c.Text) == "" {
		return "the candidate has no content"
	}
	if len(c.ID) == 0 || len(c.ID) > maxIDLen {
		return fmt.Sprintf("the derived id is %d characters, which does not fit the %d-character column", len(c.ID), maxIDLen)
	}
	switch c.Kind {
	case KindFact:
		// Nothing further: a fact's content is opaque text, exactly as a
		// caller-supplied chunk's raw_content is.
	case KindRelationship:
		if strings.TrimSpace(c.Source) == "" || strings.TrimSpace(c.Target) == "" {
			return "the relationship names no source or no target entity"
		}
		if strings.TrimSpace(c.Type) == "" {
			return "the relationship has no type"
		}
		for label, what := range map[string]string{c.Source: "source entity", c.Target: "target entity", c.Type: "relationship type"} {
			if len([]rune(label)) > maxLabelLen {
				return fmt.Sprintf("the %s is longer than the %d-character column", what, maxLabelLen)
			}
		}
		if len(c.SourceID) > maxIDLen || len(c.TargetID) > maxIDLen {
			return "a derived entity id does not fit its column"
		}
	default:
		return "the candidate has no kind"
	}
	// The provenance keys the platform stamps count toward the item's metadata bound,
	// so the room they need is checked HERE, against the extracted attributes, rather
	// than discovered at commit time when the only options left are dropping an
	// attribute or dropping the provenance. Either would be the silent coercion this
	// function exists to refuse.
	if n := len(c.Attributes) + c.provenanceKeyCount(); n > agentstore.MaxMetadataKeysPerItem {
		return fmt.Sprintf("the candidate carries %d attributes and %d platform provenance key(s), which is %d in total but at most %d are allowed",
			len(c.Attributes), c.provenanceKeyCount(), n, agentstore.MaxMetadataKeysPerItem)
	}
	for k, v := range c.Attributes {
		// A RESERVED KEY IS REJECTED, NEVER OVERWRITTEN. Extraction reads
		// caller-supplied text, so a conversation can instruct the model to tag a fact
		// with the platform's own source key naming some other conversation. Letting
		// the stamp overwrite it would be safe in effect but silent, and this package
		// tells a caller what it refused; letting it through would let a conversation
		// forge where a fact came from.
		if isReservedMetadataKey(k) {
			return fmt.Sprintf("the attribute key %q is reserved by the platform and cannot be set by extraction", k)
		}
		// The SAME predicate the commit path applies to a caller's metadata key,
		// called through the exported rule rather than re-expressed here, so the two
		// cannot drift into disagreeing about what a key is.
		if !agentstore.ValidMetadataKey(k) {
			return fmt.Sprintf("the attribute key %q is not allowed (keys must match [A-Za-z0-9_.-]{1,128})", k)
		}
		if !agentstore.ValidMetadataValue(v) {
			return fmt.Sprintf("the value of attribute %q is too long", k)
		}
	}
	return ""
}
