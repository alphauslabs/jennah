# Workspace Mandates

## Go Source Code Formatting
- Always format `.go` files after making changes and before finalizing the update.
- **Preferred Tool:** Use `goimports` if available in the environment.
- **Fallback Tool:** If `goimports` is missing, use `go fmt ./...`. In this case, notify the user that `goimports` is recommended and suggest installing it (e.g., `go install golang.org/x/tools/cmd/goimports@latest`).
- Ensure all Go source code added to the repository conforms to these standards.

## Go Building
- Always run the **Go Source Code Formatting** steps before building Go code.
- To build, run `make` from the repo root (use the default target unless specified otherwise). The root `Makefile` discovers every top-level `package main` directory and builds each into `bin/`.
