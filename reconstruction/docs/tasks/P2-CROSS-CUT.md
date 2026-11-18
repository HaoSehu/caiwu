---
status: todo
updated: 2026-11-16
owner: Claude Code 会话（编排 + 执行）
phase: P2
---

# P2-CROSS-CUT — 横切层补齐

> 本卡在 `P2-JWT-001` 双审通过后开工。它覆盖 `P2-CROSS-CUT` 中**尚未实现**的横切能力。
>
> P2 现状（实测，2026-11-16）：
> - 已实现：`platform/config`、`platform/errs`、`platform/httpx`（request_id / recover / access log / 分页）、`platform/authz`（JWT + 吊销）
> - **空目录（0 文件）**：`platform/archive`、`platform/audit`、`platform/backup`、`platform/cache`、`platform/contract`、`platform/db`、`platform/idempotency`、`platform/obs`、`platform/ratelimit`、`platform/rollout`、`platform/validate`

## 拆分（每个子批 ≤400 行，可独立验收）

| 子批 | 内容 | 验收 |
| --- | --- | --- |
| `P2-CROSS-CUT-a` | `platform/validate`：统一入参校验 + 中文错误映射 | 单测；与 `errs.FieldError` 对接 |
| `P2-CROSS-CUT-b` | `platform/idempotency`：键生成 / 存储 / 并发控制 / 冲突返回 | 单测覆盖「同键同 payload 重放」「同键异 payload 409」 |
| `P2-CROSS-CUT-c` | `platform/ratelimit`：限流（Redis/内存双实现） | 单测；`PLT_RATE_LIMITED` + `Retry-After` |
| `P2-CROSS-CUT-d` | `platform/rollout`：灰度开关（哈希稳定分流） | 单测：同输入恒同结果 |
| `P2-CROSS-CUT-e` | `platform/obs`：**Prometheus metrics + `/metrics`**（已完成）；**OTel trace 未实现**（见下方缺口） | `/metrics` 已可抓取 ✓；OTel 待补 |
| `P2-CROSS-CUT-f` | `platform/audit`：append-only 审计 | 单测；PII 脱敏 |
| `P2-CROSS-CUT-g` | `platform/cache` + `platform/db`：Redis/MySQL 连接与健康检查 | `/readyz` 真实检查；testcontainers |
| `P2-CROSS-CUT-h` | `platform/contract`：跨域纯类型（DTO / 事件 / 枚举） | 无行为；无 import 业务域 |
| `P2-CROSS-CUT-i` | `platform/backup` + `platform/archive` | 依赖 DB；须 restore 演练 |

## 前置阻塞（必须先解除，否则 a-i 全部无法验收）

| # | 缺口 | 影响 | 解除条件 |
| --- | --- | --- | --- |
| **G-1** | `sqlc.yaml` 不存在，`db/queries/`、`db/gen/` 不存在 | `make generate-db`、`make generate-check` 必然失败（`ENGINEERING.md §11` 却标 ✅） | 补 `sqlc.yaml` + 首个 `db/queries/*.sql` |
| **G-2** | `cmd/api` 无 `/metrics`；`go.mod` 无 otel/prometheus | API-DESIGN §2.5 要求 `/metrics`；ADR-002 要求覆盖 OTel + Prometheus | 随 `P2-CROSS-CUT-e` 一并补 |
| **G-3** | ~~本机缺 `sqlc`、`govulncheck`~~ **已解除**（2026-11-16 已 `go install`：sqlc v1.31.1、govulncheck 最新） | `make generate-db` 可执行；`make vuln` 可执行 | 剩余：把这两条写进 `Makefile bootstrap`（`P2-SKELETON-d`） |
| **G-7** | **`govulncheck` exit=3：17 个可达漏洞**（RUNLOG 有完整清单） | stdlib 13（需 go1.26.9~1.26.11）+ `chi v5.2.1→v5.3.0` 3 + `x/text v0.14.0→v0.39` 2。`ENGINEERING.md §5` 要求 CI 必跑，当前 CI 会红 | `P2-SKELETON-e`：`toolchain` 提至 go1.26.11+、chi 升 v5.5.0（`DEPENDENCIES.md` 已建议）、x/text 升 v0.41.0；然后 `govulncheck` 必须 exit=0 |
| **G-4** | `g` 与 `h` 之外的横切项无 `cmd/` 装配点 | 实现后无法验证「一条完整业务链路」 | 需要 `cmd/` 装配层（属 `P2-SKELETON` 收尾） |
| **G-5** | **`depguard` 未真正隔离 `platform`**（RUNLOG F-7，已用 probe 实测） | `platform/*` 可 import 任意业务域（`exit=0`）；`internal/plugin` 不在 deny 列表 | 给每条规则加 `files:` 作用域，或改 `list-mode: strict` + `allow` 白名单（`platform` 只允许 stdlib + 自身） |
| **G-6** | **Makefile 与 CI 的 `generate-check` 口径不一致**（RUNLOG F-8） | 本地 `make generate-check` 因缺 `sqlc.yaml` 必失败；CI 的 job 只跑 `generate-api`，两端不等价 | 补 `sqlc.yaml` 后把 CI job 改为 `make generate-check` |

