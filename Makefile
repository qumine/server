FUZZTIME ?= 30s

VERSION ?= $(shell git describe --tags --always --dirty)
RUNTIME ?= java25
SERVER_IMAGE ?= qumine/server:$(RUNTIME)
# server-deploy pushes the runtime images to $(REGISTRY) and applies their catalog.
REGISTRY ?=
SERVERS ?= vanilla:26.3 paper:26.3 folia:26.3
CATALOG ?= bin/catalog.yaml

.PHONY: all lint vet test verify fuzz server-build server-image server-deploy
all: lint vet test server-build
lint:
	golangci-lint fmt --diff ./...
	golangci-lint run --build-tags=smoke ./...
vet:
	go vet ./...
test:
	go test -race -count=1 ./...
verify:
	go mod tidy -diff
fuzz:
	go test -run='^$$' -fuzz='^FuzzParse$$' -fuzztime=$(FUZZTIME) ./props
	go test -run='^$$' -fuzz='^FuzzDataVersion$$' -fuzztime=$(FUZZTIME) ./world
	go test -run='^$$' -fuzz='^FuzzMinimumVersion$$' -fuzztime=$(FUZZTIME) ./world
	go test -run='^$$' -fuzz='^FuzzReadMod$$' -fuzztime=$(FUZZTIME) ./modpack

server-build:
	go build -o bin/ ./cmd/...

server-image:
	docker build -f Dockerfile --build-arg RUNTIME=$(RUNTIME) \
		--build-arg AGENT_VERSION=$(VERSION) -t $(SERVER_IMAGE) .

server-deploy:
	@test -n "$(REGISTRY)" || { echo "set REGISTRY, e.g. REGISTRY=localhost:5001/qumine" >&2; exit 1; }
	go run ./cmd/catalog build --registry $(REGISTRY) --out $(CATALOG) $(SERVERS)
	kubectl apply --server-side -f $(CATALOG)

CHART := charts/server
HELM ?= helm
# Offline Helm defaults to the Kubernetes version it was built with.
CHART_KUBE_VERSIONS := 1.35.0 1.36.0 1.37.0
TEMPLATE = $(HELM) template test $(CHART) --kube-version $(firstword $(CHART_KUBE_VERSIONS))
.PHONY: chart package-chart
chart:
	$(HELM) lint --strict $(CHART) --set eulaAccepted=true
	@set -e; for kube in $(CHART_KUBE_VERSIONS); do \
		echo "Rendering $(CHART) for Kubernetes $$kube"; \
		$(HELM) template test $(CHART) --kube-version "$$kube" --set eulaAccepted=true >/dev/null; \
	done
	@if $(HELM) template test $(CHART) --kube-version 1.34.99 --set eulaAccepted=true >/dev/null 2>&1; then \
		echo "chart accepted Kubernetes 1.34"; exit 1; \
	fi
	HELM="$(HELM)" go test ./config ./catalog -run '^Test(HelmConfig|ChartReleaseImages|Pin)$$' -count=1
	@out=$$($(TEMPLATE) --set eulaAccepted=true --set image.repository=local/test --set image.tag=dev --set 'imagePullSecrets[0].name=demo-pull') && \
		echo "$$out" | grep -F 'image: "local/test:dev"' >/dev/null && echo "$$out" | grep -F 'name: demo-pull' >/dev/null
	$(MAKE) package-chart

package-chart:
	mkdir -p bin
	$(HELM) package charts/server -d bin
