# VERSION defines the project version for the bundle.
# Update this value when you upgrade the version of your project.
# To re-generate a bundle for another specific version without changing the standard setup, you can:
# - use the VERSION as arg of the bundle target (e.g make bundle VERSION=0.0.2)
# - use environment variables to overwrite this value (e.g export VERSION=0.0.2)
#
ifeq ($(VERSION),)
LAST_RELEASED_VERSION := $(shell git tag --list "v[0-9]*.[0-9]*.[0-9]*" --sort=-v:refname | head -n1 | cut -c 2-)
ifeq ($(LAST_RELEASED_VERSION),)
LAST_RELEASED_VERSION := 0.0.0
endif
VERSION := $(shell echo $(LAST_RELEASED_VERSION) | awk -F. -v OFS=. '{$$NF+=1; print}')
# Commits since the last release tag. Used as the first pre-release identifier
# so SemVer orders successive fast builds monotonically (per-spec: pure-numeric
# identifiers are compared numerically). Falls back to total HEAD count when
# no tags exist.
COMMIT_COUNT := $(shell git rev-list --count v$(LAST_RELEASED_VERSION)..HEAD 2>/dev/null || git rev-list --count HEAD)
FULL_VERSION := v$(VERSION)-$(COMMIT_COUNT).$(shell git rev-parse --short HEAD)
else
FULL_VERSION := v$(VERSION)
endif

.PHONY: print-full-version
print-full-version: ## Print the computed full version
	@echo $(FULL_VERSION)

# CHANNELS define the bundle channels used in the bundle.
# Add a new line here if you would like to change its default config. (E.g CHANNELS = "candidate,fast,stable")
# To re-generate a bundle for other specific channels without changing the standard setup, you can:
# - use the CHANNELS as arg of the bundle target (e.g make bundle CHANNELS=candidate,fast,stable)
# - use environment variables to overwrite this value (e.g export CHANNELS="candidate,fast,stable")
CHANNELS ?= stable,fast
BUNDLE_CHANNELS := --channels=$(CHANNELS)

# DEFAULT_CHANNEL defines the default channel used in the bundle.
# Add a new line here if you would like to change its default config. (E.g DEFAULT_CHANNEL = "stable")
# To re-generate a bundle for any other default channel without changing the default setup, you can:
# - use the DEFAULT_CHANNEL as arg of the bundle target (e.g make bundle DEFAULT_CHANNEL=stable)
# - use environment variables to overwrite this value (e.g export DEFAULT_CHANNEL="stable")
DEFAULT_CHANNEL ?= stable
BUNDLE_DEFAULT_CHANNEL := --default-channel=$(DEFAULT_CHANNEL)
BUNDLE_METADATA_OPTS ?= $(BUNDLE_CHANNELS) $(BUNDLE_DEFAULT_CHANNEL)

IMAGE_REPO ?= ghcr.io/clickhouse

# IMAGE_TAG_BASE defines the docker.io namespace and part of the image name for remote images.
# This variable is used to construct full image tags for bundle and catalog images.
#
# For example, running 'make bundle-build bundle-push catalog-build catalog-push' will build and push both
# ghcr.io/clickhouse/clickhouse-operator-bundle:$VERSION and ghcr.io/clickhouse/clickhouse-operator-catalog:$VERSION.
IMAGE_TAG_BASE ?= $(IMAGE_REPO)/clickhouse-operator

# BUNDLE_IMG defines the image:tag used for the bundle.
# You can use it as an arg. (E.g make bundle-build BUNDLE_IMG=<some-registry>/<project-name-bundle>:<tag>)
BUNDLE_IMG ?= $(IMAGE_TAG_BASE)-bundle:$(FULL_VERSION)

# BUNDLE_GEN_FLAGS are the flags passed to the operator-sdk generate bundle command
BUNDLE_GEN_FLAGS ?= -q --overwrite --version $(VERSION) $(BUNDLE_METADATA_OPTS)

# USE_IMAGE_DIGESTS defines if images are resolved via tags or digests
# You can enable this value if you would like to use SHA Based Digests
# To enable set flag to true
USE_IMAGE_DIGESTS ?= false
ifeq ($(USE_IMAGE_DIGESTS), true)
	BUNDLE_GEN_FLAGS += --use-image-digests
endif

# Set the Operator SDK version to use. By default, what is installed on the system is used.
# This is useful for CI or a project to utilize a specific version of the operator-sdk toolkit.
OPERATOR_SDK_VERSION ?= v1.42.3
OPERATOR_MANAGER_VERSION ?= v1.74.0
# Image URL to use all building/pushing image targets
IMG ?= ${IMAGE_TAG_BASE}:${FULL_VERSION}
# ENVTEST_K8S_VERSION refers to the version of kubebuilder assets to be downloaded by envtest binary.
ENVTEST_K8S_VERSION ?= 1.37.0

