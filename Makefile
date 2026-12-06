# Makefile for roborev development builds

VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
# Public PostHog ingest key. Builds without it send no telemetry.
POSTHOG_PROJECT_KEY ?= phc_AzHd9YvuHR7M5poKzC6eW654d3SgKyBdoQPuwkWhimUf
# Channel that delivered the binary, for update policy and telemetry.
# Empty or kenn builds update themselves. A package manager name, such as
# homebrew, makes the build refuse to update itself.
DISTRIBUTION ?=
BINDIR ?= bin
# Recursive so a target can set DISTRIBUTION for its own build.
LDFLAGS = -X go.kenn.io/roborev/internal/version.Version=$(VERSION) -X go.kenn.io/kit/telemetry/posthog.projectKey=$(POSTHOG_PROJECT_KEY) -X go.kenn.io/roborev/internal/version.Distribution=$(DISTRIBUTION) -X go.kenn.io/kit/telemetry/posthog.distribution=$(DISTRIBUTION)
ACP_TEST_COMMAND ?= $(abspath scripts/acp-agent)
ACP_TEST_ADAPTER ?= codex
ACP_TEST_ARGS ?=
ACP_TEST_DISABLE_MODE ?=
ACP_TEST_MODE ?=
ACP_TEST_MODEL ?=
CODEX_SKILL_EVAL_MODELS ?= gpt-5.6-sol
QUALITY_EVAL_MODEL ?= zai/glm-5.3-flash
QUALITY_EVAL_REASONING ?= max
QUALITY_EVAL_REPEATS ?= 3

# Pinned golangci-lint version. Single source of truth is .custom-gcl.yml: CI
# reads it via `make print-golangci-lint-version` (see .github/workflows/ci.yml),
# and `make lint`/`make lint-ci` refuse to run unless the local binary matches.
# A mismatched version can silently apply different formatting/fixes.
GOLANGCI_LINT_VERSION := $(shell sed -n 's/^version: v//p' .custom-gcl.yml)

# Keep the golangci-lint cache per-checkout. The default user-global cache
# stores raw linter findings keyed by package content with absolute file
# paths from whichever checkout computed them. Post-processors (nolint,
# generated-file exclusion) re-read files at those paths on every run; if
# another worktree with identical content populated the cache and was later
# deleted, those reads fail and suppressed findings leak through as errors
# (golangci-lint #3502). A per-checkout cache dies with its checkout.
export GOLANGCI_LINT_CACHE := $(CURDIR)/.golangci-lint-cache

# Compile without absolute source paths so every checkout and worktree shares
# one Go build cache instead of each compiling its own copy of every package.
# Read `go env` first so flags saved with `go env -w GOFLAGS=...` survive the
# export. GOFLAGS=-trimpath=false opts out. Debuggers need a source mapping:
# docs/development.md#shared-build-cache-and-debugging.
ifeq ($(origin GOFLAGS),undefined)
GOFLAGS := $(shell go env GOFLAGS)
endif
ifeq ($(filter -trimpath -trimpath=%,$(GOFLAGS)),)
override GOFLAGS += -trimpath
endif
export GOFLAGS

.PHONY: build homebrew web-deps web-build web-dev web-test web-check web-typecheck web-lint web-format-check web-test-e2e web-assets-check web-embed web-restore web-release-check release-snapshot-check install clean test test-agent-setup test-git-isolation test-agentsview-cleanup test-codex-skill-eval test-review-quality-eval test-review-quality-offline test-integration test-sandbox-integration test-acp-integration test-acp-integration-codex test-acp-integration-claude test-postgres test-all postgres-up postgres-down test-postgres-ci api-generate api-check api-breaking lint lint-ci markdown markdown-ci check-golangci-lint print-golangci-lint-version check-actions check-renovate-config install-hooks docs-install docs-build docs-serve docs-preview docs-check docs-screenshots docs-assets-branch docs-generated-assets-branch docs-deploy-staging docs-deploy check-links check-links-live

