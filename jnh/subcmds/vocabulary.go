package subcmds

// The terminal surface over the memory vocabulary.
//
// Three operations reach ONE route, and the level is a scope id in the query
// string whose absence means the enterprise default. This file keeps that
// one-dimensional: `--scope` is the only thing that chooses a level, and it is a
// persistent flag on the parent so the three subcommands cannot disagree about
// how a level is named.
//
// Two properties do most of the work here, and both are about not flattening a
// distinction the platform went to trouble to preserve:
//
//   - A read reports the DECLARATION at a level and what RESOLVES for it as two
//     separate answers, and a declaration has three states, not two. Absent means
//     "inherits"; present-and-empty means "classifies nothing". They resolve
//     differently, so they must not print alike (this is the same distinction the
//     wire-smoke suite exists to catch on the transport).
//   - A declaration REPLACES. Omission is destructive on this surface, so a
//     declare reads before it writes and prints what it is about to drop, the way
//     `jnh team roles update` and `jnh datasets schema declare` do for the same
//     reason.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
)

// VocabularyCmd is the parent for memory-vocabulary commands.
func VocabularyCmd() *cobra.Command {
	var scope string
	cmd := &cobra.Command{
		Use:     "vocabulary",
		Aliases: []string{"vocab"},
		Short:   "Declare and read the vocabulary that types formed memory",
		Long: `Declare, read and remove the memory vocabulary: the entity classes and
relation types that memory formation classifies against.

A vocabulary steers GENERATION and nothing else. It is rendered into the
extraction prompt, so the model picks an entity's class from the classes you
declared rather than inventing one. Nothing is ever refused for being off
vocabulary: a class outside the current vocabulary is stored as written, a
relationship matching no declared relation type is recorded as extracted, and a
query may filter on any class the graph holds, including one you have since
removed.

There are two levels. The enterprise level is the default for every scope in
your enterprise; a scope-level declaration REPLACES that default for that one
scope. ` + "`--scope <id>`" + ` chooses the level, and omitting it means the enterprise
level, exactly as the API expresses it. A scope of either kind may be named:
agent workspaces and subject scopes share one identifier space and a vocabulary
applies to each identically.

Declaring an EMPTY vocabulary and REMOVING a declaration look alike and mean
opposite things. Removing restores inheritance; declaring an empty one turns
classification off for that level. Each command says which it is about to do.

Naming a scope also requires that your selectors REACH it, in the namespace its
kind selects: agent selectors for an agent workspace, subject selectors for a
subject scope, granted independently. A scope you cannot reach is reported as
not found, exactly as a scope that does not exist is, so that a refusal never
confirms one is there. The enterprise level names no scope and needs no reach.

Declaring and removing are management-class and cannot be done with an API key.
Reading can.`,
		Example: `  # What classifies memory formed for this scope, and where it comes from
  jnh vocabulary get --scope acme.user.4821

  # The enterprise default
  jnh vocabulary get

  # Declare the enterprise default
  jnh vocabulary declare \
    --class Person="a named human being" \
    --class Organization="a company, institution or other body" \
    --relation WORKS_AT="employment, current or past" \
    --signature WORKS_AT=Person:Organization

  # A support scope that types tickets instead, from a file
  jnh vocabulary declare --scope support.tier1.bot-01 --from-file support-vocab.yaml

  # Turn classification off for one scope (NOT the same as remove)
  jnh vocabulary declare --scope support.tier1.bot-01 --none

  # Give that scope the enterprise default back
  jnh vocabulary remove --scope support.tier1.bot-01

  # The resolved class names, for a script
  jnh vocabulary get --scope acme.user.4821 -o name`,
	}
	cmd.PersistentFlags().StringVar(&scope, "scope", "",
		"declare or read at this scope instead of the enterprise level (agent or subject scope)")
	if err := cmd.RegisterFlagCompletionFunc("scope", completeFrom(completeScopeIDs)); err != nil {
		// Unreachable: the flag is declared immediately above. Completion is a
		// convenience, so a failure here must not stop the command being built.
		fmt.Fprintf(stderr, "note: scope completion unavailable (%v)\n", err)
	}
	cmd.AddCommand(vocabularyGetCmd(&scope), vocabularyDeclareCmd(&scope), vocabularyRemoveCmd(&scope))
	return cmd
}