# HELM_IMG defines the image used for the helm chart oci-based repo.
HELM_IMG ?= $(IMAGE_REPO)/clickhouse-operator-helm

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

STRIP_CRD_DESCRIPTIONS ?= $(LOCALBIN)/strip-crd-descriptions

# Embedded Kubernetes types carry the full upstream docs, which dominate the CRD size.
# Strip descriptions below these fields; the fields' own and all operator-defined descriptions are kept.
# v1alpha1 templates are operator-defined structs, so only their corev1-typed fields are stripped.
STRIP_CRD_V1ALPHA1_PATHS := \
	-path v1alpha1:spec.podTemplate.topologySpreadConstraints \
	-path v1alpha1:spec.podTemplate.imagePullSecrets \
	-path v1alpha1:spec.podTemplate.affinity \
	-path v1alpha1:spec.podTemplate.tolerations \
	-path v1alpha1:spec.podTemplate.volumes \
	-path v1alpha1:spec.podTemplate.securityContext \
	-path v1alpha1:spec.podTemplate.initContainers \
	-path v1alpha1:spec.containerTemplate.resources \
	-path v1alpha1:spec.containerTemplate.volumeMounts \
	-path v1alpha1:spec.containerTemplate.env \
	-path v1alpha1:spec.containerTemplate.securityContext \
	-path v1alpha1:spec.containerTemplate.livenessProbe \
	-path v1alpha1:spec.containerTemplate.readinessProbe \
	-path v1alpha1:spec.containerTemplate.startupProbe \
	-path v1alpha1:spec.containerTemplate.lifecycle \
	-path v1alpha1:spec.versionProbeTemplate.spec.template.spec.tolerations \
	-path v1alpha1:spec.versionProbeTemplate.spec.template.spec.securityContext \
	-path v1alpha1:spec.versionProbeTemplate.spec.template.spec.containers.resources \
	-path v1alpha1:spec.versionProbeTemplate.spec.template.spec.containers.securityContext \
	-path v1alpha1:spec.dataVolumeClaimSpec

define strip-crd-descriptions
$(STRIP_CRD_DESCRIPTIONS) -crd config/crd/bases/clickhouse.com_clickhouseclusters.yaml \
	$(STRIP_CRD_V1ALPHA1_PATHS) \
	-path v1alpha1:spec.additionalVolumeClaimTemplates.spec \
	-path v1alpha2:spec.podTemplates.spec \
	-path v1alpha2:spec.dataVolumeClaimTemplates.spec \
	-path v1alpha2:spec.additionalVolumeClaimTemplateSets.templates.spec \
	-path v1alpha2:spec.podDisruptionBudget.spec
$(STRIP_CRD_DESCRIPTIONS) -crd config/crd/bases/clickhouse.com_keeperclusters.yaml \
	$(STRIP_CRD_V1ALPHA1_PATHS) \
	-path v1alpha2:spec.podTemplate.spec \
	-path v1alpha2:spec.dataVolumeClaimTemplate.spec \
	-path v1alpha2:spec.podDisruptionBudget.spec
endef

.PHONY: strip-crd-descriptions-bin
strip-crd-descriptions-bin: $(LOCALBIN) ## Build the CRD description stripping tool.
	go build -o $(STRIP_CRD_DESCRIPTIONS) ./tools/strip-crd-descriptions

.PHONY: manifests
manifests: controller-gen strip-crd-descriptions-bin ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases
	$(strip-crd-descriptions)

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test $$(go list ./... | grep -v /e2e | grep -v /deploy | grep -v /openshift) \
	--ginkgo.v

.PHONY: test-ci
test-ci: manifests generate fmt vet envtest ## Run tests in CI env.
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test $$(go list ./... | grep -v /e2e | grep -v /deploy | grep -v /openshift) \
	-v -count=1 -race -coverprofile cover.out --ginkgo.v --ginkgo.junit-report=report/junit-report.xml

fuzz-keeper: generate # Run keeper spec fuzz tests
	go test -run=^$$ -fuzz=FuzzClusterSpec -fuzztime 60s ./internal/controller/keeper

fuzz-clickhouse: generate # Run clickhouse spec fuzz tests
	go test -run=^$$ -fuzz=FuzzClusterSpec -fuzztime 60s ./internal/controller/clickhouse

fuzz: fuzz-keeper fuzz-clickhouse ## Run all fuzz tests

