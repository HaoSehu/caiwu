---
reviewer: 冷启动复审会话（P1 第 2 轮红队）
date: 2026-11-16
batch: P1
verdict: FAIL
---

# P1 红队复审（第 2 轮）

> **基线**：本报告核对的是 **08:10~08:12 落盘的版本**（审查期间文件仍在被改动，见 §7 时间线）。
> 实际被核对的快照 sha256：
>
> | 文件 | 本报告实际核对的 sha256 | `.tmp/p1-r3.sha256` 记录值 |
> | --- | --- | --- |
> | `db/migrations/000001_init_finance.up.sql` | `2132874e…396c944d4` | `9ab5e48a…7ef7ea57e` |
> | `docs/SCHEMA-DESIGN.md` | `8a7f8183…b5c5d4f` | `a31b5794…0b2a0aa` |
> | `docs/MIGRATION-MAP.md` | `b65bbf23…0e363bd` | `c2f9ed71…714ec9` |
> | `api/openapi.yaml` | `77dcfa88…16e67839b` | `77dcfa88…16e67839b` ✔ 一致 |
>
> **「文档与契约已冻结」这一前提在本次审查期间不成立**：`SCHEMA-DESIGN.md` 在 08:10:52、`up.sql` 在 08:10:13、`MIGRATION-MAP.md` 在 08:11:23 被改写，均晚于 `p1-r2-freeze.sha256`（08:01:31）与 `p1-r3.sha256`（08:12:20 生成，但内含的 `MIGRATION-MAP` 哈希 `c2f9ed71` 是改写前的旧值）。见 §7。

---

## 1. 2 个 BLOCKER 验收

### BLOCKER-1 `account_id` 必须可空 —— **技术上已修，但残留两处自相矛盾（不计 BLOCKER，列 M1/M2）**

**已修（属实）**：

- `db/migrations/000001_init_finance.up.sql:34` → `account_id BIGINT UNSIGNED NULL` ✔
- `SCHEMA-DESIGN.md:94` → 同步为 `NULL` ✔（08:10:52 那版已更新，比我第一次读到的一致）
- `ck_ledger_account_by_type`（`up.sql:61-64`、`SCHEMA-DESIGN.md:120-123`）存在，语义正确：
  `(cash AND account_id IS NOT NULL) OR (non-cash AND account_id IS NULL)` ✔
- `MIGRATION-MAP.md:386-412` 新增 **§13.1a**，给出真实分布（cash 722 / referral 6 / referral_frozen 3 / referral_available 3，12 行**全为 314**）、置 NULL 的 ETL INSERT、以及迁移后校验 SQL `COUNT(*) WHERE account_type<>'cash' AND account_id IS NOT NULL = 0` ✔

**我独立复核了「这不只是文档声明」的证据链**：

- 旧列确为 nullable + 注释「返利等非现金子账户为空」：`backend/database/migrations/2026_10_20_000005_create_finance_ledger_entries_table.php`（`account_id` 行）✔
- 旧写入口径确为「非 cash 行 account_id = null」：`backend/app/Services/Referral/ReferralService.php:2046`（`'account_id' => null` 硬编码）✔
- 旧重建口径确为强制置 null：`backend/app/Console/Commands/RebuildFinanceLedgerCommand.php:274-286` ✔
- live 库实测（只读查询）：`finance_ledger_entries` 共 **734** 行（cash 722 / referral 6 / referral_frozen 3 / referral_available 3），非 cash 12 行 `account_id` 全部非空 = 314 ✔

**BLOCKER-1 判定：修复成立。**

---

### BLOCKER-2 迁移前热备漂移三方核对 —— **已修，且比要求更完整**

**已修（属实）**：

- `MIGRATION-MAP.md:335-367` 新增 **§13.0**，标题即「迁移前的前置校验：热备漂移（BLOCKER-2，必做）」✔
- 含命令 `./caiwu-etl finance hot-standby-drift --json`，并**回源到旧系统** `FinanceHotStandbyDriftCommand.php:14-35`，正确列出 `--repair` / `--json` / 默认 dry-run + 退出码语义 ✔
- **4 项门禁**（§13.0 表格 `:358-363`）齐全：
  1. 三方无未解决漂移（退出码 0）
  2. `Σ 台账 balance_after = Σ 账户 available_amount`（`finance:audit-ledger-consistency --strict`）
  3. `Σ 批次 remaining = Σ 账户 available_amount`
  4. 7 条对账差异逐条裁决
