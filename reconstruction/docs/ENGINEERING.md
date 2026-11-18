---
status: passed
updated: 2026-11-16
owner: Claude Code 会话（编排 + 执行）
phase: P2
---

# ENGINEERING — 工程约束与质量门禁

> 本文是 `reconstruction/` 的工程宪法，**任何代码与流程违反即打回**。
> 依据：《重构任务文档》第一节「企业级工程约束」、第二节决策表、第三节红线、第八节门禁。

---

## 1. 架构治理

| # | 约束 | 强制手段 |
| --- | --- | --- |
| 1 | 限界上下文边界 | `depguard`（`.golangci.yml`）+ 架构测试；违规即构建失败 |
| 2 | 分层职责：handler 只做协议转换、service 编排用例与事务、repository 只做数据访问 | Code Review + 双审 |
| 3 | 跨域只能经 `api.go` 接口或领域事件 | `depguard` 物理阻断 import |

---

## 2. 统一基础层（`internal/platform`）

**业务代码不得各写各的**。以下能力必须复用平台层，重复实现即打回：

| 能力 | 包 | 说明 |
| --- | --- | --- |
| 统一错误模型 | `platform/errs` | problem+json + 业务错误码表；**禁止手写错误 JSON** |
| 统一分页/筛选/排序 | `platform/httpx` | 请求解析与响应结构各只有一份实现 |
| 统一校验 | `platform/validate` | validator + 自定义规则；错误信息映射为简体中文 |
| 统一幂等 | `platform/idempotency` | 键生成、存储、并发控制、冲突返回 |
| 统一审计 | `platform/audit` | 谁/何时/对哪个对象/做了什么/结果；append-only |
| 统一可观测 | `platform/obs` | trace_id / request_id 贯穿日志、指标、错误响应 |
| 统一鉴权与权限码 | `platform/authz` | 权限码集中维护 |
| 统一限流 | `platform/ratelimit` | — |
| 统一灰度 | `platform/rollout` | 按用户/租户/百分比，哈希稳定 |

---

## 3. 代码规范（工具强制）

`.golangci.yml` 启用（**禁止全局 disable**）：

```
errcheck govet staticcheck revive gosec gocritic errorlint nilerr
bodyclose sqlclosecheck contextcheck depguard ineffassign unused
misspell unconvert unparam exhaustive goconst dupl nolintlint forbidigo
```

| 禁止 | 替代 |
| --- | --- |
| 忽略 `error` | 必须处理或显式 `_ =` 并注释原因 |
| 裸 `panic` | 返回错误；仅在 `main` 启动期可 panic |
| `fmt.Println` / `log.Print*` | `log/slog` 结构化日志 |
| `//nolint` 无原因 | 必须写 `//nolint:<linter> // 原因`；`nolintlint` 强制 |

**必须通过**：`go vet ./...`、`go build ./...`、`govulncheck ./...`、`golangci-lint run ./...`。

---

## 4. 质量门禁

| # | 约束 | 阈值 |
| --- | --- | --- |
| 1 | 核心域（`finance` / `billing`）单测覆盖率 | **≥80%** |
| 2 | 关键路径 | 必须有集成测试 |
| 3 | 集成测试 | **testcontainers（真实 MySQL / Redis）**；禁止 mock 替代数据库行为 |
| 4 | 契约测试 | 实现与 OpenAPI 不一致即失败 |
| 5 | 核心接口性能基线 | P99；回归超阈值即拦截 |
| 6 | CI | **全绿才允许合并；禁止跳过** |

覆盖率测量：

```bash
make cover
go tool cover -func=coverage.out | grep -E "finance|billing"
```

### 4.1 安全上限 / 拒绝路径的测试必须用变异测试验证（强制）

**背景（实测教训）**：`P2-JWT-001` 中「token 载荷超限」与「scope 数超限」两条测试，
表面上都断言了 `IDN_UNAUTHENTICATED`，看起来在测目标分支。实际连续三层都不成立：

| 层 | 看似在测 | 实际发生了什么 |
| --- | --- | --- |
| 1 | 载荷超限 | token 先撞 `maxTokenLen`，内层检查从未执行 |
| 2 | 修正后 | 载荷 4097 字节，`4097 % 4 == 1` **不是合法 base64url**，解码先失败 |
| 3 | 再修正后 | 签名用假串，而**签名校验先于载荷解码**，假签名先被拒 |
| 4 | 再修正后 | 仍绿——因为「超限」与「非 JSON」**都返回同一个兜底码**，只断言错误码区分不出 |

**规则**：

1. **只断言错误码的测试，在错误码是兜底码时没有区分力。** 拒绝路径的测试必须断言
   **具体原因**（`errs.Error.Cause()` 含特定文案，或独立的 sentinel error）。
2. **每条拒绝路径测试必须做一次变异验证**：把目标检查改成恒假（`if false && ...`），
   确认测试**变红**，然后还原。未变红即视为无覆盖。
3. 变异验证的命令与结果要写进执行卡回执（哪条检查、变红与否）。

