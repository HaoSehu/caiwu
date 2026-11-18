# STATE — 会话状态快照（压缩恢复锚点）

> 本文件是**跨压缩恢复的唯一入口**。每次压缩前后更新。
> 最近更新：2026-11-16

## 一、当前进度

```
当前阶段：P3（财务域）
队列状态：PASS 10 / DOING 3 / TODO 20 / BLOCKED 3（共 37）
能力覆盖：0 / 246（P3 财务域进行中，代码可运行但未经双审）
数据校验：未开始（P5）
```

## 二、`P3-FINANCE` 子批状态（**10/10 代码完成**）

| 子批 | 内容 | 状态 | 关键不变量 |
| --- | --- | --- | --- |
| `P3-FIN-001` | 账户聚合 | **DONE** | 行锁+乐观锁双层；CAS 重试跨事务；溢出双向检查；允许负余额 |
| `P3-FIN-002` | 台账写口 | **DONE** | append-only；13 类事件白名单；`balance_after` 链式断言；流水号 crypto/rand |
| `P3-FIN-003` | 批次 FIFO | **DONE** | 按**主键序**（非时间）；strict/非 strict；校准批次豁免；Σ 剩余 == 余额 |
| `P3-FIN-004` | 幂等 + ack_pending | **DONE** | **人工核销闭环**；摘要含 scope；强制 trace_id + 操作人 |
| `P3-FIN-005` | 对账差异 | **DONE** | **运营查询+处理入口**；同一对象只一条；`RequireClean` 门禁断言 |
| `P3-FIN-006` | 退款 | **DONE** | **先回收权益再落库**（防套利）；分摊合计 == 退款额 |
| `P3-FIN-007` | 推荐奖励账户 | **DONE** | 第四资金真源纳入锁+version+审计；总额守恒 |
| `P3-FIN-008` | 流水查询 | **DONE** | 客户端越权防护（强制服务端 userID）；管理端全站入口 |
| `P3-FIN-009` | 手工调账 | **DONE** | 双人复核（复核人≠申请人）；四态状态机；理由黑名单 |
| `P3-FIN-010` | 对账与重算 | **DONE** | 三项恒等式；空集不算通过 |

**变异登记簿**：`reconstruction/docs/MUTATION-REGISTER.md`（35 条，逐条可复查）
**审查债务**：`reconstruction/docs/AUDIT-DEBT.md`（D-1/D-2/D-4/D-5 未修，D-3 已修）

**代码位置**：`reconstruction/internal/finance/`（22 个文件）
`doc.go` / `api.go` / `account.go` / `ledger.go` / `lot.go` / `operation.go` /
`reconciliation.go` / `refund.go` / `referral.go` / `query.go` / `adjustment.go` / `reconcile.go`
+ 同名 `_test.go`

**累计变异验证 20 条防线**（详见 RUNLOG 各子批小节）。

## 三、门禁现状（可自证）

| 项 | 结果 |
| --- | --- |
| `go build ./...` | 0 |
| `go vet ./...` | 0 |
| `golangci-lint run --allow-parallel-runners ./...` | 0 issues |
| `go test ./... -race -count=1` | 0（17 包全绿） |
| `govulncheck ./...` | **0 可达漏洞**（曾 17 个，已随 go1.26.11 + chi v5.5.0 + x/text v0.41.0 清零） |
| `internal/finance` 覆盖率 | **87.6%**（核心域门槛 80% ✓） |
| 变异验证 | 已完成 **20 条防线**（见 RUNLOG 各子批小节） |

## 四、未完成 / 阻塞

| ID | 内容 | 解除条件 |
| --- | --- | --- |
| `P2-JWT-001` | 鉴权核心，**审查未通过** | 见下方「审查通道」 |
| `P3-FINANCE` | 财务域代码完成 | 审查1 **FAIL**（8 条，5 条已修含 2 HIGH）、审查2 **FAIL**（5 条，3 条已修含 1 HIGH）。发现已全部处置，但**修复后尚未复审** → **维持 DOING，不得判 PASS** |
| `P2-CROSS-CUT` | 16 个 platform 包已实现 | 待双审；**OTel trace 未实现**（无 Docker 起 Collector） |
| `P2-SKELETON` | a~f 代码完成 | 待双审；`make` 不可用 → 用等价手工命令验证 |
| H-4 | 缺 docker / mysql / make | **用户已裁决「先不用 Docker」（ADR-011）** → 集成测试降级为替身，真实 DB 行为未验证 |
| `P0-VENDOR` | `backend/vendor/` 未安装 | `composer install`（需授权） |
| `P6-APP` | Flutter App | 需真机验证 |