- §13.2 必守规则表新增**规则 0**（`:376`）引用 §13.0 ✔
- 漂移存在时的分支也写了：`--repair` 只回写热备列；台账与账户本身不符须人工裁决、不得直接迁移 ✔

**我独立复核**：`FinanceHotStandbyDriftCommand.php` 真实存在，signature 为 `finance:hot-standby-drift {--repair} {--json}`，且已处理 `cash_balance` 列被删后的降级（`:47-54`）——文档对它的描述准确，没有编造。

**但门禁第 3 条的前提是错的（见 §3-N1）**：`finance:audit-ledger-consistency` **并不包含**批次剩余校验。我 grep 了 `AuditLedgerConsistencyCommand.php` / `LedgerConsistencyCheck.php`，`funding_lots / remaining` **0 命中**。§13.0 写「同上（该命令已含）」是**事实错误**，会导致 P5 的门禁 3 假绿。这是 BLOCKER-2 修复过程中引入的新错误，但它不推翻 BLOCKER-2 本身（命令与 4 项门禁确实补齐了），因此计 **HIGH（H1）** 而非 BLOCKER。

**BLOCKER-2 判定：修复成立（门禁 3 的执行手段有误，见 H1）。**

---

### 我自己跑的两条 P1 完成条件

| 条件 | 方法 | 结果 |
| --- | --- | --- |
| OpenAPI 3.1 可被 `oapi-codegen` 生成 | 本机 `C:\Users\cerbo\go\bin\oapi-codegen.exe` v…（现装版本），config：`models + chi-server + client`，输入 `reconstruction/api/openapi.yaml` | **EXIT=0**，产出 `gen.go` **101,183 行** ✔ |
| `MIGRATION-MAP.md` 覆盖全部业务表 | 用于 P1-2 同一份基线 `.tmp/tables.tsv`（111 张 live/文档表）逐名在 `MIGRATION-MAP.md` 中查 + live 独有 `sms_signature_blacklists` | **缺失 0**；112/112 ✔ |

补充机械校验（`PyYAML` 解析后遍历）：**305 路径 / 374 操作 / 无重复 path / 无重复 operationId / 190 个 `$ref` 全部可解析** ✔

---

## 2. 5 条 HIGH 抽查

| # | 项 | 实测证据 | 结论 |
| --- | --- | --- | --- |
| 1 | R-23⑨ `provision_data.connection_secret`（JSON 列内加密字段） | `MIGRATION-MAP.md:127` 单列一行，明确「JSON 列内字段最易漏 → 必须解析 JSON → 解密 → 重加密 → 回写」，并点了 `ProvisionService.php:1545`/`:350` 与两处静默降级（`ServiceStatusSyncService.php:849-853`、`ServiceTransformService.php:603-607`）。回源核对：`ProvisionService.php:1544-1554` `encryptConnectionCache()` = `Crypt::encryptString(json_encode([...]))`，`:352` 写入 `connection_secret`，**完全吻合** | **已闭环** ✔ |
| 2 | 混合支付幂等键粒度 + 反例 | `API-DESIGN.md:298-306`：`scope="payment:{invoice_id}"`；每次新意图**必须新键**；重试同一意图**必须复用键**；缺键一律 422 服务端**不**用 `invoice_id` 兜底；**反例**明写 `key = "invoice:{id}:pay"` 会把「余额付 300 + 网关付 700」第二笔判成重复 | **已闭环** ✔ |
| 3 | 归档 `sample` / `restore-requests` | `openapi.yaml:9905` `GET /api/v1/admin/log-archives/{batch}/sample`（`adminSampleLogArchive`）、`:9945` `POST …/{batch}/restore-requests`（`adminRequestArchiveRestore`，202 + `dry_run` + `target_dsn_label` 不传 DSN）；`ARCHIVE-STRATEGY.md:187-190` 同步且标注了「红队 P1 HIGH 修正」 | **已闭环** ✔ |
| 4 | `DELIMITER` 是否只在注释内 | `up.sql:225` `--    DELIMITER $$`、`:230` `--    DELIMITER ;`，两处均在 `--` 注释块；整个文件 `grep -n DELIMITER` 仅此 2 行。触发器已明确「**不能作为迁移的一部分**」并给出应用层/DB 权限/可选触发器三层降级（`:208-232`） | **已闭环** ✔ |
| 5 | R-30 `requires_refund` 清除点 | **未闭环（H2）**。schema 有 `billing_invoices.requires_refund` + `idx_requires_refund`（`SCHEMA-DESIGN.md:355,367`），契约有 `?requires_refund` 筛选与 `AdminInvoice.requires_refund` 字段，**但没有任何清除写入点**：`openapi.yaml` 无 `PATCH /admin/invoices/{id}`、无 `requires_refund=false` 的标记/取消端点；`API-DESIGN.md`、`SCHEMA-DESIGN.md`、`ARCHIVE-STRATEGY.md` 全文 `处理中/已冲抵/清零/复位` 0 命中；`P1-REQUIRES-REFUND-LIFECYCLE` 仍是 **TODO**。P0 R-30 的「退款成功后必须清除，否则永久阻断 AutoRenew」在 P1 仍只有列、没有写口 | **未闭环** ✘ |

