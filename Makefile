# go-infra development tasks.
#
# On Windows with MinGW-w64 8.1.0, a bare `go test -race` fails to start with
# 0xC0000139 (STATUS_ENTRYPOINT_NOT_FOUND): the race runtime resolves
# WaitOnAddress/WakeByAddress* from libkernel32.a into kernel32.dll, which
# does not export them on every Windows build. Linking libsynchronization.a
# routes those imports through the api-ms-win-core-synch-l1-2-0 API set,
# which is always present. Linux/macOS need none of this.
#
# Detection is by host OS, not by hardcoding the workaround: on Linux that
# flag is fatal (`/usr/bin/ld: cannot find -lsynchronization`).

GO ?= go
PKG := ./...

RACE_ENV :=
ifeq ($(OS),Windows_NT)
RACE_ENV := CGO_CFLAGS="-O2 -g" CGO_LDFLAGS="-lsynchronization"
endif

# Pinned so a local run and CI resolve the identical linter build.
GOLANGCI_VERSION := v2.15.0
GOVULNCHECK_VERSION := v1.10.0

CONCURRENCY_PKGS := ./structured/ ./workerpool/ ./conc/ ./event/ ./lifecycle/ ./hook/ ./queue/

.PHONY: all ci fmt vet lint deps vuln test test-race test-race-repeat stress \
        coverage api build check help

all: ci

## ci: full gate — what must pass before a commit/merge
# Order is deliberate: cheap structural checks first (fmt/vet/deps) so a
# trivial mistake fails in seconds instead of after the 4-minute race run.
# `api` and `coverage` are the two gates unique to this library and stay in
# the chain: they are what make it safe to import from other modules.
ci: fmt vet deps lint vuln test-race test-race-repeat coverage api build
	@echo "== ci passed =="

fmt:
	@echo "== gofmt =="
	@test -z "$$(gofmt -l .)" || { echo "gofmt needed on:"; gofmt -l .; exit 1; }

vet:
	@echo "== go vet =="
	$(GO) vet $(PKG)

## lint: golangci-lint with the pinned version (config in .golangci.yml)
lint:
	@echo "== golangci-lint $(GOLANGCI_VERSION) =="
	$(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION) run $(PKG)

## deps: go.mod/go.sum must already be tidy (tidy must not change anything)
deps:
	@echo "== go mod tidy check =="
	@before=$$(cat go.mod go.sum | md5sum 2>/dev/null || cat go.mod go.sum | md5); \
	$(GO) mod tidy; \
	after=$$(cat go.mod go.sum | md5sum 2>/dev/null || cat go.mod go.sum | md5); \
	if [ "$$before" != "$$after" ]; then \
		echo "go.mod/go.sum were not tidy; 'go mod tidy' changed them. Commit the result."; \
		git --no-pager diff --stat go.mod go.sum 2>/dev/null || true; \
		exit 1; \
	fi

## vuln: call-chain-aware vulnerability scan
vuln:
	@echo "== govulncheck $(GOVULNCHECK_VERSION) =="
	$(GO) run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) $(PKG)

test:
	@echo "== go test =="
	$(GO) test $(PKG) -count=1

test-race:
	@echo "== go test -race =="
	$(RACE_ENV) $(GO) test -race $(PKG) -count=1 -timeout 240s

## test-race-repeat: concurrency packages must survive repeated runs
test-race-repeat:
	@echo "== go test -race -count=5 (concurrency packages) =="
	$(RACE_ENV) $(GO) test -race -count=5 $(CONCURRENCY_PKGS)

## stress: long repeated concurrency runs, off the ci path by design
# test-race-repeat uses -count=5 because that fits the CI budget. The historical
# queue deadlock only appeared after ~120 repeats, so run this after touching any
# lock-free, close or shutdown path — 5 repeats are not enough evidence there.
stress:
	@echo "== go test -race -count=50 (concurrency packages) =="
	$(RACE_ENV) $(GO) test -race -count=50 -timeout 1800s $(CONCURRENCY_PKGS)

## coverage: per-package ratchet against scripts/coverage-baseline.txt
coverage:
	@echo "== coverage ratchet =="
	bash scripts/check-coverage.sh

## api: public API must not break against the base revision
api:
	@echo "== api compatibility =="
	bash scripts/check-api.sh $${BASE_REF:-HEAD^}

build:
	@echo "== go build =="
	$(GO) build $(PKG)

## check: alias for ci (kept so existing habits keep working)
check: ci

help:
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/## //'
