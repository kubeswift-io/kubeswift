# KubeSwift Makefile

# IMAGE_TAG defaults to sha-<short-git-hash> matching CI's tagging convention.
# Override with: make deploy IMAGE_TAG=v1.0.0
IMAGE_TAG ?= sha-$(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
CONTROLLER_IMAGE ?= ghcr.io/kubeswift-io/kubeswift/controller-manager:$(IMAGE_TAG)
SWIFTLETD_IMAGE ?= ghcr.io/kubeswift-io/kubeswift/swiftletd:$(IMAGE_TAG)
GPU_DISCOVERY_IMAGE ?= ghcr.io/kubeswift-io/kubeswift/gpu-discovery:$(IMAGE_TAG)
DRA_DRIVER_IMAGE ?= ghcr.io/kubeswift-io/kubeswift/kubeswift-dra-driver:$(IMAGE_TAG)
MIGRATION_STUNNEL_IMAGE ?= ghcr.io/kubeswift-io/kubeswift/migration-stunnel:$(IMAGE_TAG)
EGRESS_CONFORMANCE_IMAGE ?= ghcr.io/kubeswift-io/kubeswift/egress-conformance:$(IMAGE_TAG)
POD_SHIM_IMAGE ?= ghcr.io/kubeswift-io/kubeswift/pod-shim:$(IMAGE_TAG)
SNAPSHOT_S3_IMAGE ?= ghcr.io/kubeswift-io/kubeswift/snapshot-s3:$(IMAGE_TAG)
SNAPSHOT_ORAS_IMAGE ?= ghcr.io/kubeswift-io/kubeswift/snapshot-oras:$(IMAGE_TAG)
GATEWAY_IMAGE ?= ghcr.io/kubeswift-io/kubeswift/kubeswift-gateway:$(IMAGE_TAG)
SANDBOX_MATERIALIZE_IMAGE ?= ghcr.io/kubeswift-io/kubeswift/sandbox-materialize:$(IMAGE_TAG)
CSI_IMAGE ?= ghcr.io/kubeswift-io/kubeswift/kubeswift-csi:$(IMAGE_TAG)
IMAGE_REGISTRY ?= ghcr.io/kubeswift-io/kubeswift
# Push destination: parent OCI repo only (Helm appends chart name from Chart.yaml)
CHART_OCI_PUSH ?= oci://ghcr.io/kubeswift-io/charts
# Install/pull reference: full path including chart name
CHART_OCI_INSTALL ?= oci://ghcr.io/kubeswift-io/charts/kubeswift

# controller-gen is PINNED so `make generate` is reproducible regardless of
# whatever version a developer has on PATH. An unpinned binary churns the
# `controller-gen.kubebuilder.io/version` annotation on all 11 CRDs (and any
# schema differences between versions) into unrelated diffs. Bumping is a
# deliberate action: change CONTROLLER_TOOLS_VERSION, run `make generate`,
# and commit the regenerated CRDs as their own change. `go run ...@version`
# pins without depending on a prior `go install`.
CONTROLLER_TOOLS_VERSION ?= v0.20.1
CONTROLLER_GEN ?= go run sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)

# Proto / buf — the kubeswift-gateway contract (proto/kubeswift/v1). Same
# pin-via-go-run discipline as controller-gen: BUF runs a pinned version, so
# `make proto` is reproducible regardless of any buf on PATH. CI overrides BUF
# with the buf-setup-action binary (BUF=buf) to skip the go-run compile. The
# codegen plugins are version-matched to the go.mod modules (go list -m) so the
# generated code never skews from the runtime libraries the gateway links.
LOCALBIN ?= $(shell pwd)/bin
BUF_VERSION ?= v1.71.0
BUF ?= go run github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION)
PROTOC_GEN_GO_VERSION ?= $(shell go list -m -f '{{.Version}}' google.golang.org/protobuf)
PROTOC_GEN_CONNECT_GO_VERSION ?= $(shell go list -m -f '{{.Version}}' connectrpc.com/connect)

# Version stamping (defaults for local dev; overridden by release-* targets)
VERSION ?= dev
GIT_COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null || echo "unknown")
BUILD_DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || echo "unknown")

