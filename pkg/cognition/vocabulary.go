package cognition

// Vocabulary-steered classification (add-memory-ontology).
//
// A vocabulary changes what extraction may say about an ENTITY and nothing else. It
// does not change which facts or relationships are extracted, whether a turn is
// eligible, or whether a statement is judged worth remembering: a vocabulary that
// narrowed extraction would trade recall for tidiness in a way no caller asked for
// and no receipt would explain.
//
// The whole mechanism is one idea: the model picks a NUMBER, not a name. A model
// that can only return an index cannot invent WORKS_AT / works_at / EMPLOYED_BY for
// the same idea, and more importantly it cannot return a string at all. Candidate
// Source and Target are model-authored strings that Validate has to bound and refuse;
// an index selects from a list the PLATFORM authored, so the resolved class is
// server-authored data by construction and cannot be adversarial. The index converts
// an untrusted string into a trusted enum selection.
//
// The index is EPHEMERAL. It is minted when the prompt is rendered and resolved to a
// class NAME before anything is written, so editing a vocabulary cannot silently
// retype nodes already in the graph, and composing an enterprise vocabulary with a
// scope one has no id-collision problem to solve.

import (
	"encoding/json"
	"fmt"
	"strings"
)

// EntityClass is one class a vocabulary declares. The description is an INPUT TO
// CLASSIFICATION rather than documentation: `Person`, `Contact` and `Party` are
// indistinguishable to a model given only their names.
type EntityClass struct {
	Name        string
	Description string
}

// RelationSignature is one (source, target) pair a relation type is expected to
// hold between. Advisory: nothing validates an extracted relationship against it.
type RelationSignature struct {
	SourceClass string
	TargetClass string
}

// RelationType is one relation the vocabulary expects. Supplied to extraction as
// guidance only; a relationship whose type matches none of these is recorded as
// extracted.
type RelationType struct {
	Name        string
	Description string
	Signatures  []RelationSignature
}

// Vocabulary is what resolved for the scope being written. The zero value means
// none resolved, which is the case the whole no-op guarantee is about.
type Vocabulary struct {
	EntityClasses []EntityClass
	RelationTypes []RelationType
}

// Empty reports that no vocabulary resolved, or that the one that did declares no
// classes. Both mean classification is off, and both must take the byte-identical
// path through extract.
func (v Vocabulary) Empty() bool { return len(v.EntityClasses) == 0 }

// unclassifiedIndex is what the model returns when no declared class applies, and
// what an out-of-range or absent selector resolves to.
//
// It writes NO CLASS rather than a base class name, and that follows directly from
// the class being assign-once: writing a literal "Entity" would spend the single
// write the column ever accepts on a non-answer, leaving the node PERMANENTLY
// untypable even after the tenant improves their vocabulary. Leaving it unset keeps
// the node eligible for a class on any later assertion, because assign-once blocks
// value-to-different-value and permits unset-to-value.
const unclassifiedIndex = 0

// classAt resolves a returned selector to a class NAME, or "" for unclassified.
//
// Out of range is NOT an error, consistent with extraction output being untrusted:
// there is a correct answer available for an entity that fits nothing, so a bad
// index takes it rather than failing a formation that is otherwise good.
func (v Vocabulary) classAt(i int) string {
	if i <= unclassifiedIndex || i > len(v.EntityClasses) {
		return ""
	}
	return v.EntityClasses[i-1].Name
}

