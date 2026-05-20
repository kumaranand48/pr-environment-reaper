.PHONY: help build test run docker-build docker-push clean mod-tidy fmt vet lint

BINARY_NAME=pr-environment-reaper
DOCKER_IMAGE=your-registry/pr-environment-reaper
VERSION?=latest
NAMESPACE=devops

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-20s\033[0m %s\n", $$1, $$2}'

build: ## Build the Go binary
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -a -installsuffix cgo -ldflags="-w -s" -o $(BINARY_NAME) .

test: ## Run tests
	go test -v ./...

run: ## Run locally (requires kubeconfig, GITHUB_TOKEN, GITHUB_REPO, GITOPS_REPO_URL env vars)
	@echo "Required env vars: GITHUB_TOKEN, GITHUB_REPO, GITOPS_REPO_URL"
	@echo "Optional: GITOPS_SSH_KEY_PATH (default: /etc/gitops/ssh-key)"
	go run main.go \
		--kubeconfig=${HOME}/.kube/config \
		--dry-run=true \
		--reconcile-interval=1m \
		--v=4

run-dry: ## Run in dry-run mode locally
	go run main.go \
		--kubeconfig=${HOME}/.kube/config \
		--dry-run=true \
		--reconcile-interval=5m \
		--v=2

docker-build: ## Build Docker image
	docker build -t $(DOCKER_IMAGE):$(VERSION) .
	docker tag $(DOCKER_IMAGE):$(VERSION) $(DOCKER_IMAGE):latest

docker-push: docker-build ## Build and push Docker image
	docker push $(DOCKER_IMAGE):$(VERSION)
	docker push $(DOCKER_IMAGE):latest

logs: ## View controller logs
	kubectl logs -f deployment/pr-environment-reaper -n $(NAMESPACE)

restart: ## Restart controller
	kubectl rollout restart deployment/pr-environment-reaper -n $(NAMESPACE)

clean: ## Clean build artifacts
	rm -f $(BINARY_NAME)
	go clean

mod-tidy: ## Tidy Go modules
	go mod tidy

fmt: ## Format Go code
	go fmt ./...

vet: ## Run go vet
	go vet ./...

lint: fmt vet ## Run linters

all: lint test build docker-build ## Run all checks and build
