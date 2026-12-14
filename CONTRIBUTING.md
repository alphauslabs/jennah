# Contributing to Jennah

Thank you for your interest in Jennah.

## Issue-First Policy

Before opening a pull request for a new feature or architectural change, please open a GitHub Issue or Discussion first to align on design and scope.

- **Bug fixes and documentation improvements:** Small, well-tested fixes are welcome directly via PR with reproduction steps and tests.
- **New features:** Please discuss in an issue before implementing. Unsolicited feature PRs without prior issue alignment may be closed without review to protect maintainer bandwidth.

## AI-Assisted Contributions

Contributions written with coding agents or LLMs are welcome provided that:

1. You disclose AI assistance in the PR description.
2. You understand every line in the diff and have verified the behavior locally.
3. All required tests and formatting checks pass before requesting review.

## Local Development Checks

Format Go files with `goimports -w` (fallback: `go fmt ./...`) before building and testing:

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

# Run Web Console tests and TypeScript check
cd app && npm ci && npm test && npx next typegen && npx tsc --noEmit
```

## License

By contributing to Jennah, you agree that your contributions will be licensed under the Apache License, Version 2.0.
