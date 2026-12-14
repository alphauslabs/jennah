package authstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"cloud.google.com/go/spanner"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// EnterpriseScopeID is the ScopeId a MemoryVocabularies row carries when it holds
// the ENTERPRISE-LEVEL default rather than a scope override.
//
// The empty string is safe as a sentinel because it is a value the scope-creation
// path cannot produce: CreateAgent rejects a blank agent_instance_id outright, and
// authz.IsValidAgentID additionally requires an id to start and end with a letter
// or digit. So no real scope can ever key this row. TestEnterpriseSentinelCannotBeAScope
// pins that, because the whole no-discriminator-column design (D1) rests on it.
const EnterpriseScopeID = ""

// Vocabulary bounds. These exist because the resolved vocabulary is rendered into
// the extraction system prompt on EVERY formation, so an unbounded vocabulary is an
// unbounded token cost on a call that is metered as inference-bearing and is
// bounded by the region's generativeTimeout. They are NOT storage limits and must
// not be raised on the reasoning that storage is cheap (design D9).
//
// The shape is deliberately "generous class count, ungenerous descriptions" (D13),
// because descriptions dominate a rendered vocabulary. Worst case, every field
// maxed:
//
//	classes:   32 * (index + 64 name + 200 desc + punctuation) ~=  8.8k chars
//	relations: 32 * (64 + 200 + 6 * (64 + 64 + punctuation))   ~= 34.2k chars
//	                                                    total  ~= 43k chars, ~11k tokens
//
// Signature count is the term that runs away fastest, which is why it is the
// tightest of the five. A typical vocabulary (10 classes, 15 relations, 2
// signatures each) renders around 2k tokens.
const (
	MaxEntityClasses             = 32
	MaxRelationTypes             = 32
	MaxSignaturesPerRelationType = 6
	MaxVocabularyNameLen         = 64
	MaxVocabularyDescriptionLen  = 200
)

// vocabularyNameRe constrains a declared name to the SAME charset a metadata key
// uses, for the same reason (design D16): a name is rendered into the instruction
// half of the extraction call, and a name that can alter the structure of what it
// is rendered into is a structural hazard regardless of who declared it. Barring
// whitespace, newlines, quotes, brackets and colons means a name can never
// terminate its line or open something that reads as a new directive.
//
// That declaration is management-class is NOT a reason to skip this. The permission
// establishes the tenant intended the declaration; it says nothing about whether
// the text is safe to splice into a prompt, and a vocabulary is declared once and
// rendered into every formation thereafter.
var vocabularyNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// EntityClass is one kind of thing an extractor may classify an entity as.
type EntityClass struct {
	Name string `json:"name"`
	// Description is an INPUT TO CLASSIFICATION, not documentation. It is rendered
	// beside the name and is the primary signal separating classes whose names do
	// not speak for themselves (Person / Contact / Party). Optional: a vocabulary
	// declared without descriptions classifies on names alone.
	Description string `json:"description,omitempty"`
}

// RelationSignature is one (source class, target class) pair a relation type is
// expected to hold between. ADVISORY: nothing validates an extracted relationship
// against it, following schema.org's deliberately non-entailing domainIncludes /
// rangeIncludes rather than RDFS domain / range.
type RelationSignature struct {
	SourceClass string `json:"sourceClass"`
	TargetClass string `json:"targetClass"`
}

// RelationType is one relation the vocabulary expects, with the signatures it is
// expected to hold between. Relation types reach extraction as guidance only: a
// relationship whose type matches none of them is written exactly as extracted.
type RelationType struct {
	Name        string              `json:"name"`
	Description string              `json:"description,omitempty"`
	Signatures  []RelationSignature `json:"signatures,omitempty"`
}

// Vocabulary is the document stored in MemoryVocabularies.Vocabulary. It is read
// whole, written whole, and replaced wholesale, which is why it is a document
// rather than three normalized tables (design D2).
type Vocabulary struct {
	EntityClasses []EntityClass  `json:"entityClasses,omitempty"`
	RelationTypes []RelationType `json:"relationTypes,omitempty"`
}