.PHONY: build build-go build-rust build-images build-controller-image build-swiftletd-image \
	build-gpu-discovery-image build-migration-stunnel-image build-snapshot-s3-image build-snapshot-oras-image build-dra-driver-image build-gateway-image build-sandbox-materialize-image build-egress-conformance-image build-pod-shim-image build-csi-image generate deploy deploy-with-webhook deploy-with-mtls deploy-with-webhook-and-mtls undeploy load-images smoke-test smoke-test-cleanup \
	clonestrategy-test snapshot-test snapshot-inplace-test local-roundtrip-test local-clone-identity-test \
	b0-cross-node-tcp-test b0-cross-node-tcp-test-cleanup sandbox-tcp-receive-test sandbox-tcp-receive-test-cleanup sandbox-warm-checkout-test sandbox-warm-checkout-test-cleanup sandbox-hardening-test sandbox-hardening-test-cleanup sandbox-suspend-test sandbox-suspend-test-cleanup sandbox-gpu-test sandbox-gpu-test-cleanup sandbox-pod-mode-test sandbox-pod-mode-test-cleanup sandbox-policy-test sandbox-policy-test-cleanup sandbox-pod-mode-suspend-test sandbox-pod-mode-suspend-test-cleanup sandbox-egress-restricted-test sandbox-egress-restricted-test-cleanup sandbox-egress-proxied-test sandbox-egress-proxied-test-cleanup sandbox-egress-proxy-test sandbox-egress-proxy-test-cleanup sandbox-egress-preset-test sandbox-egress-preset-test-cleanup sandbox-credentials-test sandbox-credentials-test-cleanup e2e-tests \
	verify-e2e-scripts verify-kustomize-sync verify-base-image-pins \
	preflight help push-images package-chart push-chart release-dev release-rc release-stable print-version

help:
	@echo "Targets:"
	@echo "  build                 Build Go and Rust"
	@echo "  build-go              Build Go binaries (controller-manager, swiftctl, gpu-discovery)"
	@echo "  build-rust            Build Rust crates"
	@echo "  build-images          Build all container images (with version stamping)"
	@echo "  build-controller-image  Build controller-manager image"
	@echo "  build-swiftletd-image Build swiftletd image"
	@echo "  build-migration-stunnel-image  Build live-migration mTLS stunnel sidecar image (Phase 3c)"
	@echo "  build-egress-conformance-image Build the egress proxy conformance image (driver + guest)"
	@echo "  build-pod-shim-image  Build the pod mode stand-in image"
	@echo "  push-images           Push images to registry (requires auth)"
	@echo "  package-chart         Package Helm chart"
	@echo "  push-chart            Push chart to OCI registry"
	@echo "  release-dev           Build, push images + chart (dev: sha-<shortsha>)"
	@echo "  release-rc            Build, push images + chart (RC tag)"
	@echo "  release-stable        Build, push images + chart (stable tag) + GitHub Release"
	@echo "  print-version         Print version info from hack/version.sh"
	@echo "  generate              Generate CRDs and deepcopy (also syncs charts/ + runs verify-crd-sync)"
	@echo "  verify-crd-sync       Fail if config/crd/kustomization.yaml drifts from config/crd/bases/"
	@echo "  verify-render-coverage Fail if the lint profile stops rendering a workload CI expects to scan"
	@echo "  verify-values-schema  Fail if the chart's values.schema.json stops rejecting unknown keys or drifts from values.yaml"
	@echo "  deploy                Deploy controller-manager (minimal install, no webhooks). Use deploy-with-webhook for webhook-enabled deploys (requires cert-manager)."
	@echo "  deploy-with-webhook   Deploy controller-manager with admission webhooks enabled (requires cert-manager cluster-side; applies config/overlays/webhook on top of the minimal install)"
	@echo "  deploy-with-mtls      Deploy controller-manager with live-migration mTLS cert provisioner enabled (Phase 3c; requires cert-manager cluster-side; applies config/overlays/migration-mtls on top of the minimal install)"
	@echo "  deploy-with-webhook-and-mtls  Deploy with BOTH admission webhooks AND live-migration mTLS (Phase 3c; requires cert-manager; applies config/overlays/webhook-mtls). Use this on a webhook-enabled cluster to avoid the TFU #16 stranded-webhook trap"
	@echo "  undeploy              Remove KubeSwift from cluster, then CRDs"
	@echo "  load-images           Load built images into kind/minikube (local clusters)"
	@echo "  smoke-test            Run boot smoke test (requires KubeSwift cluster)"
	@echo "  smoke-test-cleanup    Remove smoke-test resources (SwiftGuest, SwiftImage, etc.) for re-runs"
	@echo "  clonestrategy-test    Run cloneStrategy: snapshot e2e (requires snapshot-capable CSI)"
	@echo "  snapshot-test         Run Tier A (CSI VolumeSnapshot) snapshot+restore e2e"
	@echo "  snapshot-inplace-test Run the in-place CSI disk rollback e2e (IMAGE=, CLASS=, NAMESPACE=)"
	@echo "  local-roundtrip-test  Run Tier B (local hostPath) memory snapshot+in-place restore e2e"
	@echo "  local-clone-identity-test  Run Tier B clone-identity-collision e2e"
	@echo "  b0-cross-node-tcp-test     Run B0 cross-node TCP regression test (requires 2+ kernel-nodes)"
	@echo "  sandbox-tcp-receive-test   Run sandbox TCP receive test, zero dropped guest frames (#766; requires a KVM kernel-node)"
	@echo "  b0-cross-node-tcp-test-cleanup  Tear down b0-cross-node SwiftGuest + probe pod"
	@echo "  e2e-tests             Run every cluster-side e2e in sequence"
	@echo "  verify-e2e-scripts    Static check (bash -n) of every e2e script (fast, no cluster)"
	@echo "  preflight             Run worker-node readiness preflight (host checks only)"