build: web-embed
	@set -e; trap '$(MAKE) web-restore' EXIT; \
		mkdir -p bin; \
		go build -ldflags="$(LDFLAGS)" -o bin/roborev ./cmd/roborev

# Homebrew build profile: the normal build with cgo, owned by Homebrew.
# Formulas run: make homebrew VERSION=<version> BINDIR=<dir>
homebrew: DISTRIBUTION = homebrew
homebrew: web-embed
	@set -e; trap '$(MAKE) web-restore' EXIT; \
		mkdir -p "$(BINDIR)"; \
		CGO_ENABLED=1 go build -ldflags="$(LDFLAGS)" -o "$(BINDIR)/roborev" ./cmd/roborev

web-deps:
	bun install --frozen-lockfile

web-build: web-deps
	cd web && bun run build

web-dev:
	cd web && bun run dev:full

web-test: web-deps
	cd web && bun run test $(WEB_TEST_FILES)

web-check: web-typecheck web-lint web-format-check

web-typecheck: web-deps
	cd web && bun run typecheck

web-lint: web-deps
	cd web && bun run eslint --max-warnings 0 $(if $(WEB_CHECK_FILES),$(WEB_CHECK_FILES),.)

web-format-check: web-deps
	cd web && bun run prettier --check $(if $(WEB_CHECK_FILES),$(WEB_CHECK_FILES),.)

web-test-e2e:
	cd web && bun run test:e2e

web-assets-check: web-build
	cd web && bun run assets:check

web-embed: web-assets-check
	cd web && bun run assets:embed

web-restore:
	cd web && bun run assets:restore

web-release-check: web-embed
	@set -e; trap '$(MAKE) web-restore' EXIT; \
		ROBOREV_RUN_WEB_RELEASE_CHECK=1 CGO_ENABLED=0 \
		go test -v ./internal/web -run '^TestEmbeddedRelease' -count=1

release-snapshot-check:
	@set -e; trap 'cd web && bun run assets:restore' EXIT; \
		goreleaser build --snapshot --clean --single-target; \
		executables="$$(find dist -type f -name roborev)"; \
		test "$$(printf '%s\n' "$$executables" | sed '/^$$/d' | wc -l | tr -d ' ')" = "1"; \
		chmod u+x "$$executables"; \
		"$$executables" verify-web-assets; \
		goreleaser release --snapshot --clean; \
		cd web && bun run assets:restore; \
		cd .. && git diff --exit-code -- internal/web/dist

install:
	@set -e; $(MAKE) web-embed; trap '$(MAKE) web-restore' EXIT; \
		if [ -z "$(HOME)" ]; then echo "error: HOME is not set" >&2; exit 1; fi; \
		mkdir -p "$(HOME)/.local/bin"; \
		go build -ldflags="$(LDFLAGS)" -o "$(HOME)/.local/bin/roborev" ./cmd/roborev; \
		echo "Installed to ~/.local/bin/roborev"

clean:
	rm -rf bin/

docs-install:
	cd docs && uv sync --frozen --no-dev

docs-build:
	cd docs && uv run --frozen bash ./vercel-build.sh

docs-serve:
	cd docs && bash assets/hydrate-assets.sh && uv run bash ./zensical-docs.sh serve

docs-preview:
	cd docs && bash assets/hydrate-assets.sh && uv run bash ./zensical-docs.sh preview $(DOCS_PREVIEW_PORT)

docs-check:
	bash scripts/check-docs.sh

markdown:
	cd docs && uv run --frozen python scripts/format_markdown.py

markdown-ci:
	cd docs && uv run --frozen python -m unittest scripts/test_format_markdown.py
	cd docs && uv run --frozen python scripts/format_markdown.py --check

# With DOCS_SCREENSHOTS_OUTPUT and DOCS_SCREENSHOTS_CORPUS set, build the
# complete docs-generated-assets tree into $(DOCS_SCREENSHOTS_OUTPUT)/assets
# from an approved corpus, using only Docker on the host.
docs-screenshots:
ifdef DOCS_SCREENSHOTS_OUTPUT
	bash docs/screenshots/build-generated-assets.sh "$(DOCS_SCREENSHOTS_OUTPUT)"