// levelLabel names the level a command is acting on, for a sentence.
func levelLabel(scopeID string) string {
	if scopeID == "" {
		return "the enterprise level"
	}
	return "scope " + scopeID
}

// vocabularyIsEmpty reports whether a declaration is the EMPTY one, which turns
// classification off rather than meaning "no declaration".
//
// Emptiness is defined by ENTITY CLASSES ALONE, matching authstore.Vocabulary's
// own rule: relation types are advisory, so a declaration carrying only relation
// types constrains nothing and resolves to nothing. Counting them here would make
// the CLI describe a level as classifying when the platform has already decided
// it does not.
func vocabularyIsEmpty(v *agentpb.MemoryVocabulary) bool {
	return len(v.GetEntityClasses()) == 0
}

// vocabularySummary counts a vocabulary for a status line.
func vocabularySummary(v *agentpb.MemoryVocabulary) string {
	return fmt.Sprintf("%s, %s",
		plural(len(v.GetEntityClasses()), "entity class", "entity classes"),
		plural(len(v.GetRelationTypes()), "relation type", "relation types"))
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

func vocabularyGetCmd(scope *string) *cobra.Command {
	return &cobra.Command{
		Use:   "get",
		Short: "Show what a level declares and what resolves for it",
		Long: `Show the vocabulary at one level: what that level DECLARES, and what
RESOLVES for it.

The two are different answers and both are reported, because the difference is
usually the thing you came to find out. A scope that declares nothing inherits
the enterprise default; a scope that declares an EMPTY vocabulary classifies
nothing. Those are opposite states that a single list could not tell apart, so
they are named in words rather than left to an empty table.

The classes and relation types printed are the RESOLVED ones, since those are
what formation actually uses. The declaration is reported as a status line, and
in full by ` + "`-o json`" + `, which prints the response exactly as the platform
expressed it and preserves the presence that carries the distinction.

` + "`-o name`" + ` lists the resolved ENTITY CLASS names. They are the vocabulary's
identifiers in the sense that matters: a class is what the vocabulary actually
constrains, and the platform itself decides whether a vocabulary is empty by
looking at its classes alone.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, creds, err := session()
			if err != nil {
				return err
			}
			out, err := fetchVocabulary(cmd.Context(), cl, creds, *scope)
			if err != nil {
				return err
			}
			if pres.format == FormatTable && !pres.projecting() {
				printVocabularyStatus(*scope, out)
				fmt.Fprintln(stdout)
			}
			return printVocabularyTerms(out.GetResolved(), out)
		},
	}
}

// fetchVocabulary reads one level.
func fetchVocabulary(ctx context.Context, cl *apiClient, creds *Credentials, scopeID string) (*agentpb.GetMemoryVocabularyResponse, error) {
	var out agentpb.GetMemoryVocabularyResponse
	if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
		return cl.getMemoryVocabulary(ctx, tok, scopeID, &out)
	}); err != nil {
		return nil, err
	}
	return &out, nil
}

// printVocabularyStatus prints the two status lines that carry the trichotomy.
//
// This is the part of the rendering that cannot be a table. "Declares nothing and
// inherits" and "declares an empty vocabulary and classifies nothing" are both
// rendered by any table as no rows, and they are opposite states, so the
// difference is stated in a sentence or it is lost.
func printVocabularyStatus(scopeID string, out *agentpb.GetMemoryVocabularyResponse) {
	w := newTable()
	fmt.Fprintf(w, "LEVEL\t%s\n", levelLabel(scopeID))

	decl := out.GetDeclaration()
	switch {
	case decl == nil && scopeID == "":
		fmt.Fprintf(w, "DECLARATION\tnone: this enterprise declares no vocabulary\n")
	case decl == nil:
		fmt.Fprintf(w, "DECLARATION\tnone: this scope inherits the enterprise default\n")
	case vocabularyIsEmpty(decl):
		fmt.Fprintf(w, "DECLARATION\tempty: classification is deliberately OFF at this level\n")
	default:
		fmt.Fprintf(w, "DECLARATION\t%s\n", cell(vocabularySummary(decl)))
	}

	switch {
	case out.GetResolved() == nil && decl != nil && vocabularyIsEmpty(decl):
		fmt.Fprintf(w, "RESOLVES\tnothing: this level declares an empty vocabulary\n")
	case out.GetResolved() == nil && scopeID == "":
		// "here or at the enterprise level" would be one place named twice.
		fmt.Fprintf(w, "RESOLVES\tnothing: every scope inheriting this default classifies nothing\n")
	case out.GetResolved() == nil:
		fmt.Fprintf(w, "RESOLVES\tnothing: no vocabulary is declared here or at the enterprise level\n")
	case scopeID == "":
		fmt.Fprintf(w, "RESOLVES\tthis enterprise declaration\n")
	case decl != nil:
		fmt.Fprintf(w, "RESOLVES\tthis scope's own declaration, replacing the enterprise default\n")
	default:
		fmt.Fprintf(w, "RESOLVES\tthe enterprise default\n")
	}
	w.Flush()
}

// printVocabularyTerms renders a vocabulary's classes and relation types.
//
// Two sections, so the multi-section rule applies: a projection cannot span them,
// because the two publish different field names and one selection could not mean
// the same thing in both. -o name is the exception rather than a violation of it:
// it reduces to ONE identifier by definition, and a vocabulary has one kind of
// identifier a script loops over.
func printVocabularyTerms(v *agentpb.MemoryVocabulary, raw proto.Message) error {
	classes := v.GetEntityClasses()
	relations := v.GetRelationTypes()

	if pres.format == FormatNDJSON {
		if pres.projecting() {
			return refuseVocabularyProjection()
		}
		if err := streamTagged("entityClass", classes); err != nil {
			return err
		}
		return streamTagged("relationType", relations)
	}
	if pres.format == FormatJSON && !pres.projecting() {
		return printProto(raw)
	}
	if pres.format == FormatName {
		return printListing(entityClassView, classes, raw, listNotes{})
	}
	if pres.projecting() {
		if len(classes) > 0 && len(relations) > 0 {
			return refuseVocabularyProjection()
		}
		if len(relations) > 0 {
			return printListing(relationTypeView(relations), relations, raw, listNotes{})
		}
		return printListing(entityClassView, classes, raw, listNotes{})
	}

	if err := printListing(entityClassView, classes, raw,
		listNotes{empty: "No entity classes resolve here: formed entities are stored untyped."}); err != nil {
		return err
	}
	sectionBreak()
	return printListing(relationTypeView(relations), relations, raw,
		listNotes{empty: "No relation types are declared: extracted relationships are recorded as the model phrases them."})
}

// refuseVocabularyProjection explains why a projection cannot span the two
// sections, and points at the formats that carry both.
//
// It does not reuse refuseMultiSectionProjection: that one's advice is to request
// a single section, and this surface has no flag that does, since the platform
// returns the whole vocabulary or none of it.
func refuseVocabularyProjection() error {
	return refuse(ReasonConflictingFlags,
		"%s cannot span entity classes and relation types: the two publish different field names, "+
			"so one selection cannot mean the same thing in both", projectionFlag()).
		withHint("read both with -o json, or -o ndjson which tags each record with its section; " +
			"-o name reduces to the entity class names")
}

// entityClassView presents one declared entity class.
var entityClassView = view[*agentpb.EntityClass]{
	id: "name",
	cols: []column[*agentpb.EntityClass]{
		{name: "name", header: "CLASS", value: func(c *agentpb.EntityClass) string { return c.GetName() }},
		{name: "description", header: "DESCRIPTION", value: func(c *agentpb.EntityClass) string {
			return dashIfEmpty(truncateCell(c.GetDescription(), 80))
		}},
	},
}

// relationTypeViewFull presents one declared relation type, signatures included.
var relationTypeViewFull = view[*agentpb.RelationType]{
	id: "name",
	cols: []column[*agentpb.RelationType]{
		{name: "name", header: "RELATION", value: func(r *agentpb.RelationType) string { return r.GetName() }},
		{name: "description", header: "DESCRIPTION", value: func(r *agentpb.RelationType) string {
			return dashIfEmpty(truncateCell(r.GetDescription(), 60))
		}},
		{name: "signatures", header: "SIGNATURES", value: func(r *agentpb.RelationType) string {
			return dashIfEmpty(signatureCell(r.GetSignatures()))
		}},
	},
}

// relationTypeView drops the signature column when no relation declares one, on
// the same terms the memory listings drop their tag column: a column that is a
// dash on every row is width spent on nothing.
func relationTypeView(rows []*agentpb.RelationType) view[*agentpb.RelationType] {
	for _, r := range rows {
		if len(r.GetSignatures()) > 0 {
			return relationTypeViewFull
		}
	}
	return relationTypeViewFull.without("signatures")
}

// signatureCell renders a relation type's signatures as one cell.
func signatureCell(sigs []*agentpb.RelationSignature) string {
	out := make([]string, 0, len(sigs))
	for _, s := range sigs {
		out = append(out, s.GetSourceClass()+">"+s.GetTargetClass())
	}
	return strings.Join(out, ", ")
}

func vocabularyDeclareCmd(scope *string) *cobra.Command {
	var (
		classes    []string
		relations  []string
		signatures []string
		fromFile   string
		none       bool
		yes        bool
	)
	cmd := &cobra.Command{
		Use:   "declare [--class NAME=DESCRIPTION]... | --from-file <file> | --none",
		Short: "Declare the vocabulary at a level, replacing what is there",
		Long: `Declare the vocabulary at one level.

A DECLARATION REPLACES. Whatever that level declared before is gone, including
anything this declaration does not mention, so the change is read back and
printed before it is sent: what it adds, what it drops, and what it
re-describes. You are asked to confirm unless --yes.

Two ways to say it, and they cannot be combined:

  --class NAME=DESCRIPTION      an entity class (repeatable)
  --relation NAME=DESCRIPTION   a relation type (repeatable)
  --signature NAME=SRC:TGT      a pair a relation type is expected to hold
                                between (repeatable; the relation must be
                                declared by a --relation on the same line)
  --from-file <file>            the whole vocabulary as JSON or YAML

A DESCRIPTION IS NOT DOCUMENTATION. It is rendered beside the name into the
extraction prompt and is the primary signal separating classes whose names do
not speak for themselves (Person against Contact against Party). It is what you
are really declaring, which is why the separator is required: write
--class Person= to declare a class with no description on purpose.

--none declares the EMPTY vocabulary, which turns classification off at that
level. It is not the same as removing the declaration, which restores
inheritance. A declare naming nothing at all is refused rather than treated as
--none, so a forgotten argument cannot silently stop your memory being typed.

The size bounds, the name character set, duplicate names and a signature naming
a class you did not declare are all checked by the platform, which is the only
place they are defined. This command does not second-guess them: it sends what
you asked for and reports what the platform says.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			want, err := vocabularyFromFlags(vocabularyInput{
				classes:    classes,
				relations:  relations,
				signatures: signatures,
				fromFile:   fromFile,
				none:       none,
			})
			if err != nil {
				return err
			}
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "declare a memory vocabulary"); err != nil {
				return err
			}
			return runVocabularyDeclare(cmd.Context(), cl, creds, *scope, want, yes)
		},
	}
	f := cmd.Flags()
	f.SortFlags = false
	// StringArray rather than StringSlice: a description is prose and contains
	// commas, which comma-splitting would shred into separate classes.
	f.StringArrayVar(&classes, "class", nil, "an entity class as NAME=DESCRIPTION (repeatable)")
	f.StringArrayVar(&relations, "relation", nil, "a relation type as NAME=DESCRIPTION (repeatable)")
	f.StringArrayVar(&signatures, "signature", nil, "a relation signature as NAME=SOURCECLASS:TARGETCLASS (repeatable)")
	f.StringVar(&fromFile, "from-file", "", "path to a vocabulary as JSON or YAML")
	f.BoolVar(&none, "none", false, "declare the EMPTY vocabulary: turn classification off at this level")
	f.BoolVar(&yes, "yes", false, "assert the intent without being asked (required when stdin cannot answer)")
	return cmd
}

