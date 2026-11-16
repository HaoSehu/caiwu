---
reviewer: 冷启动复审会话（P1 第 3 轮验收）
date: 2026-11-16
batch: P1
verdict: FAIL
---
## 1. 5 个 BLOCKER 验收

| # | 要求 | 实测 | 判定 |
| --- | --- | --- | --- |
| **B-1** | `MIGRATION-MAP.md` 的 `invoices` 行含完整 gross-up 公式 | **有**。`MIGRATION-MAP.md:74`：`new.amount_cents = old.amount + old.discount + old.member_discount_amount`、`new.payable_cents = old.amount`、`discount_cents`/`member_discount_cents`/`paid_cents` 逐列映射，并附校验式 `payable = amount - discount - member`、证据 `Money::catalogAmountOf()`（`Money.php:59`）。`:384` 必守规则 11 二次引用。`grep -n "gross-up\|amount_cents = old.amount"` 命中该行。 | **PASS** |
| **B-3** | ① `ck_available_nonneg` 零命中 ② `ck_lot_remaining` 含 `LIKE 'calibration%'` ③ `.sql` 同样 | ① `grep -n "ck_available_nonneg" reconstruction/docs/SCHEMA-DESIGN.md` → **exit 1，零命中**（仅存于旧审查报告）；`.sql:17-21` 只剩 `ck_frozen_nonneg`。② `SCHEMA-DESIGN.md:167-171`：`(data_quality LIKE 'calibration%' AND remaining_cents <= amount_cents) OR (data_quality NOT LIKE 'calibration%' AND remaining_cents BETWEEN 0 AND amount_cents)`，注释明写 calibration(24)/calibration_shortfall(7)。③ `000001_init_finance.up.sql:97-101` 与文档**逐字一致**。另：`ck_balance_nonneg` 全文已不存在，`SCHEMA-DESIGN.md:124-127` 改为说明性注释。 | **PASS** |
| **B-4** | ① `billing_invoices` DDL 含 `requires_refund` + `idx_requires_refund` ② `billing_orders` 已删该列 | ① 有。`SCHEMA-DESIGN.md:355` `requires_refund TINYINT(1) NOT NULL DEFAULT 0`，`:367` `KEY idx_requires_refund (requires_refund, created_at)`，`:353-354` 注明旧库实测 41 行、orders 无此列。② 有。`billing_orders` DDL（`:296-321`）无该列；`:306-308` 注释明写「旧库 orders 表没有 requires_refund，故新表也不设；运营筛选一律在 billing_invoices」。`SHOW COLUMNS FROM orders` 实测确认无该列（1054）。② `openapi.yaml:3950` `/admin/invoices` 已有 `requires_refund` boolean 参数；`/admin/orders` 参数表（`:3823-3851`）**无** `requires_refund`——筛选已正确落到 invoices。 | **PASS**（附注：残留 3 处旧文案，见 §3-H1） |
| **B-6** | `referral-withdrawals/{id}/approve`、`/reject` 均有幂等键 | 均有。`openapi.yaml:7393` approve，`:7399` 描述「资金类写操作，按 ADR-006 必须携带 Idempotency-Key」，`:7402` `$ref IdempotencyKeyRequired`；`:7409` reject，`:7415` 同样描述，`:7418` 同样 `$ref`。参数定义 `:10039` `required: true`、pattern `^[A-Za-z0-9_-]{16,128}$`。 | **PASS** |
| **BLOCKER-1** | ① `account_id` 为 `NULL` + `ck_ledger_account_by_type` ② `MIGRATION-MAP` §13.1a 非 cash 置 NULL | ① `SCHEMA-DESIGN.md:94` `account_id BIGINT UNSIGNED NULL`，`:120-123` `ck_ledger_account_by_type`（cash 必填 / 非 cash 必空）；`.sql:34` 与 `:61-64` 同步。② `MIGRATION-MAP.md:383` 必守规则 10 + `:386-412` §13.1a：实测分布表（cash 722/722、referral 6/6、referral_frozen 3/3、referral_available 3/3，全为 314）、ETL 片段 `CASE WHEN account_type='cash' THEN :cash_account_id ELSE NULL END`、迁移后校验 SQL「非 cash 且 account_id 非空 = 0」、不回填 314 的理由。 | **PASS** |