# Number of parallel Ginkgo processes for the e2e suite. Each process runs its own operator
# manager and spins up its own ClickHouse clusters in the shared Kind node, so keep this within
# the runner's memory budget (~4 on an 8-CPU/16G runner). Override with E2E_PROCS=N.
E2E_PROCS ?= 4

# Utilize Kind or modify the e2e tests to load the image locally, enabling compatibility with other vendors.
.PHONY: test-e2e  # Run the e2e tests against a Kind k8s instance that is spun up.
test-e2e: ginkgo ## Run all e2e tests in parallel. Honors E2E_SHARD (index/total) and E2E_PROCS.
	mkdir -p test/e2e/report
	$(GINKGO) --procs=$(E2E_PROCS) -race --timeout=30m -v \
		--junit-report=test/e2e/report/junit-report.xml --json-report=test/e2e/report/ginkgo-report.json \
		./test/e2e/

.PHONY: test-keeper-e2e  # Run the e2e tests against a Kind k8s instance that is spun up.
test-keeper-e2e: ## Run keeper e2e tests.
	go test ./test/e2e/ -race --ginkgo.label-filter keeper -test.timeout 30m -v --ginkgo.v --ginkgo.junit-report=report/junit-report.xml

.PHONY: test-clickhouse-e2e  # Run the e2e tests against a Kind k8s instance that is spun up.
test-clickhouse-e2e: ## Run clickhouse e2e tests.
	go test ./test/e2e/ -race --ginkgo.label-filter clickhouse -test.timeout 30m -v --ginkgo.v --ginkgo.junit-report=report/junit-report.xml

.PHONY: test-compat-e2e  # Run compatibility smoke tests across ClickHouse versions.
test-compat-e2e: ## Run compatibility e2e tests (requires CLICKHOUSE_VERSION env var).
	go test ./test/deploy/ -test.timeout 30m -v --ginkgo.v --ginkgo.label-filter='!olm && !upgrade' --ginkgo.junit-report=report/junit-report.xml

.PHONY: test-compat-e2e-olm  # Run OLM deployment smoke test.
test-compat-e2e-olm: ## Run OLM deployment e2e test on a dedicated cluster.
	go test ./test/deploy/ -test.timeout 30m -v --ginkgo.v --ginkgo.label-filter=olm --ginkgo.junit-report=report/junit-report.xml

.PHONY: test-compat-e2e-olm-openshift  # Run OLM deployment smoke test on OpenShift.
test-compat-e2e-olm-openshift: ## Run OLM deployment e2e against an OpenShift cluster.
	go test ./test/openshift/ -test.timeout 30m -v --ginkgo.v --ginkgo.junit-report=report/junit-report.xml

.PHONY: test-compat-e2e-manifest  # Run compatibility smoke tests (manifests deployment only).
test-compat-e2e-manifest: ## Run compatibility e2e tests using manifests deployment only (requires CLICKHOUSE_VERSION env var).
	go test ./test/deploy/ -test.timeout 30m -v --ginkgo.v --ginkgo.label-filter=manifest --ginkgo.junit-report=report/junit-report.xml

.PHONY: test-compat-e2e-upgrade  # Run operator upgrade e2e (latest release -> local build).
test-compat-e2e-upgrade: ## Run operator upgrade e2e test: deploy on the latest release, then upgrade to the local build.
	go test ./test/deploy/ -test.timeout 30m -v --ginkgo.v --ginkgo.label-filter=upgrade --ginkgo.junit-report=report/junit-report.xml

.PHONY: lint
lint: golangci-lint codespell actionlint shellcheck ## Run golangci-lint linter, codespell, and actionlint
	$(GOLANGCI_LINT) config verify
	$(GOLANGCI_LINT) run
	$(CODESPELL) --config ci/.codespellrc
	$(ACTIONLINT) -config-file ci/actionlint.yaml -shellcheck $(SHELLCHECK)

.PHONY: golangci-fmt
golangci-fmt: golangci-lint ## Run golangci-lint fmt
	$(GOLANGCI_LINT) fmt

.PHONY: lint-actions
lint-actions: actionlint shellcheck ## Lint GitHub Actions workflow files
	$(ACTIONLINT) -config-file ci/actionlint.yaml -shellcheck $(SHELLCHECK)

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	$(GOLANGCI_LINT) run --fix

##@ Helm Chart

.PHONY: generate-helmchart
generate-helmchart: kubebuilder kustomize ## Generate helm charts
	$(KUSTOMIZE) build config/helm -o dist/install-helm.yaml
	$(KUBEBUILDER) edit --plugins=helm/v2-alpha --manifests dist/install-helm.yaml
	rm .github/workflows/test-chart.yml dist/install-helm.yaml