// runVocabularyDeclare reads the level, shows what the declaration changes,
// confirms, and writes.
//
// The read happens before the dry-run gate as well, on purpose: a depiction that
// could not show what the declaration drops would be hiding the only part of this
// command that can surprise anyone. `jnh datasets schema declare` orders itself
// the same way and for the same reason.
//
// The read can also fail on its own. Declaring costs agent.vocabulary:manage
// and reading costs agent.vocabulary:read, and the two are held independently,
// so a caller entitled to declare may not be entitled to look first. That degrades
// to a warning and a blunter confirmation rather than to a refusal.
func runVocabularyDeclare(ctx context.Context, cl *apiClient, creds *Credentials, scopeID string, want *agentpb.MemoryVocabulary, yes bool) error {
	cur, readErr := fetchVocabulary(ctx, cl, creds, scopeID)
	if readErr != nil {
		fmt.Fprintf(stderr, "note: could not read what %s declares now (%v);\n"+
			"      the change cannot be shown, and this declaration REPLACES whatever is there.\n",
			levelLabel(scopeID), readErr)
	} else if pres.format == FormatTable {
		printVocabularyDiff(diffVocabulary(cur.GetDeclaration(), want))
	}

	if !yes && !params.DryRun {
		if err := confirmVocabularyDeclare(scopeID, want, readErr != nil); err != nil {
			return err
		}
	}

	in := &agentpb.DeclareMemoryVocabularyRequest{ScopeId: scopeID, Vocabulary: want}
	var out agentpb.DeclareMemoryVocabularyResponse
	if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
		return cl.declareMemoryVocabulary(ctx, tok, scopeID, in, &out)
	}); err != nil {
		return err
	}
	if pres.format == FormatTable && !pres.projecting() {
		fmt.Fprintf(stdout, "Declared for %s: %s.\n\n", levelLabel(scopeID), vocabularySummary(out.GetVocabulary()))
	}
	return printVocabularyTerms(out.GetVocabulary(), &out)
}

