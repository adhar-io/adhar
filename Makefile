LD_FLAGS=-ldflags " \
    -X adhar-io/adhar/cmd/version.Version=$(VERSION) \
    -X adhar-io/adhar/cmd/version.GitCommit=$(shell git rev-parse --short HEAD) \
    -X adhar-io/adhar/cmd/version.BuildDate=$(shell date -u +'%Y-%m-%dT%H:%M:%SZ') \
    "

# Image URL to use all building/pushing image targets
IMG ?= adhar:latest
# Single source of truth for the platform version: the latest git tag. Used for
# both the binary ldflags and the control-plane package name, so `make build`
# and a GoReleaser release stamp the same version everywhere. Falls back to
# v0.1.0 on tagless checkouts (fresh forks, shallow clones).
VERSION ?= $(shell git describe --tags --abbrev=0 2>/dev/null || echo v0.1.0)

# `sed -i` needs an empty argument on BSD/macOS and none on GNU.
SED_INPLACE ?= $(shell if sed --version >/dev/null 2>&1; then echo "sed -i"; else echo "sed -i ''"; fi)

# RELEASE_VERSION is the version `make release` will tag — a NEW version, NOT the
# auto-detected latest tag above (which is what `release` used to re-tag, causing
# "Tag vX.Y.Z already exists"). It is taken from, in order:
#   1. a positional goal:      make release v0.2.2
#   2. an explicit override:   make release VERSION=v0.2.2
RELEASE_VERSION := $(strip $(filter v%,$(MAKECMDGOALS)))
ifeq ($(RELEASE_VERSION),)
ifeq ($(origin VERSION),command line)
RELEASE_VERSION := $(VERSION)
endif
endif

# Swallow a positional `vX.Y.Z` goal so `make release v0.2.2` doesn't fail with
# "No rule to make target 'v0.2.2'". Explicit targets (vet, etc.) still win, so
# this only ever matches a version argument.
v%:
	@:

# The name of the binary. Defaults to adhar
OUT_FILE ?= adhar

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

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

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./api/..." output:crd:artifacts:config=platform/controllers/resources

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./api/..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate stack-bundle fmt vet setup-envtest ## Run tests.
	assets="$$($(ENVTEST_ASSETS))" && KUBEBUILDER_ASSETS="$$assets" go test -timeout 30m $$(go list ./... | grep -v /e2e) -coverprofile cover.out

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
.PHONY: e2e
# ENGINE selects the container engine Kind runs on: docker (Docker Desktop /
# Engine), podman, nerdctl or finch — the same set the Kind provider supports
# (docs/KIND_PROVIDER.md). Default: whatever `KIND_EXPERIMENTAL_PROVIDER` says,
# else auto-detect docker → podman → nerdctl → finch. Podman is a first-class
# local engine, so `make e2e ENGINE=podman` must pass exactly like Docker.
ENGINE ?= $(KIND_EXPERIMENTAL_PROVIDER)
e2e: build ## Run the e2e tests on Docker or Podman (ENGINE=docker|podman|nerdctl|finch). Creates (and destroys) a local Kind cluster named 'adhar' via `adhar up`.
	@engine="$(ENGINE)"; \
	if [ -z "$$engine" ]; then \
		for c in docker podman nerdctl finch; do command -v $$c >/dev/null 2>&1 && $$c info >/dev/null 2>&1 && { engine=$$c; break; }; done; \
	fi; \
	[ -n "$$engine" ] || { echo "No running container engine found (docker, podman, nerdctl or finch). The e2e tests bootstrap a Kind cluster."; exit 1; }; \
	$$engine info >/dev/null 2>&1 || { echo "$$engine is not running. The e2e tests bootstrap a Kind cluster on it."; exit 1; }; \
	echo "e2e: container engine = $$engine"; \
	KIND_EXPERIMENTAL_PROVIDER=$$engine ADHAR_E2E_ENGINE=$$engine go test -v -p 1 -timeout 120m --tags=e2e ./tests/e2e/...

