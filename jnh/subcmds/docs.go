package subcmds

import (
	"sort"
	"strings"

	"github.com/alphauslabs/jennah/pkg/docsurl"
	"github.com/spf13/cobra"
)

// commandDocs maps a command path, as cobra spells it, to the documentation
// pages that explain the concepts behind it. Each entry is a page path under
// docsurl.Base, optionally with an #anchor.
//
// Help text says how to invoke a command; these pages say what the platform does
// with the call (what formation keeps, what superseding closes, what a selector
// reaches). An agent driving the CLI reads --help first, so the pointer belongs
// there, on the command it is about, rather than once on the root.
//
// The table is one place on purpose: a rename that strands an entry is caught by
// TestDocsLinksResolve in package main, which can see the whole tree.
var commandDocs = map[string][]string{
	"jnh": {"cli/"},

	"jnh agents": {"scopes/"},
	"jnh scopes": {"scopes/"},

	"jnh agents memory form":            {"forming/"},
	"jnh agents memory query":           {"retrieval/", "metadata/", "temporal/#querying-historical-state"},
	"jnh scopes memory query":           {"retrieval/", "metadata/", "temporal/#querying-historical-state", "scopes/#querying-across-multiple-scopes"},
	"jnh agents memory inspect":         {"inspecting/"},
	"jnh scopes memory inspect":         {"inspecting/"},
	"jnh agents memory commit":          {"chunking/", "metadata/"},
	"jnh scopes memory commit":          {"chunking/", "metadata/"},
	"jnh agents memory supersede-chunk": {"temporal/#superseding-close-the-old-write-the-new"},
	"jnh scopes memory supersede-chunk": {"temporal/#superseding-close-the-old-write-the-new"},
	"jnh agents memory supersede-edge":  {"temporal/#superseding-close-the-old-write-the-new"},
	"jnh scopes memory supersede-edge":  {"temporal/#superseding-close-the-old-write-the-new"},

	"jnh vocabulary": {"vocabulary/"},

	"jnh formation-model": {"byo-model/"},
	"jnh approvals":       {"approvals/"},
	"jnh gateway":         {"gateway/"},
	"jnh doctor":          {"cli/#checking-connectivity-with-jnh-doctor"},
	"jnh mcp":             {"mcp/"},

	"jnh keys":             {"access-control/#api-keys"},
	"jnh keys permissions": {"access-control/#the-permission-catalog"},
	"jnh team":             {"access-control/"},
	"jnh team roles":       {"access-control/#custom-roles"},

	"jnh datasets":            {"datastore/"},
	"jnh datasets query":      {"datastore-rows/"},
	"jnh datasets commit":     {"datastore-rows/"},
	"jnh datasets delete-row": {"datastore-rows/"},
}

// DocumentedCommands returns the command paths that carry documentation links,
// sorted, so a test can check each still names a command in the tree.
func DocumentedCommands() []string {
	paths := make([]string, 0, len(commandDocs))
	for p := range commandDocs {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths
}

// DocsURLs returns the full documentation URLs for a command path, or nil.
func DocsURLs(path string) []string {
	var urls []string
	for _, page := range commandDocs[path] {
		urls = append(urls, docsurl.Base+page)
	}
	return urls
}

// AttachDocs appends a "Docs:" block to the long help of every command in the
// tree that has an entry in commandDocs. It must run once, after the tree is
// assembled. A command with no long help gets its short line as the body, since
// cobra would otherwise have shown that.
func AttachDocs(root *cobra.Command) {
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		if urls := DocsURLs(c.CommandPath()); len(urls) > 0 {
			body := strings.TrimRight(c.Long, "\n")
			if body == "" {
				body = c.Short
			}
			c.Long = body + "\n\nDocs:\n  " + strings.Join(urls, "\n  ")
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(root)
}
