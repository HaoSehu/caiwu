---
status: passed
updated: 2026-11-16
owner: Claude Code 会话（编排 + 执行）
phase: P0
---

# DOMAIN-MODEL — 限界上下文与领域模型

> 本文是 P0 的领域建模产出，**只做建模，不含任何业务代码**。
> 取证全部来自旧系统只读代码：`backend/`、三个旧前端、`shared/`、`docs/`。
> 每条结论带 `文件:行`；无法从代码确认的一律标注「未确认」或写入 `ASSUMPTIONS.md`。
>
> **建模原则（来自《重构任务文档》第一节「业务重心与域分层」）**
> - 财务第一，商品第二；其余域服务于这两者。
> - 核心域 `finance` / `billing` 投入最大、审查最严。
> - 域隔离：任何域不得 import 另一个域的包，跨域只能走 `api.go` 接口（依赖倒置）或 `platform/contract` 里的事件（Outbox）。

---

## 0. 前置事实校验（P0 开工前的三项实测）

| # | 文档声称 | 实测结果 | 处置 |
| --- | --- | --- | --- |
| F1 | `reconstruction/` 工程骨架已就绪，列表为 `Makefile`、`go.mod`、`.golangci.yml`、`sqlc.yaml`、`oapi-codegen.yaml`、`Dockerfile`、`docker-compose.yml`、`.github/workflows/ci.yml`、`docs/ENGINEERING.md`、`README.md` | **全部不存在**。`reconstruction/` 下只有 `docs/QUEUE.md` 与 `docs/LEDGER.md` 两个文件；全路径递归搜索上述文件名在 `E:\caiwu` 下零命中；git 历史中亦无骨架提交 | **已裁决（ADR-002）：从零新建**。P2 落实，清单见 `DECISIONS.md` |
| F2 | 前端共 4 个（含 `frontend-console-v5`） | **工作区缺失**。`E:\caiwu\frontend-console-v5` 不存在，`shared/console-kit` 不存在。但 `git show eeb397b1` 证明该端曾完整存在（205 个文件），且该提交不是当前 `main` 的祖先 | **已裁决（ADR-001）：不重建，范围定三端**。逐字节比对证明其能力已并入 `frontend-user-v4-console`：71 个 src 文件中 29 个完全一致、37 个为演进版、5 个已逐个定性为非能力损失；17 个 E2E 用例名逐条一致；VNC 解码器整体迁移。`C-SVC-*` 12 条能力一条不减 |
| F3 | 数据库结构以 `docs/DATABASE.md` 为唯一真源；文档记录 111 表 / 1536 列 / 505 索引 / 114 外键 | **实测 live 库 `idc`（MySQL 8.0.29）**：112 表 / 1544 列 / 508 索引（去重 TABLE_NAME+INDEX_NAME）/ 114 外键 / 0 CHECK。与文档逐表比对：唯一差异是 `sms_signature_blacklists`（live 有、文档无），其余 111 表完全一致 | 差异原因已定位：文档生成于 `2026-11-15 12:47:49`，而 `sms_signature_blacklists` 的迁移 `2026_11_15_000003_create_sms_signature_blacklists.php` 在其后落库。**不是采样误差，是文档过期**。见 `ASSUMPTIONS.md` A-02 |

**数据库结构口径最终采用**：live 库实测值 **112 表 / 1544 列 / 508 索引 / 114 外键 / 0 CHECK**。

未重跑 `backend/scripts/export_database_structure.php` 的原因：该脚本第 374 行硬编码输出到旧 `docs/DATABASE.md`，运行会覆盖旧目录只读文件，违反「旧目录只读」硬约定。P1 需把输出路径改为 `reconstruction/docs/DATABASE.md`（见 `QUEUE.md` 的 P1-DB-DOC-EXPORT）。

---

## 1. 限界上下文总览

**域划分口径（唯一口径，全部文档以此为准）**：

- **有业务能力的域 = 16 个**：核心域 2（`finance`、`billing`）+ 支撑域 3（`catalog`、`provisioning`、`upstream`）+ 通用域 9（`identity`、`notification`、`ticket`、`content`、`serviceconsole`、`plugin`、`sms`、`marketing`、`referral`）+ 横切可感知域 2（`admin-ops`、`automation`）。
- 另有 **1 个纯横切层 `platform`**（错误/分页/校验/幂等/审计/可观测/鉴权码/限流/灰度/DB/Redis），**不含业务能力**，故不计入 16。
- 合计 `DOMAIN-MODEL` 表 17 行 = 16 个有能力的域 + 1 个 `platform`。

```
                        ┌──────────────────────────────┐
                        │   platform（横切，无业务）      │
                        │  错误/分页/校验/幂等/审计/      │
                        │  可观测/鉴权码/限流/灰度/DB/   │
                        │  Redis/备份/归档              │
                        └──────────────────────────────┘
                                    ▲
                        ┌──────────────────────────────┐
                        │  platform/contract（纯类型）   │
                        │  DTO / 领域事件 / 枚举         │
                        └──────────────────────────────┘
                                    ▲
   ┌──────────┬──────────┬──────────┴──────────┬──────────┬──────────┐
   │ finance  │ billing  │     catalog         │provisioning│ upstream │
   │ ★核心    │ ★核心    │     支撑            │  支撑      │  支撑    │
   └──────────┴──────────┴─────────────────────┴──────────┴──────────┘
   ┌──────────┬──────────┬──────────┬──────────┬──────────┬──────────┐
   │ identity │notification│ ticket  │ content  │service-  │  plugin  │
   │  通用    │   通用    │  通用    │  通用    │ console  │  通用    │
   └──────────┴──────────┴──────────┴──────────┴──────────┴──────────┘
   ┌──────────────────────────────────────────────────────────────┐
   │ sms（商品化短信）/ marketing / referral / admin-ops / automation │
   └──────────────────────────────────────────────────────────────┘
```

| 域 | 类别 | 旧代码入口 | 能力条数 | 高风险 |
| --- | --- | --- | --- | --- |
| `finance` | ★核心 | `app/Services/Finance/**`（43 文件） | 31（C-FIN-*） | 是 |
| `billing` | ★核心 | `app/Services/Order/**`、`Finance/{Checkout,MixPayment,Invoice}*` | 38（C-BIL-*） | 是 |
| `catalog` | 支撑 | `ProductCatalog/**`（22）、`Pricing/**`（3） | 24（C-CAT-*） | 否 |
| `provisioning` | 支撑 | `Provisioning/**`（6） | 9（C-PRV-*） | 否 |
| `upstream` | 支撑 | `Upstream/**`（33）+ `plugins/servers/*` | 8（C-UPS-*） | 否 |
| `identity` | 通用 | `Auth/**`（12）、`User/**`（6）、`Admin/Rbac` | 26（C-IDN-*） | 是 |
| `notification` | 通用 | `Messaging/**`（15）、`Notification/**`（2）、`Mail/**`（4） | 9（C-NTF-*） | 否 |
| `ticket` | 通用 | `Ticket/**`（2） | 8（C-TKT-*） | 否 |
| `content` | 通用 | `Content/**`（11）、`Site/**`（3） | 10（C-CNT-*） | 否 |
| `serviceconsole` | 通用 | `ClientServiceConsole/**`（15） | 17（C-SVC-*） | 否 |
| `plugin` | 通用 | `Integrations/**`（36）+ `backend/plugins/**`（21 插件） | 6（C-PLG-*） | 是 |
| `sms` | 通用（商品化） | `Sms/**`（23）+ `plugins/sms/*`（3） | 25（C-SMS-*） | 是 |
| `marketing` | 通用 | `Coupon*`（6 服务） | 7（C-MKT-*） | 否 |
| `referral` | 通用 | `Referral/**`（4） | 7（C-REF-*） | 否 |
| `admin-ops` | 横切（用户可感知） | `System/**`（33）、`Console/Commands/**`（107） | 13（C-OPS-*） | — |
| `automation` | 横切（系统自动） | `Automation/**`（34） | 8（C-AUT-*） | — |
| `platform` | 横切 | `app/Support/**`、`app/Http/Middleware/**` | 不适用 | — |

> 共 246 条能力 + §18（CAPABILITY-MATRIX）的 8 条补充项（实名/验证码/邮件/存储/风控，建议 P1 并入 `identity`）。

---

## 2. 核心域建模

### 2.1 `finance` — 账户 / 台账 / 资金批次 / 对账 / 退款

#### 2.1.1 聚合与不变量

旧系统已有非常清晰的财务内核，**建模照搬其不变量，但重新设计表与接口**。

