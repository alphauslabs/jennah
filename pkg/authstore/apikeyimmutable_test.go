package authstore

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"sort"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
)

// An ApiKeys row's immutability is load-bearing TWO capabilities away, so it is
// guarded here rather than left as a property someone might notice.
//
// `controlplane-cache` reasons from it: because a live key's authorization cannot
// change, a cached key row can only be wrong about REVOCATION, which is what lets the
// resolver treat a cached "invalid" as authoritative regardless of freshness and lets
// the staleness budget bound exactly one class of failure. A new mutation path would
// invalidate that argument silently — no test would fail, no reviewer of the new path
// would have reason to look at a caching requirement in another capability.
//
// This test fails when a fifth writer appears. It is deliberately source-level: the
// property is "nothing else writes this table", which no behavioral test can assert
// because the thing to be caught is code that does not exist yet.
func TestApiKeysWritersAreExactlyTheKnownSet(t *testing.T) {
	// The four mutation-builder writers, and what each is permitted to write.
	//
	//   CreateAPIKey     — the insert.
	//   RevokeAPIKey     — RevokedAt. Monotonic; withdraws authority.
	//   DeleteEnterprise — DeletedAt, tombstoning every key of the enterprise.
	//                      Monotonic; withdraws authority.
	//   TouchAPIKey      — LastUsedAt ONLY. Participates in no decision, is carried in
	//                      no cached copy, and deliberately does not bump UpdatedAt.
	want := map[string]bool{
		"CreateAPIKey":     true,
		"RevokeAPIKey":     true,
		"DeleteEnterprise": true,
		"TouchAPIKey":      true,
	}

	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("parse package: %v", err)
	}

	got := map[string]bool{}
	for _, pkg := range pkgs {
		for _, file := range pkg.Files {
			var fn string
			ast.Inspect(file, func(n ast.Node) bool {
				if d, ok := n.(*ast.FuncDecl); ok {
					fn = d.Name.Name
					return true
				}
				// spanner.InsertMap / UpdateMap / InsertOrUpdateMap / Delete("ApiKeys", …)
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || !strings.Contains(sel.Sel.Name, "Map") && sel.Sel.Name != "Delete" {
					return true
				}
				lit, ok := call.Args[0].(*ast.BasicLit)
				if ok && lit.Kind == token.STRING && strings.Trim(lit.Value, `"`) == "ApiKeys" {
					got[fn] = true
				}
				return true
			})
		}
	}

	if len(got) == 0 {
		t.Fatal("found no ApiKeys writers at all — the scan is broken, not the invariant")
	}
	for fn := range got {
		if !want[fn] {
			t.Errorf("NEW ApiKeys writer %q.\n"+
				"An ApiKeys row is required to be immutable except for revocation and "+
				"enterprise-deletion tombstoning (see the api-keys capability). "+
				"`controlplane-cache` relies on that to treat a cached invalid as "+
				"authoritative and to bound its staleness budget to one class of failure. "+
				"If this write is legitimate, update BOTH capabilities before adding it here.", fn)
		}
	}
	for fn := range want {
		if !got[fn] {
			t.Errorf("expected ApiKeys writer %q is gone; update this test and the api-keys capability together", fn)
		}
	}
}

// The mutation-builder scan above cannot see RAW DML, so raw DML is pinned
// separately: no statement in this package may write ApiKeys.
//
// There used to be exactly one, the agent-selector backfill `jennah migrate` ran for
// the add-agent-access-control cutover. It was the one exception to the immutability
// rule, and it turned out to be wrong in a way this test could not see: its
// `AgentSelectors IS NULL` guard could not tell a key that predated the column from a
// key created later with deliberately no agent reach, so every migrate widened the
// latter to every agent (fix-agent-selector-backfill). It is gone, and with it the
// only exception. A key's reach and permissions are fixed at creation, revocation is
// a builder write, and nothing else touches the row.
func TestApiKeysHaveNoRawDMLWriter(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	if err != nil {
		t.Fatalf("parse package: %v", err)
	}

	var found []string
	for _, pkg := range pkgs {
		for _, file := range pkg.Files {
			ast.Inspect(file, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				// Normalise, then match on the statement's LEADING verb: matching on
				// keywords anywhere misfires ("AGENTSELECTORS" contains "SELECT").
				norm := strings.Join(strings.Fields(strings.Trim(lit.Value, "`\"")), " ")
				v := strings.ToUpper(norm)
				if strings.HasPrefix(v, "UPDATE APIKEYS") ||
					strings.HasPrefix(v, "INSERT INTO APIKEYS") ||
					strings.HasPrefix(v, "DELETE FROM APIKEYS") {
					found = append(found, norm)
				}
				return true
			})
		}
	}
	sort.Strings(found)
	if len(found) != 0 {
		t.Fatalf("raw DML writes ApiKeys, which are immutable after creation except by revocation:\n%s",
			strings.Join(found, "\n"))
	}
}

// Recording a key's use must not disturb any cached copy of it.
//
// TouchAPIKey fires on every API-key-authenticated request. If it bumped UpdatedAt, the
// control-plane cache's change detection would re-broadcast an actively-used key on
// every single request — the read churn the cache exists to remove. The property is
// load-bearing rather than incidental, so it is pinned.
func TestEmuTouchAPIKeyDoesNotBumpUpdatedAt(t *testing.T) {
	s := emuStore(t)
	ctx := context.Background()

	k, err := s.CreateAPIKey(ctx, CreateAPIKeyInput{
		EnterpriseID: uniq("e"), CreatedByUserID: uniq("u"), Label: "t", Last4: "abcd", KeyHash: uniq("hash"),
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	read := func() (updatedAt, lastUsed spanner.NullTime) {
		row, rerr := s.sc.Single().ReadRow(ctx, "ApiKeys", spanner.Key{k.KeyID}, []string{"UpdatedAt", "LastUsedAt"})
		if rerr != nil {
			t.Fatalf("read back: %v", rerr)
		}
		if cerr := row.Columns(&updatedAt, &lastUsed); cerr != nil {
			t.Fatalf("scan: %v", cerr)
		}
		return
	}

	beforeUpdated, beforeUsed := read()
	if beforeUsed.Valid {
		t.Fatal("a freshly minted key should have no LastUsedAt")
	}

	s.TouchAPIKey(ctx, k.KeyID)

	afterUpdated, afterUsed := read()
	if !afterUsed.Valid {
		t.Fatal("TouchAPIKey did not record the use at all")
	}
	if afterUpdated.Valid != beforeUpdated.Valid || !afterUpdated.Time.Equal(beforeUpdated.Time) {
		t.Fatalf("TouchAPIKey bumped UpdatedAt (%v -> %v); every request on an active key "+
			"would now produce a change-detection delta and re-broadcast the row",
			beforeUpdated.Time, afterUpdated.Time)
	}
}
