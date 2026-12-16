.DEFAULT_GOAL := help

# ==== Build metadata ====
GO ?= go
GOFMT ?= gofmt

BINARY_NAME ?= hyperfleet-desire-store
BINARY_PATH ?= bin/$(BINARY_NAME)

BUILD_DATE ?= $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
GIT_SHA ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
GIT_DIRTY ?= $(shell [ -z "$$(git status --porcelain 2>/dev/null)" ] || echo "-modified")
APP_VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "0.0.0-dev")

GOFLAGS ?= -trimpath
LDFLAGS := -s -w \
	-X main.version=$(APP_VERSION) \
	-X main.commit=$(GIT_SHA)$(GIT_DIRTY) \
	-X main.date=$(BUILD_DATE)

# FIPS mode is turned on only in the container image build. See the Dockerfile.
CGO_ENABLED ?= 1

# ==== Container image ====
QUAY_ORG ?= openshift-hyperfleet
IMAGE_REGISTRY ?= quay.io/$(QUAY_ORG)
IMAGE_NAME ?= $(BINARY_NAME)
IMAGE_TAG ?= $(APP_VERSION)
IMG ?= $(IMAGE_REGISTRY)/$(IMAGE_NAME):$(IMAGE_TAG)
PLATFORM ?= linux/amd64
BASE_IMAGE ?= registry.access.redhat.com/ubi9/ubi-minimal:latest
CONTAINER_TOOL ?= $(shell command -v podman 2>/dev/null || command -v docker 2>/dev/null)

# ==== Go tools ====
# Every tool is pinned in tools/go.mod and invoked through the module, so a
# clean checkout gets the same versions the presubmits use.
TOOL_MOD := tools/go.mod
gotool = "$(GO)" tool -modfile="$(TOOL_MOD)" $(1)
GOLANGCI_LINT := $(call gotool,golangci-lint)

# ==== Helm chart ====
HELM ?= helm
HELM_TEST_VALUES := charts/ci/default-values.yaml
HELM_DOCS := $(call gotool,helm-docs) --chart-search-root=charts --sort-values-order=file

# ==== OpenAPI contract ====
# The contract comes from the spec Go module at the version go.mod pins.
# make generate copies it to openapi/openapi.yaml and generates the types and
# client into pkg/api/openapi; neither is committed (ADR-0003).
OPENAPI_SPEC_MODULE := github.com/openshift-hyperfleet/hyperfleet-desire-store-spec
OPENAPI_SPEC_PATH := schemas/desire-store/openapi.yaml

.PHONY: help
help: ## Display this help
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_-]+:.*?##/ { printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Code Generation

.PHONY: generate
generate: ## Generate OpenAPI types and client using oapi-codegen
	$(GO) mod download
	rm -rf pkg/api/openapi
	mkdir -p pkg/api/openapi openapi
	@rm -f openapi/openapi.yaml
	@cp "$$($(GO) list -m -f '{{.Dir}}' $(OPENAPI_SPEC_MODULE))/$(OPENAPI_SPEC_PATH)" openapi/openapi.yaml
	$(call gotool,oapi-codegen) --config openapi/oapi-codegen.yaml openapi/openapi.yaml
	@printf 'package openapi\n\nimport _ "github.com/oapi-codegen/runtime"\n' > pkg/api/openapi/stub.go

##@ Development

