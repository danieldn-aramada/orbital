SHELL := /bin/bash

MODULE := github.com/armada/orbital

# Per-component versioning — each binary has its own tag lineage.
# Server: bare v* tags (e.g. v0.0.17). CLI: cli/v* tags. Orb: orb/v* tags.
SERVER_VERSION ?= $(shell git describe --tags --exclude 'cli/*' --exclude 'orb/*' --dirty 2>/dev/null || echo "v0.0.0-dev")
CLI_VERSION    ?= $(shell (git describe --tags --match 'cli/v*' --dirty 2>/dev/null || echo "cli/v0.0.0-dev") | sed 's|^cli/||')
ORB_VERSION    ?= $(shell (git describe --tags --match 'orb/v*' --dirty 2>/dev/null || echo "orb/v0.0.0-dev") | sed 's|^orb/||')

CLI_LDFLAGS    := -ldflags "-X $(MODULE)/internal/version.Version=$(CLI_VERSION)"

# Version baked into the release-check images. Override on the command line
# when validating a specific release candidate, e.g. `make release-check VERSION=v0.0.18`.
# Drives `internal/version.Version` via the Dockerfile's `ARG VERSION` (passed into
# ldflags) so /healthz, orbctl version, etc. report the value you pass.
VERSION      ?= v0.0.0-dev

# Tag for the orb image used by `make edge-up`.
# Default `local` builds fresh from the working tree on every invocation.
# Override with ORB_TAG=vX.Y.Z to reuse an already-built `orb:vX.Y.Z` image
# (must exist locally — edge-up will not pull or rebuild it).
ORB_TAG      ?= local

BIN_DIR      := bin

COMPOSE_FILE := deploy/local/docker-compose.yml

# Packages included in unit test runs and coverage reports.
# Excludes generated code (ent/*) and the Swagger docs stub.
TEST_PKGS := $(shell go list ./... | grep -vE '(/ent$$|/ent/|/docs$$)')
ACR          := armadaeksatest.azurecr.io
IMAGE        := $(ACR)/orbital:$(SERVER_VERSION)

.PHONY: help up down run-orbital run-orb seed fmt build migration migration-new migration-hash test-unit test-integration test-e2e test-e2e-ui docs-screenshots release-check release-check-down edge-up edge-down docs build-css vendor-graphiql build-orbctl push seed-aks seed-aks-dgraph seed-aks-postgres smoke-aks dev-deps

help: ## Show this help
	@grep -E '^[a-zA-Z0-9_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'

## ── daily ─────────────────────────────────────────────────────────────────────

up: ## Start the local stack (DGraph, Postgres, MinIO, Zot, orb DGraph)
	@# Create the export bind-mount targets BEFORE the containers start. If the
	@# host path is missing at start, Docker binds a directory that only exists
	@# inside its VM, and DGraph's native export fails with the unhelpful
	@# "resolving export failed because task failed".
	@mkdir -p .local/exports/blue .local/exports/scratch .local/exports/test
	docker compose -f $(COMPOSE_FILE) up -d
	@# `make down` runs -v and wipes the Postgres volume, taking orbital_test with
	@# it. Recreating here means `make up` leaves you ready to run anything,
	@# which is what the dev invariant promises.
	@for i in 1 2 3 4 5 6 7 8 9 10; do \
		docker compose -f $(COMPOSE_FILE) exec -T postgres pg_isready -U orbital >/dev/null 2>&1 && break; \
		sleep 1; \
	done
	@docker compose -f $(COMPOSE_FILE) exec -T postgres psql -U orbital -c "CREATE DATABASE orbital_test;" 2>&1 | grep -v "already exists" || true

down: ## Stop the local stack (all profiles)
	docker compose -f $(COMPOSE_FILE) --profile '*' down -v