else
	bash docs/screenshots/screenshot-all.sh
endif

docs-assets-branch:
	bash docs/assets/update-static-assets-branch.sh

docs-generated-assets-branch:
	bash docs/screenshots/update-generated-assets-branch.sh

docs-deploy-staging:
	vercel deploy docs

docs-deploy:
	vercel deploy docs --prod

# Regenerate the checked-in OpenAPI document and public Go client.
api-generate:
	go generate ./pkg/client/generated
	cd web && bun run generate

api-check:
	@set -e; tmp="$$(mktemp -d)"; trap 'chmod -R u+w "$$tmp"; rm -rf "$$tmp"' EXIT; \
		mkdir -p "$$tmp/pkg/client/generated"; \
		cp pkg/client/generated/config.yaml "$$tmp/pkg/client/generated/config.yaml"; \
		cp pkg/client/generated/native_uuid_overlay.yaml "$$tmp/pkg/client/generated/native_uuid_overlay.yaml"; \
		cp pkg/client/generated/raw_json_overlay.yaml "$$tmp/pkg/client/generated/raw_json_overlay.yaml"; \
		cp pkg/client/generated/raw_responses.tmpl "$$tmp/pkg/client/generated/raw_responses.tmpl"; \
		go run ./internal/daemon_client/openapi_generate -format yaml -o "$$tmp/pkg/client/openapi.yaml"; \
		(cd "$$tmp/pkg/client/generated" && \
			$(DOWNLOAD_RETRY) go run github.com/doordash-oss/oapi-codegen-dd/v3/cmd/oapi-codegen@v3.76.5 \
				-config config.yaml ../openapi.yaml); \
		diff -u pkg/client/openapi.yaml "$$tmp/pkg/client/openapi.yaml"; \
		diff -ru --exclude=config.yaml --exclude=generate.go --exclude=native_uuid_overlay.yaml \
			--exclude=raw_json_overlay.yaml --exclude=raw_responses.tmpl \
			pkg/client/generated "$$tmp/pkg/client/generated"
	cd web && bun run generate:check

# Fail when the committed OpenAPI contract introduces breaking changes for
# existing clients relative to BASE_REF (default origin/main).
api-breaking:
	bash scripts/openapi-breaking.sh $(BASE_REF)

# Unit tests only (excludes integration and postgres tests)
test:
	go test ./...

test-agent-setup:
	go test ./cmd/roborev ./internal/agenthook ./internal/mcpconfig -run '^(TestAgentSetupMCPReruns|TestAgentSetupPreservesMCPSettings|TestAgentSetupKeepsResolvableHookExecutable|TestAgentReadinessRequiresMatchingHookAndSkillMode|TestAgentSetupReportsUnsupportedAgentUnknown|TestAgentSetupDoesNotInstallHooksWhenMCPFails|TestDoctorReportsDaemonStartedDuringMCPCheck|TestAgentReadinessShowsNextStepOnce|TestQuickstartCodexTrust|TestClaudeKitInstallOptionsKeepExecutableAndArguments|TestInstallMergesAndSwitchesTransports|TestInstallDryRunAndInvalidInputPreserveConfig|TestInstallWhitespaceOnlyConfig|TestInstallPreservesConfigSymlinkAndMode)$$'

.PHONY: test-search-mirror-growth
# The growth tag keeps full builds and feed paging out of ordinary/race tests.
test-search-mirror-growth:
	CGO_ENABLED=0 go test -p 1 -tags=growth ./internal/searchindex ./internal/storage -run '^Test(ReconcilerInitialMirrorGrowth|SearchFeedPagingGrowth)$$' -timeout=10m -count=1 -v

test-agentsview-cleanup:
	go test ./internal/testenv -run '^Test(RunIsolatedMainStopsAgentsView|StopAgentsview)$$' -count=1

test-git-isolation:
	go test -run '^TestGitUsingTestPackagesUseIsolatedTestMain$$' .

