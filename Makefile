.PHONY: fmt lint test check vuln hooks

GOCACHE ?= /tmp/cr-go-build-cache
GOLANGCI_LINT_CACHE ?= /tmp/cr-golangci-lint-cache

fmt:
	@golangci-lint config verify
	@if [ -f go.mod ]; then \
		GOCACHE="$(GOCACHE)" GOLANGCI_LINT_CACHE="$(GOLANGCI_LINT_CACHE)" CGO_ENABLED=0 golangci-lint fmt; \
	else \
		echo "No go.mod yet; skipping golangci-lint fmt."; \
	fi

lint:
	@golangci-lint config verify
	@if [ -f go.mod ]; then \
		GOCACHE="$(GOCACHE)" GOLANGCI_LINT_CACHE="$(GOLANGCI_LINT_CACHE)" CGO_ENABLED=0 golangci-lint fmt --diff && \
		GOCACHE="$(GOCACHE)" GOLANGCI_LINT_CACHE="$(GOLANGCI_LINT_CACHE)" CGO_ENABLED=0 golangci-lint run ./... && \
		GOCACHE="$(GOCACHE)" CGO_ENABLED=0 nilaway -include-pkgs="github.com/hryang/code-review" -exclude-test-files=true ./...; \
	else \
		echo "Config verified (golangci-lint + nilaway ready). No go.mod yet; skipping package analysis."; \
	fi

test:
	@if [ -f go.mod ]; then \
		GOCACHE="$(GOCACHE)" CGO_ENABLED=0 go test ./... && \
		GOCACHE="$(GOCACHE)" go test -race ./...; \
	else \
		echo "No go.mod yet; skipping go test."; \
	fi

check:
	@$(MAKE) lint
	@$(MAKE) test

vuln:
	@if [ -f go.mod ]; then \
		GOCACHE="$(GOCACHE)" govulncheck ./...; \
	else \
		echo "No go.mod yet; skipping govulncheck."; \
	fi

hooks:
	@git config core.hooksPath .githooks
	@echo "Enabled versioned Git hooks via core.hooksPath=.githooks."