func vocabularyRemoveCmd(scope *string) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "remove",
		Short: "Remove a level's declaration, restoring inheritance",
		Long: `Remove the vocabulary declaration at one level.

Removing a SCOPE's declaration gives that scope the enterprise default back.
Removing the ENTERPRISE declaration leaves every scope that was inheriting it
classifying nothing.

This is not the same as declaring an empty vocabulary. Removing restores
inheritance; ` + "`jnh vocabulary declare --none`" + ` turns classification off. The
confirmation names what will resolve afterwards so the two cannot be confused.

Nothing already formed is reclassified. A node's class is fixed by the first
write that supplied one, and a stored class outside the current vocabulary stays
queryable, which is what keeps this reversible in the ways that matter.

A level that declares nothing is reported as NOT FOUND rather than as a
successful removal.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "remove a memory vocabulary"); err != nil {
				return err
			}
			return runVocabularyRemove(cmd.Context(), cl, creds, *scope, yes)
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "assert the intent without being asked (required when stdin cannot answer)")
	return cmd
}

// runVocabularyRemove confirms and removes.
//
// It reads the level first, because the platform's removal is IDEMPOTENT: the
// delete is a Spanner key delete, a missing key is a no-op, and the response is
// the same empty one either way. Without the read, removing a declaration that
// was never there would report a removal that did not happen.
//
// Finding nothing there is reported as nothing to remove, and is NOT an error.
// The caller is asking for a state, and refusing would make re-running a script
// fail on the half that already succeeded, which is the rule `jnh team roles
// update` already follows for a permission the role does not hold.
func runVocabularyRemove(ctx context.Context, cl *apiClient, creds *Credentials, scopeID string, yes bool) error {
	cur, readErr := fetchVocabulary(ctx, cl, creds, scopeID)
	switch {
	case readErr != nil:
		// A caller who may remove need not be able to read (the two permissions are
		// held independently), so a refused read proceeds blind rather than
		// blocking the removal.
		fmt.Fprintf(stderr, "note: could not read what %s declares now (%v); removing anyway.\n",
			levelLabel(scopeID), readErr)
	case cur.GetDeclaration() == nil:
		return printReceipt(&agentpb.RemoveMemoryVocabularyResponse{}, func() {
			fmt.Fprintf(stdout, "Nothing to remove: %s declares no vocabulary.\n", levelLabel(scopeID))
		})
	}

	if !yes && !params.DryRun {
		if err := confirmVocabularyRemove(ctx, cl, creds, scopeID); err != nil {
			return err
		}
	}
	var out agentpb.RemoveMemoryVocabularyResponse
	if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
		return cl.removeMemoryVocabulary(ctx, tok, scopeID, &out)
	}); err != nil {
		return err
	}
	return printReceipt(&out, func() {
		fmt.Fprintf(stdout, "Removed the vocabulary declaration for %s.\n", levelLabel(scopeID))
	})
}

