BIN := bin/supacove
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.buildDate=$(DATE)

# Respect GOBIN when set — installing and probing must target the same path
# (review round 4, P1-14). `go env GOBIN` is empty when unset.
GOBIN_DIR := $(shell go env GOBIN 2>/dev/null)
ifeq ($(GOBIN_DIR),)
GOBIN_DIR := $(shell go env GOPATH)/bin
else
GOBIN_DIR := $(GOBIN_DIR)
endif
OAPI := $(GOBIN_DIR)/oapi-codegen

.PHONY: help build backend frontend image image-full release api-gen api-check api-breaking metrics-check e2e docs docs-build docs-preview docs-screenshots dev test lint check clean
.NOTPARALLEL:

help:
	@grep -E '^[a-zA-Z_-]+:.*?##' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-12s\033[0m %s\n", $$1, $$2}'

backend: ## Build the backend binary (embeds the current web dist)
	CGO_ENABLED=0 go build -ldflags '$(LDFLAGS)' -o $(BIN) ./backend/cmd/supacove

frontend: ## Build the SPA and copy it into the Go embed directory
	cd frontend && npm ci && npm run build
	rm -rf backend/internal/web/dist
	cp -r frontend/dist backend/internal/web/dist
	touch backend/internal/web/dist/.gitkeep  # keep the committed embed marker

build: frontend backend ## Build everything: SPA first, then the Go binary embedding it

IMAGE ?= supacove:local
image: ## Build the release container image (runtime stage, non-root, embedded SPA)
	docker build --target runtime \
		--build-arg VERSION=$(VERSION) \
		--build-arg COMMIT=$(COMMIT) \
		--build-arg BUILD_DATE=$(DATE) \
		-t $(IMAGE) .

IMAGE_FULL ?= supacove:local-full
image-full: ## Build the full container image including PostGIS 3, http, hll & roaringbitmap
	docker build --target runtime \
		--build-arg VERSION=$(VERSION) \
		--build-arg COMMIT=$(COMMIT) \
		--build-arg BUILD_DATE=$(DATE) \
		--build-arg PG_EXTRA_EXTS="postgresql-19-postgis-3 postgresql-19-http postgresql-19-hll postgresql-19-roaringbitmap" \
		-t $(IMAGE_FULL) .

# Standalone-binary distribution: CGO is off (pure-Go SQLite) and the SPA is
# embedded, so one host cross-compiles the whole matrix into dist/release —
# one tar.gz per target plus a SHA256SUMS file. CI publishes these on v* tags
# (draft GitHub release); the only runtime prerequisite on the target host is
# a pg_dump client (see deploy/binary-README.md, shipped inside every archive).
RELEASE_TARGETS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64
DIST_DIR := dist/release

release: frontend ## Cross-compile standalone-binary archives into dist/release
	rm -rf $(DIST_DIR)
	set -e; for target in $(RELEASE_TARGETS); do \
		os=$${target%/*}; arch=$${target#*/}; \
		name=supacove_$(VERSION:v%=%)_$${os}_$${arch}; \
		mkdir -p $(DIST_DIR)/$${name}; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath \
			-ldflags '$(LDFLAGS)' -o $(DIST_DIR)/$${name}/supacove \
			./backend/cmd/supacove; \
		cp LICENSE $(DIST_DIR)/$${name}/LICENSE; \
		cp deploy/binary-README.md $(DIST_DIR)/$${name}/README.md; \
		tar --owner=0 --group=0 -czf $(DIST_DIR)/$${name}.tar.gz \
			-C $(DIST_DIR) $${name}; \
	done
	cd $(DIST_DIR) && sha256sum supacove_*.tar.gz > SHA256SUMS

api-gen: ## Regenerate server + frontend API types from api/openapi.yaml
	@test -x "$(OAPI)" || GOBIN="$(GOBIN_DIR)" go install github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.5.0
	$(OAPI) -config api/cfg.yaml api/openapi.yaml
	cd frontend && npm run gen:api

## Contract compatibility gate: no BREAKING change vs the committed
## baseline (api/openapi-baseline.yaml, refreshed at each release tag).
api-breaking:
	@command -v oasdiff >/dev/null 2>&1 || { echo "oasdiff not installed: go install github.com/oasdiff/oasdiff@v1.11.5"; exit 1; }
	oasdiff breaking --fail-on ERR api/openapi-baseline.yaml api/openapi.yaml
	@echo "contract: no breaking changes vs baseline"

## External Prometheus format validation of the live /metrics exposition.
## Needs a running instance; dumps the scrape and pipes it to promtool.
metrics-check:
	@command -v promtool >/dev/null 2>&1 || { echo "promtool not installed (or use docker: see below)"; exit 1; }
	@TMP=$$(mktemp) && trap 'rm -f "$$TMP"' EXIT; \
	curl -sfS -b "$${SB_METRICS_COOKIE:?set SB_METRICS_COOKIE to a logged-in cookie jar}" \
	  -o "$$TMP" "$${SB_BASE_URL:-http://127.0.0.1:8080}/metrics" && \
	test -s "$$TMP" && promtool check metrics < "$$TMP"

docs: ## Run the Fumadocs documentation site in dev mode
	cd docs-site && npm ci && npm run dev

docs-build: ## Build the documentation site (static export into docs-site/out)
	cd docs-site && npm ci && npm run build

docs-preview: ## Serve the built docs site with Cloudflare Pages' local simulator
	cd docs-site && npm run preview

docs-screenshots: ## Capture bilingual 2x console screenshots into docs-site/public/screenshots/
	node scripts/capture-docs-screenshots.mjs

e2e: ## Playwright suite against the final embedded binary (scripts/e2e-run.sh)
	cd frontend && npm ci && npx playwright install chromium
	sh scripts/e2e-run.sh

api-check: ## Fail if generated code drifted from the OpenAPI contract
	@test -x "$(OAPI)" || GOBIN="$(GOBIN_DIR)" go install github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@v2.5.0
	@test -x frontend/node_modules/.bin/openapi-typescript || (cd frontend && npm ci --no-fund --no-audit)
	$(OAPI) -config api/cfg.yaml api/openapi.yaml
	cd frontend && npm run gen:api
	git diff --exit-code -- backend/internal/api api frontend/src/api/schema.d.ts || \
		(echo "ERROR: generated code drifted from api/openapi.yaml — run 'make api-gen' and commit" && exit 1)

dev: ## Start the full dev environment (app + PostgreSQL + MinIO)
	docker compose up --build

test: ## Run backend tests with the race detector
	go test -race ./backend/...

## Static analysis: gofmt + vet + golangci-lint (backend),
## eslint + stylelint (frontend).
lint:
	@test -x frontend/node_modules/.bin/eslint || (cd frontend && npm ci)
	@test -z "$$(gofmt -l backend | grep -v api.gen.go)" || (gofmt -l backend | grep -v api.gen.go && echo "run gofmt -w" && exit 1)
	go vet ./backend/...
	@command -v golangci-lint >/dev/null 2>&1 || { echo "install: go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0"; exit 1; }
	golangci-lint run ./...
	cd frontend && npm run lint && npm run stylelint

check: lint frontend api-check api-breaking test ## Local gate: static checks + contract + unit tests (CI additionally runs e2e, image smoke and security scans)
	cd frontend && npx vitest run
	$(MAKE) build

clean:
	rm -rf bin dist frontend/dist frontend/node_modules docs-site/out docs-site/.next docs-site/.source
	find backend/internal/web/dist -mindepth 1 ! -name '.gitkeep' -delete 2>/dev/null || true