| 聚合根 | 旧表 | 关键字段 | 不变量（必须在新系统保留） |
| --- | --- | --- | --- |
| **账户 Account** | `finance_accounts`（420 行） | `available_amount` `frozen_amount` `currency` `version` | 余额是唯一真源；写入必须行锁 + version 乐观锁双层保护 |
| **台账行 LedgerEntry** | `finance_ledger_entries`（733 行） | `entry_no` `event_type` `change_amount` `balance_after` `source_type/source_id` `funding_lot_id` | **只插不改（append-only）**；必须带 `balance_after`；必须在事务内写 |
| **资金批次 FundingLot** | `finance_funding_lots`（91 行） | `amount` `remaining_amount` `data_quality` `origin_type/origin_id` | 每笔正数台账必有批次；**批次剩余合计 = 账户余额** |
| **消费映射 Consumption** | `finance_consumptions`（128 行） | `lot_id` `entry_id` `amount` `restored_amount` `refunded_amount` | 出账按 FIFO 从最早批次扣；`restore` 回补批次但不动台账余额 |
| **退款单 Refund** | `finance_refunds`（3 行） | 金额 / 资金来源 / 状态 | 退款只走唯一通道入余额 |
| **旧退款表（历史）** | `refunds`（3 行） | 已被 `finance_refunds` 接管 | **语义必须继承**：`manual_mark` 行以 `funds_moved=0` + `data_origin=legacy_manual_mark` **只读保留**，仅用于事实追溯，不产生新行，**不参与可退额计算**（`2026_10_20_000008_create_finance_refunds_table.php:10-18`）。**不得丢弃**（红线） |
| **退款分配证据** | `finance_refund_allocations`（0 行） | `consumption_id` + 分摊额 | 退款与原消费的血缘证据 |
| **幂等操作 FinanceOperation** | `finance_operations`（2 行） | `(scope, actor_type, actor_id, request_key)` 唯一 | 同键同 hash 重放；同键异 hash 409 |
| **推荐奖励子账户（四个余额列）** | `user_accounts.referral_frozen_balance` / `referral_available_balance` / `referral_pending_withdrawal_balance` / `referral_withdrawn_balance` | **独立资金真源，不是 `finance_accounts` 的子集** | **⚠ 红队发现 B-3：这是并行的第四条资金写路径**。`ReferralService` 直接 `update` 这四列（`:389`、`:705-706`、`:1117`、`:1129`），用**行锁 + version 乐观锁**（`UserAccount.php:67-73`），**不走 `FinanceAccountService`**。`AccountService` 明确拒绝现金写但**放行 referral 列**（`AccountService.php:59-61`）。**风险**：① ETL 若按「`finance_accounts` 是唯一真源」的叙事迁表，这四列会被漏迁 → **可提现的推荐奖励余额直接丢失**；② 该路径用 `(float)` 算术 + `round(...,2)`（`:389`、`:705`），是全文 §2.1.4「旧系统金额精度已做对」的**唯一反例**，迁移时不得沿用 |
| **对账差异** | `finance_reconciliation_diffs`（7 行） | 期望值 / 实际值 / 处理状态 | 一条对象一条记录。**⚠ 红队发现 B-2：只有写入方，没有任何处理方** —— `grep -rni "reconcil" routes/v2-admin.php` **零命中**。原 `C-FIN-023` 标「admin 触发方」是**证据错误**。新系统必须提供「管理员查询/处理差异」能力（`C-FIN-023` 拆为 system 写入 + admin 处理两条） |
| **account_type 归一记录** | `finance_ledger_account_type_normalizations`（1054 行） | 实测列仅 `id` / `source_table` / `entry_id` / `created_at` | **存量数据陷阱**：历史上 `account_type` 有 `cash_balance` 与 `cash` 并存，2026-11-09 迁移把前者归一为 `cash`。此表**只记录哪些行被改过、不记录原值**，因此 `down()` 无法精确回退。当前 live 库分布：`finance_ledger_entries` 为 cash 722 / referral 6 / referral_available 3 / referral_frozen 3；`account_transactions` 为 cash 696 / referral 6 / referral_available 3 / referral_frozen 3。**P5 ETL 必须知道这段历史** |

#### 2.1.2 三个唯一写口（新系统必须保留「唯一写口」这一结构性约束）

| 写口 | 旧实现 | 职责 | 证据 |
| --- | --- | --- | --- |
| **唯一现金余额写口** | `FinanceAccountService` | 固定锁序 `users` → `finance_accounts`；余额、台账、批次同事务提交 | `Core/FinanceAccountService.php:17-24`、`:246-256`、`:276-298` |
| **唯一台账写口** | `FinanceLedgerService` | 冻结 `event_type` 口径、`balance_after` 一致性、批次映射；三类写入 `credit` / `debit` / `restore` | `Core/FinanceLedgerService.php:13-24`、`:35-148`、`:218-223` |
| **唯一批次分配口** | `FundingLotAllocator` | FIFO 按**批次主键升序**（不按时间，历史回放存在空时间）；回补不超原入账 | `Core/FundingLotAllocator.php:15-20`、`:44-97`、`:185-187` |

**⚠ 唯一写口的真实边界（红队 B-3 修正）**：文档原称「三个唯一写口」覆盖全部资金写入。**这不准确**。实际存在**并行的第四条写路径**：

| # | 资金 | 写口 | 保护方式 | 是否在 `FinanceAccountService` 内 |
| --- | --- | --- | --- | --- |
| 1 | 现金余额 | `FinanceAccountService` | 行锁 + version | ✅ |
| 2 | 台账 | `FinanceLedgerService` | 事务内断言 | ✅ |
| 3 | 资金批次 | `FundingLotAllocator` | 行锁 | ✅ |
| 4 | **推荐奖励四列** | `ReferralService` 直接 `update user_accounts` | 行锁 + `UserAccount` 的 version | ❌ **不在** |

新系统设计时必须把第 4 条纳入同一套资金内核（或至少同一套「锁 + version + 审计」约束），否则推荐余额会变成无保护的直写路径。

**关键约束（不可推翻）**：
1. 台账写入必须在事务内，否则抛 `LogicException`（`FinanceLedgerService.php:218-223`）。
2. 批次不足时 `strict=true` 抛 409（`FundingLotAllocator.php:88-94`）。
3. `restore` 与 `markRefunded` 语义必须区分：前者「这笔钱从未花掉」回补批次剩余；后者「确实花掉了、事后退回」只写证据链不动批次剩余（`FundingLotAllocator.php:210-222`）。
4. 余额 CAS 冲突做有限重试（默认 3 次），其余业务异常不重试（`FinanceAccountService.php:158-187`）。
5. 切换期热备 `user_accounts.cash_balance`（`FinanceAccountService.php:300-330`）——**新系统不需要**，但 ETL 需知此列存在且可能与真源漂移。

#### 2.1.3 幂等语义（`finance_operations`）

`FinanceIdempotencyService` 的语义表（`Core/FinanceIdempotencyService.php:16-26`）：

| 场景 | 行为 |
| --- | --- |
| 同 `(scope, actor, key)` 且同 hash | 重放，返回首次结果 |
| 同键不同 hash | **409**，既不执行也不覆盖（防「换金额复用旧单」） |
| failed / 僵死 processing | 允许同键重试 |
| `ack_pending`（资金已提交但终态记录失败） | **409 拒绝**，不重放不重试，等人工核对 |

**⚠ 红队发现的致命缺口（B-1，必须补）**：
`ack_pending` 状态**全系统没有任何解除路径**：
- 无管理端路由（`grep -rn "ack_pending\|ACK_PENDING" routes/ app/Http/Controllers/` → **零命中**）
- 无运营页面（`frontend-admin-v4/src/pages/finance/` 只有 invoices / orders / recharges / new-customers）
- 无 CLI 修复命令
- `finance:prune-operations` **明确跳过**该状态（`PruneFinanceOperationsCommand.php:17`、`:47`），因此永久累积
- 后果：**同一幂等键的所有后续请求永远 409**，钱已扣、业务未完成、运营无法核销、用户无法解锁

→ 新系统必须在 `financial` 域提供「管理员查询并核销 ack_pending」能力（双人复核 + 审计），否则「财务可被人工接管」这一门禁不成立。已登记 `C-FIN-012b`。

**硬约束**：幂等外壳**必须在业务事务之外**。若包在业务事务里，业务回滚会把幂等事实一起带走，退化成没有幂等（`FinanceIdempotencyService.php:22-24`）。

#### 2.1.4 金额精度：旧系统已做对，必须原样继承

**这是「不可推翻」层的核心，旧实现质量高于预期，P3 重写时不得降级。**

| 事实 | 证据 |
| --- | --- |
| 存储层：金额列全部 `DECIMAL(12,2)`（live 库实测 **56 个 `decimal(12,2)` 列**，其中 53 个按命名判断为金额列），**无任何 `float` / `double` 列**（实测 float/double = 0） | live 库 `information_schema.COLUMNS` 查询；`grep -n "float(\|double(" database/migrations/*.php` 零命中 |
| 转换层：`Money::toCents()` **走字符串定点解析，不做 float 乘法** | `app/Support/Money.php:85-100`，注释明示「`0.29 * 100` 在 IEEE754 下是 `28.999999999999996`」「大额（如 `9999999999.99`）乘 100 已超出 float 的精确整数范围（2^53），直接乘法可能丢 1 分」 |
| 落库层：`Money::formatCents()` **不经 float**，直接整数除法拼字符串 | `Money.php:110-120`，注释「避免大额或负数在边界上产生 0.01 漂移」 |
| Model 层：**没有**任何金额字段 cast 成 `float` | `grep "'amount' => 'float'"` 等零命中 |
| 内存运算：仍然用 `float`（`Money::round()` / `add()` / `catalogAmountOf()` 返回 `float`） | `Money.php:62-69` |

