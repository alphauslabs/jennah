package subcmds

// How a vocabulary is expressed on the command line.
//
// Two forms, refused together. The flags carry the shape most vocabularies have;
// a file carries one that is real, version-controlled and full of prose, which is
// where a vocabulary belongs once it is more than an experiment.
//
// The flag grammar leans on something the platform already guarantees: a class or
// relation name matches [A-Za-z0-9_.-], so neither `=` nor `:` can ever appear
// inside one. Both separators are therefore unambiguous without a quoting rule,
// and a description may contain either freely.

import (
	"fmt"
	"strings"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
)

// vocabularyInput is the declaration as the flags express it.
type vocabularyInput struct {
	classes    []string
	relations  []string
	signatures []string
	fromFile   string
	none       bool
}

// named reports whether any term-carrying flag was used.
func (in vocabularyInput) named() bool {
	return len(in.classes)+len(in.relations)+len(in.signatures) > 0
}

// vocabularyFromFlags turns the flags into the vocabulary to declare.
//
// Every refusal here is one the CLI can make on its own: two input forms that
// cannot both be honoured, a flag that is not the shape it claims, a signature
// with no relation type to attach to, an invocation that named nothing at all.
// Nothing about the vocabulary's own rules is checked, because those are defined
// in one place and it is not this one (see design D7).
func vocabularyFromFlags(in vocabularyInput) (*agentpb.MemoryVocabulary, error) {
	switch {
	case in.fromFile != "" && in.named():
		return nil, refuse(ReasonConflictingFlags,
			"pass either --from-file or the --class/--relation/--signature flags, not both: "+
				"they are two spellings of one declaration, and one would silently win")
	case in.fromFile != "" && in.none:
		return nil, refuse(ReasonConflictingFlags,
			"pass either --from-file or --none, not both: --none declares the empty vocabulary, "+
				"and a file cannot also be what is declared")
	case in.none && in.named():
		return nil, refuse(ReasonConflictingFlags,
			"pass either --none or the --class/--relation/--signature flags, not both: "+
				"--none declares a vocabulary with nothing in it")
	}

	if in.none {
		// PRESENT and empty, which is what turns classification off. The platform
		// rejects an absent vocabulary outright rather than reading it as this, so
		// the message must carry the empty one rather than nothing.
		return &agentpb.MemoryVocabulary{}, nil
	}
	if in.fromFile != "" {
		return readVocabularyFile(in.fromFile)
	}
	if !in.named() {
		return nil, refuse(ReasonEmptyInput,
			"declare what? no --class, --relation, --signature or --from-file was given").
			withHint("declare classes with --class NAME=DESCRIPTION, or turn classification off " +
				"deliberately with --none")
	}
	return vocabularyFromTerms(in)
}

// vocabularyFromTerms assembles the flag form, attaching each signature to the
// relation type it names.
func vocabularyFromTerms(in vocabularyInput) (*agentpb.MemoryVocabulary, error) {
	out := &agentpb.MemoryVocabulary{}
	for _, raw := range in.classes {
		name, desc, err := parseNamedDescription("--class", raw)
		if err != nil {
			return nil, err
		}
		out.EntityClasses = append(out.EntityClasses, &agentpb.EntityClass{Name: name, Description: desc})
	}

	// Indexed by name so a signature can find its relation type. A duplicate name
	// binds to the first: the platform refuses the duplicate anyway, and refusing
	// it here too would be this command deciding a rule it does not own.
	byName := map[string]*agentpb.RelationType{}
	for _, raw := range in.relations {
		name, desc, err := parseNamedDescription("--relation", raw)
		if err != nil {
			return nil, err
		}
		rt := &agentpb.RelationType{Name: name, Description: desc}
		out.RelationTypes = append(out.RelationTypes, rt)
		if _, seen := byName[name]; !seen {
			byName[name] = rt
		}
	}

	for _, raw := range in.signatures {
		name, source, target, err := parseSignature(raw)
		if err != nil {
			return nil, err
		}
		rt, ok := byName[name]
		if !ok {
			// A statement about the command line rather than about the vocabulary:
			// there is no relation type here for the signature to belong to, so
			// there is nothing to send. Whether the CLASSES it names are declared is
			// the platform's rule, and is left to it.
			return nil, refuse(ReasonConflictingFlags,
				"--signature names the relation type %q, which no --relation declares", name).
				withHint("add --relation %s=\"...\", or drop the signature", name)
		}
		rt.Signatures = append(rt.Signatures, &agentpb.RelationSignature{
			SourceClass: source,
			TargetClass: target,
		})
	}
	return out, nil
}