test-codex-skill-eval:
	ROBOREV_RUN_CODEX_SKILL_EVAL=1 ROBOREV_CODEX_SKILL_EVAL_MODELS="$(CODEX_SKILL_EVAL_MODELS)" go test -tags=codexeval ./internal/skills -run TestCodexSkillExplicitInvocation -count=1 -v

# Runs only synthetic offline evaluation checks, regardless of the caller's environment.
test-review-quality-offline:
	env -u ROBOREV_RUN_QUALITY_EVAL -u ROBOREV_QUALITY_PLAN_ONLY -u ROBOREV_QUALITY_RESULTS -u ROBOREV_QUALITY_JUDGMENTS go test -tags=qualityeval ./internal/review -run '^TestQuality' -count=1

# Explicit source heads, auth and output path are required; see development docs.
# ROBOREV_QUALITY_PLAN_ONLY=1 prepares the complete plan without model calls.
test-review-quality-eval:
	ROBOREV_RUN_QUALITY_EVAL=1 ROBOREV_QUALITY_MODEL="$(QUALITY_EVAL_MODEL)" ROBOREV_QUALITY_REASONING="$(QUALITY_EVAL_REASONING)" ROBOREV_QUALITY_REPEATS="$(QUALITY_EVAL_REPEATS)" go test -tags=qualityeval ./internal/review -run '^TestReviewQualityEvaluation$$' -count=1 -v -timeout=0

# Unit + slow integration tests (no postgres required)
test-integration:
	go test -tags=integration ./...

test-sandbox-integration:
	ROBOREV_RUN_SANDBOX_INTEGRATION=1 go test -tags=integration ./internal/agent ./internal/sandbox -run Sandbox -count=1 -v
	ROBOREV_RUN_SANDBOX_INTEGRATION=1 go test -tags=integration ./internal/daemon -run 'CICheck.*SandboxIntegration' -count=1 -v

# ACP adapter integration smoke test (opt-in external dependency)
# Usage:
#   make test-acp-integration
#   make test-acp-integration ACP_TEST_ADAPTER=claude
#   make test-acp-integration ACP_TEST_COMMAND=codex-acp
#   make test-acp-integration ACP_TEST_ARGS="--provider codex"
#   make test-acp-integration ACP_TEST_DISABLE_MODE=1
#   make test-acp-integration ACP_TEST_MODE=plan ACP_TEST_MODEL=gpt-5
test-acp-integration:
	ROBOREV_RUN_ACP_INTEGRATION=1 \
	ROBOREV_ACP_ADAPTER="$(ACP_TEST_ADAPTER)" \
	ROBOREV_ACP_TEST_COMMAND="$(ACP_TEST_COMMAND)" \
	ROBOREV_ACP_TEST_ARGS="$(ACP_TEST_ARGS)" \
	ROBOREV_ACP_TEST_DISABLE_MODE="$(ACP_TEST_DISABLE_MODE)" \
	ROBOREV_ACP_TEST_MODE="$(ACP_TEST_MODE)" \
	ROBOREV_ACP_TEST_MODEL="$(ACP_TEST_MODEL)" \
		go test -tags="integration acp" ./internal/agent -run TestACPReviewViaExternalAdapter -count=1 -v

test-acp-integration-codex:
	@if [ "$(ACP_TEST_COMMAND)" = "$(abspath scripts/acp-agent)" ] && \
		[ -z "$$ROBOREV_ACP_ADAPTER_COMMAND" ] && \
		! command -v codex-acp >/dev/null 2>&1; then \
		echo "error: codex-acp was not found on PATH."; \
		echo ""; \
		echo "Install it with:"; \
		echo "  npm install -g @zed-industries/codex-acp"; \
		echo ""; \
		echo "Or override the wrapper command:"; \
		echo "  make test-acp-integration-codex ACP_TEST_COMMAND=/path/to/your/acp-wrapper"; \
		echo "  export ROBOREV_ACP_ADAPTER_COMMAND=/path/to/your/acp-wrapper"; \
		exit 127; \
	fi
	@$(MAKE) test-acp-integration ACP_TEST_ADAPTER=codex ACP_TEST_DISABLE_MODE=1