build: build-go build-rust

build-go:
	go build -ldflags "-X github.com/kubeswift-io/kubeswift/internal/version.Version=$(VERSION) -X github.com/kubeswift-io/kubeswift/internal/version.GitCommit=$(GIT_COMMIT) -X github.com/kubeswift-io/kubeswift/internal/version.BuildDate=$(BUILD_DATE)" ./cmd/...

build-rust:
	cd rust && KUBESWIFT_VERSION="$(VERSION)" KUBESWIFT_GIT_COMMIT="$(GIT_COMMIT)" KUBESWIFT_BUILD_DATE="$(BUILD_DATE)" cargo build

build-images: build-controller-image build-swiftletd-image build-gpu-discovery-image build-migration-stunnel-image build-snapshot-s3-image build-snapshot-oras-image build-dra-driver-image build-gateway-image build-sandbox-materialize-image build-pod-shim-image build-csi-image

build-controller-image:
	docker build -f images/controller-manager/Containerfile . -t $(CONTROLLER_IMAGE) \
		--build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) --build-arg BUILD_DATE=$(BUILD_DATE)

build-snapshot-s3-image:
	docker build -f images/snapshot-s3/Containerfile . -t $(SNAPSHOT_S3_IMAGE) \
		--build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) --build-arg BUILD_DATE=$(BUILD_DATE)

build-snapshot-oras-image:
	docker build -f images/snapshot-oras/Containerfile . -t $(SNAPSHOT_ORAS_IMAGE) \
		--build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) --build-arg BUILD_DATE=$(BUILD_DATE)

build-swiftletd-image:
	docker build -f images/swiftletd/Containerfile . -t $(SWIFTLETD_IMAGE) \
		--build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) --build-arg BUILD_DATE=$(BUILD_DATE)

build-gpu-discovery-image:
	docker build -f images/gpu-discovery/Containerfile . -t $(GPU_DISCOVERY_IMAGE) \
		--build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) --build-arg BUILD_DATE=$(BUILD_DATE)

build-dra-driver-image:
	docker build -f images/kubeswift-dra-driver/Containerfile . -t $(DRA_DRIVER_IMAGE) \
		--build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) --build-arg BUILD_DATE=$(BUILD_DATE)

build-migration-stunnel-image:
	docker build -f images/migration-stunnel/Containerfile . -t $(MIGRATION_STUNNEL_IMAGE) \
		--build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT)

build-egress-conformance-image:
	docker build -f images/egress-conformance/Containerfile . -t $(EGRESS_CONFORMANCE_IMAGE) \
		--build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) --build-arg IMAGE_REF=$(EGRESS_CONFORMANCE_IMAGE)

build-pod-shim-image:
	docker build -f images/pod-shim/Containerfile . -t $(POD_SHIM_IMAGE) \
		--build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT)

build-gateway-image:
	docker build -f images/kubeswift-gateway/Containerfile . -t $(GATEWAY_IMAGE) \
		--build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) --build-arg BUILD_DATE=$(BUILD_DATE)

build-sandbox-materialize-image:
	docker build -f images/sandbox-materialize/Containerfile . -t $(SANDBOX_MATERIALIZE_IMAGE) \
		--build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) --build-arg BUILD_DATE=$(BUILD_DATE)

build-csi-image:
	docker build -f images/kubeswift-csi/Containerfile . -t $(CSI_IMAGE) \
		--build-arg VERSION=$(VERSION) --build-arg GIT_COMMIT=$(GIT_COMMIT) --build-arg BUILD_DATE=$(BUILD_DATE)

push-images: build-images
	docker push $(CONTROLLER_IMAGE)
	docker push $(SWIFTLETD_IMAGE)
	docker push $(GPU_DISCOVERY_IMAGE)
	docker push $(MIGRATION_STUNNEL_IMAGE)
	docker push $(SNAPSHOT_S3_IMAGE)
	docker push $(DRA_DRIVER_IMAGE)
	docker push $(GATEWAY_IMAGE)
	docker push $(SANDBOX_MATERIALIZE_IMAGE)
	docker push $(POD_SHIM_IMAGE)
	docker push $(CSI_IMAGE)

package-chart:
	@CHART_VER="$${CHART_VERSION:-$$(./hack/chart-version.sh dev 2>/dev/null || echo "0.0.0-dev.unknown")}"; \
	helm package charts/kubeswift --version "$$CHART_VER" --app-version "$$CHART_VER"

push-chart: package-chart
	@CHART_VER="$${CHART_VERSION:-$$(./hack/chart-version.sh dev 2>/dev/null || echo "0.0.0-dev.unknown")}"; \
	helm push kubeswift-$$CHART_VER.tgz $(CHART_OCI_PUSH)