run-orbital: fmt ## Run orbital server (go run; fast dev iteration). Restore requires dgraph in PATH
	@# macOS prunes /tmp periodically, and when it removes an export DIRECTORY
	@# underneath a running container the bind mount goes stale: the mount was
	@# resolved at container start, so it still references the old inode and the
	@# two sides stop agreeing about that path. Recreating the directory on the
	@# host does NOT repair it — the fix is restarting the container, which is
	@# why `make up`'s mkdir only helps at start. The symptom otherwise lands much
	@# later as a backup failing with "no json.gz found after export", so check it
	@# when a developer can still act on it. Warn rather than block: only export,
	@# backup and restore need these mounts.
	@bash scripts/check-export-mounts.sh blue scratch || true
	@# DOCKER_CONFIG isolation: prevents cosign's go-containerregistry keychain
	@# from spawning docker-credential-* helpers (which on macOS live inside
	@# /Applications/Docker.app/). Spawning from iTerm's process tree triggers
	@# a macOS "iTerm would like to access data from other apps" permission
	@# dialog per credential lookup. Prod containers don't have this problem
	@# (no ~/.docker/config.json, no helpers), so this workaround stays here
	@# in the dev-only Makefile target, not in orbital's code.
	@# Optional local SSO: deploy/local/orbital.env (gitignored) supplies the OIDC
	@# tenant/client/secret that config.go deliberately does not default. Absent is
	@# fine — orbital runs and password login works, so a fresh clone needs no setup.
	@[ -f deploy/local/orbital.env ] && echo "sourcing deploy/local/orbital.env (local SSO enabled)" || true
	@# Local session key. The binary refuses the placeholder literal that used to
	@# live in the code default, because it is published in this repo and is
	@# therefore a secret nobody has. Generated once and reused, so sessions
	@# survive a restart — a per-run random key would log the developer out on
	@# every `make run-orbital`. deploy/local/*.key is already gitignored, same
	@# as cosign.key.
	@[ -f deploy/local/session-hmac.key ] || { \
		mkdir -p deploy/local && openssl rand -hex 32 > deploy/local/session-hmac.key && \
		echo "generated deploy/local/session-hmac.key"; }
	@# Developer posture lives HERE, not in the binary's defaults. ORBITAL_DEV
	@# used to supply all of this implicitly and also switched API auth off,
	@# which meant an operator who configured nothing got no auth. The binary now
	@# defaults to auth ON and hot-reload OFF; this target opts into the dev
	@# values, and deploy/local/orbital.env still wins over both (`:-` only fills
	@# a value that is unset).
	@if [ -f deploy/local/orbital.env ]; then set -a; . ./deploy/local/orbital.env; set +a; fi; \
	export ORBITAL_TEMPLATE_HOT_RELOAD_ENABLED="$${ORBITAL_TEMPLATE_HOT_RELOAD_ENABLED:-true}"; \
	export ORBITAL_API_AUTH_ENABLED="$${ORBITAL_API_AUTH_ENABLED:-false}"; \
	export ORBITAL_LOG_FORMAT="$${ORBITAL_LOG_FORMAT:-text}"; \
	export ORBITAL_SESSION_HMAC_KEY="$${ORBITAL_SESSION_HMAC_KEY:-$$(cat deploy/local/session-hmac.key)}"; \
	DOCKER_CONFIG=$$(mktemp -d) go run -ldflags "-X $(MODULE)/internal/version.Version=v0.0.0-dev" ./cmd/orbital

run-orb: fmt ## Run orb edge service (go run; fast dev iteration). Import requires dgraph in PATH
	@# Same split as orbital: hot-reload is opted into here, not defaulted in the binary.
	ORB_TEMPLATE_HOT_RELOAD_ENABLED="$${ORB_TEMPLATE_HOT_RELOAD_ENABLED:-true}" \
	ORB_LOG_FORMAT="$${ORB_LOG_FORMAT:-text}" \
	go run -ldflags "-X $(MODULE)/internal/version.Version=v0.0.0-dev" ./cmd/orb start

seed: seed-orb ## Seed DGraph with example data + admin user (local), and orb's graph
	bash scripts/seed.sh

seed-orb: ## Seed ORB's DGraph (:8082) with the same example data
	@# Orb's graph is normally filled by an import, and `make up` leaves it
	@# EMPTY — so orb's UI showed nothing next to orbital's, and four e2e specs
	@# skipped themselves rather than exercise orb's rendering. That is how the
	@# 2026-09-23 shared-JS fault reached main: only orbital's suite caught it.
	@#
	@# This is a dev FIXTURE, not a substitute for testing the import path.
	@# `make release-check` still drives a real publish -> import -> restore.
	@bash scripts/seed-dgraph.sh --dgraph http://localhost:8082

## ── tests ─────────────────────────────────────────────────────────────────────

fmt: ## Format Go code (gofmt) and the GraphQL schema (prettier, once npm install has run)
	@gofmt -w -l .
	@if [ -x node_modules/.bin/prettier ]; then node_modules/.bin/prettier --log-level warn --write 'schema/*.graphql'; fi

build: fmt ## Format + compile all Go packages
	@go build ./...

