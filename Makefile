.PHONY: all build build-dlq build-import build-replay test test-short coverage fuzz-seed fuzz-nightly fuzz-smoke conformance matrix lint arch clean tidy fmt vet docker-build docker-binary run check release-metadata-check release-check print-version help

APP_NAME              ?= remilia

# 版本号只从 v2 版本线 tag 派生（#257）；没有匹配 tag 时显式回落到 dev（#387）。
# 使用 `git tag --list` 而不是 `git describe`，缺失 tag 时不会向 stderr 打印 fatal；
# 变量是递归求值，`make clean`/`help` 不会触发版本探测，也无需平台相关的重定向语法。
DIST_TAG              ?= $(firstword $(shell git tag --list "remilia-v2*" --sort=-version:refname))
FRAMEWORK_TAG         ?= $(firstword $(shell git tag --list "v2.*" --sort=-version:refname))
VERSION               ?= $(if $(DIST_TAG),$(patsubst remilia-v%,%,$(DIST_TAG)),$(if $(FRAMEWORK_TAG),$(patsubst v%,%,$(FRAMEWORK_TAG)),dev))
FRAMEWORK_VERSION     ?= $(if $(FRAMEWORK_TAG),$(FRAMEWORK_TAG),dev)
GIT_COMMIT            ?= $(if $(shell git rev-parse --verify --quiet --short HEAD),$(shell git rev-parse --verify --quiet --short HEAD),unknown)
ifeq ($(OS),Windows_NT)
BIN_SUFFIX            := .exe
BUILD_TIME            ?= $(shell powershell -NoProfile -Command "Get-Date -Format 'yyyy-MM-ddTHH:mm:ssZ'")
else
BIN_SUFFIX            :=
BUILD_TIME            ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
endif

# #257：同时注入 distribution/framework 两条版本线，并保留 legacy main.version 兼容字段。
LDFLAGS                = -s -w \
	-X main.version=$(VERSION) \
	-X main.distributionVersion=$(VERSION) \
	-X main.frameworkVersion=$(FRAMEWORK_VERSION) \
	-X main.commit=$(GIT_COMMIT) \
	-X main.date=$(BUILD_TIME)

CGO_ENABLED ?= 0
export CGO_ENABLED
GO          ?= go
FUZZTIME    ?= 20s

help:
	@echo "Usage:"
	@echo "  make build        - Build bin/remilia"
	@echo "  make build-dlq    - Build bin/remilia-dlq"
	@echo "  make build-import - Build bin/remilia-import (v1 permission/ACL import)"
	@echo "  make build-replay - Build bin/remilia-replay (offline spool replay)"
	@echo "  make print-version - Print derived distribution/framework versions (fallback: dev)"
	@echo "  make test         - Run tests with race detection"
	@echo "  make test-short   - Run tests without -race (faster)"
	@echo "  make coverage     - Run full race/shuffle tests and write coverage-summary.json"
	@echo "  make fuzz-seed    - Run only deterministic Go fuzz seed corpora"
	@echo "  make fuzz-nightly - Run bounded fuzzing per target (FUZZ_TIME=15s)"
	@echo "  make fuzz-smoke   - Run short native Fuzz smoke targets (FUZZTIME=$(FUZZTIME))"
	@echo "  make conformance  - Run the transport adapter conformance suite"
	@echo "  make matrix       - Regenerate docs/notes/44-capability-matrix.md"
	@echo "  make lint         - Run golangci-lint"
	@echo "  make arch         - Run architecture/layering checks (tools/archlint)"
	@echo "  make fmt          - go fmt + go fix"
	@echo "  make vet          - go vet"
	@echo "  make check        - validate config.v2.yaml (if present)"
	@echo "  make docker-build - Build the container image"
	@echo "  make run          - Run the bot with config.v2.yaml"
	@echo "  make release-metadata-check - Validate release metadata without requiring git tags"
	@echo "  make release-check TAG=<tag> - Validate a framework/distribution tag locally"
	@echo "  make clean        - Remove build artifacts"