.PHONY: generate-helmchart-ci
generate-helmchart-ci: generate-helmchart generate-cluster-chart ## Generate helm charts and reset some files that will always generate diff
	git checkout dist/chart/templates/cert-manager/
	git checkout dist/chart/templates/manager/

.PHONY: build-helmchart-dependencies
build-helmchart-dependencies: ## Build helm chart dependencies
	helm dependency build dist/chart

.PHONY: package-helmchart
package-helmchart: build-helmchart-dependencies ## Package helm chart. It will be saved as clickhouse-operator-helm-$(VERSION).tgz
	helm package --version ${VERSION} --app-version v${VERSION} dist/chart

.PHONY: push-helmchart
push-helmchart: package-helmchart ## Push helm image. It will be pushed to the ${IMAGE_REPO}/(helmchart name, same as in Chart.yaml)
	helm push clickhouse-operator-helm-${VERSION}.tgz oci://$(IMAGE_REPO)

##@ Cluster Helm Chart

CLUSTER_CHART_DIR := dist/chart-cluster
GEN_CLUSTER_CHART ?= $(LOCALBIN)/gen-cluster-chart

.PHONY: gen-cluster-chart-bin
gen-cluster-chart-bin: $(LOCALBIN) ## Build the cluster-chart generator binary.
	go build -o $(GEN_CLUSTER_CHART) ./tools/gen-cluster-chart

.PHONY: generate-cluster-chart
generate-cluster-chart: manifests gen-cluster-chart-bin ## Generate cluster chart values.yaml from CRDs.
	$(GEN_CLUSTER_CHART) \
	    -clickhouse-crd config/crd/bases/clickhouse.com_clickhouseclusters.yaml \
	    -keeper-crd config/crd/bases/clickhouse.com_keeperclusters.yaml \
	    -out $(CLUSTER_CHART_DIR)

.PHONY: package-cluster-chart
package-cluster-chart: ## Package cluster chart. It will be saved as clickhouse-cluster-helm-$(VERSION).tgz
	helm package --version ${VERSION} $(CLUSTER_CHART_DIR)

.PHONY: push-cluster-chart
push-cluster-chart: package-cluster-chart ## Push cluster chart. It will be pushed to ${IMAGE_REPO}/clickhouse-cluster-helm
	helm push clickhouse-cluster-helm-${VERSION}.tgz oci://$(IMAGE_REPO)

.PHONY: lint-cluster-chart
lint-cluster-chart: ## Lint + dry-render cluster chart.
	helm lint $(CLUSTER_CHART_DIR)
	helm template test $(CLUSTER_CHART_DIR) > /dev/null

##@ Build

GIT_COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null || echo "unknown")
BUILD_TIME ?= $(shell date "+%FT%T")
VERSION_PKG = github.com/ClickHouse/clickhouse-operator/internal/version
GO_LDFLAGS = -ldflags "-X $(VERSION_PKG).Version=$(FULL_VERSION) -X $(VERSION_PKG).GitCommitHash=$(GIT_COMMIT) -X $(VERSION_PKG).BuildTime=$(BUILD_TIME)"

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build $(GO_LDFLAGS) -o bin/clickhouse-manager cmd/main.go

.PHONY: build-linux-manager
build-linux-manager:
	CGO_ENABLED=0 GOOS=linux GOARCH=${ARCH} GO111MODULE=on go build -gcflags="all=-N -l" $(GO_LDFLAGS) -o bin/manager_linux cmd/main.go

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build \
		--build-arg VERSION=$(FULL_VERSION) \
		--build-arg GIT_COMMIT=$(GIT_COMMIT) \
		--build-arg BUILD_TIME=$(BUILD_TIME) \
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
	- $(CONTAINER_TOOL) buildx create --name clickhouse-operator-builder
	$(CONTAINER_TOOL) buildx use clickhouse-operator-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) \
		--build-arg VERSION=$(FULL_VERSION) \
		--build-arg GIT_COMMIT=$(GIT_COMMIT) \
		--build-arg BUILD_TIME=$(BUILD_TIME) \
		--tag ${IMG} -f Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm clickhouse-operator-builder
	rm Dockerfile.cross

docker-buildx-latest: docker-buildx ## Build and push docker image and tag it as latest
	$(CONTAINER_TOOL) buildx imagetools create -t $(IMAGE_TAG_BASE):latest $(IMG)