**结论与 P3 要求**：
- 旧系统是「`DECIMAL(12,2)` 存储 + 边界处字符串定点转换 + 内存 float 运算」的混合方案。**落库边界上是正确的**，但内存里仍是 float。
- **⚠ 反例（红队 B-3 发现）**：**推荐奖励四列不走 `Money`**。`ReferralService` 直接写 `round((float) $account->referral_frozen_balance + $rewardAmount, 2)`（`:389`、`:705-706`、`:1117`、`:1129`），全程 float 算术。这是「金额精度已做对」叙事的**唯一例外**，也恰好是最容易丢钱的路径（可提现余额）。**迁移时不得沿用这套写法**，必须统一走整数分。
- 新系统按要求「统一最小货币单位整数」是更强的方案，做对了会消除内存 float 的残余风险。但**前提是迁移时不得依赖 float 中转**：
  - **禁止** `(int)(dec_value * 100)` 这类写法（正是旧注释警告的坑）
  - **必须**从 MySQL `DECIMAL` 原文（字符串）直接解析为整数分，如 `1234.56` → `123456`
  - 舍入规则必须显式：旧系统是 `round(value, 2)`（PHP 默认 `PHP_ROUND_HALF_UP`），新系统需**保持同一舍入方向**，否则分位边界上的金额会差 1 分
- **实测佐证**：live 库 `decimal(12,2)` 共 **56** 列（其中 53 个按命名判断为金额列），`float`/`double` 列 **0** 个。`int unsigned` 金额类列 11 个（可能是条数/次数，非金额），迁移前需逐列确认语义。

#### 2.1.5 对账与独立重算（红线要求「财务数据可被独立脚本重算验证」）

**重大发现：旧系统已经做过一次完整的财务账本迁移，其规则直接适用于 P5 ETL。**

`finance:rebuild`（`app/Console/Commands/RebuildFinanceLedgerCommand.php`）把旧 `account_transactions` / `refunds` / `user_accounts.cash_balance` 迁到新表（`finance_accounts` / `finance_ledger_entries` / `finance_funding_lots` / `finance_consumptions`），并生成批次与消费映射。

它的**三条不可违反规则**（`RebuildFinanceLedgerCommand.php:26-32`）必须原样继承到 P5：

| # | 规则 | 为何重要 |
| --- | --- | --- |
| 1 | **保留旧主键** | `recharge_records` 有两条外键依赖它平滑重指到新表 |
| 2 | **不重算历史 `balance_after`** | 只复制原值；差额通过追加 `calibration` 行表达。重算会篡改历史 |
| 3 | **不为历史虚高消费伪造批次** | 分配不足只登记差异，不补假数据 |

运行模式：默认 **dry-run**；`--execute` 才写库；`--verify-only` 只跑闸门（G1-G7）。**这与 P5「先 dry-run 产出差异报告」的要求完全一致**，可直接作为 ETL 设计模板。

**重要副作用（红队视角）**：该命令含 `DB::table('finance_accounts')->delete()`（`:709`）与 `insert`（`:251`），**绕过「唯一写口」**。这是允许的——它是迁移工具不是业务写入，但它证明「唯一写口」的边界是**业务路径**，不是全仓。P1 设计新系统时，迁移工具必须有独立的、显式的绕行通道，且不能与业务代码共用同一入口。

**6 个只读审计命令**（新系统必须等价或更强）：

| 命令 | 作用 | 证据 |
| --- | --- | --- |
| `finance:audit-ledger-consistency` | 流水与余额一致性、来源完整性、充值桥接覆盖；`--strict` 有不符即非零退出 | `AuditLedgerConsistencyCommand.php:31-37` |
| `payment:audit-third-party-boundary` | 审计 `payments` 是否只承载第三方真实资金流入 | `AuditPaymentBoundaryCommand.php:12-18` |
| `finance:audit-payment-structure` | 三元唯一键覆盖、订单实收投影漂移、`payments.order_id` 冗余列 | `AuditPaymentStructureCommand.php:37-42` |
| `reconcile:account-balance` | `account_transactions` 快照 vs `user_accounts` 余额 | `ReconcileAccountBalanceCommand.php:36-40` |
| `trade:reconcile-invoice-order` | `orders` 与 `invoices` 绑定关系与支付状态投影 | `ReconcileInvoiceOrderCommand.php:12-19` |
| `finance:hot-standby-drift` | **三方比对**：账户余额 / 批次剩余合计 / 热备列；`--repair` 只修热备列 | `FinanceHotStandbyDriftCommand.php:14-35` |

**账实不符当前是存量问题，不自动修复**：审计命令明确「账实不符属于存量业务数据问题，不在此自动修复」（`AuditLedgerConsistencyCommand.php:19-21`）。P0 结论：ETL 必须带出这些差异，不得静默抹平。

### 2.2 `billing` — 订单 / 账单 / 支付 / 充值

#### 2.2.1 三件套职责分离（项目不可破坏不变量）

| 概念 | 旧表 | 语义 | 状态机 |
| --- | --- | --- | --- |
| **订单 Order** | `orders`（544 行，注释「履约工单表」） | **购买契约**：买什么、多少、优惠、履约状态 | `0 待支付 / 1 已支付 / 4 已取消 / 5 已退款`（`OrderStatus.php`） |
| **账单 Invoice** | `invoices`（3150 行，注释「财务入口」） | **结算凭证**：资金域唯一真源，所有购买/续费/充值/扣款/退款都以账单为入口 | `0 未付 / 1 已付 / 2 部分已付（派生展示，不落库）/ 4 已取消 / 5 已退款`（`InvoiceStatus.php`） |
| **支付 Payment** | `payments`（442 行） | **资金流入**：**只**记真实第三方资金流入 | `0 待支付 / 1 成功 / 4 已取消 / 5 已退款`（`PaymentStatus.php`） |

**账单类型 8 种**（`InvoiceType.php`）：`new` 新购 / `renew` 续费 / `recharge` 充值 / `upgrade` 附加配置 / `deduction` 扣款 / `refund` 退款红字 / `referral_credit` 推荐奖励 / `manual` 手工。

**关键口径**（`Money.php:56-69` 注释）：
- 目录价 = 应付价 + 优惠券减免 + 会员折扣减免；**账单是唯一还原入口**，订单金额列降级为创建时快照，不参与资金还原。
- 若直接用折后价写 `services.amount`，续费会对折后价二次打折，产生 `0.75^n` 复利衰减。这是旧系统踩过的真实坑。

**支付边界**（`PaymentBoundaryAuditService.php:15-16`）：第三方网关清单 `PaymentGatewayCode::THIRD_PARTY_GATEWAYS`；`balance` / `manual` / `free` **不是第三方**，不得进 `payments`。

#### 2.2.2 支付回调与幂等

| 事实 | 证据 |
| --- | --- |
| 回调入口为**未认证**路由，但限流在验签之前 | `routes/v2-client.php:45-53` |
| 网关别名不在第三方清单时直接 404，不进未认证链路 | `routes/v2-client.php:50-52` |
| `payment_callbacks` 是回调凭证唯一投影写入口，各流（充值/账单/混合/退款）都经此落审计 | `PaymentCallbackProjector.php:14-18` |
| 回调写失败必须可恢复：`ack_pending` 状态即为此设计 | `FinanceIdempotencyService.php:28-32` |

#### 2.2.3 混合支付（余额 + 网关）—— 最复杂的资金链路

`MixPaymentService::payByBalanceAndGateway` 的固定顺序（`MixPaymentService.php:58-140`）：
1. 解析网关并校验启用；
2. **账单级支付锁** `lock:pay:invoice:{id}`（与余额支付、单网关支付共用，防同一账单交叉支付；`MixPaymentService.php:67-68`）；
3. 事务内锁 invoice + user；
4. 校验账单状态为 UNPAID、余额支付额 `>0` 且 `<` 待付额、余额充足；
5. `accounts->debit` 预扣 → `reservePaidProjection` 递增投影；
6. 事务外创建网关支付单（复用同网关同通道同金额的 PENDING 单）；
7. 失败时 `restoreReservedMixBalance` 回补，并记录 `recordPendingMixRestore` 供重放。

**不可推翻**：预扣与回补必须对称；`payments.payment_type` 作为通道快照，同网关不同通道的 PENDING 单**不可互相复用**（`MixPaymentService.php:140-144`）。

#### 2.2.4 支付成功后的编排（`InvoicePaidOrchestrator`）