# The engine detection of `e2e`, for the batch targets below.
E2E_ENGINE = engine="$(ENGINE)"; \
	if [ -z "$$engine" ]; then \
		for c in docker podman nerdctl finch; do command -v $$c >/dev/null 2>&1 && $$c info >/dev/null 2>&1 && { engine=$$c; break; }; done; \
	fi; \
	[ -n "$$engine" ] || { echo "No running container engine found (docker, podman, nerdctl or finch). The e2e tests bootstrap a Kind cluster."; exit 1; }; \
	$$engine info >/dev/null 2>&1 || { echo "$$engine is not running. The e2e tests bootstrap a Kind cluster on it."; exit 1; }

# The batch suites (tests/e2e/batch, design 0025 §17) are opt-in and skip under
# `make e2e`: they scaffold a JVM job and wait for its kpack build, which costs a
# Kind runner well over an hour. Each brings up (and destroys) the 'adhar' Kind
# cluster itself; ADHAR_E2E_SKIP_UP=1 uses a running one instead.
.PHONY: e2e-batch
e2e-batch: build ## Batch suite on Kind (design 0025 A1.1-A1.3, A1.7, A1.9). Creates (and destroys) the local 'adhar' Kind cluster.
	@$(E2E_ENGINE); echo "e2e-batch: container engine = $$engine"; \
	KIND_EXPERIMENTAL_PROVIDER=$$engine ADHAR_E2E_ENGINE=$$engine ADHAR_E2E_BATCH=1 go test -v -p 1 -timeout 180m --tags=e2e ./tests/e2e/batch/...

# A2.9: the same suite, plus the Phase-2 canary (A2.1-A2.7, A2.10), on a Kind
# cluster that runs Volcano. Volcano is disabled in every shipped profile until
# the production gate (design §15), so the harness stages a COPY of platform/stack
# with volcano, adhar-batch-volcano and what they need switched on and runs
# `adhar up -p <copy>`; the shipped profile is never edited.
.PHONY: e2e-batch-volcano
e2e-batch-volcano: build ## Batch suite + Volcano canary on Kind v1.37 with Volcano (design 0025 A2.1-A2.10). Creates (and destroys) the local 'adhar' Kind cluster.
	@$(E2E_ENGINE); echo "e2e-batch-volcano: container engine = $$engine"; \
	KIND_EXPERIMENTAL_PROVIDER=$$engine ADHAR_E2E_ENGINE=$$engine ADHAR_E2E_BATCH=1 ADHAR_E2E_VOLCANO=1 \
		go test -v -p 1 -timeout 340m --tags=e2e ./tests/e2e/batch/...

# core/volcano's scheduler and controllers, built from the tag the package pins,
# run as their own ServiceAccounts on the shipped RBAC against envtest (no
# cluster): the narrowed ClusterRoles still cover every call, and A2.4/A2.7 in
# miniature. The version is read from the package contract, so it cannot drift.
VOLCANO_VERSION ?= $(shell awk -F'"' '/^appVersion:/{print $$2}' platform/stack/packages/core/volcano/adhar-package.yaml)
VOLCANO_BIN_DIR ?= $(LOCALBIN)/volcano-$(VOLCANO_VERSION)
.PHONY: e2e-volcano-rehearsal
e2e-volcano-rehearsal: setup-envtest ## Volcano (pinned tag) on the shipped RBAC and scheduler config, against envtest.
	@set -e; [ -n "$(VOLCANO_VERSION)" ] || { echo "no appVersion in core/volcano/adhar-package.yaml"; exit 1; }; \
	if [ ! -x "$(VOLCANO_BIN_DIR)/vc-scheduler" ] || [ ! -x "$(VOLCANO_BIN_DIR)/vc-controller-manager" ]; then \
		src=$$(mktemp -d); trap 'rm -rf "$$src"' EXIT; \
		curl -fsSL "https://github.com/volcano-sh/volcano/archive/refs/tags/$(VOLCANO_VERSION).tar.gz" | tar xz -C "$$src"; \
		mkdir -p "$(VOLCANO_BIN_DIR)"; \
		for c in scheduler controller-manager; do (cd "$$src"/volcano-* && CGO_ENABLED=0 go build -o "$(VOLCANO_BIN_DIR)/vc-$$c" ./cmd/$$c); done; \
	fi; \
	assets="$$($(ENVTEST_ASSETS))"; \
	KUBEBUILDER_ASSETS="$$assets" VOLCANO_BIN_DIR="$(VOLCANO_BIN_DIR)" \
		go test ./platform/controllers/adharplatform/ -run 'TestVolcanoComponentsRunOnTheirNarrowedRBAC' -count=1 -v