## 注意

- **不要**在本批引入 ORM 或第三方校验框架替代 `go-playground/validator`（决策表 §一 指名）。
- 所有横切能力实现后，`docs/ENGINEERING.md §11`「当前实测状态」必须逐项复测并据实改写——**当前该表有 2 项与现实不符**（`sqlc.yaml` 缺失、`/metrics` 缺失）。

## 前置子批（先于 a~i 完成；**定义已迁移到 `P2-SKELETON.md`**）

> 下列子批的统一编号与验收标准以 `docs/tasks/P2-SKELETON.md` 为准，本表只保留摘要。

| 子批（`P2-SKELETON.md` 编号） | 内容 | 对应缺口 |
| --- | --- | --- |
| `P2-SKELETON-a` | 补 `sqlc.yaml` + `db/queries/finance/accounts.sql` → 生成 `db/gen/` | G-1 |
| `P2-SKELETON-b` | 修 `depguard`（`platform` 白名单 + `plugin` 域） | G-5 |
| `P2-SKELETON-c` | `Makefile bootstrap` 补 `sqlc` / `govulncheck` | G-3 残留 |
| `P2-SKELETON-d` | 修 17 个可达漏洞：toolchain → go1.26.11、chi → v5.5.0、x/text → v0.41.0 | G-7 |
| `P2-SKELETON-e` | CI 与 `Makefile` 的 `generate-check` 对齐 | G-6 |
| `P2-SKELETON-f` | `cmd/` 装配层：authz 接进中间件 + prod 拒绝 `MemoryRevoker` | G-4 |

## 实测缺口（2026-11-16，P2-CROSS-CUT-e）

| 项 | 要求 | 现状 |
| --- | --- | --- |
| Prometheus 指标 + `/metrics` | `cmd/api` 挂载、可抓取 | ✅ 已实现（`/metrics` 已挂载并有测试） |
| **OTel trace** | 跨服务链路追踪，`trace_id` 贯穿日志/指标/错误响应 | ❌ **未实现**。`go.mod` 无 OTel 依赖；`config.OTel` 只有字段无行为 |

**为什么没做**：OTel 需要 `otel` + `sdk` + `otlp exporter` + `otelhttp` 四个依赖（`DEPENDENCIES.md` 已锁版本），
且需要一个真实的 Collector 端点才能验证 span 真的发出。本机无 docker（H-4），无法起 Collector 验证。

**处置**：标 `PENDING`，**不得**在 `P2-CROSS-CUT` 判 PASS 时声称 OTel 已完成。
解除条件：① 装 docker 起 Collector（或提供可达端点）；② 补依赖与 `otelhttp` 中间件；③ 验证 span 真实上报。
