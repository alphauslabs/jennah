VERSION ?= $(shell git describe --tags --always --dirty --match=v* 2> /dev/null || cat $(CURDIR)/.version 2> /dev/null || echo v0)
PROXY_VERSION ?= $(shell git describe --tags --always --dirty --match='proxy-v*' 2> /dev/null || echo dev)

# Version stamps, per binary: jennah reports VERSION (v* tags) and jennah-proxy
# PROXY_VERSION (proxy-v* tags). Every other binary is built without linker flags;
# jnh in particular is stamped by goreleaser, and its own main.version must not
# pick up a backend tag here. Release steps pass the tag explicitly, since the CI
# clone is shallow and has no tags to describe.
LDFLAGS_jennah = -X main.version=$(VERSION)
LDFLAGS_jennah-proxy = -X main.proxyVersion=$(PROXY_VERSION)
BASE = $(CURDIR)

# Discover all top-level dirs that contain a 'package main' (excluding vendor/,
# bin/, .terraform/, and examples/: the latter holds self-contained example
# modules with their own go.mod that are not part of this module's build).
BINS = $(sort $(patsubst %/,%,$(dir $(shell grep -rl --include='*.go' '^package main' $(BASE) 2> /dev/null | grep -v '/vendor/' | grep -v '/examples/' | grep -v '/\.terraform/' | grep -v '/tools/'))))
BINS := $(filter-out bin vendor,$(notdir $(BINS)))

.PHONY: all clean test vet test-emulator emulator-up emulator-down dev-up dev-up-yb dev-seed dev-down dev-clean docs hooks secrets vuln release-tag $(BINS)
all: $(BINS)

# Build the Zensical docs site (classic Material theme) into docs/site/. Source
# lives in docs/; run `zensical serve` there to preview. Requires zensical
# locally: pip install zensical
docs:
	@PATH="$$HOME/.local/bin:$$PATH"; \
	if command -v zensical >/dev/null 2>&1; then \
		(cd $(BASE)/docs && zensical build --clean --strict); \
	elif command -v python3 >/dev/null 2>&1 && python3 -m zensical --version >/dev/null 2>&1; then \
		(cd $(BASE)/docs && python3 -m zensical build --clean --strict); \
	else \
		echo "docs: zensical not found. Install it with: pip install zensical" >&2; \
		exit 1; \
	fi

# Default to CGO_ENABLED=0 so pure-Go builds and tests work everywhere without
# libclockbound installed. For AWS ClockBound 3.0 release builds (hedge-cb on
# EC2 ASG / EKS), pass CGO_ENABLED=1 with libclockbound headers and libraries.
CGO_ENABLED ?= 0

# Unit tests (no external services; emulator-gated tests skip).
test:
	@CGO_ENABLED=$(CGO_ENABLED) GO111MODULE=on go test ./...

vet:
	@CGO_ENABLED=$(CGO_ENABLED) GO111MODULE=on go vet ./...

# Data-plane integration tests against a local Spanner emulator (docker + gcloud).
test-emulator:
	@$(BASE)/scripts/spanner-emulator.sh test

emulator-up:
	@$(BASE)/scripts/spanner-emulator.sh up

emulator-down:
	@$(BASE)/scripts/spanner-emulator.sh down

# Local Docker Compose dev stack (PostgreSQL 16 + pgvector, Dex OIDC, Jennah,
# jennah-proxy, agentgateway, and Next.js Web Console).
dev-up:
	@$(BASE)/scripts/dev-up.sh

# The same stack on YugabyteDB YSQL instead of PostgreSQL.
dev-up-yb:
	@$(BASE)/scripts/dev-up.sh --yugabyte

# Seed the local dev stack with demo memory, subjects, datasets, vocabulary, approvals, and gateway state.
dev-seed:
	@$(BASE)/scripts/dev-seed.sh

dev-down:
	@$(BASE)/scripts/dev-down.sh

dev-clean:
	@$(BASE)/scripts/dev-down.sh --volumes

hooks:
	git config core.hooksPath .githooks
	@echo "git hooks enabled (core.hooksPath=.githooks)"

secrets:
	@if command -v gitleaks >/dev/null 2>&1; then \
		gitleaks git --redact --verbose --config .gitleaks.toml .; \
	else \
		go run github.com/zricethezav/gitleaks/v8@v8.30.1 git --redact --verbose --config .gitleaks.toml .; \
	fi

vuln:
	@CGO_ENABLED=$(CGO_ENABLED) go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...

release-tag:
	@if [ -z "$(TAG)" ]; then \
		echo "usage: make release-tag TAG=vX.Y.Z (or jnh-vX.Y.Z)" >&2; \
		exit 1; \
	fi
	@$(BASE)/scripts/release-tag.sh "$(TAG)"

$(BINS):| $(BASE)/bin
	@CGO_ENABLED=$(CGO_ENABLED) GO111MODULE=on go build -v -trimpath -ldflags "$(LDFLAGS_$@)" -o $(BASE)/bin/$@ ./$@

$(BASE)/bin:
	@mkdir -p $@

clean:
	@rm -rf $(BASE)/bin
