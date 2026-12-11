# Image URL to use all building/pushing image targets
CONTROLLER_IMG ?= controller:latest
PROVIDER_LIBVIRT_IMG ?= ghcr.io/projectbeskar/virtrigaud/provider-libvirt:latest
PROVIDER_VSPHERE_IMG ?= ghcr.io/projectbeskar/virtrigaud/provider-vsphere:latest
PROVIDER_PROXMOX_IMG ?= ghcr.io/projectbeskar/virtrigaud/provider-proxmox:latest
TAG ?= latest

# Platform configuration for multi-arch builds
PLATFORM ?= linux/amd64
BUILD_PLATFORMS ?= linux/arm64,linux/amd64

# Base images for building containers.
# BUILDER_IMAGE must satisfy the Go version in go.mod (currently 1.26.12); the
# Makefile passes it as a --build-arg to the Dockerfiles, overriding their
# defaults, so a stale value here makes `make docker-build` fail with
# "go.mod requires go >= 1.26.12". Keep this in lockstep with go.mod.
BUILDER_IMAGE ?= golang:1.26.12
BASE_IMAGE ?= gcr.io/distroless/static:nonroot

# Go module proxy configuration
GOPROXY ?=
GOINSECURE ?=
GOPRIVATE ?=
GOSUMDB ?= sum.golang.org

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# Version information
# --match: the release tags only, not the sdk/ and proto/ module tags on the same commit
VERSION ?= $(shell git describe --tags --match 'v[0-9]*' --always --dirty)
GIT_SHA ?= $(shell git rev-parse HEAD)
LDFLAGS := -X github.com/projectbeskar/virtrigaud/internal/version.Version=$(VERSION) -X github.com/projectbeskar/virtrigaud/internal/version.GitSHA=$(GIT_SHA)

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: gen-crds
gen-crds: controller-gen ## Generate CRDs and put them in config/crd/bases
	@echo "Generating CRDs..."
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./api/infra.virtrigaud.io/v1beta1" paths="./internal/controller/..." output:crd:artifacts:config=config/crd/bases
	@echo "✅ CRDs generated in config/crd/bases/"
	@$(MAKE) --no-print-directory gen-dev-crds

# The v1alpha1 kinds (host-scoped fencing recovery requests and approvals) are
# development-only: they are never in config/crd/bases or the chart's crds/
# directory, which every install applies. Their CRDs are generated into the
# chart's files/dev-crds/ and rendered from a template only with the
# development fencing values (charts/virtrigaud/templates/fencing-recovery.yaml).
DEV_CRD_DIR = charts/virtrigaud/files/dev-crds