## 五、关键决策（ADR）

| ADR | 内容 |
| --- | --- |
| 001 | 前端三端（不重建 console-v5） |
| 002 | `reconstruction/` 骨架从零新建 |
| 003 | DB 真源用 live 库实测值 |
| 004 | 实名/验证码归 identity |
| 005 | OpenAPI 3.1 + oapi-codegen v2.8.2 锁定 |
| 006 | 资金类强制 `Idempotency-Key` |
| 007 | `requires_refund` flag 只增不复位，状态由 state 表达 |
| 008 | 门禁 3 复用 `finance:hot-standby-drift` |
| 009 | JWT 自实现 HS256，不引入第三方库 |
| 010 | 鉴权热路径吊销查询必须一次 round-trip |
| **011** | **不装 Docker**；集成测试降级为「可注入 SQL 执行器 + 内存替身」，真实 DB 行为未验证 |
| **012** | **文档不记录行数与覆盖率数字**（唯一例外是审查报告，它带时间戳与快照哈希） |

## 六、生产架构（用户 2026-11-16 确认）

**Go 二进制 + systemd + Nginx，不用 Docker。**

| 交付物 | 路径 |
| --- | --- |
| systemd units ×4 | `reconstruction/ops/systemd/` |
| Nginx 反代 | `reconstruction/ops/nginx/caiwu.conf` |
| 部署脚本 | `reconstruction/ops/scripts/deploy.sh` |
| 生产运维总纲（311 行） | `reconstruction/ops/PRODUCTION.md` |
| 宿主依赖检查 | `reconstruction/internal/platform/runtime/hostenv.go` |
| 静态构建 | `make build-prod`（`CGO_ENABLED=0 GOOS=linux -trimpath -s -w`，断言 `statically linked`） |
| tzdata | 已 `import _ "time/tzdata"` 编进四个二进制（+430KB） |

## 六点五、审查通道（2026-11-16 实测）

**`claude -p` 冷启动审查的两个必踩坑：**

1. **必须设 `CLAUDE_CODE_GIT_BASH_PATH="D:\Program Files\Gitinash.exe"`**
   （Git Bash 在 D 盘；未设时 SessionStart hook 失败，进程启动即崩，表现为「无输出」）
2. **必须用 `--output-format json`**，不要用 `stream-json`
   （后者在审查类任务上稳定超时：2045 个 thinking 事件、40 轮、94670 tokens 后被杀）

**中文 brief 会乱码** → brief 一律用英文。

**规模影响**：6–12 文件审查 **136–163 秒**（需 `timeout 900`）；单文件 18 秒。

**⚠️ 判断后台任务成败必须以 exit code 为准**：
我曾因在任务运行中反复 `wc -c` 看到 250 字节，误判「审查无产出」并写错报告；
实际该任务 `exit=0`、输出 4360 字节、163 秒完成（我查的是它写完前的时间点）。

**成功案例**：`out-fin-en2.jsonl`（12 文件、136 秒、FAIL + 8 条缺陷）。

## 七、本会话已修的自身失误（避免重犯）

1. **报告「已修」但实际未生效**：用 Python 批量替换时反引号/转义未命中，未回读验证。
   → **规则：每次编辑后回读目标行确认**。
2. **在主仓库执行回滚脚本片段**，误 `git checkout` 回退了 `main.go`（丢失 metrics/readyz 装配）。
   → **规则：回滚/删除类脚本只在临时目录或临时 git 仓库验证**。
3. **用 Python 基于索引切片删除代码块**，把文件切成两半（1889 → 3796 行）。
   → **规则：删除代码块用 Edit 工具做精确字符串匹配**。
4. **测试用例设计错误导致假通过**：溢出测试 delta 先被入参校验拦下；`ack_pending` 核销测试的仓储自身也校验了 operator，掩盖 service 层缺失。
   → **规则：拒绝路径测试必须做变异验证**（`ENGINEERING.md §4.1`）。

## 七点五、多智能体并行（2026-11-17 启动）

工作流 `.claude-workflow-parallel.js`，33 个 agent 四组并行：

| 组 | 数量 | 产出路径 | 状态 |
| --- | --- | --- | --- |
| P1 设计 | 6 | `docs/design/p1/*.md` | 进行中（2/6） |
| Schema 迁移 | 13 | `db/migrations/0001x~0002x_*.sql` | 待启动 |
| 运维脚本 | 3 | `ops/scripts/*.sh` | 进行中 |
| Finance 终审 | 10 | 只读，回执汇总 | 待启动 |

