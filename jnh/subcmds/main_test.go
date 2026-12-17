package subcmds

import (
	"fmt"
	"os"
	"testing"
)

// TestMain points the per-user config directory at a temporary one for the whole
// package, so that no test can read, overwrite, or delete the developer's own
// jnh session, even if it forgets isolateConfigDir.
func TestMain(m *testing.M) {
	os.Exit(runIsolated(m))
}

func runIsolated(m *testing.M) int {
	dir, err := os.MkdirTemp("", "jnh-test-home")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create test home:", err)
		return 1
	}
	defer os.RemoveAll(dir)
	for _, name := range configDirEnv {
		if err := os.Setenv(name, dir); err != nil {
			fmt.Fprintln(os.Stderr, "isolate test home:", err)
			return 1
		}
	}
	return m.Run()
}

// configDirEnv lists what os.UserConfigDir reads: XDG_CONFIG_HOME on Linux, HOME
// on macOS (which ignores XDG_CONFIG_HOME), and AppData on Windows.
var configDirEnv = []string{"XDG_CONFIG_HOME", "HOME", "AppData"}

// isolateConfigDir gives one test its own config directory and returns it.
func isolateConfigDir(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	for _, name := range configDirEnv {
		t.Setenv(name, home)
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("UserConfigDir: %v", err)
	}
	return dir
}