.PHONY: gen-dev-crds
gen-dev-crds: controller-gen ## Generate the development-only v1alpha1 CRDs into the chart's files/dev-crds/
	@rm -f $(DEV_CRD_DIR)/*.yaml
	$(CONTROLLER_GEN) crd paths="./api/infra.virtrigaud.io/v1alpha1" output:crd:artifacts:config=$(DEV_CRD_DIR)

.PHONY: gen-helm-crds
gen-helm-crds: controller-gen ## Generate CRDs directly into Helm chart directory
	@echo "Generating CRDs for Helm chart..."
	@mkdir -p charts/virtrigaud/crds
	$(CONTROLLER_GEN) crd paths="./api/infra.virtrigaud.io/v1beta1" output:crd:artifacts:config=charts/virtrigaud/crds
	@echo "✅ CRDs generated in charts/virtrigaud/crds/"

.PHONY: verify-helm-crds
verify-helm-crds: gen-crds gen-helm-crds ## Verify chart CRDs (gitignored, generated) match config/crd/bases exactly — CI drift guard
	@echo "Verifying Helm chart CRDs are in sync with config/crd/bases..."
	@diff -rq --exclude=.gitkeep config/crd/bases/ charts/virtrigaud/crds/ \
		|| { echo "❌ Helm chart CRDs drifted from config/crd/bases/."; \
		     echo "   charts/virtrigaud/crds/ is gitignored and generated from the Go types;"; \
		     echo "   a divergence here means 'make gen-helm-crds' no longer produces the CRD"; \
		     echo "   set the operator expects (e.g. a new CRD was added but the chart"; \
		     echo "   generator does not emit it). Run 'make gen-crds gen-helm-crds' and fix."; \
		     exit 1; }
	@echo "✅ Helm chart CRDs match config/crd/bases/"

# Alias for backwards compatibility
.PHONY: manifests
manifests: gen-crds

.PHONY: dev-deploy
dev-deploy: ## Deploy to local Kind cluster for development
	./hack/dev-deploy.sh deploy

.PHONY: dev-reload
dev-reload: ## Hot reload after code changes (rebuild images and restart pods)
	./hack/dev-deploy.sh reload

.PHONY: dev-status
dev-status: ## Show development deployment status
	./hack/dev-deploy.sh status

.PHONY: dev-logs
dev-logs: ## Follow manager logs in development cluster
	./hack/dev-deploy.sh logs

.PHONY: dev-shell
dev-shell: ## Get shell in manager pod
	./hack/dev-deploy.sh shell

.PHONY: dev-cleanup
dev-cleanup: ## Clean up development deployment
	./hack/dev-deploy.sh cleanup

.PHONY: dev-watch
dev-watch: ## Watch for file changes and auto-reload (requires fswatch or inotify-tools)
	./hack/dev-watch.sh watch

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./api/..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	@echo "Formatting code..."
	@go list ./... | grep -v '/test/integration' | xargs go fmt

.PHONY: vet
vet: vet-sdk vet-proto ## Run go vet against the root module, then sdk/ and proto/ (each a separate Go module).
	@echo "Running go vet..."
	@go list ./... | grep -v '/test/integration' | xargs go vet

.PHONY: vet-sdk
vet-sdk: ## Run go vet against the sdk/ module. Separate Go module (sdk/go.mod): not reached by root `go vet ./...`.
	@echo "Running go vet on sdk module..."
	@cd sdk && go vet ./...

.PHONY: vet-proto
vet-proto: ## Run go vet against the proto/ module. Separate Go module (proto/go.mod): not reached by root `go vet ./...`.
	@echo "Running go vet on proto module..."
	@cd proto && go vet ./...

.PHONY: test
test: gen-crds generate fmt vet setup-envtest ## Run tests.
	@echo "Running tests..."
	@KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" \
	go list ./... | grep -v '/test/e2e' | grep -v '/test/integration' | \
	xargs go test -timeout 20m -coverprofile cover.out

.PHONY: test-dev
test-dev: setup-envtest ## Vet and test a development build with the race detector (hack/test-dev.sh). Needs helm.
	@KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" ./hack/test-dev.sh

.PHONY: test-agent-mutation
test-agent-mutation: ## Mutation test of the per-host agent's operation store: every safety guard switched off in turn must fail a test; reports surviving mutants
	./hack/agent-mutation.sh

.PHONY: test-agent-model
test-agent-model: ## Reference-model run of the per-host agent's operation store with 100000 seeds (VIRTRIGAUD_MODEL_RUNS overrides)
	VIRTRIGAUD_MODEL_RUNS=$${VIRTRIGAUD_MODEL_RUNS:-100000} go test -count=1 -timeout 30m -run '^TestReferenceModel$$' ./internal/agent/opstore/

.PHONY: test-agent-model-long
test-agent-model-long: ## Long reference-model run of the per-host agent's operation store (VIRTRIGAUD_MODEL_RUNS, default 10000000)
	VIRTRIGAUD_MODEL_RUNS=$${VIRTRIGAUD_MODEL_RUNS:-10000000} go test -count=1 -timeout 0 -run '^TestReferenceModel$$' ./internal/agent/opstore/

AGENT_FUZZTIME ?= 30s

.PHONY: fuzz-agent
fuzz-agent: ## Run each fuzz target of the per-host agent's store for AGENT_FUZZTIME (default 30s)
	go test -run '^$$' -fuzz '^FuzzParseAnchorLog$$' -fuzztime $(AGENT_FUZZTIME) ./internal/agent/journal/
	go test -run '^$$' -fuzz '^FuzzDecodeStoreMeta$$' -fuzztime $(AGENT_FUZZTIME) ./internal/agent/journal/
	go test -run '^$$' -fuzz '^FuzzDecodeRecord$$' -fuzztime $(AGENT_FUZZTIME) ./internal/agent/opstore/

.PHONY: test-integration
test-integration: ## Run integration tests under test/integration/ (cross-package observability + future controller integration). Distinct from make test (unit) and make test-e2e (kind cluster + ginkgo).
	@echo "Running integration tests under test/integration/..."
	@go test -race -coverprofile=cover-integration.out ./test/integration/...

.PHONY: test-libvirt-integration
test-libvirt-integration: ## Run the go-libvirt test:///default integration tests (ADR-0008 Tier 2). Needs a reachable libvirtd (libvirt-daemon-system; no KVM/privilege). Auto-skips if none — CI wires a libvirt-daemon-system service.
	@echo "Running go-libvirt test:///default integration tests (skips if no libvirtd)..."
	@go test -race -run 'TestBuildNativeDescribe|TestNativeVsVirshParity' -v ./internal/providers/libvirt/...

.PHONY: test-conformance-clustered
test-conformance-clustered: ## Run the clustered-provider gRPC conformance suite: its fake-provider mutation meta-test and the clustered libvirt adapter. No cluster, hypervisor or network (loopback gRPC only); already part of make test, this runs just the suite with -race.
	@echo "Running the clustered-provider conformance suite (fake + mutation meta-test, then clustered libvirt)..."
	@go test -race -count=1 ./test/conformance/clustered/...
	@out=$$(go test -race -count=1 -run 'TestClusteredLibvirt_Conformance' -v ./internal/providers/libvirt/ 2>&1); rc=$$?; \
	  if [ $$rc -ne 0 ]; then echo "$$out"; else echo "$$out" | grep -E 'SKIPPED|EXPECTED FAILURE|RECOMMENDED FAILED|NOTE|^(ok|FAIL|--- FAIL)'; fi; exit $$rc

.PHONY: envtest-setup
envtest-setup: setup-envtest ## Install setup-envtest and export KUBEBUILDER_ASSETS for local runs
	@echo "To run tests locally with envtest, export:"
	@echo "export KUBEBUILDER_ASSETS=\"$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)\""

.PHONY: providers-version
providers-version: ## Print versions for manager and all providers
	@echo "Manager: $(VERSION)"
	@echo "Provider libvirt: $(VERSION)"
	@echo "Provider vSphere: $(VERSION)"
	@echo "Provider Proxmox: $(VERSION)"
	@echo "Provider mock: $(VERSION)"
	@echo "Git SHA: $(GIT_SHA)"

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
.PHONY: test-e2e
test-e2e: gen-crds generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@$(KIND) get clusters | grep -q 'kind' || { \
		echo "No Kind cluster is running. Please start a Kind cluster before running the e2e tests."; \
		exit 1; \
	}
	go test -tags=e2e ./test/e2e/ -v -ginkgo.v

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	$(GOLANGCI_LINT) run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	$(GOLANGCI_LINT) config verify

##@ Build

.PHONY: ci
ci: test lint proto-lint generate gen-crds vet ## Run all CI checks locally
	@echo "✅ All CI checks passed"

# Protocol buffer definitions
PROTO_DIR = proto
# What `make proto-breaking` compares the proto module with (a buf input; the
# git path is relative to $(PROTO_DIR); run `git fetch origin` first so origin/main
# is current). Override with e.g.
# PROTO_BREAKING_AGAINST="../.git#tag=v0.4.0,subdir=proto".
PROTO_BREAKING_AGAINST ?= ../.git\#ref=origin/main,subdir=proto

.PHONY: proto
proto: buf ## Generate gRPC stubs from protocol buffer definitions using buf
	cd $(PROTO_DIR) && $(BUF) generate

# The per-host agent's internal journal record schema. It is not part of the
# public proto module and never goes on a wire; see its journal.proto.
AGENT_JOURNAL_PROTO_DIR = internal/agent/journal/journalpb

.PHONY: proto-agent-journal
proto-agent-journal: buf ## Lint and generate the per-host agent's internal journal record types (not in the public proto module)
	cd $(AGENT_JOURNAL_PROTO_DIR) && $(BUF) lint && $(BUF) generate

# The per-host agent's internal host helper protocol (development builds
# only). It is not part of the public proto module and travels only over
# local sockets on one host; see its hostsup.proto.
AGENT_HOSTSUP_PROTO_DIR = internal/agent/hostsup/hostsuppb

.PHONY: proto-agent-hostsup
proto-agent-hostsup: buf ## Lint and generate the per-host agent's internal host helper protocol (not in the public proto module)
	cd $(AGENT_HOSTSUP_PROTO_DIR) && $(BUF) lint && $(BUF) generate

.PHONY: proto-lint
proto-lint: buf ## Lint protocol buffer definitions
	cd $(PROTO_DIR) && $(BUF) lint

.PHONY: proto-breaking
proto-breaking: buf ## Check for breaking changes in protocol buffer definitions
	cd $(PROTO_DIR) && $(BUF) breaking --against '$(PROTO_BREAKING_AGAINST)'

.PHONY: build
build: gen-crds generate fmt vet ## Build manager binary.
	# H1 PR-3 (#118): build the CANONICAL manager entrypoint (cmd/manager/main.go),
	# matching what build/Dockerfile.manager and the release pipeline build.
	# The previous target built cmd/main.go which was silently missing
	# metrics.SetupMetrics + VMSnapshot + VMMigration controllers (see #113).
	go build -ldflags "$(LDFLAGS)" -o bin/manager ./cmd/manager

# The per-host agent's privileged host helper (development builds only). It
# must be built without cgo: with cgo it cannot clear its effective
# capability set on every thread and refuses to serve. hack/helper-nocgo.sh
# names the build tag (this file must not).

.PHONY: build-helper
build-helper: ## Build the development-only host helper (bin/vrtg-helper) with CGO_ENABLED=0
	LDFLAGS="$(LDFLAGS)" ./hack/helper-nocgo.sh build

.PHONY: test-helper-nocgo
test-helper-nocgo: ## Test the host helper's capability code without cgo, as the helper is built (needs a non-root user)
	./hack/helper-nocgo.sh test

# The per-host agent's launcher (development builds only): a small static C
# program built with a pinned musl toolchain (hack/launcher-toolchain.sh,
# installed under bin/). hack/launcher.sh names the build tag for its Go
# tests (this file must not). No release build calls these targets.

.PHONY: generate-launcher-profiles
generate-launcher-profiles: ## Regenerate the launcher's profile header, probe table and golden files (not part of make generate)
	go generate ./internal/agent/launcher/codegen/

.PHONY: verify-launcher-profiles
verify-launcher-profiles: ## Fail when the launcher's generated files are not current
	go run ./internal/agent/launcher/codegen/launchergen -root . -check

.PHONY: launcher-toolchain
launcher-toolchain: ## Download (SHA-256 pinned) and build the musl toolchain the launcher is built with, into bin/
	./hack/launcher-toolchain.sh

.PHONY: build-launcher
build-launcher: launcher-toolchain ## Build the development-only launcher and selftest program (bin/vrtg-launcher, bin/vrtg-launcher-selftest)
	./hack/launcher.sh build

.PHONY: verify-launcher
verify-launcher: launcher-toolchain verify-launcher-profiles ## Build the launcher twice and compare (reproducible), refuse a dynamic ELF or a shipped test build
	./hack/launcher.sh check

.PHONY: test-launcher
test-launcher: launcher-toolchain ## Test the launcher: C unit test and unprivileged real-kernel tests (NNP, seccomp, Landlock; no root)
	./hack/launcher.sh test

.PHONY: launcher-mutation
launcher-mutation: launcher-toolchain ## Mutation builds of the launcher: every check switched off must make a test fail
	./hack/launcher.sh mutation

# The static qemu-img the launcher's qemu-img profiles run (development builds
# only): pinned sources (SHA-256 checked) built fully static with the musl
# toolchain into bin/qemu-img/. Never built or shipped by a release build.
.PHONY: build-qemu-img
build-qemu-img: launcher-toolchain ## Build the development-only static qemu-img and its host-components manifest (bin/qemu-img/)
	./hack/qemu-img-static.sh build

.PHONY: verify-qemu-img
verify-qemu-img: launcher-toolchain ## Build the static qemu-img and check it: static ELF, mode 0711, manifest digest; the check refuses a dynamic ELF
	./hack/qemu-img-static.sh check

.PHONY: build-provider-libvirt
build-provider-libvirt: proto ## Build libvirt provider binary
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/provider-libvirt ./cmd/provider-libvirt

.PHONY: build-provider-vsphere
build-provider-vsphere: proto ## Build vsphere provider binary
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/provider-vsphere ./cmd/provider-vsphere

.PHONY: build-provider-proxmox
build-provider-proxmox: proto ## Build proxmox provider binary
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/provider-proxmox ./cmd/provider-proxmox

.PHONY: build-provider-mock
build-provider-mock: ## Build mock provider binary
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/provider-mock ./cmd/provider-mock

.PHONY: build-providers
build-providers: build-provider-libvirt build-provider-vsphere build-provider-proxmox build-provider-mock ## Build all provider binaries

.PHONY: run
run: gen-crds generate fmt vet ## Run a controller from your host.
	# H1 PR-3 (#118): run the CANONICAL manager entrypoint. See `build` target above.
	go run ./cmd/manager

##@ Module Release

# The release workflow tags sdk/<version> and proto/<version> on the commit of
# the release tag <version>; these targets run the same steps in a local
# checkout (hack/module-versions.sh). VERSION must be given on the command line
# or in the environment -- the git-describe default above is not a release --
# and must be a release version (vX.Y.Z or vX.Y.Z-rcN). The tag targets only
# create local tags; push them yourself. See docs/go-modules.md.
MODULE_VERSIONS := hack/module-versions.sh

.PHONY: require-release-version
require-release-version:
	@if [ "$(origin VERSION)" = "file" ]; then \
		echo "Error: VERSION is required, e.g. make $(MAKECMDGOALS) VERSION=v0.4.1"; \
		exit 1; \
	fi
	@$(MODULE_VERSIONS) validate "$(VERSION)"

.PHONY: set-module-versions
set-module-versions: require-release-version ## Point the in-repo requires of go.mod and sdk/go.mod at VERSION (release preparation)
	$(MODULE_VERSIONS) set "$(VERSION)"

.PHONY: check-module-versions
check-module-versions: require-release-version ## Check go.mod, sdk/go.mod and proto/go.mod are consistent with VERSION
	$(MODULE_VERSIONS) check "$(VERSION)"

.PHONY: release-proto
release-proto: require-release-version ## Tag proto/VERSION locally on the commit of the release tag VERSION
	$(MODULE_VERSIONS) tag "$(VERSION)" proto

.PHONY: release-sdk
release-sdk: require-release-version ## Tag sdk/VERSION locally on the commit of the release tag VERSION
	$(MODULE_VERSIONS) tag "$(VERSION)" sdk

.PHONY: release-go-modules
release-go-modules: require-release-version ## Tag sdk/VERSION and proto/VERSION locally on the commit of the release tag VERSION
	$(MODULE_VERSIONS) tag "$(VERSION)"

##@ Build

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
#
# Examples:
#   make docker-build                                    # Build for linux/amd64 (default)
#   make docker-build PLATFORM=linux/arm64              # Build for ARM64
#   make docker-build-multiplatform                      # Build and load for linux/amd64,linux/arm64
#   make docker-buildx BUILD_PLATFORMS=linux/arm64,linux/amd64  # Build and push for multiple platforms
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	# H1 PR-3 (#118): -f build/Dockerfile.manager — use the CANONICAL Dockerfile
	# (same one the release pipeline uses). The previous implicit `-f Dockerfile`
	# pointed at the root Dockerfile + cmd/main.go, which was missing metrics
	# setup + VMSnapshot + VMMigration controllers (see #113).
	$(CONTAINER_TOOL) build --platform $(PLATFORM) -f build/Dockerfile.manager -t ${CONTROLLER_IMG} \
		--build-arg VERSION="$(VERSION)" \
		--build-arg GIT_SHA="$(GIT_SHA)" \
		--build-arg TARGETOS="$(shell echo $(PLATFORM) | cut -d'/' -f1)" \
		--build-arg TARGETARCH="$(shell echo $(PLATFORM) | cut -d'/' -f2)" \
		--build-arg BUILDER_IMAGE="$(BUILDER_IMAGE)" \
		--build-arg BASE_IMAGE="$(BASE_IMAGE)" \
		--build-arg GOPROXY="$(GOPROXY)" \
		--build-arg GOINSECURE="$(GOINSECURE)" \
		--build-arg GOPRIVATE="$(GOPRIVATE)" \
		--build-arg GOSUMDB="$(GOSUMDB)" \
		.

.PHONY: docker-build-multiplatform
docker-build-multiplatform: ## Build docker image for multiple platforms (without push)
	# H1 PR-3 (#118): same redirect as `docker-build` — see comment above.
	$(CONTAINER_TOOL) buildx build --platform $(BUILD_PLATFORMS) -f build/Dockerfile.manager -t ${CONTROLLER_IMG} \
		--build-arg VERSION=$(VERSION) \
		--build-arg GIT_SHA=$(GIT_SHA) \
		--load \
		.

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${CONTROLLER_IMG}

.PHONY: docker-provider-libvirt
docker-provider-libvirt: ## Build docker image for libvirt provider
	$(CONTAINER_TOOL) build --platform $(PLATFORM) -f cmd/provider-libvirt/Dockerfile -t $(PROVIDER_LIBVIRT_IMG) \
		--build-arg VERSION="$(VERSION)" \
		--build-arg GIT_SHA="$(GIT_SHA)" \
		--build-arg TARGETOS="$(shell echo $(PLATFORM) | cut -d'/' -f1)" \
		--build-arg TARGETARCH="$(shell echo $(PLATFORM) | cut -d'/' -f2)" \
		--build-arg BUILDER_IMAGE="$(BUILDER_IMAGE)" \
		--build-arg BASE_IMAGE="$(BASE_IMAGE)" \
		--build-arg GOPROXY="$(GOPROXY)" \
		--build-arg GOINSECURE="$(GOINSECURE)" \
		--build-arg GOPRIVATE="$(GOPRIVATE)" \
		--build-arg GOSUMDB="$(GOSUMDB)" \
		.

.PHONY: docker-provider-vsphere
docker-provider-vsphere: ## Build docker image for vsphere provider
	$(CONTAINER_TOOL) build --platform $(PLATFORM) -f cmd/provider-vsphere/Dockerfile -t $(PROVIDER_VSPHERE_IMG) \
		--build-arg VERSION="$(VERSION)" \
		--build-arg GIT_SHA="$(GIT_SHA)" \
		--build-arg TARGETOS="$(shell echo $(PLATFORM) | cut -d'/' -f1)" \
		--build-arg TARGETARCH="$(shell echo $(PLATFORM) | cut -d'/' -f2)" \
		--build-arg BUILDER_IMAGE="$(BUILDER_IMAGE)" \
		--build-arg BASE_IMAGE="$(BASE_IMAGE)" \
		--build-arg GOPROXY="$(GOPROXY)" \
		--build-arg GOINSECURE="$(GOINSECURE)" \
		--build-arg GOPRIVATE="$(GOPRIVATE)" \
		--build-arg GOSUMDB="$(GOSUMDB)" \
		.

.PHONY: docker-provider-proxmox
docker-provider-proxmox: ## Build docker image for proxmox provider
	$(CONTAINER_TOOL) build --platform $(PLATFORM) -f cmd/provider-proxmox/Dockerfile -t $(PROVIDER_PROXMOX_IMG) \
		--build-arg VERSION="$(VERSION)" \
		--build-arg GIT_SHA="$(GIT_SHA)" \
		--build-arg TARGETOS="$(shell echo $(PLATFORM) | cut -d'/' -f1)" \
		--build-arg TARGETARCH="$(shell echo $(PLATFORM) | cut -d'/' -f2)" \
		--build-arg BUILDER_IMAGE="$(BUILDER_IMAGE)" \
		--build-arg BASE_IMAGE="$(BASE_IMAGE)" \
		--build-arg GOPROXY="$(GOPROXY)" \
		--build-arg GOINSECURE="$(GOINSECURE)" \
		--build-arg GOPRIVATE="$(GOPRIVATE)" \
		--build-arg GOSUMDB="$(GOSUMDB)" \
		.

.PHONY: docker-providers
docker-providers: docker-provider-libvirt docker-provider-vsphere docker-provider-proxmox ## Build all provider docker images

.PHONY: docker-providers-multiplatform
docker-providers-multiplatform: ## Build all provider images for multiple platforms
	$(MAKE) docker-provider-libvirt-multiplatform
	$(MAKE) docker-provider-vsphere-multiplatform
	$(MAKE) docker-provider-proxmox-multiplatform

.PHONY: docker-provider-libvirt-multiplatform
docker-provider-libvirt-multiplatform: ## Build libvirt provider for multiple platforms
	$(CONTAINER_TOOL) buildx build --platform $(BUILD_PLATFORMS) -f cmd/provider-libvirt/Dockerfile -t $(PROVIDER_LIBVIRT_IMG) \
		--build-arg VERSION=$(VERSION) \
		--build-arg GIT_SHA=$(GIT_SHA) \
		--load \
		.

.PHONY: docker-provider-vsphere-multiplatform
docker-provider-vsphere-multiplatform: ## Build vsphere provider for multiple platforms
	$(CONTAINER_TOOL) buildx build --platform $(BUILD_PLATFORMS) -f cmd/provider-vsphere/Dockerfile -t $(PROVIDER_VSPHERE_IMG) \
		--build-arg VERSION=$(VERSION) \
		--build-arg GIT_SHA=$(GIT_SHA) \
		--load \
		.

.PHONY: docker-provider-proxmox-multiplatform
docker-provider-proxmox-multiplatform: ## Build proxmox provider for multiple platforms
	$(CONTAINER_TOOL) buildx build --platform $(BUILD_PLATFORMS) -f cmd/provider-proxmox/Dockerfile -t $(PROVIDER_PROXMOX_IMG) \
		--build-arg VERSION=$(VERSION) \
		--build-arg GIT_SHA=$(GIT_SHA) \
		--load \
		.

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx CONTROLLER_IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via CONTROLLER_IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	# H1 PR-3 (#118): sed-transform the CANONICAL Dockerfile (build/Dockerfile.manager)
	# into Dockerfile.cross at repo root, inserting --platform=${BUILDPLATFORM}
	# into the FROM line(s). Was previously transforming the orphan root
	# Dockerfile, building the wrong binary across all platforms (see #113).
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' build/Dockerfile.manager > Dockerfile.cross
	- $(CONTAINER_TOOL) buildx create --name virtrigaud-builder
	$(CONTAINER_TOOL) buildx use virtrigaud-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${CONTROLLER_IMG} -f Dockerfile.cross \
		--build-arg VERSION=$(VERSION) \
		--build-arg GIT_SHA=$(GIT_SHA) \
		.
	- $(CONTAINER_TOOL) buildx rm virtrigaud-builder
	rm Dockerfile.cross

.PHONY: docker-buildx-providers
docker-buildx-providers: ## Build and push all provider images for cross-platform support
	$(MAKE) docker-buildx-provider-libvirt
	$(MAKE) docker-buildx-provider-vsphere
	$(MAKE) docker-buildx-provider-proxmox

.PHONY: docker-buildx-provider-libvirt
docker-buildx-provider-libvirt: ## Build and push libvirt provider for cross-platform
	- $(CONTAINER_TOOL) buildx create --name virtrigaud-libvirt-builder
	$(CONTAINER_TOOL) buildx use virtrigaud-libvirt-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) -f cmd/provider-libvirt/Dockerfile -t $(PROVIDER_LIBVIRT_IMG) \
		--build-arg VERSION=$(VERSION) \
		--build-arg GIT_SHA=$(GIT_SHA) \
		.
	- $(CONTAINER_TOOL) buildx rm virtrigaud-libvirt-builder

.PHONY: docker-buildx-provider-vsphere
docker-buildx-provider-vsphere: ## Build and push vsphere provider for cross-platform
	- $(CONTAINER_TOOL) buildx create --name virtrigaud-vsphere-builder
	$(CONTAINER_TOOL) buildx use virtrigaud-vsphere-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) -f cmd/provider-vsphere/Dockerfile -t $(PROVIDER_VSPHERE_IMG) \
		--build-arg VERSION=$(VERSION) \
		--build-arg GIT_SHA=$(GIT_SHA) \
		.
	- $(CONTAINER_TOOL) buildx rm virtrigaud-vsphere-builder

.PHONY: docker-buildx-provider-proxmox
docker-buildx-provider-proxmox: ## Build and push proxmox provider for cross-platform
	- $(CONTAINER_TOOL) buildx create --name virtrigaud-proxmox-builder
	$(CONTAINER_TOOL) buildx use virtrigaud-proxmox-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) -f cmd/provider-proxmox/Dockerfile -t $(PROVIDER_PROXMOX_IMG) \
		--build-arg VERSION=$(VERSION) \
		--build-arg GIT_SHA=$(GIT_SHA) \
		.
	- $(CONTAINER_TOOL) buildx rm virtrigaud-proxmox-builder

.PHONY: build-installer
build-installer: gen-crds generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && $(KUSTOMIZE) edit set image controller=${CONTROLLER_IMG}
	$(KUSTOMIZE) build config/default > dist/install.yaml

##@ Deployment

.PHONY: helm-package
helm-package: gen-helm-crds ## Package Helm chart with generated CRDs
	@echo "Packaging Helm chart with generated CRDs..."
	@mkdir -p dist
	@helm package charts/virtrigaud -d dist/
	@echo "✅ Helm chart packaged successfully"

.PHONY: helm-lint
helm-lint: gen-helm-crds ## Lint Helm chart with generated CRDs
	@echo "Linting Helm chart..."
	@helm lint charts/virtrigaud
	@echo "✅ Helm chart lint passed"

.PHONY: helm-template
helm-template: gen-helm-crds ## Render the Helm chart (regenerates chart CRDs first so crds/ is never stale)
	@helm template virtrigaud charts/virtrigaud

.PHONY: verify-webhook-render
verify-webhook-render: ## Render the chart with webhooks.enabled=true and assert valid, coherent manifests (CA/caBundle, flags, kinds, SANs)
	@./hack/verify-webhook-render.sh

.PHONY: verify-networkpolicy-render
verify-networkpolicy-render: ## Render the chart's NetworkPolicies: opt-in, valid peers, and never enabled by --reuse-values from v0.3.11
	@./hack/verify-networkpolicy-render.sh

.PHONY: verify-tmp-sizelimit-render
verify-tmp-sizelimit-render: ## Render the chart's /tmp emptyDir sizeLimits: defaults, overrides, empty values, --reuse-values from v0.3.11
	@./hack/verify-tmp-sizelimit-render.sh

.PHONY: verify-max-disk-size-render
verify-max-disk-size-render: ## Render the chart's disk-size ceiling: the manager flag, the VirtualMachine webhook (always, Ignore without a ceiling) and the opt-in VMClass webhook (in sync with config/webhook), invalid values, --reuse-values from v0.3.11
	@./hack/verify-max-disk-size-render.sh

.PHONY: verify-client-rate-limits-render
verify-client-rate-limits-render: ## Render the manager's client QPS/burst: defaults 20/40, custom values, invalid values, empty values, --reuse-values from v0.3.11
	@./hack/verify-client-rate-limits-render.sh

.PHONY: verify-admission-policy-render
verify-admission-policy-render: ## Render the chart's reserved-keys ValidatingAdmissionPolicy: default on (1.30+), opt-out, exemptions, in sync with config/admission-policy, --reuse-values from v0.3.11
	@./hack/verify-admission-policy-render.sh

.PHONY: verify-golangci-lint-version
verify-golangci-lint-version: ## Fail if the CI workflow, helper scripts or .pre-commit-config.yaml pin a different golangci-lint than GOLANGCI_LINT_VERSION
	@./hack/verify-golangci-lint-version.sh

.PHONY: verify-no-lab-names
verify-no-lab-names: ## Fail if a tracked file names an internal lab host or address (fieldTesting/ excluded)
	@./hack/verify-no-lab-names.sh

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: gen-crds kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) apply -f -

.PHONY: uninstall
uninstall: gen-crds kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: gen-crds kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && $(KUSTOMIZE) edit set image controller=${CONTROLLER_IMG}
	$(KUSTOMIZE) build config/default | $(KUBECTL) apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/default | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
BUF ?= $(LOCALBIN)/buf

## Tool Versions
KUSTOMIZE_VERSION ?= v5.6.0
CONTROLLER_TOOLS_VERSION ?= v0.17.2
#ENVTEST_VERSION is the version of controller-runtime release branch to fetch the envtest setup script (i.e. release-0.20)
ENVTEST_VERSION ?= $(shell go list -m -f "{{ .Version }}" sigs.k8s.io/controller-runtime | awk -F'[v.]' '{printf "release-%d.%d", $$2, $$3}')
#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell go list -m -f "{{ .Version }}" k8s.io/api | awk -F'[v.]' '{printf "1.%d", $$3}')
GOLANGCI_LINT_VERSION ?= v2.12.2
BUF_VERSION ?= v1.46.0

.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@$(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

.PHONY: buf
buf: $(BUF) ## Download buf locally if necessary.
$(BUF): $(LOCALBIN)
	$(call go-install-tool,$(BUF),github.com/bufbuild/buf/cmd/buf,$(BUF_VERSION))

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f $(1) || true ;\
GOBIN=$(LOCALBIN) go install $${package} ;\
mv $(1) $(1)-$(3) ;\
} ;\
ln -sf $(1)-$(3) $(1)
endef