.PHONY: build
build: generate ## Build the service binary into bin/
	CGO_ENABLED=$(CGO_ENABLED) \
		$(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o "$(BINARY_PATH)" ./cmd/$(BINARY_NAME)

.PHONY: run
run: build ## Run the service locally
	./$(BINARY_PATH) serve --log-format text

.PHONY: test
test: generate ## Run unit tests with the race detector
	$(GO) test -race -coverprofile=coverage.out ./...

# The HTTP conformance harness drives the real migrate and serve binaries.
# The recipe builds the binary once per invocation into a temporary
# directory and hands its absolute path to the tests as BINARY_PATH; a
# missing or unusable binary fails the harness rather than skipping it.
# GOWORK=off keeps the build and the tests on the same module surface: the
# OpenAPI generation uses go tool -modfile, which workspace mode rejects.
define run-integration-tests
binDir=$$(mktemp -d "$${TMPDIR:-/tmp}/hf-integration-bin.XXXXXX") && \
trap 'rm -rf "$$binDir"' EXIT && \
GOWORK=off $(MAKE) --no-print-directory build BINARY_PATH="$$binDir/$(BINARY_NAME)" && \
GOWORK=off BINARY_PATH="$$binDir/$(BINARY_NAME)" $(GO) test -v -race -tags=integration -count=1 $(1) ./test/integration/...
endef

.PHONY: test-integration
test-integration: ## Run integration tests against disposable TLS PostgreSQL (requires Docker)
	$(call run-integration-tests,)

.PHONY: test-http-conformance
test-http-conformance: ## Run the HTTP store conformance harness through the public clients
	$(call run-integration-tests,-run '^TestHTTPStoreConformance$$')

.PHONY: test-all
test-all: fmt-check vet lint test test-helm ## Run every check a presubmit runs

.PHONY: cover
cover: test ## Show the coverage report
	$(GO) tool cover -func=coverage.out

.PHONY: fmt
fmt: ## Format Go code
	$(GOFMT) -s -w .

.PHONY: gofmt
gofmt: fmt ## Alias for fmt (hyperfleet-gofmt hook)

.PHONY: fmt-check
fmt-check: ## Fail if Go code is not formatted
	@diff=$$($(GOFMT) -s -d .); \
	if [ -n "$$diff" ]; then \
		echo "Code is not formatted. Run 'make fmt' to fix:"; \
		echo "$$diff"; \
		exit 1; \
	fi

.PHONY: vet
vet: generate ## Run go vet
	$(GO) vet ./...

.PHONY: go-vet
go-vet: vet ## Alias for vet (hyperfleet-go-vet hook)

.PHONY: lint
lint: generate ## Run golangci-lint
	$(GOLANGCI_LINT) run

.PHONY: clean
clean: ## Remove build artifacts and generated code
	rm -rf bin/ coverage.out pkg/api/openapi/openapi.gen.go openapi/openapi.yaml

.PHONY: install-hooks
install-hooks: ## Install the pre-commit hooks
	pre-commit install

##@ Dependencies

.PHONY: tidy
tidy: ## Tidy go.mod
	$(GO) mod tidy

.PHONY: tools
tools: ## Re-resolve the pinned tool module
	cd tools && "$(GO)" mod tidy

.PHONY: verify-tools
verify-tools: tools ## Fail if tools/go.mod drifted from the source it pins
	@git diff --exit-code HEAD -- tools/go.mod tools/go.sum || \
		(echo "tool modules out of date; run 'make tools'" && exit 1)

##@ Helm Chart

.PHONY: helm-lint
helm-lint: ## Lint the Helm chart
	$(HELM) lint charts --values $(HELM_TEST_VALUES)

.PHONY: helm-template
helm-template: ## Render the Helm chart with the test values
	$(HELM) template test-release charts --values $(HELM_TEST_VALUES)

.PHONY: helm-docs
helm-docs: ## Generate the chart README from values.yaml comments
	$(HELM_DOCS)

.PHONY: verify-helm-docs
verify-helm-docs: ## Fail if the chart README is out of date
	@tmp=$$(mktemp -d) && \
	cp -R charts $$tmp/ && \
	rm -f $$tmp/charts/README.md && \
	$(call gotool,helm-docs) --chart-search-root=$$tmp/charts --sort-values-order=file > /dev/null && \
	{ test -s $$tmp/charts/README.md || { echo "ERROR: helm-docs did not generate charts/README.md."; rm -rf $$tmp; exit 1; }; } && \
	{ diff -u charts/README.md $$tmp/charts/README.md || { echo "ERROR: charts/README.md is out of date. Run 'make helm-docs' and commit the result."; rm -rf $$tmp; exit 1; }; } && \
	rm -rf $$tmp

.PHONY: test-helm
test-helm: verify-helm-docs ## Lint, render and assert the Helm chart
	@HELM="$(HELM)" KUBECONFORM="$(call gotool,kubeconform)" YQ="$(call gotool,yq)" ./scripts/test-helm.sh

##@ Container Images

.PHONY: check-container-tool
check-container-tool:
ifndef CONTAINER_TOOL
	@echo "Error: no container tool found (podman or docker)"
	@exit 1
endif

.PHONY: image
image: check-container-tool ## Build the container image
	$(CONTAINER_TOOL) build \
		--platform $(PLATFORM) \
		--build-arg GIT_SHA=$(GIT_SHA) \
		--build-arg GIT_DIRTY=$(GIT_DIRTY) \
		--build-arg BUILD_DATE=$(BUILD_DATE) \
		--build-arg APP_VERSION=$(APP_VERSION) \
		--build-arg BASE_IMAGE=$(BASE_IMAGE) \
		-t $(IMG) .

.PHONY: image-push
image-push: check-container-tool image ## Build and push the container image
	$(CONTAINER_TOOL) push $(IMG)

##@ Verification

.PHONY: validate-tekton
validate-tekton: ## Parse the Konflux PipelineRuns as YAML
	$(call gotool,yq) eval '.' .tekton/*.yaml > /dev/null
	@echo "OK: .tekton PipelineRuns parse"

.PHONY: ci-validate
ci-validate: fmt-check vet lint test validate-tekton test-helm ## Run everything CI runs, except the image build and the integration tests
