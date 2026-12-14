package wiresmoke

// The memory vocabulary over the wire (add-memory-ontology).
//
// What this category can and cannot assert is worth stating, because the
// interesting half is out of reach here. A vocabulary steers memory FORMATION,
// and formation spends two model calls, so asserting "the declared class reached
// classification" belongs in the formation category behind its own precondition.
// What is asserted here is the CONTRACT: that all three operations round-trip at
// both levels, that declaration and resolution come back as separate answers, and
// that the absent / empty / present trichotomy survives the wire rather than being
// flattened by JSON.
//
// The trichotomy is the reason this case exists at all. It is exactly the kind of
// distinction a transport quietly loses: an empty message and an omitted message
// both serialize to very little, and a gateway that dropped one would leave
// "inherits the enterprise default" indistinguishable from "classifies nothing"
// with no error anywhere.

import (
	"context"
	"fmt"
	"net/http"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
)

func init() {
	Register(
		Case{
			ID:       "memory-vocabulary",
			Category: CategoryMemory,
			Title:    "declare, read and remove a memory vocabulary at the enterprise and scope levels",
			Covers: []string{
				agentpb.MemoryService_DeclareMemoryVocabulary_FullMethodName,
				agentpb.MemoryService_GetMemoryVocabulary_FullMethodName,
				agentpb.MemoryService_RemoveMemoryVocabulary_FullMethodName,
			},
			Run: caseMemoryVocabulary,
		},
	)
}

// vocabDeclare is one declaration, as the wire shape.
func vocabDeclare(classes ...string) *agentpb.MemoryVocabulary {
	v := &agentpb.MemoryVocabulary{}
	for _, c := range classes {
		v.EntityClasses = append(v.EntityClasses, &agentpb.EntityClass{
			Name:        c,
			Description: "declared by the wire smoke suite",
		})
	}
	return v
}