print-version:
	@eval $$(./hack/version.sh) && \
	echo "VERSION=$$VERSION" && \
	echo "VERSION_TAG=$$VERSION_TAG" && \
	echo "GIT_COMMIT=$$GIT_COMMIT" && \
	echo "GIT_COMMIT_SHORT=$$GIT_COMMIT_SHORT" && \
	echo "IMAGE_TAG=$$IMAGE_TAG" && \
	echo "CHART_VERSION=$$CHART_VERSION"

release-dev:
	@eval $$(./hack/version.sh) && \
	$(MAKE) build-images VERSION="$$VERSION" GIT_COMMIT="$$GIT_COMMIT" IMAGE_TAG="$$IMAGE_TAG" && \
	$(MAKE) push-images IMAGE_TAG="$$IMAGE_TAG" && \
	CHART_VER="$$CHART_VERSION" && \
	helm package charts/kubeswift --version "$$CHART_VER" --app-version "$$CHART_VER" && \
	helm push kubeswift-$$CHART_VER.tgz $(CHART_OCI_PUSH)

release-rc:
	@eval $$(./hack/version.sh) && \
	$(MAKE) build-images VERSION="$$VERSION" GIT_COMMIT="$$GIT_COMMIT" IMAGE_TAG="$$IMAGE_TAG" && \
	$(MAKE) push-images IMAGE_TAG="$$IMAGE_TAG" && \
	CHART_VER="$$CHART_VERSION" && \
	helm package charts/kubeswift --version "$$CHART_VER" --app-version "$$CHART_VER" && \
	helm push kubeswift-$$CHART_VER.tgz $(CHART_OCI_PUSH)

release-stable:
	@eval $$(./hack/version.sh) && \
	$(MAKE) build-images VERSION="$$VERSION" GIT_COMMIT="$$GIT_COMMIT" IMAGE_TAG="$$IMAGE_TAG" && \
	$(MAKE) push-images IMAGE_TAG="$$IMAGE_TAG" && \
	CHART_VER="$$CHART_VERSION" && \
	helm package charts/kubeswift --version "$$CHART_VER" --app-version "$$CHART_VER" && \
	helm push kubeswift-$$CHART_VER.tgz $(CHART_OCI_PUSH) && \
	echo "Create GitHub Release: gh release create $(VERSION_TAG) --generate-notes"

generate:
	$(CONTROLLER_GEN) object crd paths="./api/..." output:crd:dir=config/crd/bases
	@# After regen, copy the canonical CRDs into the Helm chart and run
	@# the sync check. Without these two steps, deploys silently skip
	@# new CRDs (the bug that produced the Phase 1 cluster gap).
	cp config/crd/bases/*.yaml charts/kubeswift/crds/
	./hack/verify-crd-sync.sh
	@# The kustomize install's RBAC and launcher-SA gate are rendered from the
	@# chart so the two installs cannot drift apart.
	./hack/sync-kustomize.sh

verify-crd-sync:
	./hack/verify-crd-sync.sh

verify-kustomize-sync:
	./hack/verify-kustomize-sync.sh

verify-render-coverage:
	./hack/verify-render-coverage.sh

verify-image-tags:
	./hack/verify-image-tags.sh

verify-values-schema:
	./hack/verify-values-schema.sh

verify-chart-readme:
	./hack/verify-chart-readme.sh

verify-cosign-interop: ## Cross-check that our cosign signatures verify (#486). Needs docker.
	@# Not in any CI gate: it pulls release binaries and runs a local registry.
	@# Run it before changing how anything is signed or verified.
	./hack/cosign-interop.sh

.PHONY: proto proto-lint
proto: ## Regenerate Go (messages + connect handlers) from proto/ into gen/.
	GOBIN=$(LOCALBIN) go install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	GOBIN=$(LOCALBIN) go install connectrpc.com/connect/cmd/protoc-gen-connect-go@$(PROTOC_GEN_CONNECT_GO_VERSION)
	PATH="$(LOCALBIN):$$PATH" $(BUF) generate

proto-lint: ## Lint the proto contract (buf lint).
	$(BUF) lint

deploy: generate verify-crd-sync
	@echo "Deploying with IMAGE_TAG=$(IMAGE_TAG)"
	kubectl apply -k config/crd
	kubectl wait --for=condition=Established --timeout=30s crd/swiftguests.swift.kubeswift.io
	kubectl wait --for=condition=Established --timeout=30s crd/swiftimages.image.kubeswift.io
	kubectl wait --for=condition=Established --timeout=30s crd/swiftkernels.kernel.kubeswift.io
	kubectl wait --for=condition=Established --timeout=30s crd/swiftseedprofiles.seed.kubeswift.io
	kubectl wait --for=condition=Established --timeout=30s crd/swiftguestclasses.swift.kubeswift.io
	kubectl wait --for=condition=Established --timeout=30s crd/swiftgpuprofiles.gpu.kubeswift.io
	kubectl wait --for=condition=Established --timeout=30s crd/swiftgpunodes.gpu.kubeswift.io
	kubectl wait --for=condition=Established --timeout=30s crd/swiftguestpools.swift.kubeswift.io
	@# Set controller-manager image tag via kustomize, apply, then reset.
	cd config/manager && sed -i 's/newTag: .*/newTag: $(IMAGE_TAG)/' kustomization.yaml
	kubectl apply -k config/default
	cd config/manager && sed -i 's/newTag: .*/newTag: latest/' kustomization.yaml
	@# Set KUBESWIFT_LAUNCHER_IMAGE so the controller creates pods with the correct swiftletd image.
	kubectl set env deployment/controller-manager -n kubeswift-system \
		KUBESWIFT_LAUNCHER_IMAGE=$(IMAGE_REGISTRY)/swiftletd:$(IMAGE_TAG)
	@# GPU discovery: set image tag and deploy RBAC + DaemonSet.
	kubectl apply -f config/rbac/gpu-discovery-rbac.yaml
	sed 's|gpu-discovery:[^[:space:]]*|gpu-discovery:$(IMAGE_TAG)|' config/daemonset/gpu-discovery.yaml | kubectl apply -f -