`handlePaidInvoice`（`InvoicePaidOrchestrator.php:60-144`）的顺序即契约：

```
账单状态校验 → 标记履约 pending → 履约（Order 路径优先，降级 Invoice-only）
→ 推荐奖励（upgrade 与短信资源包账单不发）→ 优惠券同步 → 管理员通知
→ 派发 InvoicePaid 领域事件 → 客户端通知
```

**新系统建模要点**：这是 `billing` 域向外发布领域事件的地方，事件类型应落 `platform/contract`，由 Outbox 保证「账单已付」与「履约/奖励/通知」的一致性（旧系统用同步调用 + 队列混合，新系统统一走 Outbox）。

#### 2.2.5 支付渠道与插件

`PaymentGatewayInterface` 显式声明 **9 个方法**（`app/Contracts/Integrations/Payments/PaymentGatewayInterface.php:12-36`）：`key` / `name` / `isEnabled` / `matchesMerchantId` / `supportsAction` / `precreate` / `query` / `verifyNotify` / `buildNotifyResponse`。

→ 新系统插件接口按此能力面重新设计，但**必须显式声明方法集**，禁止 `__call()` 动态转发（红线）。

---

## 3. 支撑域与通用域建模

### 3.1 `catalog` — 商品 / 定价 / 分组 / 发布

| 概念 | 旧表 / 代码 | 要点 |
| --- | --- | --- |
| 商品 | `products`（133 行） | 分类、定价、库存、上游绑定、开通策略 |
| 三级分组 | `first/second/third_product_groups`（6/15/25 行） | 承载展示配置；`ProductGroupHierarchyService` 负责层级 |
| 产品类型 | `product_types`（8 行）+ `app/Constants/ProductType.php` | **业务类型即能力契约**，替代 8 值 PHP 常量作运行时真源。新类型：`cloud_server` / `game_cloud` / `cloud_desktop` / `bare_metal` / `cdn` / `physical_machine` / `web_hosting`；legacy：`vps` / `dedicated` / `hosting` / `domain` / `other` |
| 发布包 | `product_releases`（129 行） | **不可变配置快照**，发布/灰度/回滚的唯一单元 |
| 发布事件 | `release_events`（131 行） | append-only，无删除入口，用于举证 |
| 灰度 | `release_rollouts`（0 行） | 白名单 / 分群 / 百分比，稳定哈希命中 |
| 审批 | `approval_requests`（0 行） | 编辑与发布分权，append-only |
| 属性 Schema | `catalog_attribute_schemas`（0 行） | 按产品类型版本化字段字典 |
| 定价 | `Pricing/**`（3）、`MemberGroupDiscountService`、`MarketingProductGroup*` | 会员等级折扣、营销组 |

### 3.2 `provisioning` — 开通 / 续费 / 升降配

| 用例 | 旧实现 | 要点 |
| --- | --- | --- |
| 开通 | `ProvisionService::processPaidOrder` / `processPaidInvoice` | **租约机制**防并发重复开通：`acquireProvisionLease` / `renewProvisionLease` / `releaseProvisionLease`（`ProvisionService.php:680-783`） |
| 开通重试 | `retryFailedProvision` | `service_provision_attempts`（4180 行）记录每次请求应答摘要 |
| 续费 | `ServiceRenewService` | 履约状态机 `pending/processing/succeeded/failed`（`:48-58`）；周期排序表 `CYCLE_SORT_MAP` |
| 升降配 | `ServiceUpgradeService` | 预览/报价/建单/履约四段；`lockForUpdate` 服务行（`:152`） |
| 流量包 | `ServiceTrafficPackageService` | 报价 + 建单 + 履约 |

**新系统建模要点**：开通是**跨域长事务**，必须用「状态机 + 租约 + 幂等键」而非数据库长事务。旧系统用 `service_provision_attempts` 做证据链，新系统应改为 Outbox + 状态机。

### 3.3 `upstream` — 上游供应商对接

**能力接口按域拆分（13 个 `Provides*` 接口）**，这是插件接口设计的直接依据：

| 接口 | 能力 | 证据 |
| --- | --- | --- |
| `ProvidesProvisioning` | `provisionOrder` | `Upstream/Contracts/ProvidesProvisioning.php:10` |
| `ProvidesRenewal` | 续费恢复 | `ProvidesRenewal.php:16` |
| `ProvidesStatusSync` | 批量状态同步 | `ProvidesStatusSync.php:10` |
| `ProvidesSelfStatusSync` | 自觉状态同步 | 同名文件 |
| `ProvidesScheduledAuthRefresh` | 定时刷新鉴权 | 同名文件 |
| `ProvidesConsoleAccess` | 控制台访问 | 同名文件 |
| `ProvidesConsoleCatalog` | 批量商品配置与库存 | `ProvidesConsoleCatalog.php:14-15` |
| `ProvidesConsoleNetwork` | 网络/升级/流量包/上游账单 | `ProvidesConsoleNetwork.php:10-21` |
| `ProvidesConsoleRuntime` | 详情/VNC/电源/重装/监控 | `ProvidesConsoleRuntime.php:10-19` |
| `ProvidesConsoleSecurity` | 自定义模块 | `ProvidesConsoleSecurity.php:10-11` |
| `ProvidesSmsSending` | 短信发送 | 同名文件 |
| `ProvidesSupplierFormSchema` | 供应商表单 Schema | `ProvidesSupplierFormSchema.php` |
| `ProvidesUpstreamLoginEndpoints` | 登录端点 | 同名文件 |

**旧上游驱动**：`app/Services/Upstream/Drivers/HostingPanelApi/`（+ 3 个 servers 插件：`mcloud`、`zjmf_finance`、`demo_servers`）。
**红线**：`zjmf_finance` 是**独立 provider 概念**，不得与共享主机面板 transport 混为一谈。

### 3.4 `identity` — 用户 / 会话 / 鉴权 / RBAC

| 主题 | 旧实现 | 要点 |
| --- | --- | --- |
| 管理端鉴权 | Sanctum + `ensure.admin` + `permission:{code}` | `EnsureAdminAuthenticated.php`、`CheckPermission.php` |
| 用户端鉴权 | Sanctum + `ensure.client` | `EnsureClientAuthenticated.php` |
| 开放 API 鉴权 | HMAC-SHA256 + `open.api:{scope}` | `AuthenticateOpenApi.php` |
| 管理端 MFA | TOTP，setup/enable/disable 各自限流 | `routes/v2-admin.php:61-70` |
| 权限码 | 80 个常量，16 个分组 | `app/Support/AdminPermissions.php`（369 行） |
| 客户类型 | `personal` / `enterprise` / `channel` | `CustomerMenuProfile.php:24-29` |
| 控制台动作策略 | `allowed_actions` 唯一计算入口，**fail-closed** | `ConsoleActionPolicy.php:16-33` |
| 改密码吊销会话 | 改密码时 `tokens()->delete()` 并写安全审计、可发告警 | `AuthService.php:659-679` |

**开放 API 的 9 步判定顺序（顺序即安全）**：存在 → 用户可用 → 禁用/过期 → IP → 时间戳 → **签名** → **nonce** → 限流 → scope（`AuthenticateOpenApi.php:36`）。

签名必须先于 nonce 消费，否则攻击者可用错签名抢占 nonce 把真实请求判成重放（零成本 DoS）（`AuthenticateOpenApi.php:37-38`）。前五类失败对外统一 `40100`，真实原因只进日志（`:39-40`）。

**新系统**：JWT（access 15min + refresh 7d）+ Redis 吊销列表；**不复用** `personal_access_tokens` 语义（该表 43 行属于 ETL 丢弃范畴，见 `MIGRATION-MAP.md`）。

#### 3.4.1 跨应用单点登录（红队 B-4：原文档完全未覆盖）

**现状（实测）**：官网 `frontend-user-v3-www` 与用户中心 `frontend-user-v4-console` 是**两个独立部署站点**，靠同主域 Cookie 共享 `client_token`：

| 端 | 配置 | 证据 |
| --- | --- | --- |
| 官网 | `VITE_SESSION_COOKIE_DOMAIN=.coyjs.cn` | `frontend-user-v3-www/.env:5`；`src/app/runtime/session.ts:6`（`cookieDomain`） |
| 用户中心 | `VITE_SESSION_COOKIE_DOMAIN=.coyjs.cn` | `frontend-user-v4-console/.env:6` |
| 共享实现 | `cookieDomain` 设置后会话写 Cookie 而非 localStorage，「以便在同一主域的不同子域/端口间共享登录态」 | `shared/runtime/session.ts:5-13`、`:60-96` |

**为什么 ADR-001 没解决它**：ADR-001 合并的是 `console-v5` → `user-v4-console`；**官网 `www` 仍是独立站点**。ADR-001 里「跨 SPA 跳转不再必要」说的是「跳转」，**不等于**「登录态共享」。这个能力原封不动存在，但**矩阵 21 条 identity 能力一条都没覆盖跨端登录态**。