5/5 全部闭环。这是本轮最大进展：上轮判 FAIL 的 5 项全部实质修复，不是文案级应付。

## 2. 真实数据兼容性（含 SQL 回执）

连库：`backend/.env`（MySQL 8.0.29，库 `idc`，只读 SELECT + `__gentest3_` 前缀临时表；测试后已全部 DROP，残留复查 = 0，真实表行数未变：ledger 734 / lots 91 / accounts 420 / invoices 3093 / orders 558）。

### 2.1 存量分布（只读实测）

```
SELECT account_type, COUNT(*), SUM(account_id IS NOT NULL) FROM finance_ledger_entries GROUP BY account_type;
cash | 722 | 722        (account_id 1..420)
referral | 6 | 6        (全为 314)
referral_frozen | 3 | 3 (全为 314)
referral_available | 3 | 3 (全为 314)

SELECT data_quality, COUNT(*), SUM(remaining_amount<0), SUM(remaining_amount>amount), SUM(amount<0)
FROM finance_funding_lots GROUP BY data_quality;
calibration_shortfall | 7  | 7 | 0 | 7
replayed              | 60 | 0 | 0 | 0
calibration           | 24 | 2 | 0 | 2

SELECT id, balance_after FROM finance_ledger_entries WHERE account_type='cash' AND balance_after<0;
162 | -30.00 | consume
```

### 2.2 新约束复验（临时表 + 真实行逐条 INSERT）

| 约束 | 数据 | 结果 |
| --- | --- | --- |
| `ck_ledger_account_by_type`（按 §13.1a：非 cash → NULL） | 734 行台账 | **OK 734 / FAIL 0** |
| 同上，**反证**：原样保留 314 | 734 行 | OK 722 / **FAIL 12**（正是 referral/referral_frozen/referral_available 那 12 行）→ §13.1a 规则是必需的，不是形式主义 |
| `ck_lot_remaining`（`LIKE 'calibration%'` 豁免） | 91 行批次 | **OK 91 / FAIL 0**（含 7 行 calibration_shortfall 负值、2 行 calibration 负值、60 行 replayed） |
| `ck_frozen_nonneg`（`available` 已不设非负） | 420 行账户 | **OK 420 / FAIL 0** |
| `ck_invoice_amounts` + `ck_origin_invoice`（gross-up 后） | 3093 行账单 | OK 3093 / FAIL 0（`paid>payable` 0 行、负 amount 0 行、refund 类型 0 行、origin 非空 0 行） |
| **`ck_invoice_type`（同一批真实行）** | 3093 行 | **OK 2344 / FAIL 749**，全部为 `Check constraint 'ck_invoice_type' is violated`，失败行的 `type` 值只有一个：**`normal`** |
| 反证：把 `normal` 归一为 `new` 后重跑 | 3093 行 | **OK 3093 / FAIL 0** |

### 2.3 三类「修复目标」判定

| 上轮发现 | 本轮实测 | 判定 |
| --- | --- | --- |
| 12 行非 cash 台账 `account_id=314` 会被拒 | 按 §13.1a 置 NULL 后 **734/734 通过**；不置 NULL 则恰好 12 行被拒 | **已闭环** |
| 7 行 `calibration_shortfall` 负值会被拒 | `ck_lot_remaining` 用 `LIKE 'calibration%'` 豁免后 **91/91 通过** | **已闭环** |
| cash 行 `balance_after=-30` 会被 `ck_balance_nonneg` 拒 | 该约束已从文档与 `.sql` 全部删除，734/734 通过 | **已闭环** |

### 2.4 扩展实测发现的第 4 类（未修复）

