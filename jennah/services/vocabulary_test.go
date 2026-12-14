package services

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/internal/spannertest"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// newVocabularyService builds the auth service over an emulator database with
// BOTH stores wired: authstore holds the vocabulary rows, and agentstore is what
// resolveVocabularyScope consults so a declaration naming an unknown scope is
// refused rather than stored against nothing.
func newVocabularyService(t *testing.T, ctx context.Context) (*memoryService, string) {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping emulator handler test")
	}
	db := os.Getenv("TEST_SPANNER_DB")
	if db == "" {
		t.Skip("TEST_SPANNER_DB not set; skipping emulator handler test")
	}
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })

	// One statement at a time: the emulator rejects some batched DDL, and a
	// failure then names the statement that caused it.
	for _, stmts := range [][]string{authstore.DDL, agentstore.ControlPlaneDDL, agentstore.DataPlaneSchemaDDL(8)} {
		for _, s := range spannertest.Pending(db, stmts) {
			c, cancel := context.WithTimeout(ctx, 60*time.Second)
			op, derr := admin.UpdateDatabaseDdl(c, &databasepb.UpdateDatabaseDdlRequest{
				Database: db, Statements: []string{s},
			})
			if derr == nil {
				derr = op.Wait(c)
			}
			cancel()
			if derr != nil {
				t.Fatalf("apply DDL %q: %v", strings.SplitN(s, "\n", 2)[0], derr)
			}
			spannertest.Mark(db, s)
		}
	}

	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sc.Close)

	// A memoryService now, not the auth service: the vocabulary moved onto
	// MemoryService so that aclmw's selector layer, which is keyed by service,
	// covers a scope-level call (fix-vocabulary-permissions).
	return &memoryService{appdata: &app.Data{
		AuthStore:  authstore.New(sc),
		AgentStore: agentstore.New(sc, admin, func(context.Context, string) (*spanner.Client, error) { return sc, nil }),
	}}, db
}

func pbVocab(classes ...string) *agentpb.MemoryVocabulary {
	v := &agentpb.MemoryVocabulary{}
	for _, c := range classes {
		v.EntityClasses = append(v.EntityClasses, &agentpb.EntityClass{Name: c})
	}
	return v
}