.PHONY: stack-bundle
stack-bundle: ## Build the gitignored archive of stack directories go:embed cannot carry (template skeletons with a go.mod), so the binary holds the whole stack.
	go generate ./platform/stack/

.PHONY: validate-packages
validate-packages: ## Validate every package marketplace contract (platform/stack/packages/*/*/adhar-package.yaml).
	./hack/validate-packages.sh

.PHONY: policy-test
policy-test: ## Prove every Kyverno policy the stack ships against its policy-tests/ fixtures (kyverno CLI pinned to the platform's admission controller, downloaded into bin/).
	KYVERNO_VERSION=$(KYVERNO_VERSION) LOCALBIN=$(LOCALBIN) ./hack/policy-test.sh

.PHONY: gen-package-contracts
gen-package-contracts: ## Scaffold adhar-package.yaml for packages that do not have one yet (never overwrites).
	./hack/gen-package-contracts.sh

.PHONY: lint
lint: golangci-lint validate-packages ## Run golangci-lint linter and the package-contract validator
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	$(GOLANGCI_LINT) run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	$(GOLANGCI_LINT) config verify

##@ Build

.PHONY: build
build: manifests generate stack-bundle fmt vet build-control-plane preload-images ## Build adhar binary and control-plane package (also warms the image cache for a fast `adhar up`).
	go build $(LD_FLAGS) -o $(OUT_FILE) ./cmd

.PHONY: build-control-plane
build-control-plane: ## Build Crossplane control-plane configuration package
	@echo "› Building Crossplane control-plane package..."
	@# A Crossplane v2 Configuration package contains only the meta (crossplane.yaml),
	@# XRDs and Compositions. ProviderConfigs, Function CRs and Operations are runtime
	@# resources (applied by the controller from configuration/), not package contents.
	@# Output goes to the gitignored platform/controlplane/dist/ — the package is
	@# a versioned release artifact (uploaded by GoReleaser), not a tracked file;
	@# the controller applies the embedded configuration/ tree directly.
	@mkdir -p platform/controlplane/dist
	@rm -f platform/controlplane/dist/adhar-control-plane-*.xpkg
	@if command -v crossplane >/dev/null 2>&1; then \
		mkdir -p platform/controlplane/dist/examples; \
		crossplane xpkg build \
			--package-root=platform/controlplane/configuration \
			--examples-root=platform/controlplane/dist/examples \
			--ignore="providers/*,providers/config/*,providers/cloud/*,functions/*,operations/*,rbac/*" \
			-o platform/controlplane/dist/adhar-control-plane-$(VERSION).xpkg; \
		status=$$?; \
		rm -rf platform/controlplane/dist/examples; \
		[ $$status -eq 0 ] || { echo "✗ control-plane package build failed ($$status)"; exit $$status; }; \
	else \
		echo "  crossplane CLI not found; falling back to tarball bundle"; \
		tar -czf platform/controlplane/dist/adhar-control-plane-$(VERSION).xpkg -C platform/controlplane/configuration .; \
	fi
	@echo "✓ Control-plane package ready: platform/controlplane/dist/adhar-control-plane-$(VERSION).xpkg"

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd

# Cilium critical-path images: the only ones `adhar up` still seeds into a fresh
# Kind node from the host cache (and only while the local registry cache is
# cold). Everything else is pulled through the persistent pull-through caches
# (adhar-registry-cache-* containers, volume adhar-registry-cache) that the
# first `adhar up` populates. Keep in sync with provider.CriticalPathImages
# (platform/providers/kubeadm.go); TestCiliumVersionIsPinnedConsistently checks it.
ADHAR_PRELOAD_IMAGES ?= \
	quay.io/cilium/cilium:v1.20.5 \
	quay.io/cilium/cilium-envoy:v1.39.6-1794557904-dee711ff0e84b106edd0abcdd71961af1b870359 \
	quay.io/cilium/operator-generic:v1.20.5