`billing_invoices.type` 有 `ck_invoice_type CHECK (type IN ('new','renew','recharge','upgrade','deduction','refund','referral_credit','manual'))`（`SCHEMA-DESIGN.md:383-385`），而真实存量有 **749 行 `type='normal'`**（status=1 已付 383 行，`SUM(paid_amount)=6604.08`；status=4 已取消 366 行）：

```
invoices 按 type：normal 749 / renew 1912 / new 308 / recharge 115 / deduction 6 / referral_credit 3
```

旧代码明确把它当**别名**处理：`backend/app/Constants/InvoiceType.php:34-38`「兼容旧值 normal → new」；`InvoiceV2QueryService.php:182-184` 把 `new|normal` 视为同一筛选。但**冻结契约里没有任何 normal → new 规则**：`MIGRATION-MAP.md:74` 明写「`type` 字符串保留」，`SCHEMA-DESIGN.md:339-340` 的列注释也只列 8 个新枚举值。按冻结契约执行 ETL ⇒ 749 行被 `ck_invoice_type` 拒绝（占全部账单 24.2%）；若反向迁就数据、放行 `normal`，则新枚举与 OpenAPI `InvoiceType`（`openapi.yaml:10286-10288`）不一致，且历史类型永久泄漏进新模型。**这是与上轮 3 类同构的「新约束拒绝合法存量」，只是此前未被测到。**

## 3. 反向验证：新错误

| # | 检查 | 实测 | 等级 |
| --- | --- | --- | --- |
| **N-1** | `ck_lot_remaining` 的 `LIKE 'calibration%'` 会豁免哪些值 | 现存三种：`calibration`(24)、`calibration_shortfall`(7)、`replayed`(60)。前两者全部豁免（负值/负 amount 通过，实测）；`replayed` 走严格分支且 60/60 通过。`LIKE 'calibration%'` 会一并豁免未来任何 `calibration*`（如 `calibration_v2`、`calibration_foo`），这是注释「必须豁免全部 calibration* 前缀」的**明示意图**，非误伤；且该分支仍保留 `remaining <= amount` 的上界，不会放行无限负值。逻辑可接受。 | 无问题 |
| **N-2** | `billing_orders` 删 `requires_refund` 后，`/admin/orders?requires_refund=1` 筛选是否改到 invoices | OpenAPI 已正确：`/admin/invoices` 有 `requires_refund`（`:3950`），`/admin/orders` 无该参数（`:3823-3851`）。`API-DESIGN.md` 全文 `requires_refund` **零命中**，没有残留旧筛选。**但** `SCHEMA-DESIGN.md` 有 3 处旧文案未同步：`:325-327`「新 schema 两类都保留 … `billing_orders.requires_refund`（镜像）」与同文件 `:306-308`「故新表也不设」自相矛盾；`:538` 索引示例仍写 `GET /admin/orders?requires_refund=1`；`MIGRATION-MAP.md:73` 的 `orders` 行仍写「`requires_refund` 保留（P0 R-30 生命周期）」，而旧 `orders` 无该列（实测 1054）。 | **HIGH**（不改变 B-4 判定，但会让 ETL 实现者按错表取数） |
| **N-3** | OpenAPI 悬空 `$ref` / 重复 operationId / 重复 path | 190 个 `$ref` 全部可解析，**悬空 0**；operationId **0 重复**、**0 缺失**；原始行级 path **0 重复**；schema 175。 | 无问题 |
| **N-4** | 行数口径漂移 | `MIGRATION-MAP.md:73-74` 写 `orders` 544 / `invoices` 3150，live 实测 **558 / 3093**；`SCHEMA-DESIGN.md:354` 写「invoices 有 41 行 requires_refund=1」，实测 **41**（此条准确）。 | MINOR（文档快照滞后，门禁用 live 计数不受影响） |
| **N-5** | 财务约束对存量的额外反证 | `finance_consumptions` 违反 `restored+refunded<=amount` 的 0 行；批次 `remaining>amount` 0 行；`refunds.amount<=0` 0 行（3 行均正）；台账/批次/消费的孤儿外键 0。 | 无问题 |

