.PHONY: help
help: ## Display this help
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: fmt
fmt: ## Run go fmt against code
	go fmt ./...

.PHONY: fix
fix: ## Run go fix against code
	go fix ./...

.PHONY: vet
vet: ## Run go vet against code
	go vet ./...

.PHONY: goimport
goimport:
	go install golang.org/x/tools/cmd/goimports@latest
	goimports -w -local="kubevirt.io,github.com/kubevirt,github.com/kubevirt/hyperconverged-cluster-operator"  $(shell find . -type f -name '*.go' ! -path "*/vendor/*" ! -path "./_kubevirtci/*" ! -path "*zz_generated*" )

.PHONY: test
test: fix fmt vet goimport verify-console-inspection-schema ## Run unit tests
	go test ./pkg/... -coverprofile cover.out

.PHONY: verify-console-inspection-schema
verify-console-inspection-schema: ## Verify the published Console inspection envelope still matches docs/console-inspection-v1alpha1.schema.json
	go test ./pkg/status -run '^TestSchema'

ENVTEST = $(shell pwd)/bin/setup-envtest
GINKGO = $(shell pwd)/bin/ginkgo

# Tool versions derived from go.mod to stay in sync with the module dependency graph.
# setup-envtest lives in a sub-module (tools/setup-envtest) that does not share the
# parent module's vX.Y.Z tags. We use the branch reference (e.g. release-0.23) instead,
# which is how the sub-module is published and what `go install @<branch>` resolves to.
CONTROLLER_RUNTIME_BRANCH := $(shell grep 'sigs.k8s.io/controller-runtime ' go.mod | awk '{print $$2}' | sed 's/v\([0-9]*\.[0-9]*\)\..*/release-\1/')
GINKGO_VERSION             := $(shell grep 'github.com/onsi/ginkgo/v2 ' go.mod | awk '{print $$2}')
# k8s.io/client-go v0.X.Y → envtest Kubernetes version 1.X.0
ENVTEST_K8S_VERSION        := $(shell grep 'k8s.io/client-go ' go.mod | awk '{print $$2}' | sed 's/v0\.\([0-9]*\)\..*/1.\1.0/')
# Go toolchain constraint for golangci-lint, matched to the go directive in go.mod
GOTOOLCHAIN                := go$(shell grep '^go ' go.mod | awk '{print $$2}')

.PHONY: test-integration
test-integration: envtest ginkgo ## Run integration tests with envtest
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(shell pwd)/bin -p path)" $(GINKGO) -v --trace ./test/

.PHONY: test-e2e
test-e2e: docker-build ## Run E2E tests on kind cluster
	./hack/run-e2e.sh

.PHONY: run-e2e-tests-only
run-e2e-tests-only: ginkgo ## Run E2E tests against the current cluster (set KUBECONFIG)
	mkdir -p _output
	$(GINKGO) -v --trace --timeout=1h --poll-progress-after=180s --output-dir=_output --junit-report=junit-e2e.xml --json-report=e2e-report.json ./test/e2e/...

.PHONY: envtest
envtest: $(ENVTEST) ## Download envtest-setup locally if necessary
$(ENVTEST): $(LOCALBIN)
	GOBIN=$(shell pwd)/bin go install sigs.k8s.io/controller-runtime/tools/setup-envtest@$(CONTROLLER_RUNTIME_BRANCH)

.PHONY: ginkgo
ginkgo: $(GINKGO) ## Download ginkgo locally if necessary
$(GINKGO): $(LOCALBIN)
	GOBIN=$(shell pwd)/bin go install github.com/onsi/ginkgo/v2/ginkgo@$(GINKGO_VERSION)

LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

# Container tool - auto-detects docker or podman, or can be overridden
# Usage: make docker-build
#        CONTAINER_TOOL=podman make docker-build
CONTAINER_TOOL ?= $(shell command -v docker 2>/dev/null || command -v podman 2>/dev/null)

.PHONY: require-container-tool
require-container-tool:
	@if [ -z "$(CONTAINER_TOOL)" ]; then echo "Error: Neither docker nor podman found in PATH. Please install one of them." >&2; exit 1; fi

