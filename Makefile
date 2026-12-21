# AutoHoster build commands. Run `make help` for the list.

SHELL := /bin/bash
.DEFAULT_GOAL := help

BACKEND := backend
BIN := $(CURDIR)/bin
TOOLS := $(BIN)/tools
MODULE := github.com/mrpants16/autohoster/backend

# Pinned tool versions. Change them here only.
GOLANGCI_LINT_VERSION := v2.16.0
GOVULNCHECK_VERSION := v1.11.0
TEMPL_VERSION := v0.3.1118
SQLC_VERSION := v1.31.1

GOLANGCI_LINT := $(TOOLS)/golangci-lint-$(GOLANGCI_LINT_VERSION)
GOVULNCHECK := $(TOOLS)/govulncheck-$(GOVULNCHECK_VERSION)
TEMPL := $(TOOLS)/templ-$(TEMPL_VERSION)
SQLC := $(TOOLS)/sqlc-$(SQLC_VERSION)

# Tools are built with the same Go toolchain as the code (toolchain line in go.mod).
GO_TOOLCHAIN := $(shell sed -n 's/^toolchain //p' $(BACKEND)/go.mod)

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X $(MODULE)/internal/cli.version=$(VERSION)

DEV_COMPOSE := docker compose --env-file .env -f deploy/dev/compose.yaml

.PHONY: help
help: ## Show this list
	@grep -hE '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-18s %s\n", $$1, $$2}'

.PHONY: build
build: ## Build bin/autohoster (static, no cgo)
	cd $(BACKEND) && CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN)/autohoster ./cmd/autohoster

.PHONY: test
test: ## Run unit tests with the race detector
	cd $(BACKEND) && go test -race -count=1 ./...

.PHONY: test-integration
test-integration: ## Run integration tests (starts a throwaway MySQL with Docker, or set TEST_MYSQL_ROOT_DSN)
	cd $(BACKEND) && go test -race -count=1 -tags integration ./test/integration/...

.PHONY: generate
generate: $(SQLC) $(TEMPL) ## Generate Go code from the SQL queries (sqlc) and the .templ files (templ)
	cd $(BACKEND) && $(SQLC) generate
	cd $(BACKEND) && $(TEMPL) generate -path internal/web/components

GENERATED := $(BACKEND)/internal/db/store $(BACKEND)/internal/web/components

.PHONY: generate-check
generate-check: generate ## Fail if the generated code differs from what is committed
	@test -z "$$(git status --porcelain -- $(GENERATED))" || \
		{ echo "Generated code is out of date: run make generate and commit the result"; \
		  git status --short -- $(GENERATED); exit 1; }

.PHONY: lint
lint: $(GOLANGCI_LINT) ## Run golangci-lint (includes gosec)
	cd $(BACKEND) && $(GOLANGCI_LINT) run ./...

.PHONY: fmt
fmt: $(GOLANGCI_LINT) ## Format the Go code
	cd $(BACKEND) && $(GOLANGCI_LINT) fmt ./...

.PHONY: vuln
vuln: $(GOVULNCHECK) ## Check dependencies and Go itself for known vulnerabilities (needs vuln.go.dev)
	cd $(BACKEND) && PATH="$$(go env GOROOT)/bin:$$PATH" $(GOVULNCHECK) ./...

.PHONY: check
check: lint test vuln build ## Everything CI runs

.PHONY: tools
tools: $(GOLANGCI_LINT) $(GOVULNCHECK) $(SQLC) $(TEMPL) ## Install the pinned tools into bin/tools

.PHONY: dev-db-up
dev-db-up: ## Start the local dev MySQL (reads .env)
	$(DEV_COMPOSE) up -d --wait

.PHONY: dev-db-accounts
dev-db-accounts: build ## Create the database and both accounts in the dev MySQL (then: ./bin/autohoster migrate)
	./bin/autohoster accounts-sql --client-host '%' | \
		$(DEV_COMPOSE) exec -T mysql sh -c 'MYSQL_PWD="$$MYSQL_ROOT_PASSWORD" exec mysql -uroot'

.PHONY: dev-db-down
dev-db-down: ## Stop the local dev MySQL (keeps its data)
	$(DEV_COMPOSE) down

.PHONY: clean
clean: ## Remove bin/
	rm -rf $(BIN)

# Each tool is built with the Go toolchain from backend/go.mod and stored
# under a versioned name, so changing a version above installs the new one.
$(GOLANGCI_LINT):
	@mkdir -p $(TOOLS)/tmp
	cd $(BACKEND) && GOTOOLCHAIN=$(GO_TOOLCHAIN) GOBIN=$(TOOLS)/tmp go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	mv $(TOOLS)/tmp/golangci-lint $@

$(GOVULNCHECK):
	@mkdir -p $(TOOLS)/tmp
	cd $(BACKEND) && GOTOOLCHAIN=$(GO_TOOLCHAIN) GOBIN=$(TOOLS)/tmp go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)
	mv $(TOOLS)/tmp/govulncheck $@

$(TEMPL):
	@mkdir -p $(TOOLS)/tmp
	cd $(BACKEND) && GOTOOLCHAIN=$(GO_TOOLCHAIN) GOBIN=$(TOOLS)/tmp go install github.com/a-h/templ/cmd/templ@$(TEMPL_VERSION)
	mv $(TOOLS)/tmp/templ $@

$(SQLC):
	@mkdir -p $(TOOLS)/tmp
	cd $(BACKEND) && GOTOOLCHAIN=$(GO_TOOLCHAIN) GOBIN=$(TOOLS)/tmp go install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)
	mv $(TOOLS)/tmp/sqlc $@
