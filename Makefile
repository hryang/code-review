.PHONY: fmt lint test check vuln

fmt:
	@golangci-lint config verify
	@if [ -f go.mod ]; then \
		CGO_ENABLED=0 golangci-lint fmt; \
	else \
		echo "No go.mod yet; skipping golangci-lint fmt."; \
	fi

lint:
	@golangci-lint config verify
	@if [ -f go.mod ]; then \
		CGO_ENABLED=0 golangci-lint fmt --diff && \
		CGO_ENABLED=0 golangci-lint run ./... && \
		CGO_ENABLED=0 nilaway -include-pkgs="github.com/hryang/code-review" -exclude-test-files=true ./...; \
	else \
		echo "Config verified (golangci-lint + nilaway ready). No go.mod yet; skipping package analysis."; \
	fi

test:
	@if [ -f go.mod ]; then \
		CGO_ENABLED=0 go test -race ./...; \
	else \
		echo "No go.mod yet; skipping go test."; \
	fi

check:
	@$(MAKE) lint
	@$(MAKE) test

vuln:
	@if [ -f go.mod ]; then \
		govulncheck ./...; \
	else \
		echo "No go.mod yet; skipping govulncheck."; \
	fi