---

## 3. 反向攻击：修复是否引入新错误

我按「会让 P2/P3/P5 基于错误前提开工」的门槛筛，结论：**无新 BLOCKER，但发现 1 个 HIGH（会让 P5 门禁假绿）+ 3 个 HIGH/MEDIUM（会让 ETL 或 P3 写错）**。

### H1（HIGH，新）：`MIGRATION-MAP §13.0` 门禁 3 的执行手段不存在，P5 会拿到假绿

- 原文（`MIGRATION-MAP.md:362`）：`| 3 | Σ 批次 remaining = Σ 账户 available_amount | 同上（该命令已含） |`
- 实测：`AuditLedgerConsistencyCommand.php` 的 `buildReport()`（`:82-112`）只查 4 项——行数、`source_type/source_id/trace_id` 空值、`cashBalanceSumMismatches()`、`rechargeBridgeGap()`；`LedgerConsistencyCheck.php` 全文 `funding_lots|remaining` **0 命中**。
- 影响：P5 按文档跑 `--strict` 会以退出码 0 通过，但**「批次剩余 = 账户余额」从未被校验**。这条恒等式是 P1 自己列为「财务恒等式」的核心门禁（§13.3 也写了），假绿意味着批次与余额的漂移可以静默过线。
- 修法：把门禁 3 指向真实存在的口径——`FinanceHotStandbyDriftCommand`（`:50-58` 内确有 `SUM(remaining_amount) AS lots_sum`）或 P5 新增 `caiwu-etl finance lots-sum`；或直接把 §13.0 表格里「同上（该命令已含）」改为「`hot-standby-drift` 的 lots 分支」。

### H2（HIGH，新）：R-30 的清除点仍然缺席（见 §2 第 5 条）

P0 R-30 的原话是「全仓无 `requires_refund=false` 写入点 → 标记永不复位 → 永久阻断 `AutoRenewService`」。P1 补了**读**（列 + 索引 + 筛选参数 + 响应字段），**没有补写**。这不是「HIGH 可以留到 P2」的类别——P3 的 AutoRenew 消费方与 P3 的退款编排都以「退款后标记会被清除」为前提；前提不存在，P3 会写出一个永远看不到已清除标记的实现。至少需要：`POST /admin/invoices/{id}/refund-mark:cancel`（或 `PATCH requires_refund`）+ 明确「退款成功的同一事务内清除」+ 状态机三态。

### M1（MEDIUM，新 —— 本轮修复引入的不一致）：`billing_orders.requires_refund` 在 SQL 里已删，但图注与索引表还在说「镜像列」

- `SCHEMA-DESIGN.md:305-307` → 已改为「旧库 orders 表**没有** requires_refund 列，故新表也不设」✔（与实测一致：`orders` 表 `%refund%` 列只有 `refund_amount`/`refunded_at`）
- **但同一份文档** `:325-329` 的「B-4 修正」图注仍写：**「新 schema 两类都保留：`billing_orders.requires_refund`（镜像，便于按订单查，由 invoice 变更时同步）」**
- **且** `:538` 索引表仍写 `GET /admin/orders?requires_refund=1 → idx_requires_refund`——而 `openapi.yaml` 的 `adminListOrders`（`:3820-3855`）**根本没有 `requires_refund` 参数**。
- 影响：P2 建表时按图注/索引表会把该列加回去（或按不存在的参数写实现）。这是本轮修复「删列」只改了 SQL 块、未改正文与索引表造成的分裂。

### M2（MEDIUM，新）：`MIGRATION-MAP` 的 `orders` 行仍写「requires_refund 保留」

