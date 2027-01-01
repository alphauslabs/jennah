package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/alphauslabs/jennah/jnh/subcmds"
	"github.com/alphauslabs/jennah/pkg/docsurl"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// TestNoCommandShadowsASharedFlag walks the whole command tree and fails naming
// any command that declares a flag whose name or shorthand belongs to the shared
// set on the root.
//
// Cobra resolves a leaf's own flag set FIRST, so a local declaration of a shared
// name wins silently: the persistent flag becomes unreachable on that command,
// the variable it fed stays empty, and the value the caller typed goes wherever
// the local declaration points it. Nothing at the shadowing line says what it
// displaced, because what it displaced is a line in another file.
//
// The shorthand is checked separately from the name. A private long flag with no
// shorthand still removes the shared one that has it: cobra reports the shorthand
// as unknown on that command rather than falling back to the persistent flag that
// defines it, so shadowing one spelling costs two.
//
// This test is the enforcement `cli-surface` requires. The prohibition it checks
// is not new; two commands broke it anyway and both were found by hand, which is
// what a rule nothing checks is worth.
//
// It lives in this package because this is the only one that can see both halves:
// the persistent set is declared on rootCmd here, and a test in subcmds would have
// to restate that set, which is a second source of truth for the thing being
// checked.
func TestNoCommandShadowsASharedFlag(t *testing.T) {
	shared := map[string]string{}     // flag name -> how to report it
	shorthands := map[string]string{} // shorthand -> the shared name owning it
	rootCmd.PersistentFlags().VisitAll(func(f *pflag.Flag) {
		shared[f.Name] = "--" + f.Name
		if f.Shorthand != "" {
			shorthands[f.Shorthand] = "--" + f.Name
		}
	})
	if len(shared) == 0 {
		t.Fatal("no persistent flags on the root command; this test would pass vacuously")
	}
	// The shorthand half of the check is only meaningful if a shared flag has one.
	if len(shorthands) == 0 {
		t.Fatal("no shared flag declares a shorthand; the shorthand half of this test would pass vacuously")
	}

	var offenders []string
	var walked int
	var walk func(*cobra.Command)
	walk = func(cmd *cobra.Command) {
		walked++
		// Flags() on a child includes the inherited persistent ones, so the check
		// is against LocalNonPersistentFlags(): what this command declares itself.
		cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
			if owner, dup := shared[f.Name]; dup {
				offenders = append(offenders, fmt.Sprintf(
					"%s declares --%s, which shadows the shared %s", cmd.CommandPath(), f.Name, owner))
			}
			if owner, dup := shorthands[f.Shorthand]; dup && f.Shorthand != "" {
				offenders = append(offenders, fmt.Sprintf(
					"%s declares -%s, which shadows the shared %s", cmd.CommandPath(), f.Shorthand, owner))
			}
		})
		for _, sub := range cmd.Commands() {
			walk(sub)
		}
	}
	for _, sub := range rootCmd.Commands() {
		walk(sub)
	}

	// The known offenders sit four and three levels down (`agents memory add-step`,
	// `datasets schema declare`), so a walk that stopped at the top level would
	// report a clean run over a tree that is not clean.
	if walked < 50 {
		t.Fatalf("walked %d commands, which is too few to be the whole tree", walked)
	}
	if len(offenders) > 0 {
		sort.Strings(offenders)
		t.Fatalf("a shared flag is shadowed, so it is unreachable on that command:\n  %s",
			strings.Join(offenders, "\n  "))
	}
}