##@ Build

.PHONY: build
build: fmt vet ## Build manager binary and csv-generator
	go build -o bin/manager cmd/main.go
	go build -o bin/csv-generator ./cmd/csv-generator

.PHONY: build-csv-gen
build-csv-gen: fmt vet ## Build csv-generator binary only
	go build -o bin/csv-generator ./cmd/csv-generator

.PHONY: generate-csv
generate-csv: build-csv-gen ## Generate sample CSV to stdout (for inspection)
	@echo "Generating ClusterServiceVersion..."
	@bin/csv-generator --csv-version=0.0.1 --operator-image=quay.io/openshift-virtualization/virt-platform-autopilot:latest

.PHONY: run
run: fmt vet ## Run from your host
	go run cmd/main.go

IMAGE_REGISTRY ?= quay.io/openshift-virtualization
IMAGE_TAG ?= latest
OPERATOR_IMAGE ?= $(IMAGE_REGISTRY)/virt-platform-autopilot:$(IMAGE_TAG)

.PHONY: docker-build
docker-build: require-container-tool ## Build container image (local arch only)
	$(CONTAINER_TOOL) build -t $(IMAGE_NAME) .

.PHONY: docker-push
docker-push: require-container-tool ## Push container image
	$(CONTAINER_TOOL) push $(IMAGE_NAME)

.PHONY: build-push-multi-arch
build-push-multi-arch: ## Build and push multi-arch operator image (amd64, arm64, s390x, ppc64le)
	IMAGE_NAME=$(OPERATOR_IMAGE) DOCKER_FILE=Dockerfile ./hack/build-push-multi-arch-images.sh

##@ Deployment

.PHONY: deploy
deploy: ## Deploy controller to the cluster
	kubectl apply -k config/default

.PHONY: undeploy
undeploy: ## Undeploy controller from the cluster
	kubectl delete -k config/default

##@ Code Generation

.PHONY: generate-rbac
generate-rbac: ## Generate RBAC from assets
	@echo "Generating RBAC from assets..."
	@go run cmd/rbac-gen/main.go

.PHONY: verify-rbac
verify-rbac: ## Verify RBAC matches generated (for CI)
	@echo "Verifying RBAC is up-to-date..."
	@go run cmd/rbac-gen/main.go --dry-run > /tmp/generated-rbac.yaml
	@if ! diff -u config/rbac/role.yaml /tmp/generated-rbac.yaml; then \
		echo ""; \
		echo "❌ ERROR: RBAC is out of sync with assets!"; \
		echo ""; \
		echo "The committed config/rbac/role.yaml does not match the generated RBAC."; \
		echo ""; \
		echo "To fix:"; \
		echo "  1. Run: make generate-rbac"; \
		echo "  2. Commit the updated config/rbac/role.yaml"; \
		echo ""; \
		rm -f /tmp/generated-rbac.yaml; \
		exit 1; \
	fi
	@rm -f /tmp/generated-rbac.yaml
	@echo "✓ RBAC is up-to-date"

.PHONY: generate-feature-status
generate-feature-status: ## Generate feature status table and JSON from metadata
	@echo "Generating feature status from metadata..."
	@go run cmd/feature-status-gen/main.go

.PHONY: verify-feature-status
verify-feature-status: ## Verify feature status matches generated (for CI)
	@echo "Verifying feature status is up-to-date..."
	@go run cmd/feature-status-gen/main.go --dry-run

.PHONY: update-crds
update-crds: ## Update CRD collection from upstream
	hack/update-crds.sh

.PHONY: verify-crds
verify-crds: ## Verify CRDs match upstream (for CI)
	@echo "Verifying CRDs match upstream..."
	@hack/update-crds.sh --verify

.PHONY: sync-kme-assets
sync-kme-assets: ## Sync kubevirt-metrics-exporter assets from kubevirt-metrics-exporter
	@hack/sync-kme-assets.sh

.PHONY: verify-kme-assets
verify-kme-assets: ## Verify kubevirt-metrics-exporter assets match kubevirt-metrics-exporter (for CI)
	@hack/sync-kme-assets.sh --verify

