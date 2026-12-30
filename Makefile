.PHONY: help fmt fmt-check vet build build-go build-wasm test test-go test-cover test-web test-wasm check

GO_FILES := $(shell find . -name '*.go' -not -path './.git/*' -not -path './.cache/*' -not -path './.node/*' -not -path './work/*')

help: ## Show available targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-12s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

fmt: ## Format all Go source files with gofmt
	@gofmt -w $(GO_FILES)

fmt-check: ## Fail if any Go source file is not gofmt-formatted
	@unformatted=$$(gofmt -l $(GO_FILES)); \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted Go files (run 'make fmt'):"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

vet: ## Run go vet for host and js/wasm targets
	go vet ./...
	GOOS=js GOARCH=wasm go vet ./wasm

build-go: ## Build all host Go packages
	go build ./...

build-wasm: ## Build wasm/nemo.wasm and copy wasm_exec.js
	./wasm/build.sh

build: build-go build-wasm ## Build host packages and WASM bundle

test-go: ## Run all Go tests with -race
	go test -race -count=1 ./...

test-cover: ## Run all Go tests with -race and print statement coverage
	@tmp=$$(mktemp); \
	trap 'rm -f "$$tmp"' EXIT; \
	go test -race -count=1 -coverprofile="$$tmp" ./... && \
	go tool cover -func="$$tmp" | tail -n 1

test-web: ## Run remote web UI Playwright tests
	node cmd/nemo/remote/web_test.mjs

test-wasm: build-wasm ## Run WASM Node smoke tests and Playwright browser tests
	node wasm/smoke.mjs
	node wasm/browser_test.mjs

test: test-go test-web test-wasm ## Run all Go, remote web, and WASM tests

check: fmt-check vet build test ## Run full check (fmt-check, vet, build, test)
