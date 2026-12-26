# Claude Code Settings

## Go Formatting

After any Go source code changes (`.go` files), prefer running `goimports` (if available) over `go fmt` for consistency. Fall back to `go fmt ./...` if `goimports` is not installed, but suggest installing it via `go install golang.org/x/tools/cmd/goimports@latest`.

## Building

Always run the **Go Formatting** steps before building Go code.

To build, run `make` from the repo root (use the default target unless the user specifies otherwise). The root `Makefile` discovers every top-level `package main` directory and builds each into `bin/`.

## Local Development

Run `make dev-up` to start the local PostgreSQL 16 (`pgvector`), Dex OIDC (`dev@localhost` / `dev`), `jennah`, `jennah-proxy`, `agentgateway`, and Web Console stack, and `make dev-down` to tear it down. `make dev-up-yb` runs the same stack on YugabyteDB YSQL. See `deploy/postgres/README.md` and `SKILL.md` for PostgreSQL, OIDC, embedding, formation model, and host-native setup details.

## Release Versioning
Follow semantic versioning (`vMAJOR.MINOR.PATCH` for platform/console tags and `jnh-vMAJOR.MINOR.PATCH` for CLI tags):
- Bump the minor version for new features (resetting patch to 0).
- Bump the patch version for small edits, refactors, and bug fixes.

## Release Tagging
- Never create or push a `v*` or `jnh-v*` tag before `default.yml` and all seven required CI checks (`build`, `test-postgres`, `test-spanner`, `test-app`, `test-docs`, `test-deploy`, and `secrets`) are green on `main` for `HEAD`.
- Always cut and push release tags using `./scripts/release-tag.sh <tag>` (or `make release-tag TAG=<tag>`), rather than raw `git tag` and `git push`. Use `--dry-run` to verify readiness without tagging.
