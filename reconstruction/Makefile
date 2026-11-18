# caiwu/reconstruction — 统一命令入口
#
# 硬规则（《重构任务文档》第二节）：
#   - 所有操作走 `make <target>`，不依赖个人记忆的散装命令
#   - 生成物提交入库，CI 断言「重新生成后无 diff」
#   - `make bootstrap && make up && make migrate-up && make run-api` 必须在新机器跑通
#
# 关于 GOSUMDB：`go.mod` 要求 go 1.26.11（修 13 个 stdlib 漏洞）。
# 若开发机设了 `GOSUMDB=off`（国内镜像常见），Go 每次拉 toolchain 都会因
# 「checksum database disabled」失败。这里显式设为官方 sumdb，使构建不依赖个人配置。
# 若网络无法访问 sum.golang.org，改用 `GOSUMDB=sum.golang.google.cn`。
export GOSUMDB ?= sum.golang.org

SHELL := /bin/bash
.DEFAULT_GOAL := help

MODULE      := caiwu/reconstruction
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT      ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_TIME  ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS     := -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.buildTime=$(BUILD_TIME)

# 工具版本锁定（ADR-005：oapi-codegen 必须 >= v2.8 才支持 OpenAPI 3.1）
OAPI_CODEGEN_VERSION := v2.8.2
GOLANGCI_VERSION     := v1.62.2
SQLC_VERSION         := v1.31.1

BIN_DIR := bin

.PHONY: help
help: ## 显示可用目标
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
	  awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-22s\033[0m %s\n", $$1, $$2}'

# ─────────────────────────────────────────────
# 环境准备
# ─────────────────────────────────────────────

.PHONY: bootstrap
bootstrap: ## 安装工具链与依赖（新机器第一步）
	go mod download
	go install github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@$(OAPI_CODEGEN_VERSION)
	go install github.com/golang-migrate/migrate/v4/cmd/migrate@latest
	go install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)
	go install golang.org/x/vuln/cmd/govulncheck@latest
	@echo "bootstrap done. 确保 PATH 包含 $$(go env GOPATH)/bin"

.PHONY: up
up: ## 起本地依赖（MySQL + Redis）
	docker compose up -d
	@echo "waiting for healthy..."
	@docker compose ps

.PHONY: down
down: ## 停本地依赖
	docker compose down

# ─────────────────────────────────────────────
# 代码生成（生成物入库；CI 断言无 diff）
# ─────────────────────────────────────────────

.PHONY: generate
generate: generate-api generate-db ## 生成全部代码

.PHONY: generate-api
generate-api: ## OpenAPI → Go（oapi-codegen）
	@mkdir -p internal/gen
	oapi-codegen --version | grep -q "$(OAPI_CODEGEN_VERSION)" || \
	  { echo "ERROR: 需要 oapi-codegen $(OAPI_CODEGEN_VERSION)（OpenAPI 3.1 支持要求）"; exit 1; }
	oapi-codegen -config oapi-codegen.yaml api/openapi.yaml

.PHONY: generate-db
generate-db: ## SQL → Go（sqlc）
	sqlc generate

.PHONY: generate-check
generate-check: ## CI 用：重新生成后断言无 diff
	@$(MAKE) generate
	@# 已跟踪文件的改动
	@git diff --exit-code -- internal/gen db/gen || \
	  { echo "ERROR: 生成物与提交内容不一致，请运行 make generate 并提交"; exit 1; }
	@# 未跟踪的生成物（新增文件忘提交）：git diff 捕获不到，必须单独查
	@untracked=$$(git ls-files --others --exclude-standard -- internal/gen db/gen); \
	  if [ -n "$$untracked" ]; then \
	    echo "ERROR: 以下生成物未被 git 跟踪，请 git add 并提交："; echo "$$untracked"; exit 1; \
	  fi

# ─────────────────────────────────────────────
# 构建
# ─────────────────────────────────────────────

# 生产构建参数（**无 Docker 直接跑二进制时必须显式设置**）：
#
#   CGO_ENABLED=0  → 纯静态二进制，不依赖 glibc / libnss / libresolv。
#                    本机默认 CGO_ENABLED=1（会链系统库），交叉编译到 Linux
#                    服务器时若为 1，二进制在目标机上会因缺库而无法启动。
#   GOOS=linux     → 部署目标是 Linux（systemd）
#   -trimpath      → 去掉本机绝对路径，构建可复现
#   -s -w          → 去符号表与调试信息（体积约减 30%，panic 栈仍可用）
PROD_ENV := CGO_ENABLED=0 GOOS=linux
PROD_LDFLAGS := -s -w $(LDFLAGS)
PROD_BIN_DIR := $(BIN_DIR)/linux-amd64

.PHONY: build
build: ## 构建本机二进制（开发用；不是生产产物）
	@mkdir -p $(BIN_DIR)
	go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/api ./cmd/api
	go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/worker ./cmd/worker
	go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/scheduler ./cmd/scheduler
	go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/vnc-relay ./cmd/vnc-relay
	go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/etl ./cmd/etl