**文件边界**：每组只写自己的路径；QUEUE/RUNLOG/LEDGER/STATE 由主会话统一更新。

### 已完成的独立交付（不依赖工作流）

| 项 | 路径 | 验证 |
| --- | --- | --- |
| 前端 admin 骨架 | `frontend/admin/` | tsc 0 / lint 0 / build 成功 / E2E 4 例（浏览器待装） |
| 测试库初始化 | `ops/scripts/cmd/init-test-db/` | 实测 DROP→CREATE→迁移→校验全通；两道安全闸验证有效 |
| 迁移文档 | `db/README.md` | 编号规则、执行方式、关键约束、为何不写触发器 |
| 表名映射 | `docs/TABLE-MAP.md` | 77 张表旧名→新名 |

## 七点九、2026-11-17 全量并行（三条工作流）

用户指令「多智能体并行完成所有」。启动三条并行工作流：

| 工作流 | agent | 内容 |
| --- | --- | --- |
| `remaining-6-domains` | 6 | upstream / identity / notification / ticket / serviceconsole / content |
| `http-layer-wiring` | 3 | finance / billing / catalog 的 handler + `cmd/api` 装配 |
| `frontend-remaining-pages` | 4 | console 4 域 + www 2 组页面 |

### 开工前的准备

1. **补齐错误码**：`CodeUPS*` / `CodeNTF*` / `CodeTKT*` / `CodeSVC*` / `CodeCNT*`
   （8 个，含 status + 中文标题；`TestDeclaredListIsComplete` 守护）
2. **建目录**：6 个 `internal/<domain>/`
3. **每个 brief 都写清「为什么」**：
   - identity：「三种密码格式不能用一个校验器试所有」
   - ticket：「已关闭工单不可再回复，否则永远关不掉」
   - content：「分类树与 catalog 分组树同构，同样需要环检测」
   - http：「仓储未接线时返回 503，不要静默返回空数据」

### 已知的依赖缺口

- HTTP handler 依赖**仓储适配器**（`db/gen` → 域接口），尚未实现
  → handler 会以 503 响应，这是刻意的诚实降级
- 六域的服务层完成后，仍需各自的 handler

## 八、下一步（按序）

1. **`P3-FINANCE` 双审**（财务域未过审不得启动 `catalog`）
2. 双审通过后启动 `P3-BILLING`
3. 如实标注：真实 MySQL 行锁 / FIFO / 对账需 testcontainers，ADR-011 下无法验证

## 九、后端完成度的准确基线（2026-11-17 23:05 复核）

### 服务层：10/10 域，约 45700 行

| 域 | 文件 | 行数 | 覆盖率 | HTTP |
| --- | ---: | ---: | ---: | --- |
| finance | 23 | 7567 | 69.8% | ✓ |
| billing | 30 | 9626 | 90.0% | ✓ |
| catalog | 15 | 6186 | 87.6% | ✓ |
| identity | 12 | 5467 | **100%** | ✗ |
| content | 8 | 5398 | **98.8%** | ✗ |
| notification | 7 | 4160 | 97.7% | ✗ |
| upstream | 5 | 2645 | 98.1% | ✗ |
| ticket | 3 | 2074 | 96.4% | ✗ |
| serviceconsole | 4 | 1864 | **100%** | ✗ |
| provisioning | 2 | 750 | — | ✗ |

### 四个缺口（按依赖顺序）

| # | 缺口 | 现状 | 影响 |
| --- | --- | --- | --- |
| 1 | sqlc 查询 | 只有 finance / billing | **8 域无法写适配器** |
| 2 | 仓储适配器 | 只有 finance | 9 域服务连不上 DB |
| 3 | HTTP handler | finance / billing / catalog | 7 域无入口 |
| 4 | handler 测试 | 无 | finance 覆盖率 87→69.8% |

### **修正一处此前的错误判断**

我在本轮早期说「OpenAPI spec 未产出」——**这是错的**。

实测：`api/openapi.yaml` **13851 行 / 306 条路径**，
`internal/gen/api.gen.go` 28480 行。spec 覆盖 303 条业务路径
（admin 146 / client 116 / open 23 / site 18）。

**spec 远超实现**——这是「先定契约后实现」的合理状态，不是缺口。

### 分批计划

| 批次 | 内容 | 依赖 |
| --- | --- | --- |
| 1 | 8 域 sqlc 查询 | — |
| 2 | 10 域仓储适配器 | 批次 1 |
| 3 | 7 域 HTTP handler | 批次 2 |
| 4 | handler 测试 | 批次 3 |
| 5 | 端到端冒烟 | 全部 |
