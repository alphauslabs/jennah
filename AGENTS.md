# Workspace Mandates

## Go Source Code Formatting
- Always format `.go` files after making changes and before finalizing the update.
- **Preferred Tool:** Use `goimports` if available in the environment.
- **Fallback Tool:** If `goimports` is missing, use `go fmt ./...`. In this case, notify the user that `goimports` is recommended and suggest installing it (e.g., `go install golang.org/x/tools/cmd/goimports@latest`).
- Ensure all Go source code added to the repository conforms to these standards.

## Go Building
- Always run the **Go Source Code Formatting** steps before building Go code.
- To build, run `make` from the repo root (use the default target unless specified otherwise). The root `Makefile` discovers every top-level `package main` directory and builds each into `bin/`.

## Rolling-Upgrade Compatibility (N / N-1)
- During surge replacement, old (`N-1`) and new (`N`) instances overlap on shared databases and hedge clusters.
- Static DDL changes must be additive within a single release. Use expand-and-contract across two releases for drops, renames, or type narrowing (enforced by `jennah/subcmds/ddlguard_test.go`).
- Wire payloads (`cpcache.Delta`, hedge broadcasts, and gRPC/protobuf messages) must stay additive: do not rename existing JSON tags, reuse protobuf field numbers, or reject unknown fields on broadcast receivers.

## Release Versioning
Follow semantic versioning (`vMAJOR.MINOR.PATCH` for platform/console tags and `jnh-vMAJOR.MINOR.PATCH` for CLI tags):
- Bump the minor version for new features (resetting patch to 0).
- Bump the patch version for small edits, refactors, and bug fixes.

## Release Tagging
- Never create or push a `v*` or `jnh-v*` tag before `default.yml` and all seven required CI checks (`build`, `test-postgres`, `test-spanner`, `test-app`, `test-docs`, `test-deploy`, and `secrets`) are green on `main` for `HEAD`.
- Always cut and push release tags using `./scripts/release-tag.sh <tag>` (or `make release-tag TAG=<tag>`), rather than raw `git tag` and `git push`. Use `--dry-run` to verify readiness without tagging.