```bash
# 变异验证示例（还原后应重新变绿）
sed -i 's/if len(payloadRaw) > maxClaimsBytes/if false \&\& len(payloadRaw) > maxClaimsBytes/' internal/platform/authz/codec.go
go test ./internal/platform/authz/... -run TestVerifyRejectsOversizedToken   # 必须 FAIL
git checkout -- internal/platform/authz/codec.go
```

**为什么必须**：覆盖率只说明「这行被执行过」，不说明「这个判断被验证过」。
上限类代码的价值全在拒绝分支上，而拒绝分支最容易写成永远不触发的死代码。

### 4.2 生产实现必须有直接测试，不能只靠测试替身（强制）

**背景（实测教训）**：`P2-JWT-001` 的 `authz` 包用测试替身 `fakeRedis` 验证「吊销条目写绝对过期时刻」，
替身**直接接收 `time.Time`**——比真实适配器更符合接口契约。而真实的 `cache.RevokerAdapter`
把绝对时刻又转回 `time.Until(expireAt)`（相对 TTL），导致「时钟快的实例让条目提前消失」
这个 BLOCKER 在**全部测试通过**的情况下存在了 4 轮审查。

**规则**：

1. 凡是存在「接口 + 生产实现 + 测试替身」的边界，**生产实现必须有直接测试**。
   替身测的是「调用方逻辑」，不是「生产实现是否正确满足契约」。
2. 若生产实现依赖外部服务（Redis / MySQL）无法在单测中覆盖：
   - 该实现必须有**能验证「发出的命令形状」**的测试（如注入命令记录器）；
   - 并在 `ASSUMPTIONS.md` 登记「集成测试待做」，不得默认它正确。
3. **替身不得比生产实现更宽松**。若替身的入参/语义与生产实现不同，
   必须在替身注释里写明差异，否则它会掩盖缺陷。

**判断方法**：问「如果把生产实现整段换成 `return nil, nil`，现有测试会不会红？」
若不会 → 生产实现无覆盖。

---

## 5. 安全

| # | 要求 |
| --- | --- |
| 1 | `gosec` SAST + `govulncheck` 依赖扫描，CI 必跑 |
| 2 | 密钥只从环境变量 / 密钥管理读取；**禁止入库、禁止进日志**（`config.String()` 已脱敏） |
| 3 | 越权测试覆盖**每个角色对每条敏感路径** |
| 4 | PII 脱敏：日志、错误响应、审计记录中的手机号/身份证/银行卡/邮箱必须脱敏 |
| 5 | 原始明文密钥不得落日志 |

---

## 6. 可运维

| # | 要求 |
| --- | --- |
| 1 | 核心接口定义 SLI / SLO，告警规则与阈值写入运维手册 |
| 2 | 灰度开关 + 回滚手册，**回滚必须演练过** |
| 3 | 生产事故有 Runbook |
| 4 | 四个常驻进程（api/worker/scheduler/vnc-relay）**必须配守护**：崩溃自动重启 + 开机自启 |

**时钟同步（强制）**：所有实例必须启用 NTP 对时，且多实例间时钟偏差 <1s，并配告警。
理由：JWT 的 `iat` / 水位（`RevokeAllForSubject` 的 `before`）取自本机时钟；
偏移 δ 会让「禁用用户」在 δ 窗口内漏吊销或误杀（`ASSUMPTIONS.md` A-11 的 L-1）。
**注意**：吊销条目的**寿命**已改为绝对过期时刻（`SET … EXAT`），不受时钟偏移影响；
受影响的只有水位判定的那一个数值。

> ⚠ `vnc:ensure-relay` 式的「心跳里调 ensure」**不是**守护（P0 R-09 记录的旧系统坑）。必须用 systemd / 容器 restart policy + liveness 探针。

---

## 7. 工程化流水线（可复现是硬指标）

| # | 约束 |
| --- | --- |
| 1 | 所有操作走 `make <target>`，不依赖散装命令 |
| 2 | 生成物提交入库；CI 断言 `make generate-check` 无 diff |
| 3 | 构建注入版本：`-ldflags -X main.{version,commit,buildTime}`，运行时 `/version` 可查 |
| 4 | 镜像：多阶段 → distroless，**非 root** |
| 5 | 本地依赖：`docker compose` 起 MySQL/Redis；`make up` 一键 |
| 6 | 环境分层 `local`/`staging`/`prod`，**同一镜像跨环境**，配置只从环境变量读 |
| 7 | 分支 `main` + `develop`；Conventional Commits（本仓库要求 type 首字母大写，如 `Feat`）；scope 用领域名；一个提交只做一件事 |
| 8 | 可复现验收：干净机器 `make bootstrap && make up && make migrate-up && make run-api` 必须跑通 |

**禁止**：手工生成后手改生成物；密钥写进配置文件或镜像；跳过 `make` 跑零散命令作为交付证据。

---

## 8. 审查流程（强制，缺一不算完成）

- 每个任务包必须经**两道冷启动审查**（均由当前会话发起 `claude -p`，在**独立子会话**执行，禁 `-c`、禁复用当前会话上下文）：

