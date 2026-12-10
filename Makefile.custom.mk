##@ Development

BINARY := connector-manager

.PHONY: build-linux-amd64
build-linux-amd64: ## Build the linux/amd64 binary the Dockerfile expects.
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s $(LDFLAGS)" -o $(BINARY)-linux-amd64 .

.PHONY: docker-build
docker-build: build-linux-amd64 ## Build a local dev image (TAG=connector-manager:dev).
	docker build --build-arg TARGETOS=linux --build-arg TARGETARCH=amd64 -t $(or $(TAG),connector-manager:dev) .

.PHONY: test-envtest
test-envtest: ## Run the tests against a real kube-apiserver (downloads one with setup-envtest).
	@assets="$$(go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25 use -p path)" && test -n "$$assets" \
		|| { echo "setup-envtest found no kube-apiserver" >&2; exit 1; }; \
		KUBEBUILDER_ASSETS="$$assets" go test ./... -run Envtest -count=1 -v

.PHONY: tools-doc
tools-doc: ## Regenerate docs/tools.md from the registered tools (TestToolsDocIsCurrent keeps it current).
	TOOLS_DOC_UPDATE=1 go test -count=1 -run TestToolsDocIsCurrent ./internal/api

.PHONY: openapi
openapi: ## Regenerate api/openapi.yaml from the REST operations (TestOpenAPIDocumentIsCurrent keeps it current).
	OPENAPI_UPDATE=1 go test -count=1 -run TestOpenAPIDocumentIsCurrent ./internal/api

##@ Helm

.PHONY: helm-lint
helm-lint: ## Lint the chart.
	helm lint helm/connector-manager -f helm/connector-manager/ci/ci-values.yaml

.PHONY: helm-template
helm-template: ## Render the chart with the CI values.
	helm template connector-manager helm/connector-manager -f helm/connector-manager/ci/ci-values.yaml
