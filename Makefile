.PHONY: all build build-dlq test test-short conformance matrix lint clean tidy fmt vet docker-build run check release-check help

APP_NAME              ?= remilia
RAW_VERSION           ?= $(shell git describe --tags --match "remilia-v*" --always --dirty)
RAW_FRAMEWORK_VERSION ?= $(shell git describe --tags --match "v2.*" --abbrev=0)
VERSION               ?= $(if $(RAW_VERSION),$(patsubst remilia-v%,%,$(RAW_VERSION)),dev)
FRAMEWORK_VERSION     ?= $(if $(RAW_FRAMEWORK_VERSION),$(RAW_FRAMEWORK_VERSION),dev)
GIT_COMMIT            ?= $(shell git rev-parse --short HEAD 2>NUL || echo "unknown")
BUILD_TIME            ?= $(shell powershell -Command "Get-Date -Format 'yyyy-MM-ddTHH:mm:ssZ'" 2>NUL || date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS               := -s -w \
	-X main.version=$(VERSION) \
	-X main.distributionVersion=$(VERSION) \
	-X main.frameworkVersion=$(FRAMEWORK_VERSION) \
	-X main.commit=$(GIT_COMMIT) \
	-X main.date=$(BUILD_TIME)

CGO_ENABLED ?= 0
GO          ?= go
ifeq ($(OS),Windows_NT)
BIN_SUFFIX  := .exe
GO_BUILD    := set CGO_ENABLED=$(CGO_ENABLED) && $(GO) build -trimpath -ldflags="$(LDFLAGS)"
else
BIN_SUFFIX  :=
GO_BUILD    := CGO_ENABLED=$(CGO_ENABLED) $(GO) build -trimpath -ldflags="$(LDFLAGS)"
endif

help:
	@echo "Usage:"
	@echo "  make build        - Build bin/remilia"
	@echo "  make build-dlq    - Build bin/remilia-dlq"
	@echo "  make build-import - Build bin/remilia-import (v1 permission/ACL import)"
	@echo "  make build-replay - Build bin/remilia-replay (offline spool replay)"
	@echo "  make test         - Run tests with race detection"
	@echo "  make test-short   - Run tests without -race (faster)"
	@echo "  make conformance  - Run the transport adapter conformance suite"
	@echo "  make matrix       - Regenerate docs/notes/44-capability-matrix.md"
	@echo "  make lint         - Run golangci-lint"
	@echo "  make fmt          - go fmt + go fix"
	@echo "  make vet          - go vet"
	@echo "  make check        - validate config.v2.yaml (if present)"
	@echo "  make docker-build - Build the container image"
	@echo "  make run          - Run the bot with config.v2.yaml"
	@echo "  make release-check TAG=<tag> - Validate a framework/distribution tag locally"
	@echo "  make clean        - Remove build artifacts"

all: tidy fmt vet test build

build:
	$(GO_BUILD) -o bin/$(APP_NAME)$(BIN_SUFFIX) ./cmd/remilia

build-dlq:
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build -trimpath -ldflags="-s -w" -o bin/remilia-dlq$(BIN_SUFFIX) ./cmd/remilia-dlq

build-import:
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build -trimpath -ldflags="-s -w" -o bin/remilia-import$(BIN_SUFFIX) ./cmd/remilia-import

build-replay:
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build -trimpath -ldflags="-s -w" -o bin/remilia-replay$(BIN_SUFFIX) ./cmd/remilia-replay

test:
	$(GO) test -count=1 -race -shuffle=on -p 4 -timeout 300s ./...

test-short:
	$(GO) test -count=1 -shuffle=on -p 4 -timeout 300s ./...

conformance:
	$(GO) test -count=1 -race -shuffle=on ./transport/conformance/...

matrix:
	$(GO) run ./cmd/transport-matrix -out docs/notes/44-capability-matrix.md

lint:
	golangci-lint run ./...

fmt:
	$(GO) fmt ./...
	$(GO) fix ./...

vet:
	$(GO) vet ./...

tidy:
	$(GO) mod tidy

check: build
	./bin/$(APP_NAME)$(BIN_SUFFIX) --config=config.v2.yaml --check

docker-build:
	mkdir -p dist/linux/amd64
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o dist/linux/amd64/remilia ./cmd/remilia
	docker build --build-arg TARGETPLATFORM=linux/amd64 -t remilia:dev .

run:
	$(GO) run ./cmd/remilia --config=config.v2.yaml

release-check:
ifndef TAG
	$(error TAG is required: make release-check TAG=remilia-v2.0.1)
endif
	node scripts/check-release-tags.mjs --tag "$(TAG)"

clean:
	@echo "Cleaning..."
ifeq ($(OS),Windows_NT)
	@if exist bin rmdir /s /q bin
else
	@rm -rf bin
endif
