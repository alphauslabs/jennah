package params

var (
	Config    string
	RunEnv    string
	LockTable string
	LockName  string

	// Version is the release this binary was built from. It is injected into
	// package main at build time via -ldflags "-X main.version=..." and copied
	// here so subcommands can read it without importing main.
	Version string
)