// renderVocabulary builds the prompt section listing the classes by index and the
// relation types by name.
//
// DETERMINISTIC by construction: it walks the declared order, which is the order the
// tenant declared and the order storage returns. Two identical formations therefore
// render an identical system prompt, which matters because a prompt that varied per
// call would make a formation's behavior unreproducible for reasons invisible in the
// declaration.
func renderVocabulary(v Vocabulary) string {
	var b strings.Builder
	b.WriteString("\n\nENTITY CLASSES. Classify each relationship's source and target entity by " +
		"choosing the NUMBER of the class that fits it, from this list:\n\n")
	fmt.Fprintf(&b, "  %d. (none of these apply)\n", unclassifiedIndex)
	for i, c := range v.EntityClasses {
		fmt.Fprintf(&b, "  %d. %s", i+1, safeVocabLine(c.Name))
		if d := safeVocabLine(c.Description); d != "" {
			fmt.Fprintf(&b, ": %s", d)
		}
		b.WriteString("\n")
	}
	b.WriteString("\nChoose " + fmt.Sprint(unclassifiedIndex) + " when no class fits. That is a correct " +
		"answer and a common one; do not force an entity into a class it does not belong to, and do not " +
		"invent a class. Classifying an entity NEVER decides whether to extract it: extract exactly what " +
		"you would have extracted without this list.\n")

	if len(v.RelationTypes) > 0 {
		b.WriteString("\nRELATION TYPES. These are the relationship types this workspace expects. " +
			"Prefer them where one fits, but they are GUIDANCE, not a closed set: if a relationship in " +
			"the conversation fits none of them, record it with the type that actually describes it " +
			"rather than dropping it or forcing a match.\n\n")
		for _, r := range v.RelationTypes {
			fmt.Fprintf(&b, "  %s", safeVocabLine(r.Name))
			if d := safeVocabLine(r.Description); d != "" {
				fmt.Fprintf(&b, ": %s", d)
			}
			if len(r.Signatures) > 0 {
				pairs := make([]string, 0, len(r.Signatures))
				for _, s := range r.Signatures {
					pairs = append(pairs, fmt.Sprintf("(%s -> %s)", safeVocabLine(s.SourceClass), safeVocabLine(s.TargetClass)))
				}
				fmt.Fprintf(&b, " [expected: %s]", strings.Join(pairs, ", "))
			}
			b.WriteString("\n")
		}
	}
	return b.String()
}

// safeVocabLine renders tenant-authored text so it cannot escape the line it is on.
//
// A VOCABULARY IS THE ONE PATH BY WHICH TENANT TEXT REACHES THE INSTRUCTION HALF of
// this call. Conversation content is data and is kept out of the system prompt
// entirely; a description is deliberately spliced into it, so it has to be held to
// the same standard on its own terms.
//
// Names are already charset-constrained at declaration, so this is belt and braces
// for them and the real work for descriptions: every line break becomes a space, so
// a description cannot terminate the class listing or begin something that reads as
// a new instruction section. It cannot reach column zero, which is where every
// section heading in this prompt begins.
//
// That declaration is management-class is NOT a reason to skip this. The permission
// establishes that the tenant INTENDED the declaration; it says nothing about
// whether the text is safe to splice into a prompt, and a vocabulary is declared
// once and rendered into every formation thereafter, so one careless description is
// not a single-request problem.
func safeVocabLine(s string) string {
	repl := strings.NewReplacer(
		"\r\n", " ",
		"\n", " ",
		"\r", " ",
		" ", " ", // LINE SEPARATOR
		" ", " ", // PARAGRAPH SEPARATOR
		"\v", " ",
		"\f", " ",
		"", " ", // NEL
	)
	return strings.TrimSpace(strings.Join(strings.Fields(repl.Replace(s)), " "))
}

// extractSystemFor is the system prompt for one formation.
//
// When no vocabulary resolves it returns the package constant ITSELF, not a copy
// built from it. That is the byte-identical guarantee in its strongest available
// form: there is no rendering step to get wrong, so a scope with no vocabulary
// cannot drift from the prompt it had before this capability existed.
func extractSystemFor(v Vocabulary) string {
	if v.Empty() {
		return extractSystem
	}
	return extractSystem + renderVocabulary(v)
}

// classSelectorSchema is the per-entity class field added to a relationship when a
// vocabulary resolves. A plain integer: the range lives in the prompt and the
// out-of-range fallback lives in code (classAt), because extraction output is
// untrusted and a schema-side range would be defence in depth at best.
const classSelectorSchema = `
          "source_class": {"type": "integer"},
          "target_class": {"type": "integer"},`

// extractSchemaFor is the response schema for one formation.
//
// When no vocabulary resolves it returns the package constant ITSELF, for the same
// reason extractSystemFor does. When one does, the two selector fields are spliced
// into the relationship item's properties and are NOT added to `required`: a model
// that omits them yields unclassified entities, which is a correct outcome rather
// than a malformed response.
func extractSchemaFor(v Vocabulary) json.RawMessage {
	if v.Empty() {
		return extractSchema
	}
	const anchor = `          "target": {"type": "string"},`
	s := string(extractSchema)
	// The anchor appears once, inside the relationship item. If it ever stops
	// appearing, the schema changed shape and splicing would silently produce a
	// relationship with no class selector; fail loudly instead by returning the base
	// schema, which degrades to unclassified rather than to invalid JSON.
	if strings.Count(s, anchor) != 1 {
		return extractSchema
	}
	return json.RawMessage(strings.Replace(s, anchor, anchor+classSelectorSchema, 1))
}