// confirmVocabularyDeclare states what is about to happen and asks.
//
// The sentence about replacement is printed even when the diff was shown, because
// the diff describes this declaration while the sentence describes the surface:
// a caller who reads a two-line diff should still know that the mechanism is
// replacement rather than a patch.
func confirmVocabularyDeclare(scopeID string, want *agentpb.MemoryVocabulary, blind bool) error {
	if vocabularyIsEmpty(want) {
		fmt.Fprintf(stderr, "About to declare an EMPTY vocabulary for %s.\n", levelLabel(scopeID))
		if len(want.GetRelationTypes()) > 0 {
			fmt.Fprintln(stderr, "It declares relation types but no entity classes, and a vocabulary with no")
			fmt.Fprintln(stderr, "classes is empty: the relation guidance is not rendered either.")
		}
		fmt.Fprintf(stderr, "Classification will be turned OFF there: entities formed for %s will be stored untyped.\n", levelLabel(scopeID))
		fmt.Fprintf(stderr, "This is NOT a removal. To restore inheritance instead, run `jnh vocabulary remove%s`.\n", scopeFlagSuffix(scopeID))
		return confirmRevoke(fmt.Sprintf("turn classification off for %s", levelLabel(scopeID)))
	}

	fmt.Fprintf(stderr, "About to declare a vocabulary for %s: %s.\n", levelLabel(scopeID), vocabularySummary(want))
	fmt.Fprintln(stderr, "A declaration REPLACES: anything the level declared that is not in this one is dropped.")
	if blind {
		fmt.Fprintln(stderr, "What that drops could not be read, so it is not listed above.")
	}
	if scopeID == "" {
		fmt.Fprintln(stderr, "It becomes the default for every scope that declares no vocabulary of its own.")
	} else {
		fmt.Fprintln(stderr, "It replaces the enterprise default for this scope alone.")
	}
	fmt.Fprintln(stderr, "Memory already formed is not reclassified; this steers future formations only.")
	return confirmRevoke(fmt.Sprintf("declare a vocabulary for %s", levelLabel(scopeID)))
}

