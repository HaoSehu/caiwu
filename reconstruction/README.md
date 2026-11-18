# caiwu/reconstruction

PHP（Laravel 12）→ **Go**、Vue → **React** 的破坏性重构工程。

> **破坏性重构**：按 Go 与 React 的原生理念重新设计与实现，**不复刻**旧的分层结构、命名约定、路由风格、响应信封、组件库与视觉实现。
> 交付目标是**业务能力对等或更强、可上线的全新系统**。

---

## 1. 30 分钟跑起来

### 前置

| 工具 | 版本 | 说明 |
| --- | --- | --- |
| Go | 1.26.x | `go.mod` 写 `go 1.26` + `toolchain` 锁 patch |
| Docker | 24+ | 本地 MySQL / Redis |
| Make | GNU Make 4.x | Windows 用 Git Bash 自带的 |
| oapi-codegen | **v2.8.2** | **必须 ≥ v2.8**（OpenAPI 3.1 的 `type: ['string','null']` 要求） |

### 四步启动

```bash
make bootstrap        # 拉依赖 + 装工具（oapi-codegen / migrate）
make up               # docker compose 起 MySQL 8 + Redis 7
make migrate-up       # 执行 db/migrations
make run-api          # 起 HTTP 服务（:8080）
```

健康检查：

```bash
curl localhost:8080/healthz   # 存活：进程活着即 200，不查依赖
curl localhost:8080/readyz    # 就绪：DB + Redis 可连通才 200
curl localhost:8080/version   # 版本（构建时注入）
```

### 必需环境变量

服务**缺任何一项即启动失败**（不允许运行在降级配置上）：

```
DB_HOST  DB_USER  DB_PASSWORD  DB_NAME  REDIS_ADDR  JWT_SECRET
```

可选：`APP_ENV`(local/staging/prod)、`LOG_LEVEL`、`HTTP_ADDR`、`DB_PORT`、`REDIS_PASSWORD`、`REDIS_DB`、`JWT_ACCESS_TTL`、`JWT_REFRESH_TTL`、`OTEL_EXPORTER_OTLP_ENDPOINT`。

> `prod` 下 `JWT_SECRET` 必须 ≥32 字节；`JWT_ACCESS_TTL < JWT_REFRESH_TTL`。

---

## 2. 目录职责（硬约定，不得自创结构）

```
reconstruction/
├── cmd/                     # 5 个入口，只做装配与生命周期
│   ├── api/                 #   HTTP Server（常驻，需守护）
│   ├── worker/              #   Asynq Worker（常驻，需守护）
│   ├── scheduler/           #   robfig/cron（常驻，需守护）
│   ├── vnc-relay/           #   VNC WebSocket 中继（常驻，需守护）
│   └── etl/                 #   迁移/归档/对账（非守护，按需执行）
├── internal/
│   ├── platform/            # 横切层：无业务
│   │   ├── errs/            #   统一错误模型（problem+json + 业务码表）
│   │   ├── httpx/           #   分页/响应/中间件（唯一实现）
│   │   ├── config/          #   环境变量 + 启动校验
│   │   ├── validate/        #   validator + 中文错误映射
│   │   ├── idempotency/     #   幂等键生成/存储/冲突
│   │   ├── audit/           #   append-only 审计
│   │   ├── obs/             #   OTel + Prometheus + slog
│   │   ├── authz/           #   权限码 + 中间件
│   │   ├── ratelimit/       #   限流
│   │   ├── rollout/         #   灰度开关
│   │   ├── db/              #   MySQL 连接池 + sqlc 适配
│   │   ├── cache/           #   Redis
│   │   ├── backup/          #   备份 + 校验 + 恢复演练
│   │   └── archive/         #   归档
│   ├── platform/contract/   # 纯类型：DTO / 领域事件 / 枚举（无行为）
│   ├── gen/                 # 生成物（oapi-codegen / sqlc）；单向被依赖
│   ├── finance/             # ★核心域
│   ├── billing/             # ★核心域
│   ├── catalog/             # 支撑域
│   ├── provisioning/        # 支撑域
│   ├── upstream/            # 支撑域
│   ├── identity/            # 通用域
│   ├── notification/
│   ├── ticket/
│   ├── content/
│   ├── serviceconsole/
│   ├── sms/
│   ├── marketing/
│   ├── referral/
│   └── plugin/              # 编译期注册表
├── pkg/                     # 可被外部复用的包（谨慎）
├── api/openapi.yaml         # 契约唯一真源
├── db/migrations/           # golang-migrate
├── db/queries/              # sqlc 输入
└── docs/                    # 全部交付文档
```

