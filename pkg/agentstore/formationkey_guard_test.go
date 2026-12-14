package agentstore

import (
	"strings"
	"testing"
)

// TestFormationKeyStmtsAlwaysClamped is formationkey.go's substitute for the
// package-wide static scan, which the file is exempt from (see the exemption note
// on TestEveryStatementClampsEnterprise).
//
// The exemption is narrow and only the CLAIM needs it: a DML `INSERT ... VALUES`
// binds the tenant keys as inserted values rather than as a `WHERE EnterpriseId =
// @p` predicate, which the scan's regexp cannot recognize even though such a write
// can only land in the caller's own slice. The other two statements carry the
// ordinary clamp and are checked here too, so this file's whole guarantee is in one
// place rather than split across two guards.
//
// What must hold for all three: the tenant and scope keys are the resolved values
// the store was given, every caller-influenced value binds as a parameter, and no
// value is ever interpolated into the SQL text.
func TestFormationKeyStmtsAlwaysClamped(t *testing.T) {
	// Adversarial caller values. A formation key and a fingerprint are the two
	// caller-influenced inputs here, and the key is the more dangerous of the two:
	// it is opaque, arbitrary, and lands in a primary key.
	hostile := []string{
		`z'); DROP TABLE AgentFormationKeys; --`,
		`') OR (1=1`,
		`@ent-injected`,
		`EnterpriseId = 'attacker'`,
		`other-tenant-key`,
		// Keyword-shaped but NOT exactly a token the template contains: an exact
		// match would fail the leak check below without indicating a real leak.
		`PENDING_COMMIT_TIMESTAMP()-injected`,
	}

	for _, cv := range hostile {
		stmts := map[string]struct {
			sql    string
			params map[string]any
		}{
			"claim":   {formationKeyClaimStmt(testEnt, testAgent, cv, cv).SQL, formationKeyClaimStmt(testEnt, testAgent, cv, cv).Params},
			"receipt": {formationReceiptStmt(testEnt, testAgent, cv, []byte(cv)).SQL, formationReceiptStmt(testEnt, testAgent, cv, []byte(cv)).Params},
			"lookup":  {formationKeyLookupStmt(testEnt, testAgent, cv).SQL, formationKeyLookupStmt(testEnt, testAgent, cv).Params},
		}
		for name, st := range stmts {
			// The tenant and scope keys are the RESOLVED values, never caller data.
			if st.params["ent"] != testEnt {
				t.Fatalf("%s %q: ent param = %v, want %q", name, cv, st.params["ent"], testEnt)
			}
			if st.params["agent"] != testAgent {
				t.Fatalf("%s %q: agent param = %v, want %q", name, cv, st.params["agent"], testAgent)
			}
			// The caller's key binds as a parameter.
			if st.params["key"] != cv {
				t.Fatalf("%s %q: key not bound (got %v)", name, cv, st.params["key"])
			}
			// Nothing caller-influenced appears in the SQL text.
			if strings.Contains(st.sql, cv) {
				t.Fatalf("%s: caller value %q was interpolated into the SQL:\n%s", name, cv, st.sql)
			}
			// Both key columns are named, so the row can only ever be addressed
			// within one slice.
			for _, want := range []string{"EnterpriseId", "AgentInstanceId", "@ent", "@agent", "@key"} {
				if !strings.Contains(st.sql, want) {
					t.Fatalf("%s: SQL missing %q:\n%s", name, want, st.sql)
				}
			}
			if !strings.Contains(st.sql, "AgentFormationKeys") {
				t.Fatalf("%s: SQL does not name AgentFormationKeys:\n%s", name, st.sql)
			}
		}
	}

	// The two statements that CAN carry a WHERE clamp must actually carry it. Only
	// the claim is exempt from that, and only because an INSERT has no WHERE.
	for name, sql := range map[string]string{
		"receipt": formationReceiptStmt(testEnt, testAgent, "k", nil).SQL,
		"lookup":  formationKeyLookupStmt(testEnt, testAgent, "k").SQL,
	} {
		for _, want := range []string{"EnterpriseId = @ent", "AgentInstanceId = @agent"} {
			if !strings.Contains(sql, want) {
				t.Errorf("%s: SQL does not clamp with %q:\n%s", name, want, sql)
			}
		}
	}
	if strings.Contains(formationKeyClaimStmt(testEnt, testAgent, "k", "f").SQL, "WHERE") {
		t.Error("the claim grew a WHERE clause; if it can carry a clamp it should not be exempt from the static scan")
	}

	// The receipt bytes are opaque and bound, never inspected or inlined.
	blob := []byte("{\"candidates\":[]}")
	st := formationReceiptStmt(testEnt, testAgent, "k", blob)
	if got, ok := st.Params["receipt"].([]byte); !ok || string(got) != string(blob) {
		t.Errorf("receipt payload not bound as bytes: %T %v", st.Params["receipt"], st.Params["receipt"])
	}
}