`MIGRATION-MAP.md:73`：`| orders | 544 | MIGRATE | billing.orders | … requires_refund 保留（P0 R-30 生命周期） |`
与同轮修复「旧 orders 无此列、新 orders 不设此列」直接矛盾，且旧库实测 `orders` 无此列——ETL 会去找一个不存在的列。同一份 MIGRATION-MAP 内 `invoices` 行（`:74`）已正确写「requires_refund 原样搬（权威列在 invoice）」。

### H3（HIGH，新）：`invoices.type` 的 `'normal'` 只有 **「保留字符串」**，没有归一规则，但新 `ck_invoice_type` 不接受它 —— **749 行会撞 CHECK**

- 新约束（`SCHEMA-DESIGN.md:383-385`）：`ck_invoice_type CHECK (type IN ('new','renew','recharge','upgrade','deduction','refund','referral_credit','manual'))` —— **不含 `'normal'`**
- `MIGRATION-MAP.md:74` 的转换规则只有一句「`type` 字符串保留」，**没有 `normal → new` 的映射**
- live 实测：`invoices` 按 type 分组 = `normal 749` / `renew 1912` / `new 308` / `recharge 115` / `deduction 6` / `referral_credit 3`，**落在新枚举外 = 749 行**
- 旧系统**已知**这是双值问题并有现成归一迁移：`backend/database/migrations/2026_10_07_000002_normalize_new_purchase_invoice_type.php`（注释：「`type='normal'` 且关联订单为 new → 归一为 `'new'`；无订单的 `'normal'` 保持」），读取侧还有 `InvoiceType::normalize()` 长期兼容
- 影响：P5 若照「字符串保留」搬，**749 行全部违反 `ck_invoice_type`**，billing 域迁移直接失败；即使放宽 CHECK，也会让「同一业务事件两种 type」的历史缺陷原样带进新系统（新系统 P3 的 `type <> 'refund'` 分支都会漏掉这批）。修法：`MIGRATION-MAP` 的 `invoices` 行补一条与旧迁移同口径的归一规则（有订单→`new`，无订单的 `normal` 需显式裁决），并对 `ck_invoice_type` 是否放行 `'normal'` 做一次明确决定。

### H4（HIGH，新）：`ck_invoice_amounts` 的 `paid_cents BETWEEN 0 AND payable_cents` 缺一条真实前提校验，但存量恰好安全 —— 降为 MEDIUM，附实测

任务点名要我攻击这条。结论：**逻辑自洽，当前存量不会被拒**，但**有一个未写进 §13.3 的前提**。

- 逻辑复核：`payable = amount - discount - member_discount`。负值分支 `type='refund' AND payable_cents <= 0` 对红字单成立（红字单 `amount/paid_amount` 取负，`discount` 为 NULL 在旧库 → 新表 DEFAULT 0 → `payable = -X ≤ 0` ✔）。`ck_origin_invoice` 要求红字单必须挂 `origin_invoice_id`，与 `FinanceDocumentService.php:152-170`（`origin_invoice_id = 原单 id` + `Money::format(-$refundAmount)`）一致 ✔
- 实测存量（只读）：`type<>'refund' AND (paid_amount>amount OR amount<0)` = **0**；`type<>'refund' AND paid_amount<0` = **0**；`amount - discount - member_discount_amount < 0` = **0**；`discount/member_discount_amount` NULL = **0**；`type='refund'` = **0 行**。→ **当前不会误伤。**
- 但注意：`deduction` 类型（6 行）旧值 `amount = paid_amount > 0`，新表能过；`referral_credit`（3 行）同样。真正风险是**红字单一旦产生**（旧系统已有该路径），`discount_cents=0` 时 `payable = amount`（负数），`paid_cents = paid_amount`（负数）——落在 `type='refund'` 分支，**不校验 `paid_cents` 与 `payable` 的关系**，因此「红字单 paid ≠ payable」不会被拦。这是一个**宽松**而非拒绝的缺陷，不影响 ETL。
- 建议（P2 可做）：`type='refund'` 分支补 `AND paid_cents = payable_cents`，或明确「红字单允许部分冲抵」。

### M3（MEDIUM，新）：`idx_account_created (account_id, created_at)` 的 NULL 行为没有文档说明

