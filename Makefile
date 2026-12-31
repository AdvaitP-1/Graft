CONTROLLER_GEN := go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.22.0
SETUP_ENVTEST := go run sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.25.3
ENVTEST_K8S_VERSION ?= 1.36.2

.PHONY: test envtest generate manifests m0

test:
	go vet ./...
	go test -race -count=1 ./...

envtest:
	@assets="$$($(SETUP_ENVTEST) use -p path $(ENVTEST_K8S_VERSION))" && \
		KUBEBUILDER_ASSETS="$$assets" go test -race -count=1 -tags=envtest ./api/...

generate:
	$(CONTROLLER_GEN) object paths=./api/...

manifests:
	$(CONTROLLER_GEN) crd paths=./api/... output:crd:dir=config/crd/bases

m0:
	@bash tools/m0/lab.sh

-include tools/m1/Makefile.mk

.PHONY: m2 m2-group test-postgres
m2:
	@bash tools/lab.sh m2

m2-group:
	@bash tools/lab.sh group-restore

test-postgres:
	go test -race -count=1 -tags=postgres ./internal/transform ./internal/refresh

.PHONY: scale m2-group-live
scale:
	@bash tools/lab.sh scale

m2-group-live:
	@bash tools/lab.sh longhorn

.PHONY: namespace-reuse failover
namespace-reuse:
	@bash tools/lab.sh namespace

failover:
	@bash tools/failover/lab.sh

.PHONY: partitions pressure workloads
partitions:
	@bash tools/failover/lab.sh partitions

pressure:
	@bash tools/lab.sh pressure

workloads:
	@bash tools/lab.sh workloads

.PHONY: m3 endurance zfscheck test-helm
m3:
	@bash tools/lab.sh m3

endurance:
	@bash tools/lab.sh endurance

zfscheck:
	@bash tools/lab.sh zfscheck

test-helm:
	helm lint --strict --kube-version 1.36.0 --set team=alpha -n graft-alpha-system charts/graft
	go test -count=1 -tags helm ./tools/helm