// confirmVocabularyRemove names what will resolve after the removal.
//
// Naming it is the point. "Delete this declaration" is true of both this command
// and `declare --none`, and they leave the level in opposite states, so the
// confirmation reports the OUTCOME rather than the operation.
func confirmVocabularyRemove(ctx context.Context, cl *apiClient, creds *Credentials, scopeID string) error {
	fmt.Fprintf(stderr, "About to remove the vocabulary declaration for %s.\n", levelLabel(scopeID))
	if scopeID == "" {
		fmt.Fprintln(stderr, "Afterwards every scope that inherits the default resolves NOTHING and classifies nothing.")
		fmt.Fprintln(stderr, "A scope with its own declaration is unaffected.")
	} else {
		// The scope's own read reports what IT resolves, which is its own
		// declaration: the enterprise level is a separate read, and it is the one
		// that answers what inheritance will give back.
		ent, err := fetchVocabulary(ctx, cl, creds, "")
		switch {
		case err != nil:
			fmt.Fprintf(stderr, "Afterwards this scope inherits the enterprise default, which could not be read (%v).\n", err)
		case ent.GetResolved() == nil:
			fmt.Fprintln(stderr, "Afterwards this scope resolves NOTHING: the enterprise declares no vocabulary either,")
			fmt.Fprintln(stderr, "so entities formed for it will be stored untyped.")
		default:
			fmt.Fprintf(stderr, "Afterwards this scope inherits the enterprise default (%s: %s).\n",
				vocabularySummary(ent.GetResolved()), strings.Join(classNames(ent.GetResolved()), ", "))
		}
	}
	fmt.Fprintf(stderr, "This is NOT the same as turning classification off. For that, run `jnh vocabulary declare%s --none`.\n", scopeFlagSuffix(scopeID))
	return confirmRevoke(fmt.Sprintf("remove the vocabulary declaration for %s", levelLabel(scopeID)))
}