任务点名。实测判断：MySQL InnoDB 对 NULL 建正常 B+ 树索引，`WHERE account_id=?` 等值查询与 `(account_id, created_at)` 范围扫描**不受影响**；非 cash 行只有 12 行堆在 NULL 段，基数损失可忽略（占全表 12/734 = 1.6%）。所以**不存在退化**。但 `SCHEMA-DESIGN.md` 与 `MIGRATION-MAP.md` 都**没有写**这句结论——P2 的设计者看到 nullable 列 + 复合索引会自己怀疑一遍。这是一句话就能补的文档缺口，不构成阻塞。

### M4（MEDIUM，新）：负余额「无说明的负余额」靠什么防，文档只给了「calibration 行 + 对账脚本」的空口号

任务点名。核查结论：

- 移除 `ck_available_nonneg` / `ck_balance_nonneg` 后，**应用层仍有防线**：`FinanceAccountService.php:197-201` `runMutation()` 中 `if ($balanceAfter < 0 && ! $allowNegative) throw BusinessException('余额不足', 40900, 409)`。即「无说明的负余额」在写入口径上是被拦的，`allow_negative` 是显式 opt-in。✔
- 实测存量：`finance_accounts.available_amount < 0` = **0 行**；`finance_ledger_entries cash AND balance_after < 0` = **1 行**（id=162，`-30.00`，即 P1-3 报告里那行，`allow_negative=true` 的正常产物）。→ 移除 DB 约束**不会**误伤，也不会放过存量。
- **但**文档说的「负余额的正当性由 `calibration` 台账行 + 对账脚本保证」（`SCHEMA-DESIGN.md:80`、`up.sql:17-19`）**没有落地物**：`finance:audit-ledger-consistency` 不含「负余额必须有 calibration 说明」这条断言（`buildReport()` 已逐项核对，无此检查）；`MIGRATION-MAP §13.3` 校验清单也没有。所以 P2/P5 找不到「对账脚本」在哪。属文档承诺与实现落差，MEDIUM。

### 其余反向攻击项（结论：无新错误）

| 攻击点 | 结论 |
| --- | --- |
| `ck_ledger_account_by_type` 会拒绝合法历史数据吗 | **会拒绝当前 12 行，但这是预期的**——它们 `account_id=314` 是历史错误回填，正确处置是置 NULL（§13.1a 已写）。**不是新错误**，是 BLOCKER-1 修复的正确后果。已实测 `cash` 行中 `account_id IS NULL` = **0 行**（即没有「cash 但没账户」的历史脏数据会被拒）✔ |
| `ck_lot_remaining` 是否豁免 `calibration_shortfall` | 已改 `data_quality LIKE 'calibration%'`，实测 `data_quality NOT LIKE 'calibration%' AND (remaining<0 OR remaining>amount)` = **0 行** ✔；`calibration` 24 行 + `calibration_shortfall` 7 行均被豁免 ✔ |
| `ck_frozen_nonneg` 是否误伤 | 实测 `finance_accounts.frozen_amount<0` = **0**；`user_accounts` referral 四列负值 = **0/0/0/0**（420 行）✔ |
| `ck_cons_amounts`（`restored+refunded <= amount`） | 实测违规 = **0** ✔ |
| `ck_ack_pending_has_trace` | 实测 `finance_operations` 仅 2 行且均 `succeeded` + `trace_id` 非空 ✔（注：`finish` 分支会把 trace_id 写空吗——旧表 2 行都有，安全） |
| OpenAPI 305 路径重复 / operationId 重复 | `PyYAML` 解析后键唯一性校验：**重复 path 0 / 重复 operationId 0 / 缺失 operationId 0** ✔ |
| `Money.minimum: 0` 仍与负值冲突？ | **仍存在**（`openapi.yaml:10209-10213` 未变），`LedgerEntry.amount_cents`/`balance_after_cents`/`FinanceAccount.available_cents` 全引用它，而台账有 1 行负 `balance_after`。这是 P1-2 已提的 MEDIUM（第 13 项），**未修**，不重复计新问题 |
| 8 处 `nullable: true`（3.1 应为 `type: [X,'null']`） | **仍存在 8 处**（`:10212/10257/10388/10418/10477/10743/11360/13668`）。3.1 规范下 `nullable` 是无效关键字，但 `oapi-codegen` 仍 EXIT 0（宽容解析）→ 不阻塞生成，不重复计 |

---

## 4. 独立判断：能否进入 P2

**P1 完成条件**（任务文档原文）两条：