// parseNamedDescription splits NAME=DESCRIPTION on the FIRST `=`, so a
// description may contain as many more as it likes.
//
// The separator is required even for an empty description. A bare `--class
// Person` is far more often a half-typed flag than a deliberate choice to declare
// a class with no description, and a description is the primary signal
// classification has: dropping it silently is the expensive reading of that
// ambiguity. `--class Person=` says it on purpose, and is accepted.
func parseNamedDescription(flag, raw string) (name, desc string, err error) {
	name, desc, found := strings.Cut(raw, "=")
	name, desc = strings.TrimSpace(name), strings.TrimSpace(desc)
	if !found {
		return "", "", refuse(ReasonConflictingFlags,
			"%s %q is not NAME=DESCRIPTION: no %q in it", flag, raw, "=").
			withHint("write %s %s=\"what it means\", or %s %s= for no description at all",
				flag, raw, flag, raw)
	}
	if name == "" {
		return "", "", refuse(ReasonConflictingFlags, "%s %q names nothing before the %q", flag, raw, "=")
	}
	return name, desc, nil
}

// parseSignature splits NAME=SOURCECLASS:TARGETCLASS.
//
// `:` separates the pair rather than `>`, which reads better and is what the
// output prints, because an unquoted `>` is a shell redirection: a caller who
// forgot the quotes would get no error at all, just an empty file named after the
// target class.
func parseSignature(raw string) (name, source, target string, err error) {
	name, pair, found := strings.Cut(raw, "=")
	name = strings.TrimSpace(name)
	if !found || name == "" {
		return "", "", "", signatureRefusal(raw)
	}
	source, target, found = strings.Cut(pair, ":")
	source, target = strings.TrimSpace(source), strings.TrimSpace(target)
	if !found || source == "" || target == "" || strings.Contains(target, ":") {
		return "", "", "", signatureRefusal(raw)
	}
	return name, source, target, nil
}

func signatureRefusal(raw string) error {
	return refuse(ReasonConflictingFlags,
		"--signature %q is not NAME=SOURCECLASS:TARGETCLASS", raw).
		withHint("for example: --signature WORKS_AT=Person:Organization")
}

// readVocabularyFile reads a declaration from a JSON or YAML file.
//
// It reads a DeclareMemoryVocabularyRequest, so a file may carry the wire shape
// verbatim. `scope_id` is dropped from it: the level is chosen on the command
// line, and honouring one from a file would let a file retarget the enterprise
// default while the command line said otherwise.
func readVocabularyFile(path string) (*agentpb.MemoryVocabulary, error) {
	var req agentpb.DeclareMemoryVocabularyRequest
	if err := readRequestProto(path, "scope_id", liftBareVocabulary, &req); err != nil {
		return nil, err
	}
	if req.GetVocabulary() == nil {
		return nil, fmt.Errorf("%s declares no vocabulary: expected entityClasses and relationTypes, "+
			"either at the top level or under a \"vocabulary\" key", path)
	}
	return req.GetVocabulary(), nil
}

// liftBareVocabulary wraps a file whose top level IS the vocabulary.
//
// The wrapper exists on the wire so that an absent vocabulary is distinguishable
// from an empty one, which is what stops a client that forgot the field from
// destroying a declaration. A file has no such ambiguity: writing the file is the
// presence. Requiring the wrapper anyway would be ceremony carrying no meaning,
// so both shapes are read.
//
// It lifts only when a recognisable vocabulary key is at the top level, never on
// an empty or unrecognised document: turning `{}` into an empty declaration would
// make a blank file mean "turn classification off".
func liftBareVocabulary(body map[string]any) {
	if _, wrapped := body["vocabulary"]; wrapped {
		return
	}
	bare := false
	for _, k := range []string{"entityClasses", "entity_classes", "relationTypes", "relation_types"} {
		if _, ok := body[k]; ok {
			bare = true
			break
		}
	}
	if !bare {
		return
	}
	inner := map[string]any{}
	for k, v := range body {
		inner[k] = v
		delete(body, k)
	}
	body["vocabulary"] = inner
}