**后果**：新系统若 refresh token 只存 localStorage（非 Cookie），官网登录后进控制台需**二次登录**，用户可感知的转化损失。

**新系统要求**：
- 必须显式设计「官网 ↔ 用户中心单一登录态」。推荐方案：refresh token 走 `.{domain}` 的 HttpOnly + Secure + SameSite=Lax Cookie（顺带消除 R-18 的 XSS 可读问题）；或统一身份子域做 OIDC 式跳转。
- 已登记 `C-IDN-023`（client / system，★★）。
- P4 官网**若**用 SSR（当前实现是 Vite SPA，见 §5.2），SSR 路径需能读到登录态（Cookie 可用；localStorage 不可用）——这也是选 Cookie 方案的额外理由。

### 3.5 `notification` — 消息 / 邮件 / 站内信

**Outbox 已存在且质量很高**：

| 事实 | 证据 |
| --- | --- |
| `record()` **必须在业务事务内**调用（投递任务即事务 Outbox），否则抛 `LogicException` | `Messaging/MessageRepository.php:19`、`:54-55` |
| 用**加锁读**而非一致读：MySQL REPEATABLE READ 下普通快照早于并发事务提交，会丢唯一键冲突并回滚整个业务事务 | `MessageRepository.php:68-70` |
| 租约状态机 `claim` / `finish` / `recoverExpired` | `MessageRepository.php:120-280` |
| 数据库是待投递队列真源，Redis 只是加速通道 | `routes/console.php:58-63` |

**新系统**：事件类型定义在 `platform/contract`，发布方与消费方各自实现，Asynq 做投递。**必须保留「业务事务内落 Outbox」与「租约 + 过期回收」两条语义**。

### 3.6 `sms` — 商品化短信（高风险域）

**这是全系统状态机最复杂的域之一**，17 个服务 + 16 张表。

发送链路固定 9 步（`Sms/SmsSendService.php:27-31`）：

```
① 参数与数量上限 → ② 幂等占用 → ③ 签名解析 → ④ 通道解析
→ ⑤ 防刷前置（逐号拦截）→ ⑥ 额度预检 → ⑦ 逐号调上游
→ ⑧ 结算（先扣资源包、缺口按量扣现金）→ ⑨ 返回批次
```

| 硬规则 | 证据 |
| --- | --- |
| **计费口径：按「受理成功条数」计费**，上游 blocked/failed 不计平台费 | `SmsSendService.php:35-36` |
| 资源包 **FEFO**（先到期先扣），可用性以 `expires_at` 为准不看 `status` | `SmsPackageService.php:17-25` |
| 资源包流水**只增**，`Σ delta_count` 可任意时刻重算剩余 | `SmsPackageService.php:24-25` |
| 发送幂等键 `(user_id, idempotency_key)` 唯一 | `2026_11_12_000001_create_sms_service_tables.php:246` |
| 签名/模板**状态机约束发送**，只有 `approved` 且已回填上游 ID 才可用 | 表注释（`sms_signatures`） |
| 签名黑名单按关键词拦截 | `sms_signature_blacklists`（live 库有，`docs/DATABASE.md` 未收录） |
| 智能检查**只告警不阻断**，且**不得出现在发送链路里** | `SmsSendService.php:32-34` |
| 租户 = `users.id`，无独立 tenant 实体 | 全库 13 处 `tenant` 提及均为注释语义 |

**上游同步**：`sms:sync-signatures` 每 10 分钟（`routes/console.php:73-78`）；`sms:maintain` 每 5 分钟（`:65-71`）。插件未启用时**静默成功**（上游账号没开通是常态，不该每分钟记失败）。

**新系统建模要点**：`sms` 与 `finance` 的耦合点是「按量扣费」——`sms_payg_charges` 关联台账行。跨域边界必须走接口：`sms` 定义 `Charger` 接口，`finance` 实现，`cmd/` 注入。

### 3.7 `plugin` — 插件运行时（高风险域）

**21 个插件 / 7 个域**：

| 域 | 插件 | 能力声明 |
| --- | --- | --- |
| `addons` | `aliyun_oss` `demo_style` `ftp` `qiniu` `tencent_cos` | `media.storage` |
| `captcha` | `geetest` `vaptcha` | `config` `verify` `script` |
| `certification` | `baidu_face` `demo_verification` | `personal` `scan_url` `query_status` `direct_verify` `verify_callback` `fee_config` |
| `gateways` | `ali_pay` `demo_pay` `yi_pay` | `precreate` `query` `notify_verify` |
| `mail` | `demo_mail` `multi_smtp_round_robin` `smtp` | `html` `smtp` `round_robin` `cooldown` |
| `servers` | `demo_servers` `mcloud` `zjmf_finance` | 接口类名（如 `ProvidesSmsSending::class`） |
| `sms` | `aliyun` `demo_sms` `stay33` | `verify_code` `message` |

**旧清单字段**（`plugins/*/*/config.php`）：`domain` / `slug` / `key` / `name` / `version` / `entry` / `capabilities` / `configSchema` / `extra`。

**旧运行时**：`PluginFileLoader`（`require_once` 递归）、`PluginManifest`、`PluginPackageHasher`（sha256 存 `integration_plugins.manifest_hash`）、`PluginRuntimeRegistry`。

**新系统**：编译期注册表，能力接口 + `init()` 自注册 + 主程序空导入。**敏感配置加密、API 只返回「是否已配置」与脱敏预览**两条业务要求必须保留（红线）。

### 3.8 其余通用域

| 域 | 旧入口 | 说明 |
| --- | --- | --- |
| `ticket` | `Ticket/**` | `tickets`（83）+ `ticket_replies`（212）；回复、闭单、重开、召回 |
| `content` | `Content/**` + `Site/**` | 文章 / 分类 / 媒体库 / 公告已读 / 首页 Hero；官网公开只读接口在 `routes/api.php:20-33` |
| `serviceconsole` | `ClientServiceConsole/**`（15） | 服务详情 / 电源 / 重装 / VNC / NAT / 安全组 / 流量包 / 升降配 / 动作策略 |
| `marketing` | `Coupon*`（6 服务） | 优惠券 / 发券活动 / 领取 / 高价值发放审批 |
| `referral` | `Referral/**`（4） | 推荐奖励（冻结→释放）、推广大使、提现审批 |

---

## 4. 领域事件清单（新系统 `platform/contract` 的事件类型草案）

从旧系统可提取的事件（**证据驱动，不臆造**）：

| 事件 | 触发点 | 消费方（旧系统） | 证据 |
| --- | --- | --- | --- |
| `InvoicePaid` | 账单已付 | 客户端通知、履约、推荐奖励、优惠券同步 | `app/Events/InvoicePaid.php`、`InvoicePaidOrchestrator.php:134` |
| `invoice.paid`（消息） | 同上 | `SendInvoicePaidClientNotification` | `app/Listeners/SendInvoicePaidClientNotification.php` |
| `service.auto_renew` | 定时任务 | `ServiceRenewService` | `CoreScheduledTaskProvider.php:39-57` |
| `payment.callback` | 网关回调 | `PaymentCallbackProjector` | `PaymentCallbackProjector.php` |
| `sms.message.sent` | 短信受理 | `SmsAnomalyService`（异步告警，不在主链路） | `SmsSendService.php:32-34` |
| `heartbeat.task.*` | 调度钩子 | 插件任务、旧系统 Hook | `ScheduleHookService.php:20-44` |
| `message.delivery.*` | 投递状态机 | `MessageDispatcher` | `MessageRepository.php:189-280` |
| `approval.decided` | 产品审批 | 发布流程 | `approval_requests` 表注释 |

> **未确认**：旧系统事件没有统一的类型目录，上述是从调用点反推。新系统必须在 P1 定稿完整事件目录，并写入 `platform/contract`。

---

## 5. Go 包结构方案（按限界上下文分包）

**硬规则**（来自《重构任务文档》）：`cmd/` + `internal/{domain}/` + `pkg/`；按限界上下文分包，**禁止按 controller/service/repo 技术层分包**；每域只通过 `api.go` 导出对外符号，它是**同包文件不是子包**。