| 条件 | 结论 |
| --- | --- |
| 1. OpenAPI 3.1 可被 `oapi-codegen` 生成 | **达成**（我本机实跑 EXIT=0，101,183 行） |
| 2. `MIGRATION-MAP` 覆盖全部业务表 | **达成**（112/112，缺失 0） |

**8 个 BLOCKER 闭环**：B-1~B-6 + BLOCKER-1 + BLOCKER-2 —— 我逐条核到的 **8/8 有声明的修复且证据成立**。

**是否引入新 BLOCKER**：**没有**。我最重的发现是 H3（`invoices.type` 749 行撞 `ck_invoice_type`）——它会让 **billing 域** ETL 失败，但 billing 域迁移文件**尚未产出**（`QUEUE.md` 写明「剩余 13 个域待产出」），修法是在 MIGRATION-MAP 补一条归一规则 + 决定 CHECK 是否放行 `'normal'`，属于**文档级修订**，不需要推翻任何 P2 的设计前提（P2 是 Go 骨架 + 迁移工具链）。因此**不按 FAIL 该条**。

**为什么仍判 FAIL**：

按「只有会让 P2/P3/P5 基于错误前提开工的问题才算 FAIL」这条标尺，有 **2 条命中**：

1. **H1**（门禁 3 假绿）——P5 直接以「照文档跑 `--strict` 就过」为前提开工，而这条恒等式实际未被校验。这是**执行前提错误**，会让上线的财务恒等式门禁形同虚设。修一行动词即可。
2. **H2**（R-30 清除点缺席）——这是我在第 1 轮就提的 HIGH 第 10 条，本轮**未修**。P3 的 AutoRenew 消费方与退款编排都以「退款后标记会被清除」为前提。P0 已把它定性为「永久阻断自动续费」；只加读不加写，P3 会基于错误前提实现。

H3 虽重，但落在「尚未开工的 billing 域」且修法是文档一条，**记为 P5 开工前必须闭环的条目，不作为本次 FAIL 的第三理由**。

**判断**：若把 H1/H2 视为「HIGH 留待 P2」，则 P1 可判 PASS；但这两条的共性不是「还有细节没修」，而是**文档承诺的机制不存在**（一个是门禁指向不存在的检查，一个是标记没有写口）。按「会让下游基于错误前提开工」这一条定义，**判 FAIL**。

**是否可以在 30 分钟内转 PASS**：可以。只需两项最小改动：
- `MIGRATION-MAP.md:362` 把门禁 3 的「同上（该命令已含）」改为 `hot-standby-drift` 的 lots 分支（或新增一条 `caiwu-etl finance lots-sum`）；
- `openapi.yaml` 增 `POST /api/v1/admin/invoices/{id}/requires-refund:cancel`（或等价的 `PATCH`），并在 `API-DESIGN.md` 写「退款成功同一事务内清除 + 状态机」。
外加 H3 的一条归一规则（不阻塞 P2，但建议同批落）。

---

## 5. 若上轮有误判，在此更正

必须诚实说明，**我上一轮（`review-P1-2.md`）有 3 处判断需要更正**：

### 更正 1：BLOCKER-1 的「修法」我写错了

上一轮我写的是「`account_id` 改回 `NULL` 并**删除该 FK**（或改为仅对 `account_type='cash'` 的软约束 + 触发器校验）」。

**这是错的**。保留 `FK (account_id) → finance_accounts(id)` 在 nullable 列上**完全合法**（MySQL 对 NULL 外键值不做引用检查），根本不需要删 FK；而「用触发器做软约束」恰好与同一轮确认的「本机 DB 无 SUPER、触发器不能进迁移」自相矛盾。P1 本轮采用的「nullable + CHECK 表达条件约束 + 保留 FK」是**更好**的方案。**这条是我的误判，不是 P1 的问题。**

### 更正 2：上一轮我把「§13.2 九条规则里没有热备核对」定性为 BLOCKER-2，是过重的

当时我给的后果是「迁移跑完门禁立刻变红，且无前置修复路径」。**这个后果判断本身成立**，但把它单列为 BLOCKER 而非 HIGH，部分原因是我当时没意识到 `FinanceHotStandbyDriftCommand` 已存在且已处理 `cash_balance` 列被删的降级——也就是说，「修复工作量」比我上一轮暗示的小得多（写一节文档 + 一条命令引用）。**BLOCKER 的判定（会让 P5 卡住）我仍维持**，因为门禁没有前置修复路径这一结论没变；但「需要新造能力」的隐含印象是我造成的，特此更正。