// IsEmpty reports whether this is an EMPTY declaration, which turns classification
// off at its level rather than meaning "no declaration".
//
// Emptiness is defined by ENTITY CLASSES alone, per the spec's resolution table.
// A declaration carrying relation types but no classes is therefore empty and
// resolves to nothing, so its relation guidance is not rendered either. That
// follows from classes being the only thing the vocabulary actually constrains:
// relation types are advisory, so a vocabulary that constrains nothing has no work
// to do.
func (v Vocabulary) IsEmpty() bool { return len(v.EntityClasses) == 0 }

// ErrVocabularyNotFound reports that no vocabulary is DECLARED at the level asked
// about. It is distinct from a declared-but-empty vocabulary, and the two resolve
// differently, so callers must not collapse them.
var ErrVocabularyNotFound = errors.New("no vocabulary declared at this level")

// ValidateVocabulary enforces every bound and the name charset, and rejects a
// signature naming a class the same declaration does not contain.
//
// It is called BEFORE anything is written, so a rejected declaration leaves the
// previously declared vocabulary exactly as it was. That is the property
// "the declaration is rejected and the previously declared vocabulary is unchanged"
// depends on, and it is why this is a pure function over the candidate rather than
// a check interleaved with the write.
func ValidateVocabulary(v Vocabulary) error {
	if n := len(v.EntityClasses); n > MaxEntityClasses {
		return status.Errorf(codes.InvalidArgument,
			"A vocabulary may declare at most %d entity classes; this one declares %d. "+
				"The bound exists because the vocabulary is sent to the extraction model on every formation, "+
				"not because of storage.", MaxEntityClasses, n)
	}
	if n := len(v.RelationTypes); n > MaxRelationTypes {
		return status.Errorf(codes.InvalidArgument,
			"A vocabulary may declare at most %d relation types; this one declares %d.", MaxRelationTypes, n)
	}

	declared := make(map[string]bool, len(v.EntityClasses))
	for i, c := range v.EntityClasses {
		if err := validateName("entity class", i, c.Name); err != nil {
			return err
		}
		if err := validateDescription("entity class", c.Name, c.Description); err != nil {
			return err
		}
		if declared[c.Name] {
			return status.Errorf(codes.InvalidArgument,
				"The entity class %q is declared more than once.", c.Name)
		}
		declared[c.Name] = true
	}

	seenRelation := make(map[string]bool, len(v.RelationTypes))
	for i, r := range v.RelationTypes {
		if err := validateName("relation type", i, r.Name); err != nil {
			return err
		}
		if err := validateDescription("relation type", r.Name, r.Description); err != nil {
			return err
		}
		if seenRelation[r.Name] {
			return status.Errorf(codes.InvalidArgument,
				"The relation type %q is declared more than once.", r.Name)
		}
		seenRelation[r.Name] = true

		if n := len(r.Signatures); n > MaxSignaturesPerRelationType {
			return status.Errorf(codes.InvalidArgument,
				"The relation type %q declares %d signatures; at most %d are allowed.",
				r.Name, n, MaxSignaturesPerRelationType)
		}
		// A signature naming a class this declaration does not contain can never
		// match, so it is a typo the tenant should learn about when they write it
		// rather than never. Reported naming the class, because "invalid signature"
		// would send them looking through every pair by hand.
		for _, sig := range r.Signatures {
			for _, class := range []string{sig.SourceClass, sig.TargetClass} {
				if !declared[class] {
					return status.Errorf(codes.InvalidArgument,
						"The relation type %q names the entity class %q in a signature, but this declaration "+
							"does not declare that class. A signature naming an undeclared class can never match.",
						r.Name, class)
				}
			}
		}
	}
	return nil
}

