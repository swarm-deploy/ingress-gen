GO ?= go
GOLANGCI_LINT ?= golangci-lint
VERSION ?= dev
BUILD_TIME ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
IMAGE ?= ingress-gen:e2e
NGINX_IMAGE := nginx:1.31.11-alpine

.PHONY: build test lint check e2e
build:
	$(GO) build -trimpath -ldflags '-X main.version=$(VERSION) -X main.buildTime=$(BUILD_TIME)' -o bin/ingress-gen ./cmd/ingress-gen

test:
	$(GO) test ./...
	$(GO) -C pkg/httproutes test ./...

lint:
	$(GOLANGCI_LINT) run
	$(GOLANGCI_LINT) fmt --diff
	cd pkg/httproutes && $(GOLANGCI_LINT) run
	cd pkg/httproutes && $(GOLANGCI_LINT) fmt --diff

check: lint test build
	bash scripts/check-cli.sh "$(CURDIR)/bin/ingress-gen"
	bash scripts/check-action.sh

e2e:
	bash scripts/e2e.sh "$(IMAGE)" "$(NGINX_IMAGE)" "$(GO)"