### 更正 3：上一轮 HIGH 第 3 条（`provision_data.connection_secret`）我说「新 `provisioning_services` 也未定义承载列」

本轮核对后发现：`MIGRATION-MAP.md:127` 已明确目标列是 `provisioning.services.provision_data`（同名列承载），这是**合理的**（JSON 列内字段随 JSON 整体迁移，不需要拆成独立列）。我上一轮的「未定义承载列」不成立——应该只是「未说明目标列名」，而非「无目标列」。P1 本轮把这条补清楚是对的。

### 我上一轮**维持不变**的判断

- BLOCKER-1（`account_id NOT NULL` 与旧契约冲突）——**成立**，本轮已被正确修复。
- HIGH 第 9 条（`DELIMITER`）——**成立**，本轮已改为三层降级方案。
- HIGH 第 6 条（幂等键「重试复用」未写进客户端契约）——**成立**，本轮 `API-DESIGN.md:302` 已补「重试同一意图必须复用同一个键」。
- HIGH 第 10 条（R-30 清除点）——**成立且仍未修**，见 H2。

---

## 6. 结论

**FAIL。**

**修好了什么（核实无误）**：

- 8 个 BLOCKER（含我提的 2 个）**全部闭环**，证据链我逐条回源过：`account_id` nullable + `ck_ledger_account_by_type` + §13.1a 置 NULL 规则；§13.0 热备漂移命令 + 4 项门禁；`ck_lot_remaining` 豁免 `calibration%`（实测 7 行负值批次通过）；`ck_balance_nonneg` 已移除；`requires_refund` 权威列移到 `billing_invoices`；approve/reject 补幂等键。
- 两条 P1 完成条件**我独立复测达成**：`oapi-codegen` **EXIT=0 / 101,183 行**；MIGRATION-MAP **112/112**。OpenAPI 无重复 path / 无重复 operationId / 190 个 `$ref` 全可解析。
- 5 条 HIGH 抽查中 **4 条已闭环**（R-23⑨ JSON 内加密字段、混合支付幂等粒度 + 反例、归档 sample/restore-requests、DELIMITER 仅在注释）。
- 存量数据与我复核的约束**全部通过**：734 行台账（12 行非 cash 需置 NULL，规则已给）、91 行批次（31 行 calibration* 负值，约束已豁免）、0 行负账户余额、0 行 `restored+refunded>amount`、0 行冻结负值。**没有一条新约束会误伤当前 live 数据**。

**为什么仍 FAIL —— 两条「机制不存在但文档声称存在」**：

1. **H1**：§13.0 门禁 3「Σ 批次剩余 = Σ 账户余额」写「同上（该命令已含）」，但 `finance:audit-ledger-consistency` **没有**这条检查（grep `funding_lots|remaining` = 0）。P5 会拿假绿过线。
2. **H2**：R-30 `requires_refund` 的**清除写入点**在 schema 与契约里都不存在，`P1-REQUIRES-REFUND-LIFECYCLE` 仍 TODO。P3 的 AutoRenew 与退款编排会基于「退款后标记会被清除」这一不成立的前提开工。

**另附 2 条会让 P5/P2 写错的（不单独作为 FAIL 理由）**：

3. **H3**：`invoices.type` 有 **749 行 `'normal'`**，新 `ck_invoice_type` 不接受，而 MIGRATION-MAP 只写「`type` 字符串保留」，无 `normal → new` 归一规则。billing 域迁移文件尚未产出，**P5 开工前必须补**（旧系统已有 `2026_10_07_000002_normalize_new_purchase_invoice_type.php` 可照抄口径）。
4. **M1/M2**：`billing_orders.requires_refund` 在 SQL 块里已删，但同文档图注（`SCHEMA-DESIGN.md:325-329`）、索引表（`:538`）与 `MIGRATION-MAP.md:73` 仍在描述这个不存在的列/参数。P2 建表会照图注加回去。

**给编排者的最短路径**（改动量很小，可 30 分钟内转 PASS）：

