package managedagents

import (
	"os"
	"regexp"
	"testing"
)

// TestEveryConsoleCatalogEntryHasAManifest keeps the console's catalog and these
// manifests in step until the console reads them (rebuild-mcp-surface, design D6).
func TestEveryConsoleCatalogEntryHasAManifest(t *testing.T) {
	src, err := os.ReadFile("../../app/src/lib/catalog.ts")
	if os.IsNotExist(err) {
		t.Skip("console catalog.ts is provided by enterprise overlay")
	}
	if err != nil {
		t.Fatal(err)
	}
	ids := regexp.MustCompile(`(?m)^\s+id: "([a-z0-9-]+)",`).FindAllStringSubmatch(string(src), -1)
	if len(ids) == 0 {
		t.Fatal("found no catalog ids; this check would pass vacuously")
	}
	for _, m := range ids {
		if _, ok := Get(m[1]); !ok {
			t.Errorf("the console catalog lists %q, and it has no manifest", m[1])
		}
	}
}

func TestGuardrailInstallsGroupByPayerOrg(t *testing.T) {
	m, _ := Get("aws-spend-guardrail")
	got := m.Installs([]string{
		"guardrail.e2e.222222222222.inbox", "guardrail.e2e.222222222222.config",
		"guardrail.msp_a.123456789012.inbox", "guardrail.prices", "guardrail.prices.111111111111.inbox", "crm.accounts",
	})
	if len(got) != 2 || got[0].Key != "e2e/222222222222" || len(got[0].Datasets) != 2 || got[1].Key != "msp_a/123456789012" {
		t.Fatalf("installs = %+v", got)
	}
}