MIGRATE_DEV_DB := orbital_migrate_dev

migration: ## Generate the next PostgreSQL migration from the ent schema (name=<name>; requires: make up)
	@[ -n "$(name)" ] || { echo "usage: make migration name=<name>"; exit 1; }
	@# Atlas replays the directory into an empty database, then diffs it against the ent schema.
	@docker compose -f $(COMPOSE_FILE) exec -T postgres psql -q -U orbital -d orbital \
		-c "DROP DATABASE IF EXISTS $(MIGRATE_DEV_DB);" -c "CREATE DATABASE $(MIGRATE_DEV_DB);"
	MIGRATE_DEV_URL="postgres://orbital:orbital-local-dev-secret@localhost:5432/$(MIGRATE_DEV_DB)?sslmode=disable" \
		go run -mod=mod ./ent/migrate/main.go diff $(name)

migration-new: ## Create an empty PostgreSQL migration for hand-written SQL (name=<name>)
	@[ -n "$(name)" ] || { echo "usage: make migration-new name=<name>"; exit 1; }
	go run -mod=mod ./ent/migrate/main.go new $(name)

migration-hash: ## Rehash ent/migrate/migrations/atlas.sum after editing a migration
	go run -mod=mod ./ent/migrate/main.go hash

test-unit: ## Run unit tests with coverage summary (no external services required)
	@echo "Running unit tests..."
	@go test -short -coverprofile=coverage.out -covermode=atomic $(TEST_PKGS)
	@go tool cover -func=coverage.out | tail -1

test-integration: ## Run integration tests against real services (requires: make up)
	@# Belt and braces: the test harness also creates this (testutil.EnsureTestDatabase),
	@# so a direct `go test -tags=integration` works too. `make down` runs -v and
	@# wipes the volume, so it genuinely goes missing.
	@docker compose -f $(COMPOSE_FILE) exec -T postgres psql -U orbital -c "CREATE DATABASE orbital_test;" 2>&1 | grep -v "already exists" || true
	@# The suite's live graph is dgraph-alpha-test (:8083), NOT blue (:8080) —
	@# TestMain drop_all's it, which is exactly why it must never be your dev
	@# cluster. Started HERE rather than by `make up`: it idles at ~1.4GB and no
	@# other target needs it. `--wait` blocks on the healthchecks both services
	@# declare, so the suite never races a cluster that is still coming up.
	@mkdir -p .local/exports/test
	@echo "Starting test DGraph (:8083)..."
	@docker compose -f $(COMPOSE_FILE) --profile test up -d --wait dgraph-zero-test dgraph-alpha-test
	@# Apply the schema. Belt and braces, like the test database above: every
	@# integration package's TestMain also ensures it (testutil.EnsureSchema or
	@# ResetDGraph), so a direct `go test -tags=integration ./internal/...`
	@# works without going through make. Doing it here as well means the common
	@# path never pays the first-package latency.
	@#
	@# It used to be done NOWHERE, and worked only because the cluster was
	@# long-lived and something had applied a schema at some point. A cluster
	@# started per-run is always empty, and introspection-driven tests failed
	@# with "no GraphQL schema in Dgraph".
	@curl -fsS -X POST http://localhost:8083/admin/schema \
		-H 'Content-Type: application/graphql' --data-binary @schema/schema.graphql >/dev/null
	@bash scripts/check-export-mounts.sh test scratch
	@echo "Running integration tests..."
	@go test -count=1 -tags integration -timeout 10m -p 1 $(TEST_PKGS)

test-e2e: ## Run Playwright UI tests for orbital + orb (requires both running; HEADED=true to watch)
	npx playwright test

test-e2e-ui: ## Open Playwright UI mode for interactive local test watching
	npx playwright test --ui

docs-screenshots: ## Regenerate the docs site's UI screenshots (needs make seed + orbital started with ORBITAL_VIEWS_OVERLAY_PATH=examples/docs/views-overlay.yaml)
	npx playwright test --config=playwright.docs.config.ts

e2e-divergence: ## E2E divergence flow: export→publish→orb import→SSA override→assert (requires orbital+orb+cb-bundler+cb-controller all running)
	bash scripts/e2e-divergence.sh