| 优先级 | 改动 | 位置 |
| --- | --- | --- |
| 必做 | 门禁 3 指向真实增量：`hot-standby-drift` 的 lots 分支，或新增 `caiwu-etl finance lots-sum` | `MIGRATION-MAP.md:362` |
| 必做 | 补 `requires_refund` 清除端点 + 「退款成功同一事务内清除」+ 三态生命周期 | `openapi.yaml`（`/admin/invoices/{id}/refund-mark` 或 `PATCH`）、`API-DESIGN.md` |
| 同批建议 | 补 `invoices.type` 的 `normal → new` 归一规则，并明确 `ck_invoice_type` 是否放行 `'normal'` | `MIGRATION-MAP.md:74` |
| 同批建议 | 删除/修正 `billing_orders.requires_refund` 的三处残留描述 | `SCHEMA-DESIGN.md:325-329,538`、`MIGRATION-MAP.md:73` |

---

## 7. 审查期间文档仍在改动（工程流程问题，必须记录）

「文档与契约已冻结」这一前提在本次审查期间**不成立**：

| 时间（+0800） | 事件 |
| --- | --- |
| 08:01:31 | `.tmp/p1-r2-freeze.sha256` 生成 |
| 08:01:18 | `openapi.yaml` 最后修改 |
| **08:10:13** | **`000001_init_finance.up.sql` 被改写**（我审查时正在改） |
| **08:10:52** | **`SCHEMA-DESIGN.md` 被改写** |
| **08:11:23** | **`MIGRATION-MAP.md` 被改写**（新增 §13.1a 就在这次） |
| 08:12:20 | `.tmp/p1-r3.sha256` 生成——但其内含的 `MIGRATION-MAP` 哈希 `c2f9ed71…` 是 **08:11:23 改写之前** 的值 |

也就是说：**冻结清单与实际文件不符**，任何「按 sha256 复核已冻结」的结论都不成立。本轮我实际读到的是 08:10~08:11 的版本（`up.sql` sha `2132874e`、`SCHEMA-DESIGN` sha `8a7f8183`、`MIGRATION-MAP` sha `b65bbf23`），与我第一次读到的版本（`account_id NOT NULL`、`ck_balance_nonneg` 仍在）**不是同一份**。

这直接解释了为什么我在审查中先后看到两套矛盾的表述（如 `account_id` 先 NOT NULL 后 NULL、`billing_orders.requires_refund` 一处删一处留）——部分「矛盾」是**改写过程中的中间态**。我在 §3-M1 里把 `SCHEMA-DESIGN.md:325-329` 与 `:305-307` 的矛盾列为问题，**如果那是改写未收尾的残留，请编排者在冻结前自查一遍**；我按我实际读到的最终文本判定。

**建议**：冻结必须「先停手再签名」，并在复审开始时用 `sha256sum -c` 回执证明「审查的版本 = 冻结的版本」。本轮无法做到这一点，是本次 FAIL 之外的一个流程隐患。

---

## 8. 本次核查完成度（如实）

**已完成**：
- 2 个 BLOCKER 的逐条回源（旧 migration / `RebuildFinanceLedgerCommand` / `ReferralService` / `FinanceHotStandbyDriftCommand`）+ live 库只读实测
- `oapi-codegen` **本机实跑**（EXIT=0，101,183 行）
- OpenAPI 结构机械校验（305 路径 / 374 操作 / 重复 path / 重复 operationId / 190 `$ref` 全解析）
- MIGRATION-MAP 112 表覆盖机械校验（缺失 0）
- 5 条 HIGH 全部核对（4 闭环 + 1 未闭环）
- 反向攻击：对 6 条新约束 / 索引 / CHECK 做了 **live 库只读实测**（台账 734、批次 91、账户 420、账单 3093、订单 558），逐条给出「会拒/不会拒」的实测计数
- 新问题：H1（门禁假绿）、H2（清除点缺席）、H3（`normal` 749 行撞 CHECK）、M1/M2（`billing_orders.requires_refund` 残留描述）、M3（NULL 索引无说明）、M4（负余额「对账脚本」不存在）

**未完成**：
- 未对 305 个操作逐个核对响应码与错误码（只验结构 + 抽样）
- 未对 175 个 schema 与旧表做全量列级 diff（只对 invoices/orders/ledger/finance_accounts/funding_lots 做了列级 + 数据级核对）
- 未在真实 MySQL 上重跑 8 张 finance 表的 DDL（P1-3 声称 8/8 成功，本次只做静态核对 + live 数据前提校验）
- 未验证 `billing_*` 迁移（尚未产出）
- 未核 `MIGRATION-MAP §13.1` 拓扑序第二遍 UPDATE 的实际可行性（`services ↔ orders` 环）