test-acp-integration-claude:
	@if [ "$(ACP_TEST_COMMAND)" = "$(abspath scripts/acp-agent)" ] && \
		[ -z "$$ROBOREV_ACP_ADAPTER_COMMAND" ] && \
		! command -v claude-agent-acp >/dev/null 2>&1; then \
		echo "error: claude-agent-acp was not found on PATH."; \
		echo ""; \
		echo "Install it with:"; \
		echo "  npm install -g @zed-industries/claude-agent-acp"; \
		echo ""; \
		echo "Then rerun this target."; \
		echo ""; \
		echo "Or override the wrapper command:"; \
		echo "  make test-acp-integration-claude ACP_TEST_COMMAND=/path/to/your/acp-wrapper"; \
		echo "  export ROBOREV_ACP_ADAPTER_COMMAND=/path/to/your/acp-wrapper"; \
		exit 127; \
	fi
	@$(MAKE) test-acp-integration ACP_TEST_ADAPTER=claude ACP_TEST_DISABLE_MODE=1

test-acp-integration-gemini:
	@if [ "$(ACP_TEST_COMMAND)" = "$(abspath scripts/acp-agent)" ] && \
		[ -z "$$ROBOREV_ACP_ADAPTER_COMMAND" ] && \
		! command -v gemini >/dev/null 2>&1; then \
		echo "error: gemini was not found on PATH."; \
		echo ""; \
		echo "Install it with:"; \
		echo "  npm install -g @google/gemini-cli"; \
		echo ""; \
		echo "Then rerun this target."; \
		echo ""; \
		echo "Or override the wrapper command:"; \
		echo "  make test-acp-integration-gemini ACP_TEST_COMMAND=/path/to/your/acp-wrapper"; \
		echo "  export ROBOREV_ACP_ADAPTER_COMMAND=/path/to/your/acp-wrapper"; \
		exit 127; \
	fi
	@$(MAKE) test-acp-integration ACP_TEST_ADAPTER=gemini ACP_TEST_DISABLE_MODE=1

# Start postgres for postgres tests
postgres-up:
	docker compose -f docker-compose.test.yml up -d --wait

# Stop postgres
postgres-down:
	docker compose -f docker-compose.test.yml down

# Postgres tests use a separate database for each run.
test-postgres:
ifneq (,$(filter q t,$(foreach flag,q t,$(if $(findstring $(flag),$(filter-out --%,$(firstword $(MAKEFLAGS)))),$(flag)))))
	@:
else
ifneq (,$(findstring n,$(filter-out --%,$(firstword $(MAKEFLAGS)))))
	@$(MAKE) test-postgres-run TEST_SERVICE_LEASE=preview
else
	@TEST_PG_PUBLISH=127.0.0.1::5432 exec scripts/test-lease.sh roborev sh -c 'exec "$$@" TEST_SERVICE_LEASE="$$TEST_SERVICE_LEASE"' sh $(MAKE) test-postgres-run
endif
endif

.PHONY: test-postgres-run
test-postgres-run:
ifneq (,$(filter q t,$(foreach flag,q t,$(if $(findstring $(flag),$(filter-out --%,$(firstword $(MAKEFLAGS)))),$(flag)))))
	@:
else
ifneq (,$(findstring n,$(filter-out --%,$(firstword $(MAKEFLAGS)))))
	@python3 scripts/check-test-lease.py
	@docker compose -p "$${TEST_SERVICE_LEASE:?use make test-postgres}" -f docker-compose.test.yml -f docker-compose.test-lease.yml up -d --wait postgres
	@$(MAKE) test-postgres-ci TEST_POSTGRES_URL=postgres://roborev_test:roborev_test_password@127.0.0.1:PORT/roborev_test