// All three operations at BOTH levels, through the handlers.
func TestEmulatorVocabularyHandlersBothLevels(t *testing.T) {
	ctx := context.Background()
	s, db := newVocabularyService(t, ctx)
	entID := uuid.NewString()
	caller := ctxAs(uuid.NewString(), entID, "vocab@example.test")

	scopeID := "vocab-scope"
	if err := s.appdata.AgentStore.InsertAgent(ctx, db, &agentstore.Agent{
		EnterpriseID: entID, AgentInstanceID: scopeID, AgentName: "vocab scope",
		Region: "us-east-1", Status: agentstore.StatusActive, Kind: agentstore.ScopeKindAgent,
	}); err != nil {
		t.Fatalf("seed scope: %v", err)
	}

	// --- Enterprise level: declare, read, remove ---
	if _, err := s.DeclareMemoryVocabulary(caller, &agentpb.DeclareMemoryVocabularyRequest{
		Vocabulary: pbVocab("Person", "Organization"),
	}); err != nil {
		t.Fatalf("declare at enterprise level: %v", err)
	}
	got, err := s.GetMemoryVocabulary(caller, &agentpb.GetMemoryVocabularyRequest{})
	if err != nil {
		t.Fatalf("read at enterprise level: %v", err)
	}
	if got.GetDeclaration() == nil || len(got.GetDeclaration().GetEntityClasses()) != 2 {
		t.Errorf("enterprise declaration = %v, want 2 classes", got.GetDeclaration())
	}
	if got.GetResolved() == nil || len(got.GetResolved().GetEntityClasses()) != 2 {
		t.Errorf("enterprise resolved = %v, want 2 classes", got.GetResolved())
	}

	// --- Scope level: declare replaces the enterprise default for that scope ---
	if _, err := s.DeclareMemoryVocabulary(caller, &agentpb.DeclareMemoryVocabularyRequest{
		ScopeId: scopeID, Vocabulary: pbVocab("Ticket"),
	}); err != nil {
		t.Fatalf("declare at scope level: %v", err)
	}
	got, err = s.GetMemoryVocabulary(caller, &agentpb.GetMemoryVocabularyRequest{ScopeId: scopeID})
	if err != nil {
		t.Fatalf("read at scope level: %v", err)
	}
	if cs := got.GetResolved().GetEntityClasses(); len(cs) != 1 || cs[0].GetName() != "Ticket" {
		t.Errorf("scope resolved = %v, want only Ticket (replacement, not a merge)", cs)
	}

	// --- Remove at the scope level restores inheritance ---
	if _, err := s.RemoveMemoryVocabulary(caller, &agentpb.RemoveMemoryVocabularyRequest{ScopeId: scopeID}); err != nil {
		t.Fatalf("remove at scope level: %v", err)
	}
	got, err = s.GetMemoryVocabulary(caller, &agentpb.GetMemoryVocabularyRequest{ScopeId: scopeID})
	if err != nil {
		t.Fatalf("read after remove: %v", err)
	}
	if got.GetDeclaration() != nil {
		t.Errorf("after removal the scope still reports a declaration: %v", got.GetDeclaration())
	}
	if len(got.GetResolved().GetEntityClasses()) != 2 {
		t.Errorf("after removal the scope does not inherit the enterprise vocabulary: %v", got.GetResolved())
	}

	// --- Remove at the enterprise level leaves nothing resolving ---
	if _, err := s.RemoveMemoryVocabulary(caller, &agentpb.RemoveMemoryVocabularyRequest{}); err != nil {
		t.Fatalf("remove at enterprise level: %v", err)
	}
	got, err = s.GetMemoryVocabulary(caller, &agentpb.GetMemoryVocabularyRequest{ScopeId: scopeID})
	if err != nil {
		t.Fatalf("read after enterprise removal: %v", err)
	}
	if got.GetResolved() != nil {
		t.Errorf("a vocabulary still resolves after both levels were removed: %v", got.GetResolved())
	}
}

// The read reports "inherits" and "classifies nothing" as DIFFERENT answers, which
// is the whole reason declaration and resolution are separate fields.
func TestEmulatorVocabularyReadDistinguishesInheritingFromEmpty(t *testing.T) {
	ctx := context.Background()
	s, db := newVocabularyService(t, ctx)
	entID := uuid.NewString()
	caller := ctxAs(uuid.NewString(), entID, "vocab@example.test")

	inheriting, emptyDecl := "vocab-inherit", "vocab-empty"
	for _, id := range []string{inheriting, emptyDecl} {
		if err := s.appdata.AgentStore.InsertAgent(ctx, db, &agentstore.Agent{
			EnterpriseID: entID, AgentInstanceID: id, AgentName: id,
			Region: "us-east-1", Status: agentstore.StatusActive, Kind: agentstore.ScopeKindAgent,
		}); err != nil {
			t.Fatalf("seed scope %s: %v", id, err)
		}
	}
	if _, err := s.DeclareMemoryVocabulary(caller, &agentpb.DeclareMemoryVocabularyRequest{
		Vocabulary: pbVocab("Person"),
	}); err != nil {
		t.Fatalf("enterprise declare: %v", err)
	}
	// An EMPTY declaration: a vocabulary message carrying no classes.
	if _, err := s.DeclareMemoryVocabulary(caller, &agentpb.DeclareMemoryVocabularyRequest{
		ScopeId: emptyDecl, Vocabulary: &agentpb.MemoryVocabulary{},
	}); err != nil {
		t.Fatalf("empty declare: %v", err)
	}

	a, err := s.GetMemoryVocabulary(caller, &agentpb.GetMemoryVocabularyRequest{ScopeId: inheriting})
	if err != nil {
		t.Fatalf("read inheriting: %v", err)
	}
	if a.GetDeclaration() != nil {
		t.Errorf("an inheriting scope reported a declaration: %v", a.GetDeclaration())
	}
	if len(a.GetResolved().GetEntityClasses()) != 1 {
		t.Errorf("an inheriting scope did not resolve the enterprise vocabulary: %v", a.GetResolved())
	}

	b, err := s.GetMemoryVocabulary(caller, &agentpb.GetMemoryVocabularyRequest{ScopeId: emptyDecl})
	if err != nil {
		t.Fatalf("read empty: %v", err)
	}
	if b.GetDeclaration() == nil {
		t.Error("a scope declaring empty reported NO declaration; that is the inheriting answer")
	}
	if len(b.GetDeclaration().GetEntityClasses()) != 0 {
		t.Errorf("the empty declaration came back non-empty: %v", b.GetDeclaration())
	}
	if b.GetResolved() != nil {
		t.Errorf("a scope declaring empty resolved a vocabulary: %v", b.GetResolved())
	}
}

