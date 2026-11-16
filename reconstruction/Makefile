# caiwu/reconstruction — 统一命令入口
#
# 硬规则（《重构任务文档》第二节）：
#   - 所有操作走 `make <target>`，不依赖个人记忆的散装命令
#   - 生成物提交入库，CI 断言「重新生成后无 diff」
#   - `make bootstrap && make up && make migrate-up && make run-api` 必须在新机器跑通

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
	@git diff --exit-code -- internal/gen db/gen || \
	  { echo "ERROR: 生成物与提交内容不一致，请运行 make generate 并提交"; exit 1; }

# ─────────────────────────────────────────────
# 构建
# ─────────────────────────────────────────────

.PHONY: build
build: ## 构建全部二进制
	@mkdir -p $(BIN_DIR)
	go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/api ./cmd/api
	go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/worker ./cmd/worker
	go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/scheduler ./cmd/scheduler
	go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/vnc-relay ./cmd/vnc-relay
	go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/etl ./cmd/etl

.PHONY: run-api
run-api: ## 本地起 HTTP 服务
	go run ./cmd/api

# ─────────────────────────────────────────────
# 质量门禁（CI 全绿才允许合并）
# ─────────────────────────────────────────────

.PHONY: fmt
fmt: ## 格式化
	gofmt -w -s .
	@command -v goimports >/dev/null && goimports -w . || true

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
check: fmt vet lint test ## 一键本地门禁（≈CI）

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