.PHONY: build-prod
build-prod: ## 生产构建：CGO_ENABLED=0 + GOOS=linux + trimpath + 去符号（部署到 systemd 用这个）
	@mkdir -p $(PROD_BIN_DIR)
	@for cmd in api worker scheduler vnc-relay etl; do \
	  echo "building $$cmd..."; \
	  $(PROD_ENV) go build -trimpath -ldflags "$(PROD_LDFLAGS)" \
	    -o $(PROD_BIN_DIR)/$$cmd ./cmd/$$cmd || exit 1; \
	done
	@echo "产物：$(PROD_BIN_DIR)/"
	@ls -lh $(PROD_BIN_DIR)
	@# 断言「纯静态」：file 输出应含 "statically linked"，且 ldd 报 "not a dynamic executable"
	@for cmd in api worker scheduler vnc-relay etl; do \
	  f=$(PROD_BIN_DIR)/$$cmd; \
	  if command -v file >/dev/null 2>&1; then \
	    file $$f | grep -q "statically linked" || \
	      { echo "ERROR: $$f 不是静态链接（生产机可能缺库）"; file $$f; exit 1; }; \
	  fi; \
	done
	@echo "✅ 全部为静态链接二进制"

.PHONY: build-verify-static
build-verify-static: ## 校验 build-prod 产物是否真的静态（CI 用）
	@for cmd in api worker scheduler vnc-relay etl; do \
	  f=$(PROD_BIN_DIR)/$$cmd; \
	  [ -f $$f ] || { echo "ERROR: 缺少 $$f，请先 make build-prod"; exit 1; }; \
	  if command -v ldd >/dev/null 2>&1; then \
	    ldd $$f 2>&1 | grep -q "not a dynamic executable\|not found" || \
	      { echo "ERROR: $$f 有动态依赖"; ldd $$f; exit 1; }; \
	  fi; \
	done
	@echo "✅ 静态链接校验通过"

.PHONY: run-api
run-api: ## 本地起 HTTP 服务
	go run ./cmd/api

# ─────────────────────────────────────────────
# 质量门禁（CI 全绿才允许合并）
# ─────────────────────────────────────────────

.PHONY: fmt
fmt: ## 格式化（会改写文件；不要放进门禁）
	gofmt -w -s .
	@command -v goimports >/dev/null && goimports -w . || true

.PHONY: fmt-check
fmt-check: ## 只检查格式，不改写工作树（门禁用）
	@unformatted=$$(gofmt -l -s . 2>/dev/null); \
	  if [ -n "$$unformatted" ]; then \
	    echo "ERROR: 以下文件未格式化，请运行 make fmt："; echo "$$unformatted"; exit 1; \
	  fi

.PHONY: lint
lint: ## golangci-lint（全量 linter）
	golangci-lint run ./...

.PHONY: vet
vet: ## go vet
	go vet ./...

.PHONY: test
test: ## 单元测试
	go test ./... -count=1

.PHONY: test-race
test-race: ## 单元测试（含竞态检测）
	go test ./... -count=1 -race

.PHONY: cover
cover: ## 覆盖率（核心域门槛 80%）
	go test ./... -coverprofile=coverage.out -covermode=atomic
	go tool cover -func=coverage.out | tail -1

.PHONY: vuln
vuln: ## 依赖漏洞扫描
	govulncheck ./...

.PHONY: check
check: fmt-check vet lint test ## 一键本地门禁（≈CI；只检查，不改写工作树）

# ─────────────────────────────────────────────
# 数据库迁移
# ─────────────────────────────────────────────

DB_DSN ?= mysql://$(DB_USER):$(DB_PASSWORD)@tcp($(DB_HOST):$(DB_PORT))/$(DB_NAME)

.PHONY: migrate-up
migrate-up: ## 执行全部迁移
	migrate -path db/migrations -database "$(DB_DSN)" up

.PHONY: migrate-down
migrate-down: ## 回滚一步
	migrate -path db/migrations -database "$(DB_DSN)" down 1

.PHONY: migrate-version
migrate-version: ## 当前迁移版本
	migrate -path db/migrations -database "$(DB_DSN)" version

# ─────────────────────────────────────────────
# 容器与部署
# ─────────────────────────────────────────────

.PHONY: docker-build
docker-build: ## 构建镜像（多阶段 → distroless）
	docker build \
	  --build-arg VERSION=$(VERSION) \
	  --build-arg COMMIT=$(COMMIT) \
	  --build-arg BUILD_TIME=$(BUILD_TIME) \
	  -t caiwu/reconstruction:$(VERSION) .

# ─────────────────────────────────────────────
# 清理
# ─────────────────────────────────────────────

.PHONY: clean
clean: ## 清理构建产物
	rm -rf $(BIN_DIR) coverage.out
	go clean -testcache
