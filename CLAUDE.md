# Claude Code Settings

## Go Formatting

After any Go source code changes (`.go` files), prefer running `goimports` (if available) over `go fmt` for consistency. Fall back to `go fmt ./...` if `goimports` is not installed, but suggest installing it via `go install golang.org/x/tools/cmd/goimports@latest`.

## Building

Always run the **Go Formatting** steps before building Go code.

To build, run `make` from the repo root (use the default target unless the user specifies one). The root `Makefile` discovers every top-level `package main` directory and builds each into `bin/`.