func validateName(kind string, i int, name string) error {
	if name == "" {
		return status.Errorf(codes.InvalidArgument, "The %s at position %d has no name.", kind, i)
	}
	if !vocabularyNameRe.MatchString(name) {
		return status.Errorf(codes.InvalidArgument,
			"The %s name %q is not allowed. A name must be 1 to %d characters matching [A-Za-z0-9_.-], "+
				"because names are rendered into the extraction prompt and must not be able to alter its structure.",
			kind, name, MaxVocabularyNameLen)
	}
	return nil
}

func validateDescription(kind, name, desc string) error {
	// Counted in RUNES, not bytes: the bound is about how much of the prompt the
	// description occupies, and a byte bound would silently allow far less text in
	// a non-ASCII language than in English.
	if n := len([]rune(desc)); n > MaxVocabularyDescriptionLen {
		return status.Errorf(codes.InvalidArgument,
			"The description for %s %q is %d characters; at most %d are allowed. Descriptions are the largest "+
				"part of a rendered vocabulary, so this bound is what actually bounds the prompt cost.",
			kind, name, n, MaxVocabularyDescriptionLen)
	}
	return nil
}

// vocabularyJSON encodes the document for the JSON column. An empty vocabulary
// encodes as a present JSON object with no members, NOT as NULL: the row's
// existence is what says "declared", and its emptiness is what says "classification
// off", so a NULL document would erase the distinction the row exists to carry.
func vocabularyJSON(v Vocabulary) (spanner.NullJSON, error) {
	if v.EntityClasses == nil {
		v.EntityClasses = []EntityClass{}
	}
	if v.RelationTypes == nil {
		v.RelationTypes = []RelationType{}
	}
	return spanner.NullJSON{Value: v, Valid: true}, nil
}

// decodeVocabulary reads the JSON column back into the typed document, following
// the round-trip the dataset idempotency path uses: Spanner hands back a decoded
// any, which is re-marshalled and unmarshalled into the concrete shape.
func decodeVocabulary(row *spanner.Row) (Vocabulary, error) {
	var raw spanner.NullJSON
	if err := row.Columns(&raw); err != nil {
		return Vocabulary{}, err
	}
	if !raw.Valid {
		// A row with a NULL document. Nothing writes one (see vocabularyJSON), so
		// this is a hand-edited row; read it as an empty declaration rather than
		// failing, since that is the conservative answer: classification off, and
		// no formation is refused over it.
		return Vocabulary{}, nil
	}
	blob, err := json.Marshal(raw.Value)
	if err != nil {
		return Vocabulary{}, fmt.Errorf("authstore: re-encode stored vocabulary: %w", err)
	}
	var v Vocabulary
	if err := json.Unmarshal(blob, &v); err != nil {
		return Vocabulary{}, fmt.Errorf("authstore: decode stored vocabulary: %w", err)
	}
	return v, nil
}

// DeclareVocabulary REPLACES the vocabulary at (entID, scopeID) in its entirety.
//
// It does not merge: a class or relation type is removed by omitting it, so the
// effective declaration is always readable from one document. An EMPTY vocabulary
// writes a row rather than deleting one, because an empty declaration means
// "classification off here" and a missing row means "inherit", and those are
// different answers.
func (s *Store) DeclareVocabulary(ctx context.Context, entID, scopeID string, v Vocabulary) error {
	if err := ValidateVocabulary(v); err != nil {
		return err
	}
	doc, err := vocabularyJSON(v)
	if err != nil {
		return err
	}
	_, err = s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		// InsertOrUpdate, so declaring over an existing row replaces the document
		// wholesale. CreatedAt is written on both paths because a keyed
		// InsertOrUpdate writes every column it names; it means "first declared or
		// last replaced", and nothing reads it as an assertion start.
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.InsertOrUpdate("MemoryVocabularies",
				[]string{"EnterpriseId", "ScopeId", "Vocabulary", "CreatedAt", "UpdatedAt"},
				[]any{entID, scopeID, doc, spanner.CommitTimestamp, spanner.CommitTimestamp}),
		})
	})
	if err != nil {
		return fmt.Errorf("declare vocabulary ent=%s scope=%q: %w", entID, scopeID, err)
	}
	return nil
}

