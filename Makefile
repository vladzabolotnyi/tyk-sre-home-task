IMG ?= tyk-sre-tool:dev
CLUSTER ?= tyk-sre
# Always name the cluster, so a different current context is never touched.
KUBECTL = kubectl --context kind-$(CLUSTER)
CONTROLLER_GEN = go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.21.0
# Built with the local Go, because a linter built with an older Go cannot read this code.
GOLANGCI_LINT = go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0
# Downloads a real API server and etcd for the tests.
ENVTEST = go run sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.24.2-0.20261123162830-9bde55fd9c4c

.PHONY: help
help: ## Show the available targets
	@grep -hE '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F ':.*## ' '{printf "%-10s %s\n", $$1, $$2}'

.PHONY: cluster
cluster: ## Create the kind demo cluster with sample apps
	./demo/setup.sh

.PHONY: generate
generate: ## Regenerate deepcopy code, CRDs and RBAC from the Go types
	$(CONTROLLER_GEN) object paths=./api/...
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd paths=./... output:crd:artifacts:config=config/crd/bases

.PHONY: build
build: generate ## Build the binary
	go build -o bin/manager ./cmd

.PHONY: test
test: generate ## Run the automated tests
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use 1.36 --bin-dir $(CURDIR)/bin -p path)" go test ./...

.PHONY: lint
lint: ## Run the linters
	$(GOLANGCI_LINT) run

.PHONY: deploy
deploy: generate ## Build the image and deploy it to the demo cluster
	docker build -t $(IMG) .
	kind load docker-image $(IMG) --name $(CLUSTER)
	$(KUBECTL) apply -k config/default
	$(KUBECTL) -n tyk-sre-tool-system rollout restart deploy/tyk-sre-tool-controller-manager
	$(KUBECTL) -n tyk-sre-tool-system rollout status deploy/tyk-sre-tool-controller-manager --timeout=90s

.PHONY: undeploy
undeploy: ## Remove the tool; this also deletes its CRDs and every object of those kinds
	$(KUBECTL) delete -k config/default --ignore-not-found