# deploy-with-webhook layers config/overlays/webhook on top of the minimal
# install. The overlay composes config/default + config/webhook and patches
# the controller-manager Deployment to --webhook-enabled=true with the
# cert-manager TLS Secret volumeMount. Requires cert-manager installed
# cluster-side (the overlay's Certificate + Issuer reference cert-manager
# CRDs).
#
# Operators reaching for an apply path that doesn't strand the cluster's
# ValidatingWebhookConfiguration / MutatingWebhookConfiguration resources
# pointing at a webhook-disabled controller (TFU-16 walkthrough finding):
# use this target instead of `make deploy` when the cluster has the
# webhook resources installed.
deploy-with-webhook: deploy
	@echo "Layering webhook overlay (patches deployment to --webhook-enabled=true + cert volume; applies config/webhook resources)"
	@# Same IMAGE_TAG sed-patch trick as `deploy` — the overlay composes
	@# config/manager, so kustomize re-renders manager with the patch on top.
	cd config/manager && sed -i 's/newTag: .*/newTag: $(IMAGE_TAG)/' kustomization.yaml
	kubectl apply -k config/overlays/webhook
	cd config/manager && sed -i 's/newTag: .*/newTag: latest/' kustomization.yaml
	@# Re-set the launcher image env var — the overlay's deployment patch
	@# replaces the spec.template.spec.containers[].args list, which
	@# triggers a rollout. The env var set by `deploy` survives across
	@# kustomize-apply because env is not declared in deployment.yaml,
	@# but re-set defensively to handle the case where it was cleared.
	kubectl set env deployment/controller-manager -n kubeswift-system \
		KUBESWIFT_LAUNCHER_IMAGE=$(IMAGE_REGISTRY)/swiftletd:$(IMAGE_TAG)
	kubectl -n kubeswift-system rollout status deploy/controller-manager --timeout=120s

# deploy-with-mtls layers config/overlays/migration-mtls on top of the
# minimal install. The overlay composes config/default + the cert-manager
# PKI chain (selfSigned Issuer -> CA Certificate -> CA Issuer) and patches
# the controller-manager Deployment to --migration-mtls-enabled=true, which
# registers the migrationcert reconciler (one per-node leaf Certificate,
# SAN=nodeName). Requires cert-manager installed cluster-side (the overlay's
# Issuer + Certificate reference cert-manager CRDs). Mirrors the Helm
# migration.mtls.enabled gate. Phase 3c, Option B.
deploy-with-mtls: deploy
	@echo "Layering migration-mtls overlay (patches deployment to --migration-mtls-enabled=true; applies cert-manager PKI chain)"
	@# Same IMAGE_TAG sed-patch trick as `deploy` — the overlay composes
	@# config/manager, so kustomize re-renders manager with the patch on top.
	cd config/manager && sed -i 's/newTag: .*/newTag: $(IMAGE_TAG)/' kustomization.yaml
	kubectl apply -k config/overlays/migration-mtls
	cd config/manager && sed -i 's/newTag: .*/newTag: latest/' kustomization.yaml
	@# Re-set the launcher image env var defensively — the overlay's
	@# deployment patch replaces the args list, which triggers a rollout.
	kubectl set env deployment/controller-manager -n kubeswift-system \
		KUBESWIFT_LAUNCHER_IMAGE=$(IMAGE_REGISTRY)/swiftletd:$(IMAGE_TAG)
	kubectl -n kubeswift-system rollout status deploy/controller-manager --timeout=120s

