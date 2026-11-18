---
status: doing
updated: 2026-11-16
owner: Claude Code 会话（编排 + 执行）
phase: P2
---

# P2-SKELETON — 骨架缺口补齐（toolchain / sqlc / depguard / CI 一致性）

> `F-6`（`cmd/api/main_test.go` 的 `//nolint:errcheck`）**已在 `P2-JWT-001` 中修掉**
> （改为 `errors.Is(err, http.ErrServerClosed)`），本卡不再包含该项。
> 每个子批单批 ≤400 行 diff。
>
> 来源证据：`RUNLOG.md`「P2 开工」节的 F-1~F-8 与「govulncheck 首次运行」节。

## 子批划分

| 子批 | 内容 | 状态 | 验收结果 |
| --- | --- | --- | --- |
| `P2-SKELETON-a` | `sqlc.yaml` + `db/queries/finance/accounts.sql` + `db/gen/`（340 行生成物） | **DONE** | `sqlc generate` = 0；再生成 `diff -r` 无差异 ✓；金额字段为 `int64` ✓ |
| `P2-SKELETON-b` | `depguard` 三条规则（`domains` / `generated` / `platform-isolation`） | **DONE** | 4 方向 probe 全符合：`platform→finance` 拦截、`platform→plugin` 拦截、`gen→finance` 拦截、`finance→gen` 放行 ✓ |
| `P2-SKELETON-c` | `Makefile bootstrap` 补 `sqlc@v1.31.1` / `govulncheck` | **DONE（未实跑）** | 语法已核对；本机无 `make`，见 H-4 |
| `P2-SKELETON-d` | go1.26.11 + chi v5.5.0 + x/text v0.41.0 | **DONE** | `govulncheck` 由 exit=3（17 个）→ **exit=0** ✓ |
| `P2-SKELETON-e` | CI 的 `generate-check` 改为调 `make generate-check`；`Makefile` 增加未跟踪生成物检查 | **DONE** | 本地手工等价序列验证三步全过 ✓ |
| `P2-SKELETON-f` | `cmd/api/{auth_wiring,health}.go`：authz 装配 + prod 拒绝内存实现 + 真实 `/readyz` + `/metrics` | **DONE** | `cmd/api` 覆盖率 75%；prod 拒绝与 fail-closed 均经变异验证 ✓ |
| （追加）`P2-PROC-SUPERVISION` | `ops/systemd/` 四个 unit + README | **DONE（仅文件）** | 真机 `systemctl enable --now` + SIGKILL 自愈演练**未做**（需 root，见 H-4） |

**另修的两个基础设施缺陷**：

- `make check` 原本含 `gofmt -w`（会**改写**工作树）→ 改为 `fmt-check`（只检查、不改写）
- `/readyz` 原本硬编码 `{"db":"ok","redis":"ok"}`（**假就绪**）→ 空检查项 503、任一失败 503、检查有超时上限

## 每批的固定要求

- 执行卡六段式写进 `docs/tasks/<子批>.md`
- 两道 `claude -p` 冷启动审查（`stream-json`，见 RUNLOG 的方法论）
- 拒绝路径测试必须做**变异测试**（`ENGINEERING.md §4.1`）

## 明确不做

- 不在本卡内实现 `platform/{validate,idempotency,ratelimit,rollout,obs,audit,cache,db,contract,backup,archive}` —— 那些属 `P2-CROSS-CUT-a~i`
- 不引入 ORM；不改 API 契约