release-check: ## Build images, start containers, perform e2e (set version; VERSION=v0.0.18)
	@# Fail fast on the one prerequisite this target cannot start itself: the
	@# bundler lives in the sibling configbundle repo, and the containerised
	@# orbital publishes through host.docker.internal:8020. Without it the run
	@# gets ~20 minutes in and dies with `connection refused` at the publish
	@# step — a long way from the cause.
	@lsof -ti :8020 >/dev/null 2>&1 || { \
		echo "ERROR: nothing listening on :8020 — the bundler must be running."; \
		echo "       cd ../configbundle && make run-bundler"; \
		echo "       (the release-check orbital container has API auth off, so no credentials are needed)"; \
		exit 1; }
	@echo "Building orbital + orb images at VERSION=$(VERSION)"
	@# DOCKER_CONFIG isolation: same footgun as run-orbital — Docker Desktop's
	@# credsStore spawns docker-credential-desktop for every image pull/build,
	@# triggering iTerm's macOS Automation permission dialog. We point DOCKER_CONFIG
	@# at a fresh dir with NO config.json (so credsStore isn't loaded) but WITH a
	@# cli-plugins symlink so buildx (a CLI plugin) stays discoverable — the
	@# Dockerfile uses --mount=type=cache which requires BuildKit.
	@TMP=$$(mktemp -d); \
		ln -s $$HOME/.docker/cli-plugins $$TMP/cli-plugins; \
		DOCKER_CONFIG=$$TMP docker build --target=orbital -t orbital:local -t orbital:$(VERSION) --build-arg VERSION=$(VERSION) . && \
		DOCKER_CONFIG=$$TMP docker build --target=orb     -t orb:local     -t orb:$(VERSION)     --build-arg VERSION=$(VERSION) . && \
		DOCKER_CONFIG=$$TMP docker compose -f $(COMPOSE_FILE) --profile orbital --profile orb up -d orbital orb
	@echo "Waiting for orbital + orb to be ready..."
	@until curl -fs http://localhost:8001/healthz >/dev/null && curl -fs http://localhost:8010/healthz >/dev/null; do sleep 1; done
	bash scripts/seed.sh
	npx playwright test --config=playwright.release-check.config.ts

release-check-down: ## Stop the release-check containers (deps from `make up` are unaffected)
	docker compose -f $(COMPOSE_FILE) --profile orbital --profile orb stop orbital orb
	docker compose -f $(COMPOSE_FILE) --profile orbital --profile orb rm -f orbital orb

## ── as needed ─────────────────────────────────────────────────────────────────

edge-up: ## Start edge sim — builds orb:local from working tree (or ORB_TAG=vX.Y.Z to reuse a pre-built image). Mutually exclusive with `make up` (port conflicts).
	@[ -f deploy/local/sync-credentials.json ] || { echo "ERROR: deploy/local/sync-credentials.json missing — copy from sync-credentials.example.json and fill in ACR password"; exit 1; }
	@[ -f deploy/local/edge.env ] || { echo "ERROR: deploy/local/edge.env missing — copy from edge.env.example and fill in the Azure Blob secret + DC repo"; exit 1; }
	@if [ "$(ORB_TAG)" = "local" ]; then \
		echo "Building orb:local from working tree..."; \
		docker build --target=orb -t orb:local . ; \
	else \
		docker image inspect orb:$(ORB_TAG) >/dev/null 2>&1 || { echo "ERROR: orb:$(ORB_TAG) not found locally. Build it (e.g. make release-check VERSION=$(ORB_TAG)) or omit ORB_TAG to build from working tree."; exit 1; }; \
		echo "Using pre-built orb:$(ORB_TAG) (tagging as orb:local for compose)"; \
		docker tag orb:$(ORB_TAG) orb:local ; \
	fi
	docker compose -f deploy/local/docker-compose.edge.yml up -d
	@echo "edge sim up. orb is running at http://localhost:8010 against the local zot."

edge-down: ## Stop the edge sim
	docker compose -f deploy/local/docker-compose.edge.yml down -v

docs: ## Regenerate Swagger docs for orbital + orb (requires swag)
	swag init -g main.go -o docs --dir cmd/orbital,internal/handler,internal/ocitype,internal/graphdiff,internal/configitems
	swag init -g doc.go -o docs/orb --dir cmd/orb,internal/orbserver,internal/orb,internal/ocitype,internal/divergence,internal/configitems

# ── Documentation site ───────────────────────────────────────────────────────
# Docusaurus site in website/. `url` and `baseUrl` are read from the environment
# at build time, so the same source publishes to any host — override these to
# retarget without touching the config.
DOCS_ACCOUNT  ?= orbitaldocs
DOCS_URL      ?= https://orbitaldocs.z1.web.core.windows.net
DOCS_BASE_URL ?= /