// TestSharedFormatFlagReachesAddStep pins the runtime symptom the shadow caused,
// which no flag-metadata check can observe: cobra merges persistent flags into a
// command's set lazily, so on any unexecuted command `-o` resolves to nothing,
// including every command where it works.
//
// Parsing is the only proof. Each invocation is otherwise invalid (no --step-id),
// so the LOCAL refusal naming that flag means parsing reached the handler with the
// format flag accepted, where `unknown shorthand flag` would mean it never did.
// Nothing is sent in either case: the refusal precedes all credential and network
// work.
//
// The third case is the one that used to corrupt a row. `--output "3 members"` was
// the step's tool output and is now a format, so it fails as an unknown format
// before the command runs, rather than writing a step whose tool_output is a
// format name and whose presentation never changed.
func TestSharedFormatFlagReachesAddStep(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"scopes", "memory", "add-step", "scope-1", "-o", "json"}, "--step-id"},
		{[]string{"scopes", "memory", "add-step", "scope-1", "--output", "json"}, "--step-id"},
		{[]string{"agents", "memory", "add-step", "agent-1", "-o", "json"}, "--step-id"},
		// The old spelling with an old value: loud, and before anything is sent.
		{[]string{"scopes", "memory", "add-step", "scope-1", "--step-id", "s-1", "--output", "3 members"}, "output format"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			restoreOutput := params.Output
			t.Cleanup(func() { params.Output = restoreOutput })

			var sb strings.Builder
			rootCmd.SetOut(&sb)
			rootCmd.SetErr(&sb)
			rootCmd.SetArgs(tc.args)
			t.Cleanup(func() { rootCmd.SetOut(nil); rootCmd.SetErr(nil); rootCmd.SetArgs(nil) })

			err := rootCmd.Execute()
			if err == nil {
				t.Fatalf("want a refusal mentioning %q", tc.want)
			}
			if strings.Contains(err.Error(), "shorthand") || strings.Contains(err.Error(), "unknown flag") {
				t.Fatalf("the shared format flag is not reachable here: %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// A flag's default value is rendered into cobra's help text. Binding
// $JENNAH_API_KEY as --api-key's default therefore printed the live secret in
// `jnh --help` and in every subcommand's help, which is output people paste into
// bug reports and agents capture into transcripts.
//
// The fix is that the flag carries no default at all and the environment is read
// when the key is read (subcmds.APIKey). This asserts the property that matters:
// whatever is in the environment, the flag's default is empty, so there is
// nothing for help to print.
func TestAPIKeyFlagCarriesNoDefaultValue(t *testing.T) {
	const secret = "jennah_sk_l_supersecretvalue"
	t.Setenv("JENNAH_API_KEY", secret)

	f := rootCmd.PersistentFlags().Lookup("api-key")
	if f == nil {
		t.Fatal("no --api-key flag")
	}
	if f.DefValue != "" {
		t.Fatalf("--api-key DefValue = %q, want empty: a default is printed into help text", f.DefValue)
	}

	// And the whole help output, which is what actually gets shared.
	var sb strings.Builder
	rootCmd.SetOut(&sb)
	rootCmd.SetErr(&sb)
	t.Cleanup(func() { rootCmd.SetOut(nil); rootCmd.SetErr(nil) })
	if err := rootCmd.Help(); err != nil {
		t.Fatalf("help: %v", err)
	}
	if strings.Contains(sb.String(), secret) {
		t.Fatal("help output contains the API key from the environment")
	}
	if !strings.Contains(sb.String(), "JENNAH_API_KEY") {
		t.Error("help output does not name the environment variable it reads")
	}
}

// TestDocsLinksResolve checks that every command path in the documentation table
// still names a command, that the command's help carries each link once, and
// that each #anchor is an element id on the built page under lp/docs/. A rename
// on either side (a command, or a heading in docs/) would otherwise drop the
// link silently, since nothing else reads the table. The built site is checked
// in, so this stays offline; it is as fresh as the last `make docs`.
func TestDocsLinksResolve(t *testing.T) {
	pages := map[string]string{} // page path to built HTML, read once
	builtPage := func(page string) (string, error) {
		if html, ok := pages[page]; ok {
			return html, nil
		}
		for _, root := range []string{filepath.Join("..", "docs", "site"), filepath.Join("..", "lp", "docs")} {
			b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(page), "index.html"))
			if err == nil {
				pages[page] = string(b)
				return pages[page], nil
			}
		}
		return "", os.ErrNotExist
	}

	cmds := map[string]*cobra.Command{}
	var walk func(*cobra.Command)
	walk = func(c *cobra.Command) {
		cmds[c.CommandPath()] = c
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(rootCmd)

	for _, path := range subcmds.DocumentedCommands() {
		c, ok := cmds[path]
		if !ok {
			t.Errorf("%q has documentation links but is not a command", path)
			continue
		}
		for _, url := range subcmds.DocsURLs(path) {
			if n := strings.Count(c.Long, url); n != 1 {
				t.Errorf("%q help carries %s %d times, want 1", path, url, n)
			}
			page, anchor, ok := strings.Cut(strings.TrimPrefix(url, docsurl.Base), "#")
			if !ok {
				continue
			}
			html, err := builtPage(page)
			if os.IsNotExist(err) {
				// Built Zensical HTML is not checked into the OSS repo; verify the
				// markdown source file exists under docs/docs/.
				slug := strings.Trim(page, "/")
				srcPath := filepath.Join("..", "docs", "docs", filepath.FromSlash(slug)+".md")
				if _, statErr := os.Stat(srcPath); statErr != nil {
					t.Errorf("%q links %s, and neither built HTML nor source %s exists: %v", path, url, srcPath, statErr)
				}
				continue
			}
			if err != nil {
				t.Errorf("%q links %s, but the built page is unreadable: %v", path, url, err)
				continue
			}
			if !strings.Contains(html, `id="`+anchor+`"`) {
				t.Errorf("%q links %s, but built page for %s has no id %q (heading renamed? run `make docs`)", path, url, page, anchor)
			}
		}
	}
}