else
	@python3 scripts/check-test-lease.py && \
		docker compose -p "$${TEST_SERVICE_LEASE:?use make test-postgres}" -f docker-compose.test.yml -f docker-compose.test-lease.yml up -d --wait postgres && \
		{ \
			address=$$(docker compose -p "$$TEST_SERVICE_LEASE" -f docker-compose.test.yml -f docker-compose.test-lease.yml port postgres 5432) || { echo 'could not determine postgres port' >&2; exit 1; }; \
			[ -n "$$address" ] || { echo 'could not determine postgres port' >&2; exit 1; }; \
			report_dir="gotestsum/$$TEST_SERVICE_LEASE"; \
			mkdir -p "$$report_dir" && \
			$(MAKE) test-postgres-ci TEST_POSTGRES_REPORT_DIR="$$report_dir" TEST_POSTGRES_URL="postgres://roborev_test:roborev_test_password@$$address/roborev_test"; \
		}
endif
endif

.PHONY: test-postgres-growth
test-postgres-growth:
	go tool gotestsum --format pkgname-and-test-fails --format-icons text \
		--jsonfile gotestsum/postgres-growth.json \
		--packages "./internal/storage/..." \
		-- -tags=postgres -v -run '^TestIntegration_(FirstPullGrowth|FirstPullQueryGrowth|PullCursorPlans|PullCachedPlansAfterPeerArrives)$$'

# Run all tests (unit + integration + postgres)
test-all: test-integration test-postgres

# Lint Go code and auto-fix where possible (local development)
# Verify golangci-lint is installed and exactly matches the pinned version.
# Fails loudly on mismatch rather than letting a different version silently
# reformat files or report different findings than CI.
check-golangci-lint:
	@if ! command -v golangci-lint >/dev/null 2>&1; then \
		echo "golangci-lint not found. Install the pinned version:" >&2; \
		echo "  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v$(GOLANGCI_LINT_VERSION)" >&2; \
		exit 1; \
	fi; \
	have="$$(golangci-lint version --short 2>/dev/null)"; \
	if [ "$$have" != "$(GOLANGCI_LINT_VERSION)" ]; then \
		echo "Error: golangci-lint version mismatch (must match CI)." >&2; \
		echo "  found:    $${have:-unknown}" >&2; \
		echo "  required: $(GOLANGCI_LINT_VERSION)" >&2; \
		echo "Install the pinned version:" >&2; \
		echo "  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v$(GOLANGCI_LINT_VERSION)" >&2; \
		exit 1; \
	fi

# Print the pinned golangci-lint version (consumed by CI to stay in lockstep).
print-golangci-lint-version:
	@echo "$(GOLANGCI_LINT_VERSION)"

# golangci-lint with kit's kennlint plugin; rebuilt when .custom-gcl.yml changes.
CUSTOM_GCL := $(CURDIR)/.cache/golangci-lint/custom-gcl$(if $(filter Windows_NT,$(OS)),.exe)

$(CUSTOM_GCL): .custom-gcl.yml
	golangci-lint custom --destination "$(CURDIR)/.cache/golangci-lint" --name custom-gcl --version v$(GOLANGCI_LINT_VERSION)

lint: check-golangci-lint $(CUSTOM_GCL)
	TMPDIR="$(CURDIR)/.cache/golangci-lint" TMP="$(CURDIR)/.cache/golangci-lint" "$(CUSTOM_GCL)" run --allow-serial-runners --fix ./...

# Lint Go code without fixing (for CI)
lint-ci: check-golangci-lint $(CUSTOM_GCL) lint-workflow-retries
	TMPDIR="$(CURDIR)/.cache/golangci-lint" TMP="$(CURDIR)/.cache/golangci-lint" "$(CUSTOM_GCL)" run --allow-serial-runners ./...

# Validate Renovate config.
check-renovate-config:
	@if ! command -v renovate-config-validator >/dev/null 2>&1; then \
		echo "renovate-config-validator not found. Install with: mise use --global npm:renovate@latest" >&2; \
		exit 1; \
	fi
	renovate-config-validator renovate.json

# Validate GitHub Actions workflows.
check-actions:
	mise exec -- jactionlint --profile=correctness --no-online --shellcheck= --pyflakes=