```
reconstruction/
├── cmd/
│   ├── api/                 # HTTP Server 入口，唯一装配层
│   ├── worker/              # 异步 Worker（当前为空壳，见 OPS-WORKER-STUB）
│   ├── scheduler/           # 定时调度（当前为空壳）
│   ├── vnc-relay/           # TCP/WS 双向中继（当前为空壳）
│   ├── etl/                 # 独立 ETL 程序（migrate 已实现；archive/reconcile 未实现）
│   └── adapter/             # 仓储适配器（域接口 → sqlc/SQL 实现）
├── internal/
│   ├── platform/            # 横切，无业务（17 个包，见下）
│   ├── platform/contract/   # 纯类型：DTO / 事件 / 枚举（无行为）
│   ├── finance/             # ★核心：扁平文件，无子包（见下方偏差）
│   ├── billing/             # ★核心：扁平文件
│   ├── catalog/
│   ├── provisioning/        # 只有 model.go，无 http.go
│   ├── upstream/
│   ├── identity/
│   ├── notification/
│   ├── ticket/
│   ├── content/
│   ├── serviceconsole/
│   ├── (sms/ 未建)          # 表已建（000019），域实现与 internal 包都不存在
│   ├── (marketing/ 未建)    # 表已建（000020），域实现不存在
│   ├── (referral/ 未建)     # 表已建（000021），域实现不存在
│   ├── (plugin/ 未建)       # 表已建（000022），插件注册表不存在
│   └── gen/                 # oapi-codegen 生成物（单向被依赖）
├── api/openapi.yaml
├── db/
│   ├── migrations/
│   └── queries/
├── frontend/                # 三个 React 端（P4，ADR-001 定三端）
│   ├── admin/               # Vite + React 19 + Arco Design
│   ├── www/                 # **同样是 Vite SPA**（不是 Next.js，见偏差 §5.2）
│   └── console/             # Vite + React 19 + Arco Design（原 console-v5 已并入）
└── docs/
```

### 5.1 依赖规则（`depguard` 强制）

| 规则 | 内容 |
| --- | --- |
| R1 | 禁止循环依赖 |
| R2 | **任何域不得 import 另一个域的包**（含核心域互引） |
| R3 | 域只能依赖：标准库、`internal/platform`、`internal/platform/contract` |
| R4 | 跨域同步调用用依赖倒置：消费方定义接口，`cmd/` 装配注入 |
| R5 | 跨域异步用领域事件 + Outbox |
| R6 | 每域只经 `api.go` 导出 |
| R7 | `internal/gen` 只能被业务域单向依赖 |

> **R6 的实际执行情况（2026-11-19 核实，审计 `API-EXPORT-SURFACE`）**：
> `ls internal/*/api.go` 只有 **3 个**：`billing` / `finance` / `notification`。
> `catalog` / `content` / `identity` / `serviceconsole` / `ticket` / `upstream`
> / `provisioning` **没有 `api.go`**，对外符号（如 `catalog.AdminProductLister`
> 在 `catalog/http.go`、`identity.UserDirectory` 在 `identity/http.go`）直接
> 定义在实现文件里。
>
> **为什么不硬修**：Go 的可见性只能到包级，`api.go` 只是「同包的约定文件」，
> 无法在编译期阻止别人引用同包其它文件里的导出符号。把其余 7 个域的导出面
> 重新划线会牵动 `http.go` 的类型声明与全仓引用点，**风险大于收益**。
> 因此**如实记录为已知偏差**，并登记为 `QUEUE.md` 的 `P4-API-EXPORT-SURFACE`
> （TODO）。真正能强制隔离的路径是 `internal/<域>/internal/` 子包，但那要求
> 先把域拆成「公开 API 包 + 私有实现包」，属架构级重构，不在当前批次范围。

**已识别的跨域同步调用点（P1 必须设计接口）**：

| 调用方 | 被调方 | 场景 | 旧证据 |
| --- | --- | --- | --- |
| `billing` | `finance` | 余额支付扣款、混合支付预扣 | `MixPaymentService.php:97-110` |
| `billing` | `provisioning` | 账单已付 → 履约 | `InvoicePaidOrchestrator.php:83-98` |
| `billing` | `referral` | 账单已付 → 推荐奖励 | `InvoicePaidOrchestrator.php:95-97` |
| `billing` | `marketing` | 支付后优惠券同步 | `InvoicePaidOrchestrator.php:101-114` |
| `billing` | `notification` | 支付成功通知（事件） | `InvoicePaidOrchestrator.php:134` |
| `sms` | `finance` | 按量扣费 | `SmsSendService.php`（9 步链路第 ⑧ 步） |
| `sms` | `billing` | 资源包购买建单 | `SmsPackageController::storeOrder` |
| `sms` | `upstream` | 签名/模板上游同步 | `SmsSignatureUpstreamService` |
| `provisioning` | `upstream` | 开通/续费/升配 | `ProvisionService.php:258` |
| `serviceconsole` | `upstream` | 电源/重装/VNC/监控 | `ClientServiceConsole/**` |
| `provisioning` | `catalog` | 读取商品配置 | `ProvisionPlanBuilder` |
| `serviceconsole` | `catalog` | 控制台模板/动作能力 | `ConsoleActionPolicy::resolve`（`:59-80`）；动作常量 `:26-40` |

---

### 5.2 计划结构 vs 实际结构（2026-11-19 核实）

审计 `DOC-DOMAINMODEL-STACK` 指出本节的「计划」被当成「事实」在传。逐条对照：

| 项 | 本节原计划 | 实际仓库 | 处置 |
| --- | --- | --- | --- |
| 目录名 | `web/{admin,www,console}` | **`frontend/{admin,console,www}`** | 已按实际改写上方树 |
| 官网技术栈 | Next.js 15 + TDesign + ISR | **Vite + React 19 + Arco Design**（`frontend/www/package.json` 无 `next` / `tdesign`，`scripts.build` 是 `tsc --noEmit && vite build`） | **已知偏差**：`API-DESIGN.md` §2.4 的「SEO 要求：Next.js App Router + 构建期 ISR」**当前无法满足**。`frontend/www` 是纯客户端 SPA，首屏依赖 JS，`sitemap.xml` / `robots.txt` / JSON-LD 均未实现。见 `P4-WWW` 待办 |
| admin / console 技术栈 | Arco / TDesign | 两端都是 **Arco Design 2.66.18 + React 19.3.1** | 已按实际改写 |
| finance 子包 | `account/` `ledger/` `lots/` `reconcile/` `refund/` `internal/` | **扁平文件**：`account.go` `ledger.go` `lot.go` `reconcile.go` `refund.go` 等，**无子包** | **已知偏差**：`internal/<域>/internal/` 的「本域私有」隔离在 Go 里无法靠目录实现（同包即公开）。当前靠 `api.go` 约定 + 代码审查 |
| billing 子包 | `order/` `invoice/` `payment/` `recharge/` | **扁平文件**（18 个源文件） | 同上 |
| sms / marketing / referral / plugin | 四个 internal 目录 | **四个都不存在**，只有迁移表 | 域实现未开始，见 `QUEUE.md` / 审计 `API-EXPORT-SURFACE` |
| `gen/` | `internal/gen` | `internal/gen`（oapi）+ `db/gen`（sqlc） | 实际是两个生成物目录 |

> **这张表是唯一的「计划 vs 现实」对照**。以后要引用本节，先看这张表——
> 上面的树是「目标结构」，不是「现状」。

## 6. 风险与未决项

