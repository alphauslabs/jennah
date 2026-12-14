package main

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

var proprietaryInternalPrefixes = []string{
	"github.com/alphauslabs/jennah/internal/awsmp",
	"github.com/alphauslabs/jennah/internal/billing",
	"github.com/alphauslabs/jennah/internal/dormancy",
	"github.com/alphauslabs/jennah/internal/enterprise",
	"github.com/alphauslabs/jennah/internal/ripple",
	"github.com/alphauslabs/jennah/internal/slacknotify",
}

// TestOSSPackagesHaveNoProprietaryImports pins the OSS/Enterprise seam so core
// packages and OSS binaries can be cut into public alphauslabs/jennah without
// editing a single import.
func TestOSSPackagesHaveNoProprietaryImports(t *testing.T) {
	ossTargets := []string{
		"github.com/alphauslabs/jennah/jennah/app",
		"github.com/alphauslabs/jennah/jennah/services",
		"github.com/alphauslabs/jennah/jennah/fleet",
		"github.com/alphauslabs/jennah/jennah/subcmds",
		"github.com/alphauslabs/jennah/jennah-proxy/...",
		"github.com/alphauslabs/jennah/jnh/...",
		"github.com/alphauslabs/jennah/pkg/...",
	}
	checkNoProprietaryDeps(t, nil, ossTargets)
}

// TestOSSBuildTagExcludesProprietaryPackages verifies that building the main
// jennah binary with -tags oss pulls zero proprietary internal packages.
func TestOSSBuildTagExcludesProprietaryPackages(t *testing.T) {
	checkNoProprietaryDeps(t, []string{"-tags", "oss"}, []string{"github.com/alphauslabs/jennah/jennah"})
}

func checkNoProprietaryDeps(t *testing.T, extraFlags, targets []string) {
	t.Helper()
	args := append([]string{"list", "-json"}, extraFlags...)
	args = append(args, targets...)
	cmd := exec.Command("go", args...)
	cmd.Dir = ".."
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	type pkgInfo struct {
		ImportPath  string   `json:"ImportPath"`
		Imports     []string `json:"Imports"`
		TestImports []string `json:"TestImports"`
		Deps        []string `json:"Deps"`
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var p pkgInfo
		if err := dec.Decode(&p); err != nil {
			t.Fatalf("decode go list json: %v", err)
		}
		seen := map[string]bool{}
		for _, dep := range append(append(append([]string{}, p.Imports...), p.TestImports...), p.Deps...) {
			if seen[dep] {
				continue
			}
			seen[dep] = true
			for _, forbidden := range proprietaryInternalPrefixes {
				if dep == forbidden || strings.HasPrefix(dep, forbidden+"/") {
					t.Errorf("OSS package %s depends on proprietary package %s", p.ImportPath, dep)
				}
			}
		}
	}
}