all: tidy fmt vet arch test build

# print-version 不依赖其它目标，供测试和发布前检查确认两条版本线的显式回落值。
print-version:
	@echo distribution=$(VERSION)
	@echo framework=$(FRAMEWORK_VERSION)

build:
	$(GO) build -trimpath -ldflags="$(LDFLAGS)" -o bin/$(APP_NAME)$(BIN_SUFFIX) ./cmd/remilia

build-dlq:
	$(GO) build -trimpath -ldflags="-s -w" -o bin/remilia-dlq$(BIN_SUFFIX) ./cmd/remilia-dlq

build-import:
	$(GO) build -trimpath -ldflags="-s -w" -o bin/remilia-import$(BIN_SUFFIX) ./cmd/remilia-import

build-replay:
	$(GO) build -trimpath -ldflags="$(LDFLAGS)" -o bin/remilia-replay$(BIN_SUFFIX) ./cmd/remilia-replay

test:
	$(GO) test -count=1 -race -shuffle=on -p 4 -timeout 300s ./...

test-short:
	$(GO) test -count=1 -shuffle=on -p 4 -timeout 300s ./...

fuzz-seed:
	$(GO) test -count=1 -run '^Fuzz' -p 4 -timeout 180s ./...

FUZZ_TIME ?= 15s
fuzz-nightly:
	node scripts/run-fuzz.mjs --fuzz-time=$(FUZZ_TIME) $(if $(FUZZ_PKGS),--pkgs $(FUZZ_PKGS))
# 覆盖率策略见 docs/v2/testing.md 6.4：整体趋势 advisory、无全仓硬阈值；
# CI 的阻塞检查还会要求 Redis/etcd services 下的服务测试没有被跳过。
coverage:
	node scripts/run-go-test.mjs --results test-results.jsonl \
		-count=1 -race -shuffle=on -p 4 -coverprofile=coverage.out \
		-covermode=atomic -timeout 300s ./...
	node scripts/check-test-quality.mjs --profile coverage.out \
		--results test-results.jsonl --label local-coverage --summary coverage-summary.json

fuzz-smoke:
	node scripts/fuzz-smoke.mjs --out fuzz-smoke.json --fuzztime $(FUZZTIME)

conformance:
	$(GO) test -count=1 -race -shuffle=on ./transport/conformance/...

matrix:
	$(GO) run ./cmd/transport-matrix -out docs/notes/44-capability-matrix.md

lint:
	golangci-lint run ./...

arch:
	$(GO) run ./tools/archlint -root .

fmt:
	$(GO) fmt ./...
	$(GO) fix ./...

vet:
	$(GO) vet ./...

tidy:
	$(GO) mod tidy

check: build
	./bin/$(APP_NAME)$(BIN_SUFFIX) --config=config.v2.yaml --check

# #384：本地镜像上下文布局与 dockers_v2 保持一致（<ctx>/<platform>/remilia），
# 构建上下文固定为 build/，其下的 build/linux/amd64/remilia 不被根 .dockerignore 排除。
# 通过递归 make 的命令行变量导出 GOOS/GOARCH/CGO_ENABLED，兼容 cmd 与 POSIX shell。
docker-build:
	$(MAKE) --no-print-directory docker-binary GOOS=linux GOARCH=amd64 CGO_ENABLED=0
	docker build -f Dockerfile --build-arg TARGETPLATFORM=linux/amd64 -t remilia:dev build

docker-binary:
	$(GO) build -trimpath -ldflags="$(LDFLAGS)" -o build/linux/amd64/remilia ./cmd/remilia

run:
	$(GO) run ./cmd/remilia --config=config.v2.yaml

release-metadata-check:
	node scripts/check-release-metadata.mjs

release-check:
ifndef TAG
	$(error TAG is required: make release-check TAG=remilia-v2.0.1)
endif
	node scripts/check-release-tags.mjs --tag "$(TAG)"

clean:
	@echo "Cleaning..."
	@git clean -fdqX -- bin build
