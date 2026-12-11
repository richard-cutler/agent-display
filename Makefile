# Build, test and release entry points. `make help` lists the targets.
#
# Go is $(GO) and pnpm is $(PNPM); Node work uses pnpm only. Variables a
# target reads are named in its help line or in the comment above it.
# A `## text` after a target's prerequisites is its line in `make help`.

GO      ?= go
PNPM    ?= pnpm
PREFIX  ?= /usr/local
# The test image tag for integration and itest-image. Empty means
# scripts/itest.sh's default; the environment variable
# AGENT_DISPLAY_TEST_IMAGE, which the script reads, sets it too.
IMAGE   ?= $(AGENT_DISPLAY_TEST_IMAGE)
# The dashboard address e2e-real uses (the grace exit spec uses the next
# port too). Empty means the suite's default, 127.0.0.1:17475.
E2E_LISTEN ?=

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
NOVNC   := $(shell sed -n 's/.*"@novnc\/novnc": *"\([^"]*\)".*/\1/p' web/package.json)
# The module path comes from go.mod, so the -X flags below always name
# the package that is built.
MODULE  := $(shell $(GO) list -m 2>/dev/null)
VPKG     = $(if $(MODULE),$(MODULE)/internal/version,$(error '$(GO) list -m' printed no module path))
LDFLAGS  = -s -w -X $(VPKG).Version=$(VERSION) -X $(VPKG).Commit=$(COMMIT) -X $(VPKG).NoVNC=$(NOVNC)
# The oldest Go release that go.mod allows.
MIN_GO  := $(shell sed -n 's/^go //p' go.mod)
ARCHES  := amd64 arm64
HELPERBIN := internal/backend/docker/helperbin
NOVNC_DIR := web/node_modules/@novnc/novnc
SKILL   := skills/agent-display/SKILL.md
ITEST   := $(if $(IMAGE),AGENT_DISPLAY_TEST_IMAGE='$(IMAGE)' )scripts/itest.sh

.DEFAULT_GOAL := all

.PHONY: help all build web web-install install fmt-check vet vet-darwin lint check unit race test build-min-go \
	integration integration-local itest-image e2e e2e-real vulncheck ci \
	check-go dist release-files release verify-release clean distclean

help: ## List the targets
	@awk -F ':.*## ' '/^##@ / { printf "\n%s\n", substr($$0, 5) } /^[a-zA-Z0-9_-]+:.*## / { printf "  %-18s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

##@ Build

all: web build ## Build the frontend, then bin/agent-display with it embedded

build: ## Build bin/agent-display for this machine, embedding whatever web/dist holds
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/agent-display ./cmd/agent-display

web-install: ## Install the frontend's dependencies from the lockfile
	cd web && $(PNPM) install --frozen-lockfile

# `pnpm build` builds into a staging directory and swaps it with
# web/dist, so a concurrent `go build` never embeds a half-written
# frontend. Every build has web/dist/.gitkeep.
web: web-install ## Build the frontend into web/dist
	cd web && $(PNPM) build

# Does not build, so that `sudo make install` never compiles as root.
install: ## Install bin/agent-display under PREFIX (default /usr/local); honours DESTDIR
	@test -x bin/agent-display || { echo 'bin/agent-display is missing; run `make all` first' >&2; exit 1; }
	install -D -m 0755 bin/agent-display '$(DESTDIR)$(PREFIX)/bin/agent-display'

##@ Checks