func caseMemoryVocabulary(ctx context.Context, e *Env) error {
	// A real scope, so the scope level is exercised against something the scope
	// directory actually resolves rather than a name that would be NOT FOUND.
	scopeID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}

	// Whatever this enterprise already declares is restored at the end. The suite
	// runs against a live deployment, and an enterprise using the vocabulary for
	// real must not find it gone because a smoke run tidied up after itself.
	var before agentpb.GetMemoryVocabularyResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, MemoryVocabularyPath, nil, &before); err != nil {
		return Fail("GetMemoryVocabulary (enterprise, initial)", err)
	}
	prior := before.GetDeclaration()
	e.DeferAlways("enterprise vocabulary", func(ctx context.Context) error {
		if prior == nil {
			code, err := e.Client.Do(ctx, http.MethodDelete, MemoryVocabularyPath, nil, nil)
			if code == http.StatusNotFound {
				return ErrAlreadyGone
			}
			return err
		}
		_, err := e.Client.Do(ctx, http.MethodPut, MemoryVocabularyPath,
			&agentpb.DeclareMemoryVocabularyRequest{Vocabulary: prior}, nil)
		return err
	})

	// --- Enterprise level ---
	var declared agentpb.DeclareMemoryVocabularyResponse
	if _, err := e.Client.Do(ctx, http.MethodPut, MemoryVocabularyPath,
		&agentpb.DeclareMemoryVocabularyRequest{Vocabulary: vocabDeclare("Person", "Organization")},
		&declared); err != nil {
		return Fail("DeclareMemoryVocabulary (enterprise)", err)
	}
	if n := len(declared.GetVocabulary().GetEntityClasses()); n != 2 {
		return fmt.Errorf("FAIL: DeclareMemoryVocabulary echoed %d entity classes, want 2", n)
	}
	OK("enterprise vocabulary declared: Person, Organization")

	// A DESCRIPTION must survive the wire. It is an input to classification rather
	// than decoration, so a transport that dropped it would silently degrade every
	// formation without failing anything.
	var entRead agentpb.GetMemoryVocabularyResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, MemoryVocabularyPath, nil, &entRead); err != nil {
		return Fail("GetMemoryVocabulary (enterprise)", err)
	}
	if entRead.GetDeclaration() == nil {
		return fmt.Errorf("FAIL: the enterprise reports NO declaration immediately after declaring one")
	}
	for _, c := range entRead.GetDeclaration().GetEntityClasses() {
		if c.GetDescription() == "" {
			return fmt.Errorf("FAIL: class %q came back with no description, so descriptions do not "+
				"survive the wire and classification would silently lose its primary signal", c.GetName())
		}
	}
	if n := len(entRead.GetResolved().GetEntityClasses()); n != 2 {
		return fmt.Errorf("FAIL: the enterprise resolves %d entity classes, want 2", n)
	}
	OK("enterprise declaration and resolution both returned, descriptions intact")

	// --- Scope level: a declaration REPLACES the enterprise default ---
	if _, err := e.Client.Do(ctx, http.MethodPut, ScopeVocabularyPath(scopeID),
		&agentpb.DeclareMemoryVocabularyRequest{ScopeId: scopeID, Vocabulary: vocabDeclare("Ticket")},
		nil); err != nil {
		return Fail("DeclareMemoryVocabulary (scope)", err)
	}
	e.Defer("scope vocabulary "+scopeID, func(ctx context.Context) error {
		code, err := e.Client.Do(ctx, http.MethodDelete, ScopeVocabularyPath(scopeID), nil, nil)
		if code == http.StatusNotFound {
			return ErrAlreadyGone
		}
		return err
	})

	var scopeRead agentpb.GetMemoryVocabularyResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, ScopeVocabularyPath(scopeID), nil, &scopeRead); err != nil {
		return Fail("GetMemoryVocabulary (scope)", err)
	}
	cs := scopeRead.GetResolved().GetEntityClasses()
	if len(cs) != 1 || cs[0].GetName() != "Ticket" {
		return fmt.Errorf("FAIL: the scope resolves %v, want only Ticket: a scope-level vocabulary "+
			"REPLACES the enterprise default rather than merging with it", names(cs))
	}
	OK("scope vocabulary replaces the enterprise default")

	// --- The trichotomy: empty is NOT absent ---
	if _, err := e.Client.Do(ctx, http.MethodPut, ScopeVocabularyPath(scopeID),
		&agentpb.DeclareMemoryVocabularyRequest{
			ScopeId: scopeID, Vocabulary: &agentpb.MemoryVocabulary{},
		}, nil); err != nil {
		return Fail("DeclareMemoryVocabulary (scope, empty)", err)
	}
	var emptyRead agentpb.GetMemoryVocabularyResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, ScopeVocabularyPath(scopeID), nil, &emptyRead); err != nil {
		return Fail("GetMemoryVocabulary (scope, empty)", err)
	}
	if emptyRead.GetDeclaration() == nil {
		return fmt.Errorf("FAIL: a scope declaring an EMPTY vocabulary reports no declaration at all, " +
			"which is the answer an INHERITING scope gives. The absent-versus-empty distinction did " +
			"not survive the wire")
	}
	if n := len(emptyRead.GetDeclaration().GetEntityClasses()); n != 0 {
		return fmt.Errorf("FAIL: the empty declaration came back carrying %d entity classes", n)
	}
	if emptyRead.GetResolved() != nil {
		return fmt.Errorf("FAIL: a scope declaring an empty vocabulary still RESOLVES %v; an empty "+
			"declaration turns classification off rather than inheriting",
			names(emptyRead.GetResolved().GetEntityClasses()))
	}
	OK("an empty declaration is present-and-empty, and resolves nothing")

	// --- Removal restores inheritance, which is a different answer again ---
	if _, err := e.Client.Do(ctx, http.MethodDelete, ScopeVocabularyPath(scopeID), nil, nil); err != nil {
		return Fail("RemoveMemoryVocabulary (scope)", err)
	}
	var afterRemove agentpb.GetMemoryVocabularyResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, ScopeVocabularyPath(scopeID), nil, &afterRemove); err != nil {
		return Fail("GetMemoryVocabulary (scope, after remove)", err)
	}
	if afterRemove.GetDeclaration() != nil {
		return fmt.Errorf("FAIL: the scope still reports a declaration after it was removed")
	}
	if n := len(afterRemove.GetResolved().GetEntityClasses()); n != 2 {
		return fmt.Errorf("FAIL: after removal the scope resolves %d classes, want the 2 it inherits "+
			"from the enterprise. Removal must restore inheritance, not turn classification off", n)
	}
	OK("removing a scope declaration restores inheritance")

	// --- An unset vocabulary on declare is refused, not read as a removal ---
	code, err := e.Client.Do(ctx, http.MethodPut, MemoryVocabularyPath,
		&agentpb.DeclareMemoryVocabularyRequest{}, nil)
	if err == nil {
		return fmt.Errorf("FAIL: a declare carrying NO vocabulary was accepted; a client that forgets " +
			"the field would silently destroy the vocabulary it meant to leave alone")
	}
	if code != http.StatusBadRequest {
		return fmt.Errorf("FAIL: a declare carrying no vocabulary returned HTTP %d, want 400: %v", code, err)
	}
	OK("a declare with no vocabulary is refused rather than treated as a removal")

	return nil
}

// names renders entity class names for an error message.
func names(cs []*agentpb.EntityClass) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.GetName())
	}
	return out
}