| # | 风险 / 未决 | 影响 | 处置 |
| --- | --- | --- | --- |
| R-01 | `reconstruction/` 工程骨架完全缺失 | P2 无法「复用并按需扩展」 | **已解除（ADR-002）**：裁决从零新建。《第一节》「不得另建一套」在项目内失效，改为按《第二节决策表》+《企业级工程约束》逐项落实 |
| R-02 | `frontend-console-v5` 工作区缺失，仅存于孤立提交 | 原为「四端变三端，云服务器控制台上线缺失」 | **已解除（ADR-001）**：不重建，能力已并入 `frontend-user-v4-console`（29 文件字节一致 + 37 演进版 + 17 个 E2E 用例名一致 + VNC 解码器整体迁移）。门禁第 6 条改为三端 |
| R-03 | 财务域存在**存量账实不符**（`finance_reconciliation_diffs` 7 条；审计命令明确不自动修复） | ETL 若不携带差异，新系统「财务重算一致」门禁可能一开始就是红的 | P1/P5 必须把这些差异显式带出并逐条裁决 |
| R-04 | `user_accounts.cash_balance` 热备列与真源双写 | 若漂移，ETL 取哪个作准 | 以 `finance_accounts.available_amount` 为真源；`cash_balance` 仅作校验（`FinanceAccountService.php:300-303` 注释亦如此） |
| R-05 | 短信域 16 张表 + 17 个服务，状态机最复杂 | 重写成本与回归风险最高 | 高风险域强化验证；先建状态机 golden case |
| R-06 | 插件 21 个、能力声明格式不统一（字符串 vs 接口类名） | 编译期注册表映射需逐个人工核对 | 按《第四节》要求写「旧能力 → 新接口方法 → 验收用例」对照表 |
| R-07 | 旧系统事件无统一目录 | Outbox 事件设计可能漏 | P1 定稿事件目录并双审 |
| R-08 | 调度语义复杂（19 核心任务 + 4 旧 Hook + 插件任务 + 15 分钟槽位去重） | 新 `robfig/cron` 若简单每分钟跑一次会重复执行 | **槽位序号由时间戳推导，不依赖进程内状态**：`TickSlot::globalNumber()` = `intdiv(ts, 900) + 1`，`dailyIndex()` = `hour*4 + minute/15 + 1`（`TickSlot.php:24-32`）。**进程重启不会重置序号**，这是旧系统的正确设计，新系统照此实现即可。真正需复刻的是「同一槽位不重复派发」的持久化去重（`schedule_ticks` 表 2883 行）与 `HeartbeatTaskRegistry` 的 4 个 Provider 聚合 |
| R-09 | **VNC Relay 是独立常驻进程**：`vnc:relay`（WebSocket 中转，浏览器只连本站域名） | 任务文档的四常驻进程假设**成立**。**但守护方式原文档写反了（红队 B-5）**：`vnc:ensure-relay` **不是**自动拉起，其类注释明确「不再注册到心跳任务，仅保留为手工健康检查/故障修复命令」（`VncRelayEnsureCommand.php:14-16`），且全仓 `grep "vnc:ensure-relay"` 除命令自身外**零注册**。真正的守护靠宝塔进程守护（`docs/参考资料/运维/部署与调度指南.md:32`、`:66`） | P2 的 `cmd/vnc-relay` 必须提供**真正的进程守护**（systemd/容器 restart policy）与 **liveness 探针**，不得依赖「心跳里调 ensure」这种假自愈。`relay_token` 每次兑换独立签发，不得复用（`ServiceVncService.php:274-283`） |
| R-10 | **四常驻进程的守护与开机自启在文档中零提及** | 旧系统靠宝塔（计划任务 + 进程守护）；新系统是 `cmd/{api,worker,scheduler,vnc-relay,etl}` 五个二进制，谁来拉起、谁做 liveness、重启后谁自愈，无一处交代 | 这是「上不了线」级缺口。P2 必须产出 systemd unit / 容器编排 + 健康检查 + 开机自启，并纳入门禁第 10 条验收 |
| R-11 | **迁移工具会绕过唯一写口**：`finance:rebuild --fresh` 直接 `delete`/`insert` `finance_accounts` | 若新系统把迁移工具当业务代码同入口，会破坏「唯一写口」的结构性约束 | P1 必须给迁移工具独立的、显式的绕行通道（独立二进制 `cmd/etl`），且不得与业务 handler 共用 repository |
| R-12 | `refunds` 表（3 行）标注「功能已移除不再产生新行」，但仍有数据 | 若「功能已移除」被理解为「可丢弃」，会违反「存量业务数据不得静默丢弃」红线 | ETL 必须迁移并留档。**已确认迁移语义**：`manual_mark` 行以 `funds_moved=0` + `data_origin=legacy_manual_mark` 只读保留，不参与可退额计算；`BackfillRefundRecordsCommand.php:57` 已有迁移实现可参考 |
| R-13 | 能力矩阵 C-OPS-004 只有「发起备份并下载」，**缺「恢复演练」能力**（旧 `DatabaseBackupTaskService` 无 sha256、无 restore 验证） | 门禁第 9 条要求「restore 到临时库并比对成功」，没有该能力就无法过门禁 | P1/P2 必须新增「恢复演练」能力与自动化脚本。已登记为 `C-OPS-004b`（标注「新系统必须补齐」） |
| R-14 | **资金真源共「三张台账 + 一张余额表」**：`finance_ledger_entries`（733 行）与 `account_transactions`（708 行）并存，另加 `user_accounts.referral_*` 四列（红队 B-3 扩展），`account_type` 分布几乎一致但不完全相同（cash 722 vs 696） | 若 ETL 只迁一张，另一张的历史会丢；若两张都迁，可能重复计数 | P1 必须先裁决「以哪张为真源」，并核对两表差异。`normalize_ledger_account_type.php` 已把两表都作为归一对象。**关键**：存在受护栏保护的归档迁移 `2026_10_21_000016_archive_legacy_finance_tables.php`，计划把 `account_transactions` → `archived_account_transactions`、`refunds` → `archived_refunds`（改名不 DROP，留审计口径），但**必须 `FINANCE_ALLOW_RETIRE=true` 才执行**，当前 live 库仍是原名 → **说明 T+7 退役尚未执行**。ETL 必须同时兼容「已改名」与「未改名」两种形态 |
| R-15 | **热备列无 version 保护，且存在「重建直写新表不走内核」的路径**（`FinanceHotStandbyDriftCommand.php:14-24` 注释明示） | 「唯一写口」在历史上**被绕过过**，`cash_balance` 可能已漂移 | 已有三方对账命令 `finance:hot-standby-drift`；ETL 取真源前必须先跑它确认无未解决漂移 |
| R-16 | **服务分类不能只用 `product_type`**：用户端「已开通产品」按**一级菜单 code**（`first_product_groups.code`）分组，注释明示「两个一级菜单同为 `cloud_server` 时不得被合并」；只展示前台可见前 5 个一级菜单，第 6 个固定为「其他服务」 | 三端合并（ADR-001）后，用户中心的服务列表若按 `product_type` 简单分类，会把原本独立的两个 `cloud_server` 类目错误合并，用户看到的产品分组与原控制台不一致 | P1/P4 必须继承「按一级菜单 code 分组 + 前 5 + 其他服务」语义（`ServiceOverviewService.php:231-250`）。能力矩阵 C-SVC-001 需补充该细分口径 |
| R-17 | **原 console-v5 是独立部署站点**（独立域名 `console-server.*`、独立发版、`VITE_CONSOLE_ASSET_BASE_URL`） | ADR-001 合并后失去「只发控制台不发用户中心」的独立发版权；若产品侧要求独立域名/独立发版，三端方案无法满足 | 已在 `DECISIONS.md` ADR-001「被放弃的收益」显式记录。P4 若确认需要独立站点，需重审 ADR-001 |
| R-18 | **跨应用登录态靠同主域 Cookie 共享，且是「非 HttpOnly 脚本 Cookie」** | 旧控制台与用户中心是两个 SPA，凭 `.coyjs.cn` 域 Cookie 共享 `client_token`（`shared/runtime/session.ts:3-13`）。合并为三端后同属一个 SPA，共享**变得更简单**，但**XSS 可读取凭证的残余风险并未消除**：注释明示「后端当前是纯 Bearer Token 模式，凭证必须能被前端 JS 读到才能放进 Authorization 头，因此写入的 Cookie 只能是非 HttpOnly 的脚本 Cookie，XSS 仍可读取」（`session.ts:31-40`） | 新系统改用 JWT + Redis 吊销（决策表），**这是消除该风险的机会**：应改为 HttpOnly + Secure + SameSite=Lax 的服务端会话 Cookie，或 access token 存内存 + refresh token 用 HttpOnly Cookie。P1 安全设计必须处理，不能默认沿用旧姿态。`SameSite=Lax` 而非 `Strict` 的原因也有实测依据（`session.ts:42-47`：Strict 会让外链进站首屏显示未登录） |
| R-19 | **「功能半死 / 已停写但仍在读」的 5 张表未进入 ETL 范围**（红队发现；`sms_channels` 已移出，见 R-29） | 若 ETL 漏建或静默丢弃，会造成功能缺失或数据丢失：`schedule_run_logs`（28,358 行，`ScheduleRunLogService.php:53` 明示「V9-02 已停写」但仍在读）、`message_logs`(394)、`message_recipients`(48)、`gateway_logs`(42)、`experience_templates`(5，`ProductRegistryController.php:82-150` 在用） | P1 必须逐表裁决「迁移 / 归档 / 丢弃并留档」。原文档 R-11 只识别了 `refunds` 一张。**注**：`sms_channels`/`sms_channel_routes` 是**运行时在用**的能力（解析链第 1-3 级），不属半死表，已单独记为 R-28 |
| R-20 | **软删语义未登记**（红队发现） | `users`、`products`、`coupons`、`content_articles` 有 `deleted_at`；交易四表（`services`/`invoices`/`orders`/`payments`）的软删**已于 2026-10-25 移除**（`2026_10_25_110100_remove_soft_deletes_from_trade_tables.php:10-18`） | ETL 若「全量迁移」会把软删用户/商品也迁过去；新系统若无软删语义就等于**复活已删数据**。P1 必须明确每张表的软删行处置 |
| R-21 | **ETL 外键插入拓扑序未登记**（红队发现） | `finance_ledger_entries.account_id → finance_accounts.id RESTRICT`；`finance_funding_lots` 同时依赖 accounts + entries。插入顺序必须是 `users → finance_accounts → finance_ledger_entries → finance_funding_lots → finance_consumptions` | P5 若按表名字母序迁移会直接 FK 失败。另：全库 **450 列 NOT NULL 且无默认值**，ETL 必须严格按原值插入、不得省略字段 |
| R-22 | **调度配置时点漂移**（红队发现） | `AutomationScheduleExpression::resolve` 生成 cron，而 `CronRule::isDue` 用**已 floor 到 15 分钟**的 `slotStartedAt` 匹配；`isHeartbeatAlignedTime` 要求 `minute % 15 === 0`，**不合规配置被静默回退到默认值**（`AutomationScheduleExpression.php:91-110`） | 运营在管理端设「每天 02:07 续费提醒」→ 系统静默按默认时间跑，无告警。P2 必须在保存时校验并提示，而非静默吞掉 |
| R-23 | **加密列迁移断点（红队 N-1/N-6；会丢钱/上不了线）** | 敏感数据依赖 Laravel `Crypt`（`APP_KEY`）；实测 `grep -rln "Crypt::encryptString" app/ --include=*.php` = **14 个文件**，至少 10 类存储点：① `settings` 加密项（`Setting.php`，前缀 `enc:`）；② `api_keys.secret_ciphertext`（`EncryptedApiSecret`）；③ `LegacyEncrypted` 3 表 3 列（`users.id_card`、`verification_histories.id_card`、`sms_message_recipients.recipient`）；④ `admin_users.mfa_secret`（`AdminMfaService.php:103` 加密 / `:230` 解密）；⑤ `message_configurations.configuration_encrypted`；⑥ `message_deliveries.payload_encrypted`；⑦ 插件配置凭据（`PluginConfigRepository`）；⑧ 上游/服务绑定凭据（`UpstreamBindingWriter`、`ServiceUpstreamBindingWriter`、`ServiceTransformService`、`ServiceStatusSyncService`）；⑨ 开通数据 `provision_data.connection_secret`（`ProvisionService.php:1545`）；⑩ 管理员服务编辑（`HandlesAdminUserServices`）<br><br>**失败姿态必须分「静默退化」与「显式报错」两类**（红队第 6 轮修正，原「三类」分类有误）：<br>**(A) 静默退化类（最危险，共 7 处实测）**——解密失败不抛错，返回空值，**会被误判为「本来就没配置」**：① `Setting` → 空串（`Setting.php:145-146`）；② `LegacyEncrypted` → **密文原文**（`LegacyEncrypted.php:25-26`；密文形似 Base64，会被当证件号/手机号展示，**最难排查**）；③ `PluginConfigRepository.php:399-403` → `return []`；④ `UpstreamBindingWriter.php:250-254` → `return []`；⑤ `ServiceStatusSyncService.php:849-853` → `return []`；⑥ `ServiceTransformService.php:603-607` → `return $directConnection`（静默降级）；⑦ `AdminMfaService.php:230-240` → `return null`（有 `Log::error`，但调用方拿到 null 后按「未启用 MFA」处理）<br>**(B) 显式抛错类**——`Crypt::decryptString` 的 `DecryptException` 向上抛，至少会炸。<br><br>**P5 ETL 必须**：① 用**旧 `APP_KEY`** 解密 → 新密钥体系重加密；② **逐条校验可解密且非回退值**（不能只看行数）；③ **静默退化类必须能识别**——迁移后对每个加密列做「解密 → 判断是否为原密文/空值 → 与原明文语义比对」；④ 新系统**禁止任何静默回退**（空串、`[]`、`null`、原文、部分降级都不允许），必须 fail-fast 并暴露原因 |
| R-24 | **关键任务失败无告警机制（红队 B-2 残留）** | `mix-restore-replay` 等关键任务失败只回写 `details.last_replay_error`（`MixPaymentService.php:300-301`），不写审计、不升优先级、无管理端提示。若该任务长期失败（队列堵/DB 异常/代码 bug），滞留资金**无人发现** | 新系统必须：① 关键任务连续 N 次失败 → 写 `activity_logs` + 管理端红点；② 告警项本身要纳入 `platform/obs`（`C-OPS-010`）；③ 失败计数与阈值可配置。**这是 B-2 的最后一环，缺它则「人工兜底」仍依赖人主动去查** |
| R-25 | **第二个「只打标不处理」的死胡同：`requires_refund`（红队 N-2，会丢钱）** | `RetryFailedProvisionCommand.php:38`、`:47`、`:188-199`：对「已付未履约超时」账单打 `requires_refund` 标记，注释明示「**只标记不退款**」。但管理端账单列表**无此筛选**、前端零引用、文档零提及 | 后果：钱收了、货没发、系统自己写「转人工退款」，但运营**无法枚举**这批账单。新系统必须提供「可筛选 `requires_refund` 并一键发起退款」的运营能力（`C-BIL-031b`），否则这批钱永久悬空 |
| R-26 | **退款不回收权益，存在套利（红队 N-3，会丢钱）** | 退款类型白名单含 `UPGRADE`（`InvoiceRefundService.php:91`），而**短信资源包与流量包都走 upgrade 类账单**；`SmsPackTransaction::TYPE_REVOKE` 常量存在（`SmsPackTransaction.php:39`）但**全仓无调用方**（仅 Resource 里做文案映射） | 后果：用户可「买短信包 → 退款 → 包仍在」套利。新系统退款必须触发权益回收（且回收要幂等、要能重试），或明确禁止对含资源包的 upgrade 账单退款 |
| R-27 | **切流窗口与在途一致性未设计（红队 N-4）** | QUEUE 中已有 `P7-CUTOVER` 任务，但仍需明确设计内容。**实测更正**：`backend/.env` 中**不存在** `ALIPAY_NOTIFY_URL`；`config/alipay.php:14` 的 `notify_url` 回退为空串（`env('ALIPAY_NOTIFY_URL', '')`），即**通知地址由网关插件在发起支付时逐笔传入**，不是全局硬编码 | 一次性切换时，切流瞬间的在途支付单（已发起未回调）会打到旧系统；旧系统停服后回调丢失 → 用户付款但不开通。P7 必须设计：切换前静默期、在途单清单、**逐笔通知地址的生成规则迁移**、双写或对账补偿 |
| R-28 | **口令哈希兼容（红队 N-5；证据已按实测更正）** | 仓库**没有** `config/hashing.php`（Laravel 默认即 bcrypt）。**更硬的阻塞是存量 legacy 哈希**：ZJMF 迁移用户的 `###`+md5 格式，由 `LegacyPasswordVerifier` 链式校验（`AuthService.php:650`、`:1112`；`ClientLoginFlowService.php:87` 明确「旧哈希用户必须经 LegacyPasswordVerifier 校验，否则登录可用但改绑必失败」），且**已有惰性 rehash** 机制（`verify()` 的 `&$needsPasswordRehash` 出参） | Go 侧必须：① 保留 bcrypt 校验；② **必须实现 `###`+md5 legacy 校验**（否则这批用户全部无法登录/改密）；③ 登录成功时惰性 rehash 到新算法。三件缺一即上线阻塞 |
| R-29 | **短信通道维护能力缺失（红队第 3 轮）** | `sms_channels`（live 0 行）、`sms_channel_routes` 表存在且 `SmsChannelService.php:36-140` 有完整解析链（① 租户显式选择 → ② 租户路由 → ③ 全局路由 → **④ 抛 42207 硬失败**），但管理端通道维护路由已被删除（工作区 `D` 状态：`SmsChannelController.php` 已删） | 若上游要新增/切换通道，**运营只能改库**；且第 ④ 级是**刻意的硬失败**——类注释 `:20-27` 明示「旧实现没通道就用上游默认通道」是**刻意删除**的行为（多售卖上游并存时会导致成本/计费/对账失控），所以通道未配好时**短信直接发不出**。这不是「半死表」，是**运行时在用的能力缺口**。P1 必须补「通道与通道路由维护」能力（`C-SMS-025`），或明确改为配置驱动并写进运维手册。**实现时不得引入「静默回落到上游默认通道」，那正是被刻意删除的有害行为** |
| R-30 | **`requires_refund` 与退款逻辑自相矛盾，且无解除点（红队 N-7）** | `requires_refund` 有多个写入方：① `RetryFailedProvisionCommand.php:203`（超时未履约）；② `OrderService.php:74-84`——**账单保持 PAID 只打标**（注释解释了为何不置 CANCELLED：会留下「已取消 + paid_amount>0」的悬空收款，且红字冲抵要求原单 PAID）。但 `InvoiceRefundService.php:225-227` **要求订单状态为 `PAID` 才允许退款**——若某条路径把订单置为 CANCELLED 再打标，这批单**既不能自动退款也不能一键退款**。更关键：全仓**没有 `requires_refund = false` 的清除写入点**，退款完成后标记永不复位 → `AutoRenewService` 会被**永久阻断自动续费** | P1 设计 `C-BIL-031b` 时必须处理三件事：① 明确哪些订单状态组合下「一键退款」可行，不可行的给出替代路径（如手工冲抵）；② **退款成功后必须清除 `requires_refund`**（否则自动续费永久失效）；③ 把「标记生命周期」画成状态机（打标 → 处理中 → 已退款/已冲抵 → 清除），不得只写不读 |

---

## 7. P0 完成条件自检

| 条件 | 状态 |
| --- | --- |
| 能力矩阵覆盖全部线上功能 | 见 `CAPABILITY-MATRIX.md`（246 条，三端范围） |
| 每条能力都能映射到某个限界上下文 | 见该文档的上下文归属列 |
| 不含业务代码 | ✅ 本文纯建模 |
| 所有路径在 `reconstruction/` 内，旧目录只读 | ✅ 只读访问 `backend/`、`docs/`、三个前端 |