# Check links in Markdown files. Links to roborev.io/docs are checked against
# docs/, because the live site can lag behind main.
check-links:
	@if ! command -v lychee >/dev/null 2>&1; then \
		echo "lychee not found. Install with: mise use --global lychee" >&2; \
		exit 1; \
	fi
	lychee --config lychee.toml --root-dir "$(CURDIR)" \
		--remap '^https://roborev\.io/docs/(.*?)(\.md)?$$ file://$(CURDIR)/docs/$$1' './**/*.md'

# Check links in Markdown files, with links to roborev.io/docs on the live site.
check-links-live:
	@if ! command -v lychee >/dev/null 2>&1; then \
		echo "lychee not found. Install with: mise use --global lychee" >&2; \
		exit 1; \
	fi
	lychee --config lychee.toml --root-dir "$(CURDIR)" './**/*.md'

# Install pre-commit and pre-push hooks via prek.
install-hooks:
	@if ! command -v prek >/dev/null 2>&1; then \
		echo "prek not found. Install with: brew install prek" >&2; \
		exit 1; \
	fi
	prek install

# CI target: run postgres tests without managing docker (assumes postgres is running)
TEST_POSTGRES_REPORT_DIR ?= gotestsum
TEST_POSTGRES_RUN ?=
test-postgres-ci:
	go tool gotestsum --format pkgname-and-test-fails --format-icons text \
		--jsonfile $(TEST_POSTGRES_REPORT_DIR)/postgres-storage.json \
		--rerun-fails=2 --rerun-fails-report $(TEST_POSTGRES_REPORT_DIR)/postgres-storage-reruns.txt \
		--packages "./internal/storage/..." \
		-- -tags=postgres -v -run '$(if $(TEST_POSTGRES_RUN),$(TEST_POSTGRES_RUN),Integration)'
	go tool gotestsum --format pkgname-and-test-fails --format-icons text \
		--jsonfile $(TEST_POSTGRES_REPORT_DIR)/postgres-daemon.json \
		--rerun-fails=2 --rerun-fails-report $(TEST_POSTGRES_REPORT_DIR)/postgres-daemon-reruns.txt \
		--packages "./internal/daemon/..." \
		-- -tags=postgres -v -run '$(if $(TEST_POSTGRES_RUN),$(TEST_POSTGRES_RUN),^TestIntegration)'

# Workflow actions run at the commits in .github/workflows/actions.lock,
# including actions that other actions call. The organization requires
# SHA-pinned actions, and the lockfile is what satisfies that for nested refs.
# The version comes from constraints.ghActionsLock in renovate.json.
# Renovate uses the same version when it regenerates the lockfile after
# bumping an action.
GH_ACTIONS_LOCK_VERSION ?= $(shell sed -nE "s/^[[:space:]]*\"?ghActionsLock\"?:[[:space:]]*[\"']([^\"']*)[\"'].*/\1/p" renovate.json)

.PHONY: gh-actions-lock-install actions-lock actions-lock-check-local actions-lock-check

gh-actions-lock-install:
	@test -n "$(GH_ACTIONS_LOCK_VERSION)" || { echo "constraints.ghActionsLock is missing from renovate.json" >&2; exit 1; }
	@if [ "$$(gh actions-lock --version 2>/dev/null)" != "actions-lock version $(GH_ACTIONS_LOCK_VERSION)" ]; then \
		gh extension remove actions-lock >/dev/null 2>&1 || true; \
		$(DOWNLOAD_RETRY) gh extension install github/gh-actions-lock --pin $(GH_ACTIONS_LOCK_VERSION); \
	fi

# Lock every workflow action after adding or bumping a `uses:` line
actions-lock: gh-actions-lock-install
	gh actions-lock --no-interactive

# Offline check that every workflow action has a lockfile entry
actions-lock-check-local: gh-actions-lock-install
	gh actions-lock --verify-local

# Network check that the lockfile is complete and every locked commit is still valid
actions-lock-check: gh-actions-lock-install
	gh actions-lock --verify

.PHONY: lint-workflow-retries
lint-workflow-retries:
	GOOS= GOARCH= go run go.kenn.io/kit/cmd/kennlint@v0.47.3 workflow-retries
