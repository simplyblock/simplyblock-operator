# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Image URL to use all building/pushing image targets
VERSION ?= 0.1.0
IMG_BASE ?= quay.io/simplyblock-io/simplyblock-operator
IMG_TAG  ?= $(VERSION)
IMG      ?= $(IMG_BASE):$(IMG_TAG)
ECR_IMG_BASE ?= public.ecr.aws/simply-block/simplyblock-operator
ECR_IMG      ?= $(ECR_IMG_BASE):$(IMG_TAG)

# simplyblock-rebalancer image (built from Dockerfile.simplyblock-rebalancer)
REBALANCER_IMG_BASE     ?= quay.io/simplyblock-io/simplyblock-rebalancer
REBALANCER_IMG          ?= $(REBALANCER_IMG_BASE):$(IMG_TAG)
ECR_REBALANCER_IMG_BASE ?= public.ecr.aws/simply-block/simplyblock-rebalancer
ECR_REBALANCER_IMG      ?= $(ECR_REBALANCER_IMG_BASE):$(IMG_TAG)
BUNDLE_IMG ?= quay.io/simplyblock-io/simplyblock-operator-bundle:$(VERSION)
OPENSHIFT_VERSION ?= v4.19

# Related images deployed by the operator (used in relatedImages for airgap support).
# The simplyblock and ultra tags follow the operator's: no "v", and a hotfix dash
# as a dot (v26.3.2-1 is 26.3.2.1), as helm-charts/scripts/stamp-release-version.sh maps them.
RELEASE_IMAGE_TAG  := $(shell printf '%s' '$(IMG_TAG)' | sed -E 's/^v//; s/-([0-9]+)$$/.\1/')
CLUSTER_IMAGE_BASE ?= quay.io/simplyblock-io/simplyblock
CLUSTER_IMAGE_TAG  ?= $(RELEASE_IMAGE_TAG)
SPDK_IMAGE_BASE    ?= quay.io/simplyblock-io/ultra
SPDK_IMAGE_TAG     ?= $(RELEASE_IMAGE_TAG)
NUMA_PLUGIN_IMAGE_BASE ?= quay.io/simplyblock-io/numa-resource-plugin
NUMA_PLUGIN_IMAGE_TAG  ?= v1.0.0

# OLM offers a bundle as the update of every installed release in its
# olm.skipRange, and of no other: no published bundle names the one it replaces.
# The range starts at the oldest release the release upgrade accepts, the
# MinimumSource of the newest module in internal/upgrade/releases, which
# TestTheBundleSkipRangeStartsAtTheOldestReleaseTheUpgradeAccepts holds this to.
OLM_SKIP_RANGE_FROM ?= 26.4.0-beta6
OLM_SKIP_RANGE      ?= >=$(OLM_SKIP_RANGE_FROM) <$(VERSION)

YQ_CSV_EXPR = .metadata.annotations.containerImage = strenv(OPERATOR_IMG) \
  | .spec.relatedImages = [{"name": "simplyblock-operator", "image": strenv(OPERATOR_IMG)}, \
    {"name": "simplyblock", "image": strenv(CLUSTER_IMG)}, \
    {"name": "ultra-spdk", "image": strenv(SPDK_IMG)}, \
    {"name": "simplyblock-rebalancer", "image": strenv(REBALANCER_IMG)}, \
    {"name": "csi-provisioner", "image": "registry.redhat.io/openshift4/ose-csi-external-provisioner-rhel9@sha256:a98c005d267bad6283399c087e8ef763cb1475f100f0dd95af1bacfc506eacb4"}, \
    {"name": "csi-attacher", "image": "registry.redhat.io/openshift4/ose-csi-external-attacher-rhel9@sha256:15249e46272479dccdc009bf785213b318da14d279dbb968b0468da0bb2935e8"}, \
    {"name": "csi-resizer", "image": "registry.redhat.io/openshift4/ose-csi-external-resizer-rhel9@sha256:13d557b88ef9feb803f3b79bf8a4ad37b1038564e4aa2700ffe360de9584d94c"}, \
    {"name": "csi-node-driver-registrar", "image": "registry.redhat.io/openshift4/ose-csi-node-driver-registrar-rhel9@sha256:f94e2e21bb13248391e902e543e9a6fdb637070128ec9c68a0e06da43b5a3bf6"}] \
  | .spec.install.spec.deployments[0].spec.template.spec.containers[0].image = strenv(OPERATOR_IMG) \
  | (.spec.install.spec.deployments[0].spec.template.spec.containers[0].env[] | select(.name == "SB_NODEPROBE_IMAGE")).value = strenv(OPERATOR_IMG) \
  | (.spec.install.spec.deployments[0].spec.template.spec.containers[0].env[] | select(.name == "SB_OPERATOR_IMAGE")).value = strenv(OPERATOR_TAGGED_IMG) \
  | (.spec.install.spec.deployments[0].spec.template.spec.containers[0].env[] | select(.name == "SB_NUMA_PLUGIN_IMAGE")).value = strenv(NUMA_PLUGIN_IMG) \
  | .spec.install.spec.deployments[0].spec.template.spec.containers[0].env += [{"name": "SIMPLYBLOCK_REBALANCER_IMAGE", "value": strenv(REBALANCER_IMG)}] \
  | .metadata.annotations."operatorframework.io/initialization-resource" |= (from_json | .spec.source.local.image = strenv(CLUSTER_IMG) | to_json(0)) \
  | .metadata.annotations."alm-examples" |= (from_json | (.[] | select(.kind == "ControlPlane") | .spec.source.local.image) = strenv(CLUSTER_IMG) | to_json)
