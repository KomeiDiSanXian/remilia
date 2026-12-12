.PHONY: all build build-dlq test test-short lint clean tidy fmt vet docker-build run check print-version help

APP_NAME    ?= remilia
ifeq ($(OS),Windows_NT)
NULL_DEV    := NUL
BIN_SUFFIX  := .exe
else
NULL_DEV    := /dev/null
BIN_SUFFIX  :=
endif

# #257：只从 v2 版本线派生版本号。仓库历史上仍有 v1 标签（如 v1.83.1），
# 不能让本地 Makefile 构建的 v2 二进制报告 v1.*。
DIST_TAG          := $(shell git describe --tags --match 'remilia-v2*' --dirty 2>$(NULL_DEV))
FRAMEWORK_TAG     := $(shell git describe --tags --match 'v2*' --dirty 2>$(NULL_DEV))
VERSION           ?= $(if $(DIST_TAG),$(patsubst remilia-%,%,$(DIST_TAG)),$(if $(FRAMEWORK_TAG),$(FRAMEWORK_TAG),dev))
FRAMEWORK_VERSION ?= $(if $(FRAMEWORK_TAG),$(FRAMEWORK_TAG),dev)
GIT_COMMIT  ?= $(shell git rev-parse --short HEAD 2>$(NULL_DEV) || echo "unknown")
BUILD_TIME  ?= $(shell powershell -Command "Get-Date -Format 'yyyy-MM-ddTHH:mm:ssZ'" 2>$(NULL_DEV) || date -u +%Y-%m-%dT%H:%M:%SZ)
# 同时注入 distribution/framework 两条版本线，和 GoReleaser 的 ldflags 对齐（#245/#257）。
LDFLAGS     := -s -w -X main.version=$(VERSION) -X main.frameworkVersion=$(FRAMEWORK_VERSION) -X main.commit=$(GIT_COMMIT) -X main.date=$(BUILD_TIME)

CGO_ENABLED ?= 0
GO          ?= go
ifeq ($(OS),Windows_NT)
GO_BUILD    := set CGO_ENABLED=$(CGO_ENABLED) && $(GO) build -trimpath -ldflags="$(LDFLAGS)"
else
GO_BUILD    := CGO_ENABLED=$(CGO_ENABLED) $(GO) build -trimpath -ldflags="$(LDFLAGS)"
endif

help:
	@echo "Usage:"
	@echo "  make build        - Build bin/remilia"
	@echo "  make build-dlq    - Build bin/remilia-dlq"
	@echo "  make build-import - Build bin/remilia-import (v1 permission/ACL import)"
	@echo "  make test         - Run tests with race detection"
	@echo "  make test-short   - Run tests without -race (faster)"
	@echo "  make lint         - Run golangci-lint"
	@echo "  make fmt          - go fmt + go fix"
	@echo "  make vet          - go vet"
	@echo "  make check        - validate config.v2.yaml (if present)"
	@echo "  make print-version - print derived distribution/framework versions"
	@echo "  make docker-build - Build the container image"
	@echo "  make run          - Run the bot with config.v2.yaml"
	@echo "  make clean        - Remove build artifacts"

all: tidy fmt vet test build

print-version:
	@echo distribution=$(VERSION)
	@echo framework=$(FRAMEWORK_VERSION)

build:
	$(GO_BUILD) -o bin/$(APP_NAME)$(BIN_SUFFIX) ./cmd/remilia

build-dlq:
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build -trimpath -ldflags="-s -w" -o bin/remilia-dlq$(BIN_SUFFIX) ./cmd/remilia-dlq

build-import:
	CGO_ENABLED=$(CGO_ENABLED) $(GO) build -trimpath -ldflags="-s -w" -o bin/remilia-import$(BIN_SUFFIX) ./cmd/remilia-import

test:
	$(GO) test -count=1 -race -shuffle=on -p 4 -timeout 300s ./...

test-short:
	$(GO) test -count=1 -shuffle=on -p 4 -timeout 300s ./...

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

clean:
	@echo "Cleaning..."
ifeq ($(OS),Windows_NT)
	@if exist bin rmdir /s /q bin
else
	@rm -rf bin
endif
