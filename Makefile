IMG ?= tyk-sre-tool:dev
CLUSTER ?= tyk-sre
CHART = charts/tyk-sre-tool
# Always name the cluster, so a different current context is never touched.
KUBECTL = kubectl --context kind-$(CLUSTER)
CONTROLLER_GEN = go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.21.0
# Built with the local Go, because a linter built with an older Go cannot read this code.
GOLANGCI_LINT = go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0
# Downloads a real API server and etcd for the tests.
ENVTEST = go run sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.24.2-0.20261123162830-9bde55fd9c4c

.PHONY: help
help: ## Show the available targets
	@grep -hE '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F ':.*## ' '{printf "%-12s %s\n", $$1, $$2}'

.PHONY: cluster
cluster: ## Create the kind demo cluster with sample apps
	CLUSTER=$(CLUSTER) ./demo/setup.sh

.PHONY: generate
generate: ## Regenerate deepcopy code, CRDs and RBAC from the Go types, and copy them to the chart
	$(CONTROLLER_GEN) object paths=./api/...
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd paths=./... output:crd:artifacts:config=config/crd/bases
	cp config/crd/bases/*.yaml $(CHART)/crds/
	cp config/rbac/role.yaml config/rbac/leader_election_role.yaml $(CHART)/files/

.PHONY: build
build: generate ## Build the binary
	go build -o bin/manager ./cmd

.PHONY: test
test: generate ## Run the automated tests
	@# Go would reuse old results, because it cannot see the files that helm and kubectl read.
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use 1.36 --bin-dir $(CURDIR)/bin -p path)" go test -count=1 ./...

.PHONY: verify
verify: ## Run the integration tests on the demo cluster, with real traffic and rollouts
	CLUSTER=$(CLUSTER) go test -tags integration -count=1 -timeout 10m -v ./integration

.PHONY: lint
lint: ## Run the linters
	$(GOLANGCI_LINT) run

.PHONY: load
load: generate
	docker build -t $(IMG) .
	kind load docker-image $(IMG) --name $(CLUSTER)

.PHONY: deploy
deploy: load ## Build the image and deploy it to the demo cluster
	$(KUBECTL) apply -k config
	$(KUBECTL) -n tyk-sre-tool-system rollout restart deploy/tyk-sre-tool-controller-manager
	$(KUBECTL) -n tyk-sre-tool-system rollout status deploy/tyk-sre-tool-controller-manager --timeout=90s

.PHONY: deploy-helm
deploy-helm: load ## Deploy with the Helm chart instead, on a cluster without the tool
	helm --kube-context kind-$(CLUSTER) upgrade --install tyk-sre-tool $(CHART) \
		--namespace tyk-sre-tool-system --create-namespace --wait --timeout 90s
	$(KUBECTL) -n tyk-sre-tool-system rollout restart deploy/tyk-sre-tool-controller-manager
	$(KUBECTL) -n tyk-sre-tool-system rollout status deploy/tyk-sre-tool-controller-manager --timeout=90s

.PHONY: clean
clean: ## Remove the tool, its requests and the sample apps, but keep the cluster
	@# Requests go first: once their CRDs are gone, Kubernetes no longer cleans up the policies they own.
	@if $(KUBECTL) get crd workloadisolations.sre.tyk.io workloadhardenings.sre.tyk.io >/dev/null 2>&1; then \
		$(KUBECTL) delete workloadisolations,workloadhardenings --all --cascade=foreground --timeout=60s; fi
	$(KUBECTL) delete -k config --ignore-not-found
	$(KUBECTL) delete -f demo/isolation-policy.yaml -f demo/sample-apps.yaml -f demo/failing-app.yaml --ignore-not-found
	$(KUBECTL) delete namespace -l sre.tyk.io/integration-test=true

.PHONY: destroy
destroy: ## Delete the whole demo cluster
	kind delete cluster --name $(CLUSTER)