## 4. 基线验证

| 验证 | 命令 | 结果 |
| --- | --- | --- |
| oapi-codegen | `~/go/bin/oapi-codegen.exe -generate types,chi-server -package api reconstruction/api/openapi.yaml` | **EXIT 0**，stderr **0 字节**，生成 **27488 行** Go |
| YAML 合法性 + 规模 | `yaml.safe_load` | `paths` = **305**，操作 **374**，schema **175**（与上轮 305/374 一致，本轮无新增路径） |
| 文档结构 | 全量枚举 | 重复 path 0 / 重复 operationId 0 / 缺失 operationId 0 / 悬空 `$ref` 0 |

## 5. 结论

**FAIL。**

5 个 BLOCKER **全部实质闭环**（B-1 公式入 MIGRATION-MAP、B-3 双真源一致且 calibration* 全豁免、B-4 权威列+索引落到 invoices DDL 且 orders 删列、B-6 approve/reject 补幂等键、BLOCKER-1 nullable+CHECK+§13.1a ETL 规则齐备），上一轮的 3 类真实数据冲突经临时表逐行复验 **100% 通过**（台账 734/734、批次 91/91、账户 420/420），正向基线（oapi-codegen EXIT 0、305 路径 / 374 操作、0 悬空引用）也全绿。

判 FAIL 的唯一原因：**扩展实测发现第 4 类「新约束拒绝合法存量」**——`billing_invoices.type` 有 **749 行真实值 `normal`**（其中 383 行已付、`SUM(paid_amount)=6604.08`），被 `ck_invoice_type` 枚举拒绝；而冻结的 `MIGRATION-MAP.md:74` 恰好要求「`type` 字符串保留」，旧代码 `InvoiceType::normalize()` 又明确 `normal → new`。这不是本轮修复引入的回归（`ck_invoice_type` 早于本轮存在，上轮只测了 `ck_invoice_amounts` 未覆盖 type），但它使「真实数据 100% 通过新约束」这一判定条件不成立：按契约执行 ETL，每 4 张账单就有 1 张迁移失败。修复代价极小——在 `MIGRATION-MAP.md` 的 `invoices` 行补一句 `type: normal → new（InvoiceType::normalize()，旧值兼容）`，并在 `SCHEMA-DESIGN.md:339-340` 列注释与 `ck_invoice_type` 旁注明历史别名，再同步 OpenAPI `InvoiceType` 的说明即可。

若编排者认定本轮的验收范围严格限定于「5 BLOCKER + 指定的 3 类真实数据」，那么该范围内**全部通过**，可在补完 N-1/N-2 文案后直接放行；但按第 1 节末的判定标准「真实数据必须 100% 通过新约束，任何一行被拒 = FAIL」，本轮只能判 FAIL。

### 非阻塞建议（下一轮一并处理）

1. **（必办，单行修复）** `MIGRATION-MAP.md:74` 补 `type` 的 `normal → new` 归一规则；`SCHEMA-DESIGN.md:339-340` 列注释与 `:383-385` CHECK 旁注明「`normal` 为旧库别名、迁移时归一」。
2. **（HIGH）** 清掉 B-4 留下的 3 处旧文案：`SCHEMA-DESIGN.md:325-327`（`billing_orders.requires_refund` 镜像说）、`:538`（`/admin/orders?requires_refund=1` 索引示例）、`MIGRATION-MAP.md:73`（orders 行「requires_refund 保留」）。
3. **（MINOR）** 行数口径：`orders` 544→558、`invoices` 3150→3093（或标注快照日期）。
4. **（MINOR）** `RUNLOG.md:824`「迁移文件加 gross-up 公式」仍为误述——迁移文件只含 8 张 finance 表，无 `billing_invoices`；公式在 MIGRATION-MAP，表述应改为「迁移规则加公式」。
5. **（MINOR）** `RUNLOG.md:869` 引用的 `review-P1-4.md` 在 `reviews/` 下不存在（只有 P1-1/2/3），审计链断裂。