| 审查 | 关注点 |
| --- | --- |
| 第一道 · 设计与正确性 | 领域边界、聚合、事务边界；API 设计；金额精度/时区/字符集/并发/幂等；安全；语言惯用法；门禁是否被放宽；性能数据 |
| 第二道 · 红队 | 假设自己是攻击者 + 生产事故复盘者，只找「能过测试但上线会炸」的问题 |

报告落盘 `docs/reviews/review-<批次>-{1,2}.md`，必须含：查了哪些文件、跑了哪些命令与退出码、`文件:行` 依据、PASS/FAIL、打回项最小修正要求。

**禁止**：当前会话代写审查报告；当前会话自审；只给结论不给证据。

---

## 9. 红线（禁止自动执行，只能出方案 + ADR + 保守替代）

1. 未完成数据迁移与校验就切换流量
2. 存量数据静默丢弃、截断或类型降级（如 DECIMAL 金额 → float）
3. ETL 不能重跑、不幂等、没有行数与校验和核对
4. 财务数据迁移前后无法被独立脚本重算验证
5. 同一任务包内同时修改「数据迁移脚本」与「业务逻辑」
6. 回滚窗口内删除旧系统代码、迁移文件或业务规则文档
7. 新增质量豁免（skip 测试 / 删断言 / 放宽阈值 / 全局 lint disable）
8. 未经演练就声称备份或回滚可用
9. 对生产库、生产 DNS、真实支付通道的任何写操作
10. 在没有领域模型与 API 设计定稿的情况下开始写业务代码

---

## 10. 项目不可破坏不变量

| # | 不变量 |
| --- | --- |
| 1 | 支付记录只记真实第三方资金流入，不记余额支付 / 手动开服 / 免费订单 |
| 2 | 订单（购买契约）、账单（结算凭证）、支付（资金流入）职责分离，不得合并 |
| 3 | 账务恒等式：台账汇总 = 账户余额，必须可被独立脚本重算验证 |
| 4 | `zjmf_finance` 是独立 provider 概念，不得与共享主机面板 transport 混为一谈 |
| 5 | 插件适配器必须显式声明可调用方法，禁止动态转发 |
| 6 | 插件敏感配置必须加密存储，API 只返回「是否已配置」与脱敏预览 |

---

## 11. 当前实测状态（每轮更新）

> **2026-11-16 复测修正**：本表此前把 `make generate-check` 标为 ✅，与事实不符——
> `sqlc.yaml`、`db/queries/`、`db/gen/` 均不存在，该 target 必然失败。已据实改写。

| 门禁 | 状态 | 命令 / 依据 |
| --- | --- | --- |
| `go build ./...` | ✅ 退出码 0 | 2026-11-16 实测 |
| `go vet ./...` | ✅ 退出码 0 | 2026-11-16 实测 |
| `go test ./... -race` | ✅ 退出码 0 | `cmd/api` + `platform/{authz,config,errs,httpx}` 全 ok |
| `golangci-lint run ./...` | ✅ 0 issues | v1.62.2 |
| `make generate-check` | ❌ **无法执行** | `sqlc.yaml` / `db/queries/` / `db/gen/` 缺失 → `generate-db` 失败。阻塞项见 `QUEUE.md` 的 `P2-SKELETON` |
| 覆盖率 | `authz` 见 `LEDGER.md` 实测 / `config` 78% / `errs` 63% / `httpx` 73% | 核心域 80% 门槛在 P3 生效 |
| `govulncheck` | ✅ **exit=0（0 可达漏洞）** | 2026-11-16 曾发现 17 个（stdlib 13 + chi 3 + x/text 2），已随 go1.26.11 + chi v5.5.0 + x/text v0.41.0 清零。详见 RUNLOG |
| OTel / Prometheus / `/metrics` | ❌ **未接入** | `go.mod` 无相关依赖；`cmd/api` 无 `/metrics`（`API-DESIGN.md §2.5` 要求） |
| 业务链路 | ❌ **未跑通** | `cmd/api` 的 `/api/v1` 路由仍是空挂载点，业务 handler 在 P3 接入 |

## fmt.Print* 的豁免边界（2026-11-17）

规则：**服务代码禁用 `fmt.Print*`**，必须用 `log/slog`（结构化日志，request_id 全链路贯穿）。

**唯一豁免**：`ops/scripts/cmd/` 下的运维 CLI。

理由：
- 这些是**面向人手工执行的一次性工具**（如 `init-test-db`），输出是可读文本而非日志
- 它们不参与服务的 request_id 链路（没有请求上下文）
- 用 slog 输出「==> 创建库 foo」对操作者反而更难读

豁免以 `.golangci.yml` 的 `issues.exclude-rules` 精确指定路径，**不是全局关闭 forbidigo**。
任何新增豁免都必须在此节记录路径、理由与边界。

当前豁免清单：
| 路径 | 豁免的 linter | 理由 |
| --- | --- | --- |
| `_test.go` | dupl, goconst | 测试允许重复与字面量 |
| `internal/gen/` | lll, dupl, goconst, revive, gocritic, gosec, errcheck, unparam | 生成物，由工具保证质量 |
| `ops/scripts/cmd/` | forbidigo | 运维 CLI，面向人读 |