YQ_ANNOTATIONS_EXPR = .annotations."com.redhat.openshift.versions" = strenv(OPENSHIFT_VERSION)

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

# Shared dev-tool downloader: pins golangci-lint, kustomize, controller-gen, yq
# and setup-envtest into the repo-root .bin with checksum verification. Defines
# $(BIN_DIR), $(GOLANGCI_LINT), $(KUSTOMIZE), $(CONTROLLER_GEN), $(YQ), $(ENVTEST).
# Tool versions are pinned in scripts/tools.manifest.
include ../scripts/tools.mk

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

# The license header controller-gen writes into every manifest it generates.
YAML_HEADER := hack/boilerplate.yaml.txt

.PHONY: manifests
manifests: controller-gen yq ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	@# headerFile puts the license header into each generated manifest; the
	@# yq edits below keep it.
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role,headerFile="$(YAML_HEADER)" \
		crd:allowDangerousTypes=true,headerFile="$(YAML_HEADER)" webhook:headerFile="$(YAML_HEADER)" \
		paths="./..." output:crd:artifacts:config=config/crd/bases
	@# The +simplyblock: field markers become CRD annotations the Control Center
	@# reads; controller-gen cannot carry a custom marker into a CRD itself.
	@bash hack/apply-field-markers.sh config/crd/bases "$(YQ)"
	@# The operatorManaged markers are also the table the operator-managed-fields
	@# validator reads, with a webhook marker per kind. The file is written from
	@# the CRDs just generated, so controller-gen's webhook pass runs once more to
	@# register what it declares.
	@go run ./hack/fieldmarkers -webhook internal/webhook/zz_generated.operatormanaged.go config/crd/bases
	"$(CONTROLLER_GEN)" webhook:headerFile="$(YAML_HEADER)" paths="./..."
	@# Those webhooks fail closed and read only spec, so a matchCondition keeps
	@# every metadata-only update off them: removing a finalizer while the
	@# operator is down must not wait for the operator. A webhook marker cannot
	@# express matchConditions, so they are set on the generated file.
	@"$(YQ)" -i '(select(.kind == "ValidatingWebhookConfiguration") | .webhooks[] | select(.name | test("^vmanaged-")) | .matchConditions) = [{"name": "spec-changed", "expression": "!has(object.spec) || !has(oldObject.spec) || object.spec != oldObject.spec"}]' config/webhook/manifests.yaml
	@# The converted kinds come out of controller-gen serving v1alpha1 and
	@# v1alpha2. The installed CRDs keep v1alpha2 alone; the upgrade tool gets the
	@# two-version copies with the conversion stanza in config/crd/conversion.
	@bash hack/split-converted-crds.sh config/crd "$(YQ)"

.PHONY: generate
generate: controller-gen openapi ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt" paths="./..."

# The versions of the metrics group that openapi-gen runs over. There is one
# today, and the loop is what a second one would need: the generator writes one
# file per output package, and the aggregated API server merges the definitions
# of every version it serves.
METRICS_API_VERSIONS ?= v1alpha2