# deploy-with-webhook-and-mtls layers config/overlays/webhook-mtls — BOTH
# admission webhooks AND the live-migration mTLS provisioner — on top of the
# minimal install. Use this on a cluster that wants both: the migration-mtls
# overlay alone sets --webhook-enabled=false, which on a webhook-enabled
# cluster strands the ValidatingWebhookConfiguration at a dead endpoint
# (TFU #16). Requires cert-manager (webhook serving cert + migration PKI).
# Phase 3c, Option B.
deploy-with-webhook-and-mtls: deploy
	@echo "Layering webhook-mtls overlay (--webhook-enabled=true --migration-mtls-enabled=true; webhook cert + migration PKI)"
	cd config/manager && sed -i 's/newTag: .*/newTag: $(IMAGE_TAG)/' kustomization.yaml
	kubectl apply -k config/overlays/webhook-mtls
	cd config/manager && sed -i 's/newTag: .*/newTag: latest/' kustomization.yaml
	@# Pin BOTH the launcher (swiftletd) and the migration-stunnel sidecar
	@# images to the same tag. The overlay's deployment patch replaces args
	@# (triggers a rollout); the sidecar image must match the controller
	@# (its default :latest is pushed only by release-stable, not release-dev).
	kubectl set env deployment/controller-manager -n kubeswift-system \
		KUBESWIFT_LAUNCHER_IMAGE=$(IMAGE_REGISTRY)/swiftletd:$(IMAGE_TAG) \
		KUBESWIFT_MIGRATION_STUNNEL_IMAGE=$(IMAGE_REGISTRY)/migration-stunnel:$(IMAGE_TAG)
	kubectl -n kubeswift-system rollout status deploy/controller-manager --timeout=120s

undeploy:
	kubectl delete -k config/default --ignore-not-found --timeout=60s
	kubectl delete -k config/crd --ignore-not-found --timeout=60s

load-images:
	@if command -v kind >/dev/null 2>&1; then \
		kind load docker-image $(CONTROLLER_IMAGE) $(SWIFTLETD_IMAGE) $(GPU_DISCOVERY_IMAGE); \
	elif command -v minikube >/dev/null 2>&1; then \
		minikube image load $(CONTROLLER_IMAGE); \
		minikube image load $(SWIFTLETD_IMAGE); \
		minikube image load $(GPU_DISCOVERY_IMAGE); \
	else \
		echo "Install kind or minikube for load-images"; exit 1; \
	fi

smoke-test:
	@test/smoke/boot-test.sh --no-cleanup

# Phase 2 live-migration manual demo (test surface — NOT a usable
# migration workflow). Drives the swiftletd send/receive primitives
# end-to-end via kubectl annotate; does NOT go through the
# SwiftMigration controller. See test/migration/manual/README.md for
# the security banner and prerequisites.
#
# Required env: SWIFTGUEST=<name> TARGET_NODE=<hostname>
# Optional env: NAMESPACE=<ns> (default: default)
migration-phase2-manual:
	@if [ -z "$$SWIFTGUEST" ]; then echo "SWIFTGUEST=<name> is required"; exit 1; fi
	@if [ -z "$$TARGET_NODE" ]; then echo "TARGET_NODE=<hostname> is required"; exit 1; fi
	@cd test/migration/manual && \
		SWIFTGUEST=$$SWIFTGUEST NAMESPACE=$${NAMESPACE:-default} ./source.sh && \
		TARGET_NODE=$$TARGET_NODE ./destination.sh && \
		./run.sh && \
		./verify.sh

# smoke-test-cleanup removes resources created by all smoke test scenarios.
# Uses NAMESPACE (default: default). Run: make smoke-test-cleanup NAMESPACE=myns
smoke-test-cleanup:
	@test/smoke/boot-test.sh --cleanup-only

# Tier A (csi-volume-snapshot) end-to-end: source guest, snapshot, restore,
# verify the per-guest PVC carries dataSource and the restore-seeded label.
# Caught the Tier A data-loss bug fixed in PR #21 — would have caught it
# from the day SwiftRestore was added had it run in CI.
snapshot-test:
	@test/snapshot/snapshot-test.sh

# In-place disk rollback (#711): a csi-volume-snapshot restore onto the
# snapshot's own guest swaps its root disk; checks the disk content.
snapshot-inplace-test:
	@test/snapshot/inplace-rollback-test.sh

# cloneStrategy: snapshot end-to-end: SwiftImage with status.cloneSeed,
# fast per-guest PVC clone via dataSource: VolumeSnapshot.
clonestrategy-test:
	@test/clonestrategy/clonestrategy-test.sh

# Tier B (local hostPath) memory snapshot + in-place restore: tmpfs
# sentinel survives the kill+restore cycle.
local-roundtrip-test:
	@test/snapshot/local-roundtrip-test.sh

# Tier B clone restore: machine-id, hostname, SSH host keys, guest-side
# MAC are documented to collide between source and clones (resume-vs-boot
# limitation). The test asserts that the documented behavior is what
# operators observe.
local-clone-identity-test:
	@test/snapshot/local-clone-identity-test.sh

