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
MIGRATE_VERSION      := v4.20.1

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
	@# -tags mysql 不能省：golang-migrate 的 MySQL 驱动在 database/mysql 包下，
	@# CLI 不带你装了也用不了（报 unknown driver）。这是 OPS-MAKE-MIGRATE 的坑之一。
	go install -tags 'mysql' github.com/golang-migrate/migrate/v4/cmd/migrate@$(MIGRATE_VERSION)
	go install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)
	go install golang.org/x/vuln/cmd/govulncheck@latest
	@echo "bootstrap done. Ensure PATH contains $$(go env GOPATH)/bin"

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
	@# 版本门槛必须写成**单行** recipe：开发机是 Windows + mingw32-make（无 make），
	@# 它不处理「行尾反斜杠续行」，会把 `\` 与换行原样喂给 sh，recipe 报 unexpected EOF。
	@oapi-codegen --version | grep -q "$(OAPI_CODEGEN_VERSION)" || { echo "ERROR: need oapi-codegen $(OAPI_CODEGEN_VERSION) (OpenAPI 3.1 support required)"; exit 1; }
	@# 先删再写：Windows 上若编辑器/杀毒/搜索索引把生成物映射进内存，
	@# oapi-codegen 原地覆盖会报 "user-mapped section open" 而失败。
	@# 生成物是可复现产物，删除后立即重建，不存在数据丢失风险。
	@rm -f internal/gen/api.gen.go
	oapi-codegen -config oapi-codegen.yaml api/openapi.yaml

.PHONY: generate-db
generate-db: ## SQL → Go（sqlc）
	sqlc generate

.PHONY: generate-check
generate-check: ## CI 用：重新生成后断言无 diff
	@$(MAKE) generate
	@# 已跟踪文件的改动（单行，原因见 generate-api 上方注释）
	@git diff --exit-code -- internal/gen db/gen || { echo "ERROR: generated code differs from committed copy; run make generate and commit"; exit 1; }
	@# 未跟踪的生成物（新增文件忘提交）：git diff 捕获不到，必须单独查
	@untracked=$$(git ls-files --others --exclude-standard -- internal/gen db/gen); if [ -n "$$untracked" ]; then echo "ERROR: untracked generated files (git add them):"; echo "$$untracked"; exit 1; fi

.PHONY: contract-check
contract-check: ## 契约 ↔ 路由表双向核对（ENGINEERING.md 门禁第 4 条）
	@# 这是该门禁此前唯一缺失的实现：generate-check 只断言「生成物可由 spec 复现」，
	@# 从不检查「spec 与运行期路由一致」。命令同时被 cmd/spectest 的测试覆盖，
	@# 因此 `go test ./...` 也会跑它；这里的 Make 目标只是给人用的快捷入口。
	go run ./cmd/spectest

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
	@# recipe 一律单行：Windows 的 mingw32-make 把「反斜杠+换行」原样交给 sh（GNU make
	@# 在 DOS/Windows 上的既定行为），多行写法会直接报语法错误。
	@for cmd in api worker scheduler vnc-relay etl; do echo "building $$cmd..."; $(PROD_ENV) go build -trimpath -ldflags "$(PROD_LDFLAGS)" -o $(PROD_BIN_DIR)/$$cmd ./cmd/$$cmd || exit 1; done
	@echo "artifacts: $(PROD_BIN_DIR)/"
	@ls -lh $(PROD_BIN_DIR)
	@# 断言「纯静态」：file 输出应含 "statically linked"
	@for cmd in api worker scheduler vnc-relay etl; do f=$(PROD_BIN_DIR)/$$cmd; if command -v file >/dev/null 2>&1; then file $$f | grep -q "statically linked" || { echo "ERROR: $$f is not statically linked"; file $$f; exit 1; }; fi; done
	@echo "OK: all binaries are statically linked"

.PHONY: build-verify-static
build-verify-static: ## 校验 build-prod 产物是否真的静态（CI 用）
	@for cmd in api worker scheduler vnc-relay etl; do f=$(PROD_BIN_DIR)/$$cmd; [ -f $$f ] || { echo "ERROR: missing $$f; run make build-prod first"; exit 1; }; if command -v ldd >/dev/null 2>&1; then ldd $$f 2>&1 | grep -q "not a dynamic executable\|not found" || { echo "ERROR: $$f has dynamic dependencies"; ldd $$f; exit 1; }; fi; done
	@echo "OK: static-link check passed"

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
	@unformatted=$$(gofmt -l -s . 2>/dev/null); if [ -n "$$unformatted" ]; then echo "ERROR: unformatted files (run make fmt):"; echo "$$unformatted"; exit 1; fi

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

# 迁移用的 DSN 变量。
#
# 为什么必须给默认值：此前只有 DB_DSN 拼接式，DB_USER/DB_PASSWORD/DB_HOST/
# DB_PORT/DB_NAME 全无定义，展开成 `mysql://:@tcp(:)/`，make migrate-up 必失败。
# 默认值与 internal/platform/config 一致（127.0.0.1 / 3306 / caiwu），
# 与 docker-compose.yml 的本地依赖也一致，新机器 bootstrap 后可直接用。
DB_HOST     ?= 127.0.0.1
DB_PORT     ?= 3306
DB_USER     ?= caiwu
DB_PASSWORD ?= caiwu
DB_NAME     ?= caiwu
# DSN 协议：golang-migrate 用 mysql://。**必须带 multiStatements=true**——
# 一个 .up.sql 里有多条 DDL，缺它时第二条语句即语法错误（官方 README 明写）。
DB_DSN ?= mysql://$(DB_USER):$(DB_PASSWORD)@tcp($(DB_HOST):$(DB_PORT))/$(DB_NAME)?multiStatements=true

.PHONY: migrate-up
migrate-up: ## 执行全部迁移（走 etl migrate，与部署脚本同一条路径）
	@# 与 deploy.sh / runbook 用同一个二进制，避免「本地 make 能过、服务器 CLI 不能」。
	@# env 传入方式：`make migrate-up DB_PASSWORD=xxx`——不要在 Makefile 里写死密钥。
	@DB_HOST=$(DB_HOST) DB_PORT=$(DB_PORT) DB_USER=$(DB_USER) DB_PASSWORD=$(DB_PASSWORD) DB_NAME=$(DB_NAME) 	  go run ./cmd/etl migrate up --dir db/migrations

.PHONY: migrate-down
migrate-down: ## 回滚一步（财务域迁移会被 etl 拒绝，见红线）
	@DB_HOST=$(DB_HOST) DB_PORT=$(DB_PORT) DB_USER=$(DB_USER) DB_PASSWORD=$(DB_PASSWORD) DB_NAME=$(DB_NAME) 	  go run ./cmd/etl migrate down --yes --dir db/migrations

.PHONY: migrate-version
migrate-version: ## 当前迁移版本
	@DB_HOST=$(DB_HOST) DB_PORT=$(DB_PORT) DB_USER=$(DB_USER) DB_PASSWORD=$(DB_PASSWORD) DB_NAME=$(DB_NAME) 	  go run ./cmd/etl migrate status --dir db/migrations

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