# gofmt comes from the same Go release as $(GO).
fmt-check: ## Fail if gofmt would change any Go file
	@out=$$("$$($(GO) env GOROOT)/bin/gofmt" -l cmd internal web/*.go); \
	if [ -n "$$out" ]; then echo 'gofmt would change:' >&2; echo "$$out" >&2; exit 1; fi

vet: ## Run go vet, with and without the integration tag
	$(GO) vet ./...
	$(GO) vet -tags integration ./...

# The darwin code can't run here, but vet type-checks it and its tests,
# so a change that breaks the macOS build fails on Linux too.
vet-darwin: ## Run go vet for darwin/arm64, with and without the integration tag
	GOOS=darwin GOARCH=arm64 $(GO) vet ./...
	GOOS=darwin GOARCH=arm64 $(GO) vet -tags integration ./...

lint: fmt-check vet web-install ## Run fmt-check, vet and the frontend's linter
	cd web && $(PNPM) lint

check: ## Shellcheck the scripts; check go.mod against docker/go-toolchain
	GO='$(GO)' scripts/ci.sh check

unit: ## Run the unit tests
	$(GO) test -count=1 ./...

race: ## Run the unit tests with the race detector (needs gcc)
	CGO_ENABLED=1 $(GO) test -race -count=1 ./...

test: vet unit ## Run vet and the unit tests

# The go command downloads that release if it is not installed.
build-min-go: ## Build and vet with the oldest Go that go.mod allows
	GOTOOLCHAIN=go$(MIN_GO) $(GO) build ./...
	GOTOOLCHAIN=go$(MIN_GO) $(GO) vet ./...

integration: ## Run the integration tests in the Debian trixie image (docker; IMAGE picks the tag)
	$(ITEST)

integration-local: ## Run the integration tests on this machine, which needs the packages in docker/packages.txt
	$(GO) test -tags integration -count=1 -timeout 30m ./...

itest-image: ## Rebuild the integration test image
	$(ITEST) --build-only

e2e: web build ## Run Playwright against the mock dashboard
	cd web && $(PNPM) e2e

# web/e2e/real/setup.ts makes its own private installation under a new
# /tmp/ade-* directory (runtime, state and config directories and a
# config file), so the user's own sessions and config are not involved,
# and removes it afterwards.
e2e-real: web build ## Run Playwright against a real dashboard and sessions (needs the runtime packages; E2E_LISTEN picks the address)
	cd web && AGENT_DISPLAY_E2E=real AGENT_DISPLAY_BIN='$(CURDIR)/bin/agent-display' \
		$(if $(E2E_LISTEN),AGENT_DISPLAY_LISTEN='$(E2E_LISTEN)') $(PNPM) e2e

# Binary mode reports what is linked into the binaries, including the
# standard library of the Go release that built them. Needs network.
vulncheck: dist ## Run govulncheck on the release binaries
	GO='$(GO)' scripts/ci.sh vulncheck

# CI itself runs scripts/ci.sh in a debian:trixie container
# (.github/workflows/ci.yml), where the integration tests and e2e-real
# run directly. Here the integration tests use the docker image, and
# e2e-real is left out because it needs the runtime packages on this
# machine; run it separately if they are installed. The Docker backend's
# integration tests (CI's docker job) skip in the image; run them on a
# machine with Docker:
#   go test -tags integration -count=1 ./internal/backend/docker/...
ci: check lint vet-darwin unit race integration e2e vulncheck build-min-go ## Run what CI runs, as far as this machine can

##@ Release

# A Go older than go.mod's toolchain line would ship the standard
# library's known vulnerabilities.
check-go: ## Fail if Go is older than go.mod's toolchain line
	GO='$(GO)' scripts/release.sh check-go

# The darwin binaries embed the gzipped Linux binaries, the Docker
# backend's helper in its container, from $(HELPERBIN) (build tag
# embedhelper), so the Linux ones are built first.
dist: check-go web ## Build the frontend and static binaries for linux and darwin, amd64 and arm64, into dist/
	mkdir -p dist
	for arch in $(ARCHES); do \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$arch $(GO) build -trimpath -ldflags '$(LDFLAGS)' \
			-o dist/agent-display-linux-$$arch ./cmd/agent-display || exit 1; \
		gzip -9 -n -c dist/agent-display-linux-$$arch > $(HELPERBIN)/agent-display-linux-$$arch.gz || exit 1; \
	done
	for arch in $(ARCHES); do \
		CGO_ENABLED=0 GOOS=darwin GOARCH=$$arch $(GO) build -trimpath -tags embedhelper -ldflags '$(LDFLAGS)' \
			-o dist/agent-display-darwin-$$arch ./cmd/agent-display || exit 1; \
	done

# What ships next to the binaries: the project's MIT license, noVNC's
# license notice and the MPL-2.0 text it points to, the MIT license of
# pako, which noVNC vendors and the frontend bundles, the agent skill
# and the installer.
release-files: web-install
	mkdir -p dist
	cp LICENSE dist/LICENSE
	cp $(NOVNC_DIR)/LICENSE.txt dist/LICENSE.noVNC.txt
	cp $(NOVNC_DIR)/docs/LICENSE.MPL-2.0 dist/LICENSE.MPL-2.0
	cp $(NOVNC_DIR)/vendor/pako/LICENSE dist/LICENSE.pako.txt
	cp $(SKILL) dist/SKILL.md
	cp scripts/install.sh dist/install.sh

release: dist release-files ## Build dist/ in full (binaries, licenses, SKILL.md, install.sh, SHA256SUMS) and verify it; VERSION sets the version
	cd dist && rm -f SHA256SUMS && sha256sum agent-display-linux-* agent-display-darwin-* LICENSE* SKILL.md install.sh > SHA256SUMS
	GO='$(GO)' scripts/release.sh verify

verify-release: ## Check the files in dist/ without rebuilding them
	GO='$(GO)' scripts/release.sh verify

##@ Cleaning

clean: ## Remove bin/, dist/, the embedded helpers and the built frontend (web/dist keeps .gitkeep)
	rm -rf bin dist
	rm -f $(HELPERBIN)/*.gz
	[ ! -d web/dist ] || find web/dist -mindepth 1 ! -name .gitkeep -delete

distclean: clean ## Also remove web/node_modules and Playwright's output
	rm -rf web/node_modules web/test-results web/playwright-report web/blob-report
