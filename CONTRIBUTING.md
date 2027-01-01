# Contributing to Jennah

Thank you for your interest in Jennah.

## Issue-First and Spec-Driven Workflow

Before implementing a new feature, API addition, or architectural change, please align on scope and design first:

- **Bug fixes and documentation improvements:** Small, well-tested fixes are welcome directly via pull request with reproduction steps and tests. They do not require an OpenSpec change.
- **New features and behavior changes:** Open a GitHub Issue, Discussion, or spec-only pull request first using [OpenSpec](https://github.com/Fission-AI/OpenSpec) (`openspec/changes/<change-name>/` with `proposal.md`, delta `specs/`, `design.md`, and `tasks.md`). Unsolicited feature PRs without prior alignment may be closed without review to protect maintainer bandwidth.
- **Picking up existing OpenSpec changes:** Active proposals live under `openspec/changes/` with checklists in `tasks.md`. Before starting work on one, open a brief GitHub Issue (or comment on an existing Discussion) naming the change and task numbers you plan to take, so maintainers can confirm it is still active and unclaimed. Smaller pull requests scoped to a section or single task are preferred; check off completed items in `tasks.md` in each PR, and leave archiving the change until all tasks are complete.

Validate OpenSpec artifacts strictly before opening or updating a PR:

```bash
# Validate a specific change strictly
openspec validate "<change-name>" --strict

# Validate main specs when syncing or archiving
openspec validate --specs --strict
```

## AI-Assisted Contributions

Contributions written with coding agents or LLMs are welcome provided that:

1. You disclose AI assistance in the PR description.
2. You understand every line in the diff and have verified the behavior locally.
3. All required tests, formatting checks, and secret scans pass before requesting review.

## Secret Scanning

This repository scans for leaked credentials and internal identifiers with `gitleaks` (`.gitleaks.toml`). Enable the local pre-commit hook once per clone:

```bash
# Enable .githooks/pre-commit to scan staged changes before commit
make hooks

# Run the full-history secret scan (same check as CI)
make secrets
```

## Local Development Checks

Format Go files with `goimports -w` (fallback: `go fmt ./...`) before building and testing. The `main` branch is protected by a ruleset requiring pull request review and all seven CI checks (`build`, `test-postgres`, `test-spanner`, `test-app`, `test-docs`, `test-deploy`, and `secrets`):

```bash
# Build all Go binaries
make

# Run unit, boundary, and tenancy guard tests
CGO_ENABLED=0 go test -count=1 ./...

# Run PostgreSQL 16+ and pgvector conformance suite
TEST_POSTGRES_DSN=\
"postgres://jennah:jennah@127.0.0.1:5432/jennah_test?sslmode=disable" \
  ./scripts/postgres-test.sh

# Run Cloud Spanner emulator conformance suite
./scripts/spanner-emulator.sh

# Run Web Console tests, type checks, and production build
cd app && npm ci && npm test && npx next typegen && npx tsc --noEmit && npm run build

# Validate Zensical documentation when editing docs/
make docs

# Scan git history for secrets
make secrets

# Check for known vulnerabilities in reachable Go code
make vuln
```

## Releasing and Tagging

Release tags (`vMAJOR.MINOR.PATCH` and `jnh-vMAJOR.MINOR.PATCH`) must only be created after `default.yml` is green on `main` for the target commit. Use the gated helper script (or `make release-tag`):

```bash
# Verify checks without tagging or pushing
./scripts/release-tag.sh --dry-run v0.18.4

# Create and push the annotated tag after verifying CI
./scripts/release-tag.sh v0.18.4
# or: make release-tag TAG=v0.18.4
```

The `release-jnh.yml` workflow also checks that the tagged commit is an ancestor of `origin/main` and has a completed successful `default.yml` run before publishing release artifacts or updating the Homebrew tap.

## License

By contributing to Jennah, you agree that your contributions will be licensed under the Apache License, Version 2.0.