.PHONY: preload-images
preload-images: ## Pre-pull the Cilium critical-path images into the host cache so a COLD first `adhar up` seeds them into the Kind node (later runs use the local registry cache instead). Runs as part of `make build`; set ADHAR_SKIP_PRELOAD=1 to skip.
	@if [ -n "$(ADHAR_SKIP_PRELOAD)" ]; then \
		echo "preload-images: skipped (ADHAR_SKIP_PRELOAD set)"; \
	elif ! docker info >/dev/null 2>&1; then \
		echo "preload-images: Docker not available — skipping cache warm (adhar up will pull images adhar-controlplane)"; \
	else \
		echo "preload-images: warming host Docker cache ($(words $(ADHAR_PRELOAD_IMAGES)) images, parallel)…"; \
		echo "$(ADHAR_PRELOAD_IMAGES)" | tr ' ' '\n' | grep . | xargs -P 4 -n 1 sh -c 'docker pull "$$1" >/dev/null 2>&1 && echo "  ok  $$1" || echo "  skip $$1"' _; \
		echo "Host cache warmed. 'adhar up' will preload these into the Kind node."; \
	fi

.PHONY: clean-image-cache
clean-image-cache: ## Remove the local Kind image cache (containers + volume); the next `adhar up` pulls from the internet again
	@ENGINE=$$(command -v docker >/dev/null 2>&1 && echo docker || echo podman); \
	for c in $$($$ENGINE ps -aq --filter label=io.adhar.role=registry-cache); do $$ENGINE rm -f $$c >/dev/null; done; \
	$$ENGINE volume rm adhar-registry-cache >/dev/null 2>&1 || true; \
	echo "› image cache removed"

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build \
		--build-arg VERSION=$(VERSION) \
		--build-arg GIT_COMMIT=$(shell git rev-parse --short HEAD) \
		--build-arg BUILD_DATE=$(shell date -u +'%Y-%m-%dT%H:%M:%SZ') \
		-t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	# copy existing Dockerfile and insert --platform=${BUILDPLATFORM} into Dockerfile.cross, and preserve the original Dockerfile
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross
	- $(CONTAINER_TOOL) buildx create --name adhar-builder
	$(CONTAINER_TOOL) buildx use adhar-builder
	- $(CONTAINER_TOOL) buildx build \
		--push \
		--platform=$(PLATFORMS) \
		--build-arg VERSION=$(VERSION) \
		--build-arg GIT_COMMIT=$(shell git rev-parse --short HEAD) \
		--build-arg BUILD_DATE=$(shell date -u +'%Y-%m-%dT%H:%M:%SZ') \
		--tag ${IMG} \
		-f Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm adhar-builder
	rm Dockerfile.cross

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && $(KUSTOMIZE) edit set image adhar=${IMG}
	$(KUSTOMIZE) build config/default > dist/install.yaml

##@ Release Management

.PHONY: release
release: ## Create and push a release tag (e.g. make release v0.2.2); CI (GoReleaser) builds and publishes everything
	@REL="$(RELEASE_VERSION)"; \
	if [ -z "$$REL" ]; then \
		echo "Error: specify the version to release, e.g. 'make release v0.2.2'"; \
		echo "       (latest tag is $$(git describe --tags --abbrev=0 2>/dev/null || echo none))"; \
		exit 1; \
	fi; \
	case "$$REL" in \
		v[0-9]*.[0-9]*.[0-9]*) ;; \
		*) echo "Error: version must look like vX.Y.Z (got '$$REL')"; exit 1;; \
	esac; \
	git fetch --force --tags >/dev/null 2>&1 || true; \
	if git rev-parse "$$REL" >/dev/null 2>&1; then \
		echo "Error: Tag $$REL already exists"; exit 1; \
	fi; \
	NUM="$${REL#v}"; \
	if grep -q "badge/version-" README.md; then \
		$(SED_INPLACE) "s|badge/version-[0-9][0-9A-Za-z.\-]*-blue|badge/version-$$NUM-blue|g" README.md; \
		if git diff --quiet -- README.md; then \
			echo "README version badge already at $$NUM"; \
		else \
			echo "README version badge -> $$NUM"; \
			git add README.md; \
			git commit -m "docs: release $$REL" >/dev/null; \
		fi; \
	else \
		echo "Warning: no version badge found in README.md; skipping the version bump"; \
	fi; \
	git tag -a "$$REL" -m "Release $$REL"; \
	git push origin "$$REL"; \
	git push origin HEAD; \
	echo "Tag $$REL pushed. The release workflow now builds and publishes the release:"; \
	echo "  https://github.com/adhar-io/adhar/actions/workflows/release.yaml"