.PHONY: sync-audit-dashboard
sync-audit-dashboard: ## Sync the audit dashboard from the latest upstream file revision
	@python3 hack/sync_audit_dashboard.py

.PHONY: verify-audit-dashboard
verify-audit-dashboard: ## Verify the audit dashboard against its recorded upstream commit
	@python3 hack/sync_audit_dashboard.py --verify

.PHONY: test-audit-dashboard-sync
test-audit-dashboard-sync: ## Test audit dashboard synchronization without network access
	@python3 -B -m unittest discover -s hack -p 'test_sync_audit_dashboard.py'

.PHONY: validate-crds
validate-crds: ## Validate CRDs can be loaded (parser check)
	@echo "Validating CRDs can be parsed..."
	@go test ./test/crd_test.go -v

##@ Dependencies

.PHONY: tidy
tidy: ## Run go mod tidy
	go mod tidy

.PHONY: vendor
vendor: ## Run go mod vendor
	go mod vendor

##@ Linting

GOLANGCI_LINT ?= $(shell which golangci-lint)
ifeq ($(GOLANGCI_LINT),)
GOLANGCI_LINT = $(shell go env GOPATH)/bin/golangci-lint
endif

.PHONY: lint
lint: ## Run golangci-lint
	@if ! command -v $(GOLANGCI_LINT) >/dev/null 2>&1; then \
		echo "golangci-lint v2 not found. Installing..."; \
		go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest; \
	fi
	GOTOOLCHAIN=$(GOTOOLCHAIN) $(GOLANGCI_LINT) run

SHELLCHECK ?= $(shell which shellcheck)

.PHONY: shellcheck
shellcheck: ## Run shellcheck on all shell scripts
	@if ! command -v shellcheck >/dev/null 2>&1; then \
		echo "shellcheck not found. Please install it:"; \
		echo "  On Fedora/RHEL: sudo dnf install shellcheck"; \
		echo "  On Ubuntu/Debian: sudo apt-get install shellcheck"; \
		echo "  On macOS: brew install shellcheck"; \
		exit 1; \
	fi
	@echo "Running shellcheck on hack/ and assets/ scripts..."
	@find hack assets -name '*.sh' -type f -exec shellcheck -x {} +

.PHONY: lint-python
lint-python: ## Run flake8 and isort on Python scripts in assets/
	@if ! command -v flake8 >/dev/null 2>&1; then \
		echo "flake8 not found. Please install it:"; \
		echo "  On Fedora/RHEL: sudo dnf install python3-flake8"; \
		echo "  On Ubuntu/Debian: sudo apt-get install python3-flake8"; \
		echo "  On macOS: brew install flake8"; \
		exit 1; \
	fi
	@if ! command -v isort >/dev/null 2>&1; then \
		echo "isort not found. Please install it:"; \
		echo "  On Fedora/RHEL: sudo dnf install python3-isort"; \
		echo "  On Ubuntu/Debian: sudo apt-get install python3-isort"; \
		echo "  On macOS: brew install isort"; \
		exit 1; \
	fi
	@scripts=$$(find assets -name '*.py' -type f); \
	if [ -n "$$scripts" ]; then \
		echo "Running flake8 on asset Python scripts..."; \
		flake8 $$scripts; \
		echo "Running isort on asset Python scripts..."; \
		isort --check --diff $$scripts; \
	else \
		echo "No Python scripts found in assets/"; \
	fi

##@ Observability

.PHONY: test-alerts
test-alerts: ## Test Prometheus alert rules with promtool
	@hack/test-alert-rules.sh

.PHONY: lint-metrics
lint-metrics: ## Lint Prometheus metric naming conventions with prom-metrics-linter
	./hack/prom_metric_linter.sh --operator-name="kubevirt" --sub-operator-name="autopilot"

.PHONY: lint-assets
lint-assets: ## Check for prohibited KubeletConfig usage in assets
	@hack/lint-no-kubeletconfig.sh

.PHONY: lint-coderabbit
lint-coderabbit: ## Validate .coderabbit.yaml schema and referenced PR labels
	@python3 scripts/check-coderabbit-config.py