# B0 regression: cross-node pod-to-pod TCP from launcher pods. Catches
# any revert of the launcher br0 default subnet to a value that would
# collide with the cluster's per-node Calico pod CIDR allocations.
# See docs/design/live-migration-phase-3a-spike.md (B0 finding).
b0-cross-node-tcp-test:
	@test/networking/b0-cross-node-tcp.sh validate

b0-cross-node-tcp-test-cleanup:
	@test/networking/b0-cross-node-tcp.sh cleanup

# Repeated downloads into a SwiftSandbox lose no frame in the guest (#766).
# Needs a KVM node: the failure is in the guest's virtio-net receive path.
sandbox-tcp-receive-test:
	@test/networking/sandbox-tcp-receive.sh validate

sandbox-tcp-receive-test-cleanup:
	@test/networking/sandbox-tcp-receive.sh cleanup

# A checkout made as soon as a SwiftSandboxPool reports a warm slot runs on it.
# Needs a KVM node: the window is the slot's real microVM boot.
sandbox-warm-checkout-test:
	@test/sandbox/warm-pool-checkout.sh validate

sandbox-warm-checkout-test-cleanup:
	@test/sandbox/warm-pool-checkout.sh cleanup

# The tenant CSI driver (csi.kubeswift.io) against two real guests: create,
# attach, refusals, a filesystem moved between guests with its data, a raw
# block volume, delete. Needs volume hotplug on, Go and KVM nodes; NODE_A /
# NODE_B pin the guests to different nodes.
tenant-csi-test:
	@test/storage/tenant-csi.sh validate

tenant-csi-test-cleanup:
	@test/storage/tenant-csi.sh cleanup

# What a sandbox guest runs as and what its kernel and launcher give it:
# Landlock (nono), vmgenid, image USER / securityContext, nested off by
# default, launcher requests. Needs a KVM node and public internet (nono).
sandbox-hardening-test:
	@test/sandbox/hardening.sh validate

sandbox-hardening-test-cleanup:
	@test/sandbox/hardening.sh cleanup

# Sandbox suspend and resume (spec.operatingMode): memory kept, clock reset,
# virtio-fs rootfs, cleanup of a deleted suspended sandbox, refusals.
sandbox-suspend-test:
	@test/sandbox/suspend.sh validate

sandbox-suspend-test-cleanup:
	@test/sandbox/suspend.sh cleanup

# Pod mode: Pods with runtimeClassName kubeswift-microvm run in microVMs
# (fail-closed admission, Service, exec, logs, Secrets and ConfigMaps, exit
# codes, restarts, relay authorization, teardown). Needs the chart with
# sandboxMaterialize.podMode.enabled and a KVM node.
sandbox-pod-mode-test:
	@test/sandbox/pod-mode.sh validate

sandbox-pod-mode-test-cleanup:
	@test/sandbox/pod-mode.sh cleanup

# Sandbox policy pack (docs/sandbox/policy.md): each rule by server-side
# dry-run, and that an object admitted before its namespace was labelled can
# still be deleted. Needs the chart with sandboxPolicy.enabled.
sandbox-policy-test:
	@test/sandbox/sandbox-policy.sh validate

sandbox-policy-test-cleanup:
	@test/sandbox/sandbox-policy.sh cleanup

sandbox-pod-mode-suspend-test:
	@test/sandbox/pod-mode-suspend.sh validate

sandbox-pod-mode-suspend-test-cleanup:
	@test/sandbox/pod-mode-suspend.sh cleanup

# The launcher refuses a memory snapshot of a GPU sandbox; with GPU_IMAGE, a
# CUDA run. Needs a GPU node. Not part of e2e-tests.
sandbox-gpu-test:
	@test/sandbox/gpu.sh validate

sandbox-gpu-test-cleanup:
	@test/sandbox/gpu.sh cleanup

# What a restricted sandbox guest can reach: metadata, node and API server
# addresses and Services in front of them stay blocked whatever the allowlist
# says, including a Service repointed at a node while the guest runs. Needs a
# KVM node; PUBLIC_TARGET (default 1.1.1.1:443, empty to skip).
sandbox-egress-restricted-test:
	@test/sandbox/egress-restricted.sh validate

sandbox-egress-restricted-test-cleanup:
	@test/sandbox/egress-restricted.sh cleanup

# Network mode proxied (built-in broker): only the allowlist, by address or
# by name, never nodes or the API server, warm checkout included. Needs a KVM
# node and internet egress (PUBLIC_HOST, OTHER_HOST).
sandbox-egress-proxied-test:
	@test/sandbox/egress-proxied.sh validate

sandbox-egress-proxied-test-cleanup:
	@test/sandbox/egress-proxied.sh cleanup