docs-site: ## Build the documentation site into docs/site/build
	@test -d docs/site || { echo "docs/site not present — the docs site lives on the docs-site branch"; exit 1; }
	@cd docs/site && npm ci --silent
	@# Docusaurus does not prune: a deleted page survives in a stale build.
	@rm -rf docs/site/build
	cd docs/site && DOCS_URL=$(DOCS_URL) DOCS_BASE_URL=$(DOCS_BASE_URL) npm run build

docs-site-serve: docs-site ## Build and serve the docs site locally on :3210 (search works; npm start does not index)
	cd docs/site && npx docusaurus serve --port 3210

docs-site-publish: docs-site ## Publish the docs site to Azure Blob static website (requires: az login)
	@echo "==> Publishing to $(DOCS_URL)"
	@# Two passes. Assets are content-hashed so they cache forever; HTML must
	@# revalidate or a deploy is invisible to anyone who has visited before.
	az storage blob upload-batch -s docs/site/build -d '$$web' \
		--account-name $(DOCS_ACCOUNT) --auth-mode login --overwrite \
		--pattern "assets/*" --content-cache "public, max-age=31536000, immutable" --output none
	az storage blob upload-batch -s docs/site/build -d '$$web' \
		--account-name $(DOCS_ACCOUNT) --auth-mode login --overwrite \
		--content-cache "no-cache" --output none
	@echo "==> Live at $(DOCS_URL)"

build-css: ## Compile web/sass/main.scss → web/shared/static/css/main.css (requires: npm install)
	npm run build-css

vendor-graphiql: ## Rebuild the bundled GraphiQL in web/shared/static/graphiql-<version>/ from package-lock.json (requires: npm ci)
	node scripts/vendor-graphiql.mjs

build-orbctl: fmt ## Build the orbctl CLI → bin/orbctl
	go build $(CLI_LDFLAGS) -o $(BIN_DIR)/orbctl ./cmd/orbctl

dev-deps: ## Install host-side dev tools (dgraph wrapper for macOS). Re-run after pulling changes.
	mkdir -p $(HOME)/.local/bin
	cp scripts/dgraph-host-wrapper.sh $(HOME)/.local/bin/dgraph
	chmod +x $(HOME)/.local/bin/dgraph
	@echo "dgraph wrapper installed to ~/.local/bin/dgraph"
	@echo "Ensure ~/.local/bin is on PATH (add to .zshrc: export PATH=\"\$$HOME/.local/bin:\$$PATH\")"

## ── release / AKS ─────────────────────────────────────────────────────────────

push: ## Build and push orbital image to ACR (set version; SERVER_VERSION=v0.0.20). Requires: az acr login --name armadaeksatest
	docker buildx build --platform linux/amd64 --target=orbital --build-arg VERSION=$(SERVER_VERSION) -t $(IMAGE) --push .

push-orb: ## Build and push orb image to ACR (set version; ORB_VERSION=v0.0.1). Requires: az acr login --name armadaeksatest
	docker buildx build --platform linux/amd64 --target=orb --build-arg VERSION=$(ORB_VERSION) -t $(ACR)/orb:$(ORB_VERSION) -t $(ACR)/orb:latest --push .

# Target namespace for AKS seeding — pick the orbital instance (e.g. NAMESPACE=orbital-green). Default: netbox.
NAMESPACE ?= netbox

seed-aks-dgraph: ## Seed AKS DGraph only (no Postgres). NAMESPACE=<ns> (default netbox); CLEAN=1 drops DGraph first.
	@if [ "$(CLEAN)" = "1" ]; then \
		bash scripts/seed-aks.sh --namespace $(NAMESPACE) --clean; \
	else \
		bash scripts/seed-aks.sh --namespace $(NAMESPACE); \
	fi

seed-aks-postgres: ## Seed AKS Postgres admin/readonly users. NAMESPACE=<ns> (default netbox).
	bash scripts/seed-aks-postgres.sh --namespace $(NAMESPACE)

seed-aks: seed-aks-dgraph seed-aks-postgres ## Seed AKS DGraph + Postgres users (full bootstrap). NAMESPACE=<ns> (default netbox); CLEAN=1.

smoke-aks: ## Smoke tests against AKS dev (requires: kubectl port-forward svc/orbital 8001:8001 -n orbital)
	npx playwright test --config=playwright.release-check.config.ts