.PHONY: openapi
openapi: openapi-gen ## Generate the OpenAPI v3 definitions the aggregated metrics API server serves.
	for version in $(METRICS_API_VERSIONS); do \
		"$(OPENAPI_GEN)" \
			--output-file zz_generated.openapi.go \
			--output-model-name-file zz_generated.model_name.go \
			--output-dir ./api/metrics/$$version \
			--output-pkg github.com/simplyblock/simplyblock-operator/api/metrics/$$version \
			--go-header-file hack/boilerplate.go.txt \
			--readonly-pkg k8s.io/apimachinery/pkg/apis/meta/v1 \
			--readonly-pkg k8s.io/apimachinery/pkg/api/resource \
			--readonly-pkg k8s.io/apimachinery/pkg/runtime \
			--readonly-pkg k8s.io/apimachinery/pkg/version \
			k8s.io/apimachinery/pkg/apis/meta/v1 \
			k8s.io/apimachinery/pkg/api/resource \
			k8s.io/apimachinery/pkg/runtime \
			k8s.io/apimachinery/pkg/version \
			github.com/simplyblock/simplyblock-operator/api/metrics/$$version || exit 1; \
	done

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(ENVTEST_ASSETS)" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= simplyblock-operator-test-e2e

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@case "$$($(KIND) get clusters)" in \
		*"$(KIND_CLUSTER)"*) \
			echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation." ;; \
		*) \
			echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
			$(KIND) create cluster --name $(KIND_CLUSTER) ;; \
	esac

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -ginkgo.v
	$(MAKE) cleanup-test-e2e

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	"$(GOLANGCI_LINT)" run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	"$(GOLANGCI_LINT)" config verify

# PROMETHEUS_OPERATOR_VERSION is the prometheus-operator release embedded as a
# prerequisite. Change it and run the target below to update.
PROMETHEUS_OPERATOR_VERSION ?= v0.95.2

.PHONY: prometheus-operator-manifest
prometheus-operator-manifest: ## Regenerate the embedded prometheus-operator from its upstream bundle.
	hack/update-prometheus-operator.sh $(PROMETHEUS_OPERATOR_VERSION)

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	mkdir -p build
	go build -o build/manager ./cmd

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd

# The API upgrade tool, built on its own and not in the operator image: it is a
# prerequisite for running the new operator, so shipping it inside that
# operator's image would put it behind the pull it precedes.
#
# The platform is a variable, and the output name carries it, so that CI can
# build every combination from one runner and collect the results side by side.
#
# CGO is off. The tool reaches the Kubernetes API with the caller's credentials
# and does no crypto of its own, and a static binary is copyable to the host it
# is run from.
UPGRADE_GOOS   ?= $(shell go env GOOS)
UPGRADE_GOARCH ?= $(shell go env GOARCH)
# Windows runs only files that end in .exe.
UPGRADE_EXT    ?= $(if $(filter windows,$(UPGRADE_GOOS)),.exe,)
UPGRADE_BIN    ?= build/simplyblock-upgrade-$(UPGRADE_GOOS)-$(UPGRADE_GOARCH)$(UPGRADE_EXT)
# The release the tool upgrades to (design-release-upgrade.md §6.1), the chart version.
UPGRADE_VERSION ?= dev