.PHONY: release-snapshot
# sbom is skipped so a local snapshot does not require syft; signing is skipped
# by GoReleaser itself in snapshot mode (keyless signing needs CI's OIDC token).
release-snapshot: goreleaser ## Build a local snapshot release with GoReleaser (nothing is tagged or published)
	@$(GORELEASER) release --snapshot --clean --skip=docker,sbom
	@echo "Snapshot artifacts are in dist/"

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) apply -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && $(KUSTOMIZE) edit set image adhar=${IMG}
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
HELM ?= $(LOCALBIN)/helm

# GoReleaser
GORELEASER ?= $(LOCALBIN)/goreleaser
GORELEASER_VERSION ?= v2.8.2

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.3
CONTROLLER_TOOLS_VERSION ?= v0.23.0
#ENVTEST_VERSION is the version of controller-runtime release branch to fetch the envtest setup script (i.e. release-0.20)
ENVTEST_VERSION ?= $(shell go list -m -f "{{ .Version }}" sigs.k8s.io/controller-runtime | awk -F'[v.]' '{printf "release-%d.%d", $$2, $$3}')
#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31):
# the minor k8s.io/api targets. Its assets are published days to weeks after a
# Kubernetes release, so ENVTEST_ASSETS (hack/envtest/assets.sh) uses it when
# setup-envtest can fetch it and otherwise the newest published minor below it,
# printing which one it used.
ENVTEST_K8S_VERSION ?= $(shell go list -m -f "{{ .Version }}" k8s.io/api | awk -F'[v.]' '{printf "1.%d", $$3}')
ENVTEST_ASSETS = ./hack/envtest/assets.sh $(ENVTEST) $(LOCALBIN) $(ENVTEST_K8S_VERSION)
GOLANGCI_LINT_VERSION ?= latest
HELM_VERSION ?= v4.3.3
# The kyverno CLI `make policy-test` runs: the version of the admission controller
# the platform deploys (platform/stack/packages/security/kyverno, chart 3.10.0), so
# a fixture proves what the cluster will actually admit. 1.20 runs ONLY the
# policies.kyverno.io (CEL) types: its CLI refuses a legacy ClusterPolicy outright.
KYVERNO_VERSION ?= v1.20.0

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
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION) (or the newest published below it)..."
	@$(ENVTEST_ASSETS) || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: embedded-resources
embedded-resources: kustomize helm
	export PATH=$(LOCALBIN):$$PATH; ./hack/embedded-resources.sh;

.PHONY: clean-control-plane
clean-control-plane: ## Clean control-plane build artifacts
	@rm -rf platform/controlplane/dist
	@echo "✓ Control-plane build artifacts cleaned"

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
# Built with the exact Go toolchain this module targets (from go.mod) so the
# linter's Go language version matches; builds with an older Go refuse to lint
# modules whose go directive is newer than the Go used to build the linter.
MODULE_GO_VERSION = $(shell awk '/^go /{print $$2}' go.mod)
$(GOLANGCI_LINT): $(LOCALBIN)
	@[ -f "$(GOLANGCI_LINT)-$(GOLANGCI_LINT_VERSION)" ] || { \
	set -e; \
	echo "Building golangci-lint $(GOLANGCI_LINT_VERSION) with Go $(MODULE_GO_VERSION)"; \
	rm -f $(GOLANGCI_LINT) || true; \
	GOTOOLCHAIN=go$(MODULE_GO_VERSION) GOBIN=$(LOCALBIN) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION); \
	mv $(GOLANGCI_LINT) $(GOLANGCI_LINT)-$(GOLANGCI_LINT_VERSION); \
	} ;\
	ln -sf $(GOLANGCI_LINT)-$(GOLANGCI_LINT_VERSION) $(GOLANGCI_LINT)

.PHONY: helm
helm: $(HELM) ## Download helm locally if necessary.
$(HELM): $(LOCALBIN)
	$(call go-install-tool,$(HELM),helm.sh/helm/v4/cmd/helm,$(HELM_VERSION))

.PHONY: goreleaser
goreleaser: $(GORELEASER) ## Download goreleaser locally if necessary.
$(GORELEASER): $(LOCALBIN)
	$(call go-install-tool,$(GORELEASER),github.com/goreleaser/goreleaser/v2,$(GORELEASER_VERSION))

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
