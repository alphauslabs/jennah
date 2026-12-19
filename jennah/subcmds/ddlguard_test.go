package subcmds

import (
	"regexp"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
	"github.com/alphauslabs/jennah/pkg/querygate"
	pgstorage "github.com/alphauslabs/jennah/pkg/storage/postgres"
)

var destructiveDDLPattern = regexp.MustCompile(`\b(DROP TABLE|DROP COLUMN|ALTER COLUMN|RENAME TO|RENAME COLUMN)\b`)

// allowedDestructiveDDL explicitly allowlists pre-existing statements that are
// safe under N/N-1 rolling upgrades. Add entries only when an expand-and-contract
// migration has already completed in a prior release (cite that tag).
var allowedDestructiveDDL = map[string]string{
	"ALTER TABLE MEMBERSHIPS ALTER COLUMN ROLE STRING(64) NOT NULL": "widening Role from STRING(32) to STRING(64); backwards-compatible with N-1",
}

func normalizeDDL(stmt string) string {
	return strings.ToUpper(strings.Join(strings.Fields(stmt), " "))
}

func findDestructiveDDL(stmt string) (string, bool) {
	norm := normalizeDDL(stmt)
	match := destructiveDDLPattern.FindString(norm)
	if match == "" {
		return "", false
	}
	if _, ok := allowedDestructiveDDL[norm]; ok {
		return "", false
	}
	return match, true
}

func TestNoDestructiveStaticDDL(t *testing.T) {
	groups := []struct {
		name  string
		stmts []string
	}{
		{"authstore.DDL", authstore.DDL},
		{"agentstore.ControlPlaneDDL", agentstore.ControlPlaneDDL},
		{"agentstore.DataPlaneBaseDDL", agentstore.DataPlaneBaseDDL("endpoint")},
		{"agentstore.DataPlaneSchemaDDL", agentstore.DataPlaneSchemaDDL(8)},
		{"agentstore.LexicalIndexDDL", agentstore.LexicalIndexDDL()},
		{"approvals.ControlPlaneDDL", approvals.ControlPlaneDDL},
		{"dsstore.ControlPlaneDDL", dsstore.ControlPlaneDDL},
		{"dsstore.CatalogDDL", dsstore.CatalogDDL},
		{"dsstore.DataPlaneDDL", dsstore.DataPlaneDDL(1)},
		{"gatewaystore.ControlPlaneDDL", gatewaystore.ControlPlaneDDL},
		{"lifecycle.ControlPlaneDDL", lifecycle.ControlPlaneDDL},
		{"querygate.ControlPlaneDDL", querygate.ControlPlaneDDL},
		{"pgstorage.ControlPlaneDDL", pgstorage.ControlPlaneDDL()},
		{"pgstorage.DataPlaneDDL", pgstorage.DataPlaneDDL(8)},
	}

	for _, g := range groups {
		t.Run(g.name, func(t *testing.T) {
			for i, stmt := range g.stmts {
				if kw, bad := findDestructiveDDL(stmt); bad {
					t.Errorf("%s[%d] contains destructive DDL %q; use expand-and-contract across two releases:\n%s",
						g.name, i, kw, stmt)
				}
			}
		})
	}
}

func TestFindDestructiveDDLSelfTest(t *testing.T) {
	cases := []struct {
		stmt    string
		wantBad bool
	}{
		{"ALTER TABLE Foo ADD COLUMN IF NOT EXISTS Bar INT64", false},
		{"CREATE TABLE IF NOT EXISTS Foo (Id STRING(64))", false},
		{"ALTER TABLE Memberships ALTER COLUMN Role STRING(64) NOT NULL", false},
		{"DROP TABLE Foo", true},
		{"drop   column  Bar", true},
		{"ALTER TABLE Foo ALTER COLUMN Baz INT64", true},
		{"ALTER TABLE Foo RENAME TO Bar", true},
		{"ALTER TABLE Foo RENAME COLUMN Old TO New", true},
	}
	for _, tc := range cases {
		_, bad := findDestructiveDDL(tc.stmt)
		if bad != tc.wantBad {
			t.Errorf("findDestructiveDDL(%q) = %v, want %v", tc.stmt, bad, tc.wantBad)
		}
	}
}
