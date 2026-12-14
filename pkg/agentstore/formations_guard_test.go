package agentstore

import (
	"strings"
	"testing"
	"time"
)

// TestFormationStmtsAlwaysClamped is formations.go's substitute for the
// package-wide static scan, which the file is exempt from (see the exemption note
// on TestEveryStatementClampsEnterprise).
//
// Two exemptions, held to two different standards:
//
//   - Every per-formation statement, the two INSERTs included, addresses exactly
//     one (enterprise, scope) slice: the tenant keys are the resolved values the
//     store was given, bound as parameters, and every statement that can carry a
//     WHERE clamp carries one.
//   - The recovery listing is enterprise-wide BY DESIGN, so it is held to reading
//     identifiers only and binding nothing a caller could influence. Whatever it
//     returns goes to a claim, which is clamped.
func TestFormationStmtsAlwaysClamped(t *testing.T) {
	hostile := []string{
		`z'); DROP TABLE AgentFormations; --`,
		`') OR (1=1`,
		`@ent-injected`,
		`EnterpriseId = 'attacker'`,
		`other-tenant-key`,
		`CURRENT_TIMESTAMP()-injected`,
	}

	for _, cv := range hostile {
		ref := FormationRef{ent: testEnt, agent: testAgent, id: cv}
		sub := FormationSubmission{Key: cv, Fingerprint: cv, Request: []byte(cv),
			Principal: FormationPrincipal{Kind: cv, ID: cv, APIKeyID: cv}}
		stmts := map[string]struct {
			sql    string
			params map[string]any
		}{
			"get":     {formationGetStmt(testEnt, testAgent, cv).SQL, formationGetStmt(testEnt, testAgent, cv).Params},
			"byKey":   {formationByKeyStmt(testEnt, testAgent, cv).SQL, formationByKeyStmt(testEnt, testAgent, cv).Params},
			"accept":  {formationAcceptStmt(ref, sub).SQL, formationAcceptStmt(ref, sub).Params},
			"adopt":   {formationAdoptStmt(ref, sub, []byte(cv), time.Now()).SQL, formationAdoptStmt(ref, sub, []byte(cv), time.Now()).Params},
			"claim":   {formationClaimStmt(ref, time.Minute).SQL, formationClaimStmt(ref, time.Minute).Params},
			"finish":  {formationFinishStmt(ref, 1, []byte(cv)).SQL, formationFinishStmt(ref, 1, []byte(cv)).Params},
			"commit":  {formationCommitFinishStmt(ref, 1, []byte(cv)).SQL, formationCommitFinishStmt(ref, 1, []byte(cv)).Params},
			"fail":    {formationFailStmt(ref, 1, cv, cv).SQL, formationFailStmt(ref, 1, cv, cv).Params},
			"requeue": {formationRequeueStmt(ref, 1, time.Second).SQL, formationRequeueStmt(ref, 1, time.Second).Params},
			"extend":  {formationExtendStmt(ref, 1, time.Second).SQL, formationExtendStmt(ref, 1, time.Second).Params},
			"delete":  {formationDeleteStmt(ref).SQL, formationDeleteStmt(ref).Params},
		}
		for name, st := range stmts {
			if st.params["ent"] != testEnt {
				t.Fatalf("%s %q: ent param = %v, want %q", name, cv, st.params["ent"], testEnt)
			}
			if st.params["agent"] != testAgent {
				t.Fatalf("%s %q: agent param = %v, want %q", name, cv, st.params["agent"], testAgent)
			}
			if strings.Contains(st.sql, cv) {
				t.Fatalf("%s: caller value %q was interpolated into the SQL:\n%s", name, cv, st.sql)
			}
			for _, want := range []string{"AgentFormations", "EnterpriseId", "AgentInstanceId", "@ent", "@agent"} {
				if !strings.Contains(st.sql, want) {
					t.Fatalf("%s: SQL missing %q:\n%s", name, want, st.sql)
				}
			}
			if strings.HasPrefix(strings.TrimSpace(st.sql), "INSERT") {
				continue
			}
			for _, want := range []string{"EnterpriseId = @ent", "AgentInstanceId = @agent"} {
				if !strings.Contains(st.sql, want) {
					t.Errorf("%s: SQL does not clamp with %q:\n%s", name, want, st.sql)
				}
			}
		}
	}

	// Every transition out of RUNNING is fenced on the claiming attempt, or a
	// zombie attempt could overwrite a newer one. The delete only ever removes a
	// FAILED formation.
	for name, sql := range map[string]string{
		"finish":  formationFinishStmt(FormationRef{}, 1, nil).SQL,
		"commit":  formationCommitFinishStmt(FormationRef{}, 1, nil).SQL,
		"fail":    formationFailStmt(FormationRef{}, 1, "", "").SQL,
		"requeue": formationRequeueStmt(FormationRef{}, 1, 0).SQL,
		"extend":  formationExtendStmt(FormationRef{}, 1, time.Second).SQL,
	} {
		if !strings.Contains(sql, "Attempts = @attempt") || !strings.Contains(sql, "State = 'RUNNING'") {
			t.Errorf("%s is not fenced on the running attempt:\n%s", name, sql)
		}
	}
	if !strings.Contains(formationDeleteStmt(FormationRef{}).SQL, "State = 'FAILED'") {
		t.Error("the delete is not restricted to FAILED formations")
	}

	// The enterprise-wide listing: identifiers only, and the limit is its only
	// parameter.
	owed := formationOwedStmt(10)
	sel := owed.SQL[:strings.Index(owed.SQL, "FROM")]
	for _, col := range []string{"Request", "Receipt", "Principal", "Fingerprint", "FormationKey"} {
		if strings.Contains(sel, col) {
			t.Errorf("the owed listing reads %s; it may read identifiers only:\n%s", col, owed.SQL)
		}
	}
	if len(owed.Params) != 1 || owed.Params["limit"] != int64(10) {
		t.Errorf("the owed listing binds %v; it may bind only its limit", owed.Params)
	}
}

func TestLeaseSecondsRoundsUp(t *testing.T) {
	for d, want := range map[time.Duration]int64{
		0:                       0,
		time.Second:             1,
		1500 * time.Millisecond: 2,
		time.Millisecond:        1,
		10 * time.Minute:        600,
	} {
		if got := leaseSeconds(d); got != want {
			t.Errorf("leaseSeconds(%v) = %d, want %d", d, got, want)
		}
	}
}