.PHONY: verify-coderabbit-schema
verify-coderabbit-schema: ## Verify the vendored CodeRabbit schema matches upstream (for CI)
	@python3 scripts/check-coderabbit-config.py --verify-upstream

.PHONY: update-coderabbit-schema
update-coderabbit-schema: ## Fetch and vendor the latest CodeRabbit schema, re-pinning the reviewed SHA
	@python3 scripts/check-coderabbit-config.py --update-schema

##@ Local Development (Kind)

CLUSTER_NAME ?= virt-platform-autopilot
IMAGE_NAME ?= virt-platform-autopilot:latest

.PHONY: kind-setup
kind-setup: ## Setup local Kind cluster with CRDs and mock HCO
	CLUSTER_NAME=$(CLUSTER_NAME) ./hack/kind-cluster.sh setup

.PHONY: kind-create
kind-create: ## Create local Kind cluster
	CLUSTER_NAME=$(CLUSTER_NAME) ./hack/kind-cluster.sh create

.PHONY: kind-delete
kind-delete: ## Delete local Kind cluster
	CLUSTER_NAME=$(CLUSTER_NAME) ./hack/kind-cluster.sh delete

.PHONY: kind-status
kind-status: ## Check Kind cluster status
	CLUSTER_NAME=$(CLUSTER_NAME) ./hack/kind-cluster.sh status

.PHONY: kind-install-crds
kind-install-crds: ## Install CRDs into Kind cluster
	CLUSTER_NAME=$(CLUSTER_NAME) ./hack/kind-cluster.sh install-crds

.PHONY: kind-create-mock-hco
kind-create-mock-hco: ## Create mock HCO instance
	CLUSTER_NAME=$(CLUSTER_NAME) ./hack/kind-cluster.sh create-mock-hco

.PHONY: kind-load
kind-load: docker-build ## Build and load operator image into Kind
	CLUSTER_NAME=$(CLUSTER_NAME) IMAGE_NAME=$(IMAGE_NAME) ./hack/deploy-local.sh load

.PHONY: deploy-local
deploy-local: ## Deploy operator to local Kind cluster (full)
	CLUSTER_NAME=$(CLUSTER_NAME) IMAGE_NAME=$(IMAGE_NAME) ./hack/deploy-local.sh deploy

.PHONY: redeploy-local
redeploy-local: ## Quick redeploy to Kind (rebuild + restart)
	CLUSTER_NAME=$(CLUSTER_NAME) IMAGE_NAME=$(IMAGE_NAME) ./hack/deploy-local.sh redeploy

.PHONY: undeploy-local
undeploy-local: ## Undeploy operator from Kind cluster
	CLUSTER_NAME=$(CLUSTER_NAME) ./hack/deploy-local.sh undeploy

.PHONY: logs-local
logs-local: ## Tail operator logs from Kind cluster
	kubectl logs -f -n openshift-cnv \
		-l app=virt-platform-autopilot \
		--context kind-$(CLUSTER_NAME) \
		--tail=100

.PHONY: status-local
status-local: ## Show operator status in Kind cluster
	CLUSTER_NAME=$(CLUSTER_NAME) ./hack/deploy-local.sh status

.PHONY: debug-local
debug-local: ## Show debugging info for local deployment
	@echo "=== Cluster Info ==="
	kubectl cluster-info --context kind-$(CLUSTER_NAME)
	@echo ""
	@echo "=== Operator Pods ==="
	kubectl get pods -n openshift-cnv --context kind-$(CLUSTER_NAME)
	@echo ""
	@echo "=== HyperConverged CR ==="
	kubectl get hyperconverged -n openshift-cnv --context kind-$(CLUSTER_NAME) -o wide
	@echo ""
	@echo "=== Managed Resources ==="
	kubectl get machineconfigs,kubeletconfigs,nodehealthchecks --context kind-$(CLUSTER_NAME)

##@ All-in-one targets

.PHONY: all
all: fmt vet test build ## Build and test everything

.PHONY: dev-cycle
dev-cycle: fmt vet test redeploy-local ## Full dev cycle: format, test, redeploy