### 域隔离硬规则（`depguard` + 架构测试强制）

1. 禁止循环依赖
2. **任何域不得 import 另一个域的包**
3. 域只能依赖：标准库、`internal/platform`、`internal/platform/contract`
4. 跨域**同步**调用用依赖倒置：消费方定义接口，`cmd/` 装配注入
5. 跨域**异步**通信用领域事件 + Outbox（事件类型定义在 `platform/contract`）
6. 每域只经 `api.go` 导出对外符号（**同包文件，不是子包**）
7. `internal/gen` 只能被业务域单向依赖

---

## 3. 阶段映射

| 阶段 | 内容 | 交付物 | 状态 |
| --- | --- | --- | --- |
| P0 | 业务能力盘点与领域建模 | `CAPABILITY-MATRIX.md`、`DOMAIN-MODEL.md` | ✅ 双审 PASS |
| P1 | API 与数据模型设计 | `api/openapi.yaml`、`API-DESIGN.md`、`SCHEMA-DESIGN.md`、`MIGRATION-MAP.md`、`ARCHIVE-STRATEGY.md` | ✅ 双审 PASS |
| P2 | Go 骨架与横切 | `platform/{errs,httpx,config}`、5 个 `cmd/`、工程化产物 | 🔄 进行中 |
| P3 | 领域实现（finance → billing → ...） | 各域 | TODO |
| P4 | React 三端 | `web/{admin,console,www}` | TODO |
| P5 | ETL 与数据校验 | `cmd/etl` | TODO |
| P6 | Flutter App 处置 | — | TODO |
| P7 | 集成验证与切换 | — | TODO |
| P8 | 收尾 | 《收尾报告》 | TODO |

---

## 4. 常用命令

| 命令 | 作用 |
| --- | --- |
| `make help` | 列出全部目标 |
| `make check` | 本地门禁 ≈ CI（fmt + vet + lint + test） |
| `make generate` | 重新生成 OpenAPI/sqlc 代码 |
| `make generate-check` | **CI 用**：断言生成物与提交一致 |
| `make test-race` | 含竞态检测 |
| `make cover` | 覆盖率 |
| `make vuln` | `govulncheck` |
| `make docker-build` | 多阶段 → distroless 镜像 |

---

## 5. 常见故障

| 症状 | 原因 | 处理 |
| --- | --- | --- |
| 启动即退出，打印「配置校验失败（N 项）」 | 必填环境变量缺失 | 按提示补齐；**不会以降级配置启动** |
| `oapi-codegen` 报 `unhandled Schema type: &[string null]` | 版本 < v2.8（不支持 OpenAPI 3.1） | 装 v2.8.2：`go install ...@v2.8.2` |
| `make generate-check` 报有 diff | 改了 `openapi.yaml` 但没重新生成 | `make generate` 并提交生成物 |
| 迁移文件未被 git 跟踪 | 根 `.gitignore` 的 `*.sql` 规则 | 已为 `db/migrations/*.sql` 开例外；dump/schema 快照仍被拦 |
| `govulncheck` 网络失败 | `sum.golang.org` 不可达 | `go env -w GOPROXY=https://goproxy.cn,direct` + `GOSUMDB=off` |
| Windows 下 Ctrl-C 不触发优雅关闭 | Windows 不支持 `SIGTERM` 投递 | 本地用 Ctrl-C；生产（Linux）由 systemd/容器发 SIGTERM |

---

## 6. 相关文档

全部在 `docs/`：

- `CAPABILITY-MATRIX.md` — 246 条业务能力
- `DOMAIN-MODEL.md` — 16 个能力域、30 项风险
- `API-DESIGN.md` / `SCHEMA-DESIGN.md` / `MIGRATION-MAP.md` / `ARCHIVE-STRATEGY.md`
- `DECISIONS.md`（ADR）/ `ASSUMPTIONS.md` / `QUEUE.md` / `RUNLOG.md` / `LEDGER.md`
- `ENGINEERING.md` — 工程约束与门禁
- `ROLLBACK.md` — 回滚手册
- `reviews/` — 双审报告