PLATFORMS_SPLITTED = $(shell echo $(PLATFORMS) | tr "," " ")
.PHONY: docker-save
docker-save: ## Save docker images as a tgz archives.
	for PLATFORM in $(PLATFORMS_SPLITTED); do\
		$(CONTAINER_TOOL) pull --platform=$$PLATFORM $(IMG);\
		$(CONTAINER_TOOL) image save --platform=$$PLATFORM $(IMG) | gzip > clickhouse-operator_$(VERSION)_$$(echo $$PLATFORM | tr "/" "_").tar.gz;\
	done

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/default > dist/install.yaml

.PHONY: build-installer-stripped
build-installer-stripped: controller-gen strip-crd-descriptions-bin kustomize ## Generate a consolidated installer with description-stripped CRDs (for client-side kubectl apply).
	mkdir -p dist
	$(CONTROLLER_GEN) crd:maxDescLen=0 paths="./..." output:crd:artifacts:config=config/crd/bases
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/default > dist/install-stripped-crds.yaml
	$(CONTROLLER_GEN) crd paths="./..." output:crd:artifacts:config=config/crd/bases
	$(strip-crd-descriptions)

.PHONY: build-crds
build-crds: manifests kustomize ## Generate standalone CRD manifests.
	mkdir -p dist
	$(KUSTOMIZE) build config/crd > dist/crds.yaml

.PHONY: build-crds-stripped
build-crds-stripped: controller-gen strip-crd-descriptions-bin kustomize ## Generate standalone CRD manifests with descriptions stripped (for client-side kubectl apply).
	mkdir -p dist
	$(CONTROLLER_GEN) crd:maxDescLen=0 paths="./..." output:crd:artifacts:config=config/crd/bases
	$(KUSTOMIZE) build config/crd > dist/crds-stripped.yaml
	$(CONTROLLER_GEN) crd paths="./..." output:crd:artifacts:config=config/crd/bases
	$(strip-crd-descriptions)

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) apply --server-side --force-conflicts -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/default | $(KUBECTL) apply --server-side --force-conflicts -f -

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
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
GINKGO ?= $(LOCALBIN)/ginkgo
KUBEBUILDER ?= $(LOCALBIN)/kubebuilder
CODESPELL ?= $(LOCALBIN)/codespell
CRD_SCHEMA_CHECKER ?= $(LOCALBIN)/crd-schema-checker
CRD_REF_DOCS ?= $(LOCALBIN)/crd-ref-docs
ACTIONLINT ?= $(LOCALBIN)/actionlint
SHELLCHECK ?= $(LOCALBIN)/shellcheck

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.3
CONTROLLER_TOOLS_VERSION ?= v0.23.0
ENVTEST_VERSION ?= release-0.25
GOLANGCI_LINT_VERSION ?= v2.15.0
GINKGO_VERSION ?= v2.36.0
KUBEBUILDER_VERSION ?= v4.16.0
CODESPELL_VERSION ?= 2.4.3
CRD_SCHEMA_CHECKER_VERSION ?= latest
CRD_REF_DOCS_VERSION ?= v0.3.0
ACTIONLINT_VERSION ?= v1.7.12
SHELLCHECK_VERSION ?= v0.11.0

.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

.PHONY: ginkgo
ginkgo: $(GINKGO) ## Download ginkgo locally if necessary.
$(GINKGO): $(LOCALBIN)
	$(call go-install-tool,$(GINKGO),github.com/onsi/ginkgo/v2/ginkgo,$(GINKGO_VERSION))

.PHONY: kubebuilder
kubebuilder: $(KUBEBUILDER) ## Download kubebuilder locally if necessary.
$(KUBEBUILDER): $(LOCALBIN)
	@test -f $(KUBEBUILDER)-$(KUBEBUILDER_VERSION) || { \
		echo "Downloading kubebuilder $(KUBEBUILDER_VERSION)" ;\
		rm -f $(KUBEBUILDER) || true ;\
		curl -L -o $(KUBEBUILDER)-$(KUBEBUILDER_VERSION) "https://github.com/kubernetes-sigs/kubebuilder/releases/download/$(KUBEBUILDER_VERSION)/kubebuilder_$(shell go env GOOS)_$(shell go env GOARCH)" ;\
		chmod +x $(KUBEBUILDER)-$(KUBEBUILDER_VERSION) ;\
	}
	@ln -sf $(KUBEBUILDER)-$(KUBEBUILDER_VERSION) $(KUBEBUILDER)