// RemoveVocabulary deletes the declaration at (entID, scopeID), restoring
// inheritance at the scope level and leaving no vocabulary at the enterprise level.
//
// A HARD delete, not a tombstone. This table is deliberately outside cpcache
// (design D10), so nothing polls it for deletions and a tombstone would be a row
// nobody ever collects. Idempotent: removing a declaration that is not there
// succeeds, because the caller's intent ("this level declares nothing") is already
// the state.
func (s *Store) RemoveVocabulary(ctx context.Context, entID, scopeID string) error {
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		return txn.BufferWrite([]*spanner.Mutation{
			spanner.Delete("MemoryVocabularies", spanner.Key{entID, scopeID}),
		})
	})
	if err != nil {
		return fmt.Errorf("remove vocabulary ent=%s scope=%q: %w", entID, scopeID, err)
	}
	return nil
}

// GetVocabulary reads the declaration AT one level, without resolving. It returns
// ErrVocabularyNotFound when that level declares nothing, which a caller must keep
// distinct from a declared-but-empty vocabulary.
func (s *Store) GetVocabulary(ctx context.Context, entID, scopeID string) (Vocabulary, error) {
	row, err := s.sc.Single().ReadRow(ctx, "MemoryVocabularies",
		spanner.Key{entID, scopeID}, []string{"Vocabulary"})
	if spanner.ErrCode(err) == codes.NotFound {
		return Vocabulary{}, ErrVocabularyNotFound
	}
	if err != nil {
		return Vocabulary{}, fmt.Errorf("read vocabulary ent=%s scope=%q: %w", entID, scopeID, err)
	}
	return decodeVocabulary(row)
}

// ResolveVocabulary answers what formation for scopeID should actually classify
// against, per the spec's resolution table:
//
//	scope declaration absent            -> the enterprise vocabulary (which may also be absent)
//	scope declaration present, non-empty -> that vocabulary, REPLACING the enterprise one outright
//	scope declaration present, empty     -> none; classification off for this scope
//
// It never merges the two levels. Merging is more ergonomic but leaves removal
// undefined (may a scope drop an inherited class?) and makes the effective
// vocabulary unreadable from any one document, which matters more than usual here
// because that document is also what gets rendered into a prompt.
//
// THIS IS THE ONE SEAM resolution is reached through. A cache belongs underneath
// this function and nowhere else (design D10), so call sites must not read the
// rows themselves.
//
// Passing EnterpriseScopeID asks for the enterprise level directly, in which case
// there is no fallback: its absence is simply "none resolves".
func (s *Store) ResolveVocabulary(ctx context.Context, entID, scopeID string) (Vocabulary, bool, error) {
	if scopeID != EnterpriseScopeID {
		v, err := s.GetVocabulary(ctx, entID, scopeID)
		switch {
		case err == nil:
			// Present. Empty means classification is explicitly OFF here, which is a
			// resolution of "none" rather than a reason to consult the enterprise.
			if v.IsEmpty() {
				return Vocabulary{}, false, nil
			}
			return v, true, nil
		case errors.Is(err, ErrVocabularyNotFound):
			// Absent: fall through and inherit.
		default:
			return Vocabulary{}, false, err
		}
	}

	v, err := s.GetVocabulary(ctx, entID, EnterpriseScopeID)
	switch {
	case err == nil:
		if v.IsEmpty() {
			return Vocabulary{}, false, nil
		}
		return v, true, nil
	case errors.Is(err, ErrVocabularyNotFound):
		return Vocabulary{}, false, nil
	default:
		return Vocabulary{}, false, err
	}
}