.PHONY: build-upgrade
build-upgrade: ## Build simplyblock-upgrade for UPGRADE_GOOS/UPGRADE_GOARCH.
	mkdir -p $(dir $(UPGRADE_BIN))
	CGO_ENABLED=0 GOOS=$(UPGRADE_GOOS) GOARCH=$(UPGRADE_GOARCH) \
		go build -ldflags "-X main.version=$(UPGRADE_VERSION)" -o $(UPGRADE_BIN) ./cmd/simplyblock-upgrade
	@echo "built $(UPGRADE_BIN)"

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build --build-arg VERSION=$(VERSION) --build-arg RELEASE=1 -t ${IMG} -f Dockerfile ..

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	# Preserve an existing --platform on the first FROM; otherwise inject it for buildx cross-builds.
	if grep -Eq '^FROM[[:space:]]+--platform=' Dockerfile; then \
		cp Dockerfile Dockerfile.cross; \
	else \
		sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross; \
	fi
	- $(CONTAINER_TOOL) buildx create --name simplyblock-operator-builder
	$(CONTAINER_TOOL) buildx use simplyblock-operator-builder
	$(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${IMG} --build-arg VERSION=$(VERSION) --build-arg RELEASE=1 -f Dockerfile.cross ..
	- $(CONTAINER_TOOL) buildx rm simplyblock-operator-builder
	rm Dockerfile.cross

.PHONY: docker-buildx-ecr
docker-buildx-ecr: ## Build and push docker image to ECR public for cross-platform support
	if grep -Eq '^FROM[[:space:]]+--platform=' Dockerfile; then \
		cp Dockerfile Dockerfile.cross; \
	else \
		sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross; \
	fi
	- $(CONTAINER_TOOL) buildx create --name simplyblock-operator-builder
	$(CONTAINER_TOOL) buildx use simplyblock-operator-builder
	$(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${ECR_IMG} --build-arg VERSION=$(VERSION) --build-arg RELEASE=1 -f Dockerfile.cross ..
	- $(CONTAINER_TOOL) buildx rm simplyblock-operator-builder
	rm Dockerfile.cross

.PHONY: docker-build-simplyblock-rebalancer
docker-build-simplyblock-rebalancer: ## Build the simplyblock-rebalancer image.
	$(CONTAINER_TOOL) build -t ${REBALANCER_IMG} -f Dockerfile.simplyblock-rebalancer ..

.PHONY: docker-push-simplyblock-rebalancer
docker-push-simplyblock-rebalancer: ## Push the simplyblock-rebalancer image.
	$(CONTAINER_TOOL) push ${REBALANCER_IMG}

.PHONY: docker-buildx-simplyblock-rebalancer
docker-buildx-simplyblock-rebalancer: ## Build and push multi-arch simplyblock-rebalancer image to quay.io.
	- $(CONTAINER_TOOL) buildx create --name simplyblock-operator-builder
	$(CONTAINER_TOOL) buildx use simplyblock-operator-builder
	$(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${REBALANCER_IMG} -f Dockerfile.simplyblock-rebalancer ..
	- $(CONTAINER_TOOL) buildx rm simplyblock-operator-builder

.PHONY: docker-buildx-ecr-simplyblock-rebalancer
docker-buildx-ecr-simplyblock-rebalancer: ## Build and push multi-arch simplyblock-rebalancer image to ECR.
	- $(CONTAINER_TOOL) buildx create --name simplyblock-operator-builder
	$(CONTAINER_TOOL) buildx use simplyblock-operator-builder
	$(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${ECR_REBALANCER_IMG} -f Dockerfile.simplyblock-rebalancer ..
	- $(CONTAINER_TOOL) buildx rm simplyblock-operator-builder

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default > dist/install.yaml

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

MANIFEST_ACCEPT := application/vnd.oci.image.index.v1+json,application/vnd.docker.distribution.manifest.list.v2+json,application/vnd.docker.distribution.manifest.v2+json

.PHONY: verify-config-yaml
verify-config-yaml: yq ## Check that every manifest under config/ parses as YAML.
	@set -e; \
	bad=0; \
	for f in $$(find config -name '*.yaml' | sort); do \
	  if ! "$(YQ)" e 'true' "$$f" >/dev/null 2>&1; then \
	    echo "ERROR: $$f is not valid YAML:"; \
	    "$(YQ)" e 'true' "$$f" 2>&1 | sed 's/^/  /' || true; \
	    bad=1; \
	  fi; \
	done; \
	if [ "$$bad" != 0 ]; then \
	  echo "operator-sdk reports a ClusterServiceVersion base it cannot parse as"; \
	  echo "a missing manifest rather than a syntax error, so an invalid file"; \
	  echo "here surfaces only when a release runs 'make bundle'."; \
	  exit 1; \
	fi; \
	echo "config/: every manifest parses"

.PHONY: verify-crd-kustomization
verify-crd-kustomization: ## Check that every generated CRD is listed in config/crd/kustomization.yaml.
	@hack/check-crd-kustomization.sh

.PHONY: bundle
bundle: yq kustomize verify-config-yaml verify-crd-kustomization ## Generate bundle manifests with digest-pinned images (operator image must be pushed first)
	@set -e; export PATH="$(BIN_DIR):$$PATH"; \
	operator-sdk generate kustomize manifests -q; \
	OPERATOR_DIGEST=$$(curl -sI \
	  "https://quay.io/v2/simplyblock-io/simplyblock-operator/manifests/$(IMG_TAG)" \
	  -H "Accept: $(MANIFEST_ACCEPT)" \
	  | grep -i "docker-content-digest" | awk '{print $$2}' | tr -d '\r\n'); \
	test -n "$$OPERATOR_DIGEST" \
	  || { echo "ERROR: could not fetch digest for $(IMG_BASE):$(IMG_TAG) — is the image pushed?"; exit 1; }; \
	CLUSTER_DIGEST=$$(curl -sI \
	  "https://quay.io/v2/simplyblock-io/simplyblock/manifests/$(CLUSTER_IMAGE_TAG)" \
	  -H "Accept: $(MANIFEST_ACCEPT)" \
	  | grep -i "docker-content-digest" | awk '{print $$2}' | tr -d '\r\n'); \
	test -n "$$CLUSTER_DIGEST" \
	  || { echo "ERROR: could not fetch digest for $(CLUSTER_IMAGE_BASE):$(CLUSTER_IMAGE_TAG)"; exit 1; }; \
	SPDK_HOST=$$(printf %s "$(SPDK_IMAGE_BASE)" | cut -d/ -f1); \
	SPDK_REPO=$$(printf %s "$(SPDK_IMAGE_BASE)" | cut -d/ -f2-); \
	SPDK_AUTH=""; \
	if [ "$$SPDK_HOST" = public.ecr.aws ]; then \
	  SPDK_AUTH="Authorization: Bearer $$(curl -s "https://public.ecr.aws/token/?scope=repository:$$SPDK_REPO:pull" \
	    | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')"; \
	fi; \
	SPDK_DIGEST=$$(curl -sI \
	  "https://$$SPDK_HOST/v2/$$SPDK_REPO/manifests/$(SPDK_IMAGE_TAG)" \
	  $${SPDK_AUTH:+-H "$$SPDK_AUTH"} \
	  -H "Accept: $(MANIFEST_ACCEPT)" \
	  | grep -i "docker-content-digest" | awk '{print $$2}' | tr -d '\r\n'); \
	test -n "$$SPDK_DIGEST" \
	  || { echo "ERROR: could not fetch digest for $(SPDK_IMAGE_BASE):$(SPDK_IMAGE_TAG)"; exit 1; }; \
	REBALANCER_DIGEST=$$(curl -sI \
	  "https://quay.io/v2/simplyblock-io/simplyblock-rebalancer/manifests/$(IMG_TAG)" \
	  -H "Accept: $(MANIFEST_ACCEPT)" \
	  | grep -i "docker-content-digest" | awk '{print $$2}' | tr -d '\r\n'); \
	test -n "$$REBALANCER_DIGEST" \
	  || { echo "ERROR: could not fetch digest for $(REBALANCER_IMG_BASE):$(IMG_TAG) — is the image pushed?"; exit 1; }; \
	NUMA_PLUGIN_DIGEST=$$(curl -sI \
	  "https://quay.io/v2/simplyblock-io/numa-resource-plugin/manifests/$(NUMA_PLUGIN_IMAGE_TAG)" \
	  -H "Accept: $(MANIFEST_ACCEPT)" \
	  | grep -i "docker-content-digest" | awk '{print $$2}' | tr -d '\r\n'); \
	test -n "$$NUMA_PLUGIN_DIGEST" \
	  || { echo "ERROR: could not fetch digest for $(NUMA_PLUGIN_IMAGE_BASE):$(NUMA_PLUGIN_IMAGE_TAG)"; exit 1; }; \
	(cd config/manager && "$(KUSTOMIZE)" edit set image controller=$(IMG_BASE)@$$OPERATOR_DIGEST); \
	"$(KUSTOMIZE)" build config/manifests | operator-sdk generate bundle -q --overwrite --version $(VERSION); \
	OPERATOR_IMG="$(IMG_BASE)@$$OPERATOR_DIGEST" \
	OPERATOR_TAGGED_IMG="$(IMG_BASE):$(IMG_TAG)@$$OPERATOR_DIGEST" \
	CLUSTER_IMG="$(CLUSTER_IMAGE_BASE):$(CLUSTER_IMAGE_TAG)@$$CLUSTER_DIGEST" \
	SPDK_IMG="$(SPDK_IMAGE_BASE):$(SPDK_IMAGE_TAG)@$$SPDK_DIGEST" \
	REBALANCER_IMG="$(REBALANCER_IMG_BASE)@$$REBALANCER_DIGEST" \
	NUMA_PLUGIN_IMG="$(NUMA_PLUGIN_IMAGE_BASE):$(NUMA_PLUGIN_IMAGE_TAG)@$$NUMA_PLUGIN_DIGEST" \
	"$(YQ)" e '$(YQ_CSV_EXPR)' -i bundle/manifests/simplyblock-operator.clusterserviceversion.yaml; \
	OLM_SKIP_RANGE='$(OLM_SKIP_RANGE)' \
	"$(YQ)" e '.metadata.annotations."olm.skipRange" = strenv(OLM_SKIP_RANGE)' \
	  -i bundle/manifests/simplyblock-operator.clusterserviceversion.yaml; \
	OPENSHIFT_VERSION="$(OPENSHIFT_VERSION)" \
	"$(YQ)" e '$(YQ_ANNOTATIONS_EXPR)' -i bundle/metadata/annotations.yaml;

.PHONY: bundle-validate
bundle-validate: ## Validate the generated bundle with the operatorframework suite OperatorHub certification runs
	operator-sdk bundle validate ./bundle --select-optional suite=operatorframework

.PHONY: bundle-dev
bundle-dev: yq kustomize ## Generate a bundle that references images by tag, for branch builds (bundle resolves digests on Quay)
	@set -e; export PATH="$(BIN_DIR):$$PATH"; \
	operator-sdk generate kustomize manifests -q; \
	(cd config/manager && "$(KUSTOMIZE)" edit set image controller=$(IMG_BASE):$(IMG_TAG)); \
	"$(KUSTOMIZE)" build config/manifests | operator-sdk generate bundle -q --overwrite --version $(VERSION); \
	OPERATOR_IMG="$(IMG_BASE):$(IMG_TAG)" \
	OPERATOR_TAGGED_IMG="$(IMG_BASE):$(IMG_TAG)" \
	CLUSTER_IMG="$(CLUSTER_IMAGE_BASE):$(CLUSTER_IMAGE_TAG)" \
	SPDK_IMG="$(SPDK_IMAGE_BASE):$(SPDK_IMAGE_TAG)" \
	REBALANCER_IMG="$(REBALANCER_IMG_BASE):$(IMG_TAG)" \
	NUMA_PLUGIN_IMG="$(NUMA_PLUGIN_IMAGE_BASE):$(NUMA_PLUGIN_IMAGE_TAG)" \
	"$(YQ)" e '$(YQ_CSV_EXPR)' -i bundle/manifests/simplyblock-operator.clusterserviceversion.yaml

.PHONY: bundle-build
bundle-build: bundle
	docker build -f bundle.Dockerfile -t $(BUNDLE_IMG) .

.PHONY: bundle-push
bundle-push: bundle-build
	docker push $(BUNDLE_IMG)

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" apply -f -; else echo "No CRDs to install; skipping."; fi

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -; else echo "No CRDs to delete; skipping."; fi

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

# Tool binaries ($(GOLANGCI_LINT), $(KUSTOMIZE), $(CONTROLLER_GEN), $(YQ),
# $(ENVTEST)) and their pinned versions come from ../scripts/tools.mk, included
# near the top of this file. Only operator-specific tool config lives here.

# System tools expected on PATH (not downloaded).
KUBECTL ?= kubectl
KIND ?= kind

# setup-envtest's version and its Kubernetes asset version are derived from
# go.mod (not statically pinned in the manifest); the envtest target in
# tools.mk consumes $(ENVTEST_VERSION), and its setup-envtest target
# $(ENVTEST_K8S_VERSION), at recipe time.
# gomodver resolves the effective version of a go.mod dependency (honoring replace).
define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef

#ENVTEST_VERSION is setup-envtest's own tag, which is controller-runtime's from
# go.mod: the tool module is tagged in lockstep with it (i.e. v0.24.1).
#
# A tag rather than the release-X.Y branch this used to name. A branch is not a
# version: `go install @release-0.24` resolves to whatever its head is that
# minute, so the hash tools.lock pins against went stale the moment upstream
# pushed to it, and every build in the monorepo failed on a mismatch for a change
# nobody here made. A tag cannot move, so the lock stays true and what CI
# installs is what was reviewed.
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?/v/')

#ENVTEST_K8S_VERSION is the Kubernetes version for envtest assets, from go.mod (i.e. 1.31).
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')