.PHONY: codespell
codespell: $(CODESPELL) ## Install codespell locally if necessary.
$(CODESPELL): $(LOCALBIN)
	@test -f $(CODESPELL)-$(CODESPELL_VERSION) || { \
		echo "Installing codespell $(CODESPELL_VERSION)" ;\
		rm -f $(CODESPELL) || true ;\
		python3 -m pip install --target=$(LOCALBIN)/codespell-deps-$(CODESPELL_VERSION) codespell==$(CODESPELL_VERSION) ;\
		echo '#!/bin/bash' > $(CODESPELL)-$(CODESPELL_VERSION) ;\
		echo 'DIR="$$(cd "$$(dirname "$$0")" && pwd)"' >> $(CODESPELL)-$(CODESPELL_VERSION) ;\
		echo 'PYTHONPATH="$$DIR/codespell-deps-$(CODESPELL_VERSION)" "$$DIR/codespell-deps-$(CODESPELL_VERSION)/bin/codespell" "$$@"' >> $(CODESPELL)-$(CODESPELL_VERSION) ;\
		chmod +x $(CODESPELL)-$(CODESPELL_VERSION) ;\
	}
	@ln -sf $(CODESPELL)-$(CODESPELL_VERSION) $(CODESPELL)

.PHONY: crd-schema-checker
crd-schema-checker: $(CRD_SCHEMA_CHECKER) ## Download crd-schema-checker locally if necessary.
$(CRD_SCHEMA_CHECKER): $(LOCALBIN)
	$(call go-install-tool,$(CRD_SCHEMA_CHECKER),github.com/openshift/crd-schema-checker/cmd/crd-schema-checker,$(CRD_SCHEMA_CHECKER_VERSION))

.PHONY: actionlint
actionlint: $(ACTIONLINT) ## Download actionlint locally if necessary.
$(ACTIONLINT): $(LOCALBIN)
	$(call go-install-tool,$(ACTIONLINT),github.com/rhysd/actionlint/cmd/actionlint,$(ACTIONLINT_VERSION))

.PHONY: shellcheck
shellcheck: $(SHELLCHECK) ## Download shellcheck locally if necessary.
$(SHELLCHECK): $(LOCALBIN)
	@test -f $(SHELLCHECK)-$(SHELLCHECK_VERSION) || { \
		set -e ;\
		echo "Downloading shellcheck $(SHELLCHECK_VERSION)" ;\
		ARCH=$$(go env GOARCH | sed -e 's/amd64/x86_64/' -e 's/arm64/aarch64/') ;\
		curl -sSfL "https://github.com/koalaman/shellcheck/releases/download/$(SHELLCHECK_VERSION)/shellcheck-$(SHELLCHECK_VERSION).$(shell go env GOOS).$${ARCH}.tar.gz" \
			| tar -xzO shellcheck-$(SHELLCHECK_VERSION)/shellcheck > $(SHELLCHECK)-$(SHELLCHECK_VERSION).tmp ;\
		chmod +x $(SHELLCHECK)-$(SHELLCHECK_VERSION).tmp ;\
		mv $(SHELLCHECK)-$(SHELLCHECK_VERSION).tmp $(SHELLCHECK)-$(SHELLCHECK_VERSION) ;\
	}
	@ln -sf $(SHELLCHECK)-$(SHELLCHECK_VERSION) $(SHELLCHECK)

