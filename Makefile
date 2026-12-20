GOLANGCI_LINT_VERSION := v2.15.0
GOLANGCI_LINT := $(CURDIR)/bin/golangci-lint
DEV_DATABASE_URL := postgres://footfall:footfall@localhost:5432/footfall?sslmode=disable
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: generate build test cover lint lint-build fmt tidy dev docker

generate:
	go generate ./...

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/footfall-server ./cmd/footfall-server

test:
	go test -race ./...

cover:
	go test -race -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1

lint-build:
	GOBIN=$(CURDIR)/bin go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

lint:
	@test -x $(GOLANGCI_LINT) || $(MAKE) lint-build
	$(GOLANGCI_LINT) run ./...

fmt:
	@test -x $(GOLANGCI_LINT) || $(MAKE) lint-build
	$(GOLANGCI_LINT) fmt ./...

tidy:
	go mod tidy

dev:
	docker compose up -d --wait postgres
	DATABASE_URL="$(DEV_DATABASE_URL)" FOOTFALL_LOG_LEVEL=debug SENTRY_ENVIRONMENT=development go run ./cmd/footfall-server

docker:
	docker build --build-arg VERSION=$(VERSION) -t footfall-server:dev .