// scopeFlagSuffix spells the --scope flag back into a suggested command, so the
// suggestion is one a caller can paste rather than one they must adapt.
func scopeFlagSuffix(scopeID string) string {
	if scopeID == "" {
		return ""
	}
	return " --scope " + scopeID
}

// classNames lists a vocabulary's entity class names.
func classNames(v *agentpb.MemoryVocabulary) []string {
	out := make([]string, 0, len(v.GetEntityClasses()))
	for _, c := range v.GetEntityClasses() {
		out = append(out, c.GetName())
	}
	return out
}

// vocabChange is one difference a declaration would make.
type vocabChange struct {
	op     string // "+", "-" or "~"
	kind   string // "class" or "relation"
	name   string
	detail string
}

// diffVocabulary reports what declaring want would change, against the
// declaration currently at that level.
//
// It diffs against the DECLARATION, never against what resolves. At a scope
// declaring its first override, the resolution is the enterprise's vocabulary, and
// diffing against that would report every inherited class as dropped when nothing
// of the sort is happening: the scope had no declaration to drop.
//
// A nil current declaration means the level declares nothing, so everything in
// want is an addition.
func diffVocabulary(cur, want *agentpb.MemoryVocabulary) []vocabChange {
	var changes []vocabChange

	curClasses := map[string]*agentpb.EntityClass{}
	for _, c := range cur.GetEntityClasses() {
		curClasses[c.GetName()] = c
	}
	for _, c := range want.GetEntityClasses() {
		prev, ok := curClasses[c.GetName()]
		switch {
		case !ok:
			changes = append(changes, vocabChange{"+", "class", c.GetName(), ""})
		case prev.GetDescription() != c.GetDescription():
			changes = append(changes, vocabChange{"~", "class", c.GetName(), "description changed"})
		}
		delete(curClasses, c.GetName())
	}
	for _, name := range sortedKeys(curClasses) {
		changes = append(changes, vocabChange{"-", "class", name, ""})
	}

	curRelations := map[string]*agentpb.RelationType{}
	for _, r := range cur.GetRelationTypes() {
		curRelations[r.GetName()] = r
	}
	for _, r := range want.GetRelationTypes() {
		prev, ok := curRelations[r.GetName()]
		switch {
		case !ok:
			changes = append(changes, vocabChange{"+", "relation", r.GetName(), ""})
		default:
			var what []string
			if prev.GetDescription() != r.GetDescription() {
				what = append(what, "description changed")
			}
			if signatureCell(prev.GetSignatures()) != signatureCell(r.GetSignatures()) {
				what = append(what, "signatures changed")
			}
			if len(what) > 0 {
				changes = append(changes, vocabChange{"~", "relation", r.GetName(), strings.Join(what, ", ")})
			}
		}
		delete(curRelations, r.GetName())
	}
	for _, name := range sortedKeys(curRelations) {
		changes = append(changes, vocabChange{"-", "relation", name, ""})
	}
	return changes
}

// sortedKeys returns a map's keys in a stable order, so a diff of the same two
// vocabularies prints the same way twice.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// printVocabularyDiff prints what a declaration would change.
//
// It prints to STDOUT rather than to stderr, unlike the confirmation: the diff is
// the command's own finding about the request, in the same place the schema
// declare diff goes, while the confirmation is a question asked of the operator.
func printVocabularyDiff(changes []vocabChange) {
	if len(changes) == 0 {
		fmt.Fprintln(stdout, "No change: this level already declares exactly that.")
		return
	}
	w := newTable()
	for _, c := range changes {
		// The detail cell is written only when there is one. A trailing empty cell
		// is still a cell, so tabwriter pads the name out to the column width and
		// every added or dropped line ends in trailing whitespace.
		if c.detail == "" {
			fmt.Fprintf(w, "%s %s\t%s\n", c.op, c.kind, cell(c.name))
			continue
		}
		fmt.Fprintf(w, "%s %s\t%s\t%s\n", c.op, c.kind, cell(c.name), cell(c.detail))
	}
	w.Flush()
}