// A declaration for a scope that does not exist is NOT FOUND, so a typo cannot
// leave a row that silently never resolves for anything.
func TestEmulatorVocabularyUnknownScopeIsNotFound(t *testing.T) {
	ctx := context.Background()
	s, _ := newVocabularyService(t, ctx)
	entID := uuid.NewString()
	caller := ctxAs(uuid.NewString(), entID, "vocab@example.test")

	for _, call := range []struct {
		name string
		run  func() error
	}{
		{"declare", func() error {
			_, err := s.DeclareMemoryVocabulary(caller, &agentpb.DeclareMemoryVocabularyRequest{
				ScopeId: "no-such-scope", Vocabulary: pbVocab("Person"),
			})
			return err
		}},
		{"remove", func() error {
			_, err := s.RemoveMemoryVocabulary(caller, &agentpb.RemoveMemoryVocabularyRequest{
				ScopeId: "no-such-scope",
			})
			return err
		}},
		{"read", func() error {
			_, err := s.GetMemoryVocabulary(caller, &agentpb.GetMemoryVocabularyRequest{
				ScopeId: "no-such-scope",
			})
			return err
		}},
	} {
		t.Run(call.name, func(t *testing.T) {
			if err := call.run(); status.Code(err) != codes.NotFound {
				t.Errorf("got %v, want NotFound", err)
			}
		})
	}
}

// An UNSET vocabulary on declare is rejected rather than read as an empty
// declaration or as a removal, so a client that forgets the field cannot destroy
// the vocabulary it meant to leave alone.
func TestEmulatorVocabularyDeclareRequiresTheField(t *testing.T) {
	ctx := context.Background()
	s, _ := newVocabularyService(t, ctx)
	entID := uuid.NewString()
	caller := ctxAs(uuid.NewString(), entID, "vocab@example.test")

	if _, err := s.DeclareMemoryVocabulary(caller, &agentpb.DeclareMemoryVocabularyRequest{
		Vocabulary: pbVocab("Person"),
	}); err != nil {
		t.Fatalf("declare: %v", err)
	}
	// Field omitted entirely.
	_, err := s.DeclareMemoryVocabulary(caller, &agentpb.DeclareMemoryVocabularyRequest{})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("an unset vocabulary got %v, want InvalidArgument", err)
	}
	// And it destroyed nothing.
	got, err := s.GetMemoryVocabulary(caller, &agentpb.GetMemoryVocabularyRequest{})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(got.GetResolved().GetEntityClasses()) != 1 {
		t.Errorf("the rejected declare changed the stored vocabulary: %v", got.GetResolved())
	}
}

// A bounds or charset violation is relayed as InvalidArgument from the handler
// rather than flattened to Internal, so the caller learns which bound they hit.
func TestEmulatorVocabularyRejectionIsRelayed(t *testing.T) {
	ctx := context.Background()
	s, _ := newVocabularyService(t, ctx)
	entID := uuid.NewString()
	caller := ctxAs(uuid.NewString(), entID, "vocab@example.test")

	_, err := s.DeclareMemoryVocabulary(caller, &agentpb.DeclareMemoryVocabularyRequest{
		Vocabulary: pbVocab("Bad Name"),
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a charset violation got %v, want InvalidArgument", err)
	}
	if !strings.Contains(err.Error(), "Bad Name") {
		t.Errorf("the rejection does not name the offending class: %v", err)
	}
}