CRD_BASE_REF ?= origin/main
# Violations from embedded Kubernetes core types (securityContext bools, resource maps, etc.)
# that are structural to the k8s API, not operator design choices. These are automatically
# suppressed by ratcheting for existing fields, but appear when adding new fields that embed core types.
CRD_COMPAT_EMBEDDED_TYPE_RE := (securityContext|windowsOptions)\.|metadata\.(labels|annotations) |resources\.(limits|requests) |selector\.matchLabels|nodeSelector
# v1alpha2 embeds full corev1 PodSpecs (bools/maps defined upstream) and uses the standard labels/annotations maps.
# The logger bools are carried over unchanged from v1alpha1.
CRD_COMPAT_EMBEDDED_TYPE_RE := $(CRD_COMPAT_EMBEDDED_TYPE_RE)|version/v1alpha2 field/\^\.spec\.(podTemplates\[\*\]\.spec|podTemplate\.spec|versionProbeTemplate\.spec\.template\.spec)\.|version/v1alpha2 field/\^\.spec\.(labels|annotations) |version/v1alpha2 field/\^\.spec\.settings\.logger\.(logToFile|jsonLogs) 
# Budget below etcd's ~1MiB per-object cap so CRD growth fails CI before installs break.
CRD_MAX_BYTES ?= 800000
.PHONY: check-crd-size
check-crd-size: ## Fail if any CRD manifest exceeds $(CRD_MAX_BYTES) bytes.
	@FAILED=0; \
	for crd in config/crd/bases/*.yaml; do \
		SIZE=$$(wc -c < "$$crd"); \
		if [ "$$SIZE" -gt $(CRD_MAX_BYTES) ]; then \
			echo "$$crd is $$SIZE bytes, exceeds budget of $(CRD_MAX_BYTES) (etcd object cap is ~1MiB)"; \
			FAILED=1; \
		fi; \
	done; \
	exit $$FAILED
.PHONY: check-crd-compat
check-crd-compat: crd-schema-checker check-crd-size ## Check CRD backward compatibility against $(CRD_BASE_REF).
	@FAILED=0; \
	for crd in config/crd/bases/*.yaml; do \
		echo "Checking $$crd against $(CRD_BASE_REF)..."; \
		BASELINE=$$(mktemp); \
		if ! git show $(CRD_BASE_REF):$$crd > "$$BASELINE" 2>/dev/null; then \
			echo "  No baseline found at $(CRD_BASE_REF):$$crd — skipping (new CRD)"; \
			rm -f "$$BASELINE"; \
			continue; \
		fi; \
		ERRORS=$$($(CRD_SCHEMA_CHECKER) check-manifests \
			--existing-crd-filename="$$BASELINE" --new-crd-filename="$$crd" 2>&1 \
			| grep -v -E '^info: ' \
			| grep -v -E '$(CRD_COMPAT_EMBEDDED_TYPE_RE)' || true); \
		if [ -n "$$ERRORS" ]; then \
			echo "$$ERRORS"; \
			FAILED=1; \
		fi; \
		rm -f "$$BASELINE"; \
	done; \
	exit $$FAILED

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

.PHONY: operator-sdk
OPERATOR_SDK ?= $(LOCALBIN)/operator-sdk
operator-sdk: ## Download operator-sdk locally if necessary.
ifeq (,$(wildcard $(OPERATOR_SDK)-$(OPERATOR_SDK_VERSION)))
ifeq (, $(shell which operator-sdk 2>/dev/null))
	@{ \
	set -e ;\
	mkdir -p $(dir $(OPERATOR_SDK)) ;\
	rm -f $(OPERATOR_SDK) || true ;\
	OS=$(shell go env GOOS) && ARCH=$(shell go env GOARCH) && \
	curl -sSLo $(OPERATOR_SDK)-$(OPERATOR_SDK_VERSION) https://github.com/operator-framework/operator-sdk/releases/download/$(OPERATOR_SDK_VERSION)/operator-sdk_$${OS}_$${ARCH} ;\
	chmod +x $(OPERATOR_SDK)-$(OPERATOR_SDK_VERSION) ;\
	ln -sf $(OPERATOR_SDK)-$(OPERATOR_SDK_VERSION) $(OPERATOR_SDK) ;\
	}
else
OPERATOR_SDK = $(shell which operator-sdk)
endif
else
	@ln -sf $(OPERATOR_SDK)-$(OPERATOR_SDK_VERSION) $(OPERATOR_SDK)
endif

operator-sdk-path: operator-sdk
	@echo $(OPERATOR_SDK)

.PHONY: bundle
bundle: manifests kustomize operator-sdk ## Generate bundle manifests and metadata, then validate generated files.
	$(OPERATOR_SDK) generate kustomize manifests -q
	cd config/manager && $(KUSTOMIZE) edit set image controller=$(IMG)
	$(KUSTOMIZE) build config/manifests | $(OPERATOR_SDK) generate bundle $(BUNDLE_GEN_FLAGS)
	$(OPERATOR_SDK) bundle validate ./bundle

.PHONY: bundle-build
bundle-build: ## Build the bundle image.
	docker build -f bundle.Dockerfile -t $(BUNDLE_IMG) .

.PHONY: bundle-push
bundle-push: ## Push the bundle image.
	$(MAKE) docker-push IMG=$(BUNDLE_IMG)

.PHONY: bundle-buildx
bundle-buildx: ## Build and push bundle docker image for cross-platform support
	# copy existing Dockerfile and insert --platform=${BUILDPLATFORM} into Dockerfile.cross, and preserve the original Dockerfile
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' bundle.Dockerfile > bundle.Dockerfile.cross
	- $(CONTAINER_TOOL) buildx create --name clickhouse-operator-bundle-builder
	$(CONTAINER_TOOL) buildx use clickhouse-operator-bundle-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${BUNDLE_IMG} -f bundle.Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm clickhouse-operator-bundle-builder
	rm bundle.Dockerfile.cross

.PHONY: scorecard
scorecard: operator-sdk
	$(OPERATOR_SDK) scorecard bundle --wait-time=2m

.PHONY: opm
OPM = $(LOCALBIN)/opm
opm: ## Download opm locally if necessary.
ifeq (,$(wildcard $(OPM)-$(OPERATOR_MANAGER_VERSION)))
ifeq (,$(shell which opm 2>/dev/null))
	@{ \
	set -e ;\
	mkdir -p $(dir $(OPM)) ;\
	rm -f $(OPM) || true ;\
	OS=$(shell go env GOOS) && ARCH=$(shell go env GOARCH) && \
	curl -sSLo $(OPM)-$(OPERATOR_MANAGER_VERSION) https://github.com/operator-framework/operator-registry/releases/download/${OPERATOR_MANAGER_VERSION}/$${OS}-$${ARCH}-opm ;\
	chmod +x $(OPM)-$(OPERATOR_MANAGER_VERSION) ;\
	ln -sf $(OPM)-$(OPERATOR_MANAGER_VERSION) $(OPM) ;\
	}
else
OPM = $(shell which opm)
endif
else
	@ln -sf $(OPM)-$(OPERATOR_MANAGER_VERSION) $(OPM)
endif

# The image tag given to the resulting catalog image (e.g. make catalog-build CATALOG_IMG=example.com/operator-catalog:v0.2.0).
CATALOG_IMG ?= $(IMAGE_TAG_BASE)-catalog:$(FULL_VERSION)

# Set CATALOG_BASE_IMG to an existing catalog image tag to add $BUNDLE_IMGS to that image.
ifneq ($(origin CATALOG_BASE_IMG), undefined)
FROM_INDEX_OPT := --from-index $(CATALOG_BASE_IMG)
endif

.PHONY: catalog-dockerfile
catalog-dockerfile: opm ## Generate catalog Dockerfile
	rm -f catalog.Dockerfile && $(OPM) generate dockerfile catalog

.PHONY: catalog-template
catalog-template: # Generate catalog template with all bundles from registry
	./ci/generate-catalog-template.sh $(IMAGE_TAG_BASE)-bundle

.PHONY: catalog-render
catalog-render: opm catalog-template ## Generate FBC catalog from template
	CONTAINERS_REGISTRIES_CONF=/dev/null $(OPM) alpha render-template catalog/clickhouse-operator-template.yaml > catalog/catalog.yaml
	$(OPM) validate catalog

.PHONY: catalog-build
catalog-build: catalog-render catalog-dockerfile ## Build a catalog image using FBC
	$(CONTAINER_TOOL) build -f catalog.Dockerfile -t $(CATALOG_IMG) .

.PHONY: catalog-buildx
catalog-buildx: catalog-render catalog-dockerfile ## Build and push catalog image for cross-platform support
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' catalog.Dockerfile > catalog.Dockerfile.cross
	- $(CONTAINER_TOOL) buildx create --name clickhouse-operator-catalog-builder
	$(CONTAINER_TOOL) buildx use clickhouse-operator-catalog-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag $(CATALOG_IMG) -f catalog.Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm clickhouse-operator-catalog-builder
	rm -f catalog.Dockerfile.cross

.PHONY: catalog-push-latest
catalog-push-latest:
	$(CONTAINER_TOOL) buildx imagetools create -t $(IMAGE_TAG_BASE)-catalog:latest $(CATALOG_IMG)

# Push the catalog image.
.PHONY: catalog-push
catalog-push: ## Push a catalog image.
	$(MAKE) docker-push IMG=$(CATALOG_IMG)

##@ Documentation

.PHONY: crd-ref-docs
crd-ref-docs: $(CRD_REF_DOCS) ## Download crd-ref-docs locally if necessary.
$(CRD_REF_DOCS): $(LOCALBIN)
	$(call go-install-tool,$(CRD_REF_DOCS),github.com/elastic/crd-ref-docs,$(CRD_REF_DOCS_VERSION))

.PHONY: docs-generate-api-ref
docs-generate-api-ref: crd-ref-docs ## Generate API reference documentation from CRD types.
	$(CRD_REF_DOCS) \
		--source-path=api/v1alpha1 \
		--config=docs/templates/.crd-ref-docs.yaml \
		--templates-dir=docs/templates \
		--renderer=markdown \
		--output-path=docs/reference/api-reference.mdx \
		--max-depth=10

.PHONY: docs-lint-vale
docs-lint-vale: ## Run Vale linter on documentation
	@command -v vale >/dev/null 2>&1 || { echo "Vale is required but not installed. https://vale.sh/docs/install"; exit 1; }
	vale --config='.vale.ini' *.md docs

.PHONY: docs-link-check
docs-link-check: ## Run linkspector on documentation
	@command -v linkspector >/dev/null 2>&1 || { echo "linkspector is required but not installed. npm install -g @umbrelladocs/linkspector"; exit 1; }
	linkspector check

.PHONY: docs-lint
docs-lint: docs-lint-vale docs-link-check ## Run all documentation linters