# A proxied sandbox with its own proxy container (Envoy): the proxy decides
# the guest's egress, the kernel keeps the proxy off nodes, the API server and
# private addresses. Needs a KVM node, internet egress, and the controller
# allowing the Envoy and busybox images (sandboxMaterialize.egressProxyImages).
# Not part of e2e-tests (needs that chart value).
sandbox-egress-proxy-test:
	@test/sandbox/egress-proxy.sh validate

sandbox-egress-proxy-test-cleanup:
	@test/sandbox/egress-proxy.sh cleanup

# Egress proxy presets: the Envoy translator from kubeswift-egress-adapters
# configures an unmodified Envoy from the egress-intent file. Needs the
# presets the script names (sandboxMaterialize.egressProxyPresets). Not part
# of e2e-tests.
sandbox-egress-preset-test:
	@test/sandbox/egress-preset.sh validate

sandbox-egress-preset-test-cleanup:
	@test/sandbox/egress-preset.sh cleanup

sandbox-credentials-test:
	@test/sandbox/credentials.sh validate

sandbox-credentials-test-cleanup:
	@test/sandbox/credentials.sh cleanup

# Every cluster-side e2e in sequence. Each script accepts --no-cleanup;
# this target opts out so the cluster is clean between scripts.
e2e-tests: smoke-test snapshot-test clonestrategy-test local-roundtrip-test local-clone-identity-test b0-cross-node-tcp-test sandbox-tcp-receive-test sandbox-warm-checkout-test sandbox-hardening-test sandbox-egress-restricted-test sandbox-egress-proxied-test

# Fast static check: every e2e script parses (bash -n). Catches
# typos / unclosed quotes without needing a cluster. Designed to run
# on every PR.
verify-e2e-scripts:
	@set -e; for script in $$(find test -name '*.sh' -type f); do \
		echo "  bash -n $$script"; \
		bash -n "$$script" || { echo "FAIL: $$script has syntax errors"; exit 1; }; \
	done; \
	echo "  all e2e scripts parse"

# Provisioning-native hygiene checks for the Grafana dashboards under
# config/grafana/ (no __inputs, no ${DS_*} placeholders, stable uids),
# plus a drift check against the Helm chart copies. Import-style JSON
# silently breaks sidecar/ConfigMap provisioning — see
# docs/design/observability.md D6. Designed to run on every PR.
verify-dashboards:
	@./tools/lint-dashboards.sh

# Static dependency lint for the sandbox kernel config
# (build/kernels/sandbox/configs/sandbox-linux.config). buildroot uses it as the
# whole kernel config and runs `make olddefconfig`, which SILENTLY drops a driver
# whose Kconfig dependency is unmet (e.g. VIRTIO_PCI without PCI -> no virtio at all).
# That shipped once and only surfaced on a live cluster; this catches it per-PR
# without a full kernel build. Also checks that each sandbox defconfig pins its
# Linux version with a hash and avoids a known-bad one (#766). Run in CI.
verify-sandbox-config:
	@./build/kernels/sandbox/verify-config.sh
	@./build/kernels/sandbox/verify-kernel-version.sh
	@./build/kernels/sandbox/verify-module-abi.sh
	@./build/kernels/sandbox/verify-init-defaults.sh

# Every Containerfile base image pinned as <image>:<tag>@sha256:<digest>, so a
# build uses the base that was reviewed; Dependabot proposes new digests. Run
# in CI.
verify-base-image-pins:
	@./hack/verify-base-image-pins.sh

# Boot-smoke the generated Tier-2/3 HGX QEMU topology (pcie-root-port per
# device, NUMA memory backends, SMP) against the SHIPPING QEMU in the swiftletd
# image, with emulated PCIe endpoints substituted on the same root ports — no
# GPU hardware needed. Lab tool (needs /dev/kvm + docker), not wired into CI.
# See docs/design/gpu-testing-without-hardware.md.
verify-qemu-topology:
	@./test/gpu/verify-qemu-topology.sh

# Inject / remove a hardware-faithful fake 8-GPU HGX H100 SwiftGPUNode so the
# shared-NVSwitch allocation + FM-version-gate path can be exercised on a
# cluster with NO HGX hardware. Honors $KUBECONFIG.
# See docs/gpu/hgx-hardware-free-validation.md.
inject-fake-hgx:
	@./test/gpu/inject-fake-hgx-node.sh
remove-fake-hgx:
	@./test/gpu/inject-fake-hgx-node.sh remove

# Sync the canonical dashboards (config/grafana/) into the Helm chart
# (charts/kubeswift/dashboards/), where templates/monitoring/dashboards.yaml
# embeds them via .Files.Get. Same pattern as the CRD copy step — the
# chart copies are build artifacts, never edited directly.
dashboards-sync:
	@cp config/grafana/*.json charts/kubeswift/dashboards/
	@echo "  dashboards synced to charts/kubeswift/dashboards/"

preflight:
	@./scripts/kubeswift-preflight.sh
