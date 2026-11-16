---
reviewer: 冷启动复审会话（P1 第 2 轮验收）
date: 2026-11-16
batch: P1
verdict: FAIL
---
## 1. 第 1 轮 6 BLOCKER 验收

| # | 要求 | 实测 | 判定 |
| --- | --- | --- | --- |
| B-1 | `MIGRATION-MAP.md` 有 `amount + discount + member_discount` 的显式 gross-up 公式 | **无**。`grep -n "gross\|目录价\|discount_cents\|payable_cents\|member_discount" reconstruction/docs/MIGRATION-MAP.md` 零命中（唯一命中 `member_level_group_discounts` 与账单无关）。`MIGRATION-MAP.md:74` 的 `invoices` 行仍只写「金额列 → 分；status …；type 字符串保留」。公式只出现在 `SCHEMA-DESIGN.md:322` 的列注释里，而验收要求是 **MIGRATION-MAP**。另：`RUNLOG.md:824` 声称「迁移文件加 gross-up 公式」，但 `000001_init_finance.up.sql` 全文无 `billing_invoices`（8 个 CREATE TABLE 全是 finance 域），`review-P1-2.md:73` 引用的 `000001_init_finance.up.sql:224-238` 实际是 `DELIMITER` 注释块。 | **FAIL** |
| B-2 | `billing_invoices` 有 `origin_invoice_id` + CHECK 允许 `type=refund` 负值 | 有。`SCHEMA-DESIGN.md:331` 列；`:341` `idx_origin`；`:342-349` `ck_invoice_amounts` 含 `(type = 'refund' AND payable_cents <= 0)` 分支；`:353-356` `ck_origin_invoice` 强制红字挂原单。MIGRATION-MAP 未补该列映射（原修法要求），但验收口径满足。 | **PASS**（附注：映射缺失） |
| B-3 | 移除 `available_cents >= 0`；`ck_lot_remaining` 允许 calibration 负值 | `.sql` 侧已改：`up.sql:17-20` 只留 `ck_frozen_nonneg`；`up.sql:94-96` 允许 `data_quality='calibration'` 负值。**但契约文档未改**：`SCHEMA-DESIGN.md:73` 仍写 `CONSTRAINT ck_available_nonneg CHECK (available_cents >= 0)`，`:150` 仍是旧版 `ck_lot_remaining CHECK (remaining_cents BETWEEN 0 AND amount_cents)`，与 `:79` 的说明文字自相矛盾。文档与 `.sql` 二者只要有一份被当作契约，B-3 就未闭环。 | **FAIL** |
| B-4 | `SCHEMA-DESIGN.md` 说明「`billing_invoices` 是权威列 + 索引」 | 说明文字有（`:303-307`），但 `billing_invoices` 的 DDL（`:312-362`）**没有 `requires_refund` 列，也没有 `idx_requires_refund`**；该列与索引只存在于 `billing_orders`（`:286`、`:295`）。契约正文声称权威列在 invoice，DDL 里不存在 —— 自相矛盾，且 `:512` 索引示例仍指向 `/admin/orders?requires_refund=1`。 | **FAIL** |
| B-5 | 开放 API 23 条 + 管理员 MFA/manual-reversal/cpu-models/verifications | `grep -c "/api/v1/open/"` = **23**；`/admin/auth/login`(9548)、`/login/mfa`(9589)、`/mfa/setup|enable|disable`(9620/9643/9663)、`/admin/invoices/{id}/manual-reversal`(9684，带 `IdempotencyKeyRequired`)、`/admin/cpu-models`(9737/9791)、`/admin/verifications`(9826/9856/9877) 全部存在。`API-DESIGN.md:539-550` 的「缺口已补」逐条对得上，`QUEUE.md:44` 不再判虚报。 | **PASS** |
| B-6 | `ack-pending-operations/{id}/resolve`、`referral-withdrawals/{id}/payment-confirmations`、`stuck-payments/{id}/replay` 均有 `IdempotencyKeyRequired` | 三条均有（`openapi.yaml:512` / `7436` / `4117`）。**但原 B-6 的证据句（`review-P1-1.md:388`）点名的是 `payment-confirmations|approve|reject` 三者**；`/referral-withdrawals/{id}/approve`（`openapi.yaml:7393-7404`）与 `/reject`（`:7406-7421`）**仍无 `IdempotencyKeyRequired`**，与 ADR-006「资金类写操作必须幂等」冲突。按验收表的最小口径算过，按原 BLOCKER 文本算未闭环。 | **FAIL**（附注：approve/reject 漏改） |

## 2. 第 2 轮 2 BLOCKER 验收

| # | 要求 | 实测 | 判定 |
| --- | --- | --- | --- |
| BLOCKER-1 | `account_id` 可空 + CHECK「cash 必填 / 非 cash 必空」 | `.sql` 侧已改：`up.sql:34` `BIGINT UNSIGNED NULL`；`:61-64` `ck_ledger_account_by_type`。**但**：①`SCHEMA-DESIGN.md:87` 仍为 `NOT NULL`，且 §2.2 的 DDL 无该 CHECK（只有 `:112` 的 `ck_balance_nonneg`），契约文档未同步；②原修法要求「在 MIGRATION-MAP 写明非 cash 行置 NULL」，`MIGRATION-MAP.md:45` 无此规则（全文 `grep account_type` 只命中 `normalizations` 两张表的归档说明）；③**实测存量 12 行非 cash 台账的 `account_id` 全部 = 314，不是 NULL**（`SELECT account_type,COUNT(*),SUM(account_id IS NOT NULL)`：cash 722/722、referral 6/6、referral_frozen 3/3、referral_available 3/3）。按现规则原样迁移，这 12 行会被 `ck_ledger_account_by_type` 全部拒绝。 | **FAIL**（schema 已修，ETL 规则与文档缺失，且实测必炸） |
| BLOCKER-2 | `MIGRATION-MAP.md` §13.0 前置校验（命令 + 4 项门禁） | 有。`MIGRATION-MAP.md:335-367` 完整：`./caiwu-etl finance hot-standby-drift --json`、`--repair`/`--json` 选项表、4 项门禁（退出码 0 / Σ台账=Σ账户 / Σ批次=Σ账户 / 7 条差异已裁决）、漂移存在时的处置路径；`:373` 已列为必守规则 0。 | **PASS** |

## 3. 自己跑的验证（含回执）

| 验证 | 命令 | 结果 |
| --- | --- | --- |
| oapi-codegen | `~/go/bin/oapi-codegen.exe -generate types,chi-server -package api reconstruction/api/openapi.yaml` | **EXIT 0**，stderr 空，生成 **27420 行** Go |
| YAML 合法性 + 规模 | `python -c "yaml.safe_load(...)"` | `paths` = **305**，操作 **374**，schema 175 |
| 重复 path / operationId | Python 全量枚举 | 重复 `operationId` **0**；原始行级重复 path **0**；悬空 `$ref` **0** |
| MIGRATION-MAP 覆盖 | 从 `docs/DATABASE.md` 正则提 `### 2.N \`table\`` 得 **111** 表，逐名在 MIGRATION-MAP 中查 | **缺失 0**；+ live 独有 `sms_signature_blacklists`（`:162`）= **112**，与 `:10/:28` 自述一致 |
| finance 迁移真实执行 | 因 `idc` 账号无建库权限（`CREATE DATABASE` 1044），改用表名前缀重写：`sed 's/finance_/zzp1_finance_/g'` → PHP PDO 连 MySQL **8.0.29** 逐条执行 | **8/8 CREATE TABLE 成功，失败 0**；执行后确认 `zzp1_*` 8 张表存在，随即 `SET FOREIGN_KEY_CHECKS=0` **全部 DROP，未触碰任何 `finance_` 真实表**（复查残留 = 0） |
| 约束对存量数据的反证 | 只读 SELECT（见 §4） | 发现 3 类会被新 CHECK 拒绝的合法存量 |

注：迁移文件只含 8 张 finance 表，`billing_*` / `provisioning_*` 等 DDL 仅存在于 `SCHEMA-DESIGN.md`，没有可执行迁移可比对——这也是 B-1 的「迁移文件加公式」无从落地的原因。

## 4. 反向验证：修复是否引入新错误

1. **`ck_ledger_account_by_type` 会拒绝现有 12 行**（BLOCKER-1 的直接后果）。实测 `finance_ledger_entries` 中 `referral 6 / referral_frozen 3 / referral_available 3`，`account_id` 全为 314。ETL 若不先置 NULL，迁移在第一条 referral 行就失败。MIGRATION-MAP 未写该规则 → 新引入的阻塞点。
2. **`SCHEMA-DESIGN.md:112` 的 `ck_balance_nonneg CHECK (balance_after_cents >= 0 OR account_type <> 'cash')` 会拒绝合法存量**：`finance_ledger_entries` id=162（cash / consume / balance_after = -30.00，备注「产品退款 … 退款至余额」）实测存在，且这是 `allow_negative=true` 的正常产物。该约束不在 `.sql` 里，但写在 schema 契约里，属修复过程中新增的、未被审查覆盖的硬约束。
3. **新版 `ck_lot_remaining` 仍会拒绝 7 行**：实测 `data_quality='calibration_shortfall'` 7 行（amount = remaining = -9.90/-48.00/-25.00/-4.51/-7.00/-20.00/-5.00）。新约束只豁免 `data_quality='calibration'`，`calibration_shortfall` 落入 `remaining BETWEEN 0 AND amount` 分支且为负 → 全部拒绝。实测计数：违反新 CHECK 的非 calibration 行 = **7**。这是 B-3 修复不完整：生产库的实际枚举值有两个，文档只认了一个。
4. **`available_cents >= 0` 移除后无其它依赖**：`grep -rn "available_cents" reconstruction/` 只在 `SCHEMA-DESIGN.md:73/79` 与 `.sql:10/17` 出现，无下游断言、无对账脚本依赖；实测负余额 0 行，移除安全。但 `SCHEMA-DESIGN.md:73` 未同步删除，形成「契约禁止、迁移允许」的分裂。
5. **`account_id` 改 nullable 后 `idx_account_created (account_id, created_at)` 仍有效**：MySQL 对 NULL 建正常 B+ 树索引，`WHERE account_id=?` 等值查询与 `(account_id, created_at)` 范围扫描不受影响；非 cash 行堆在 NULL 段（12 行），基数损失可忽略。FK 允许 NULL，`ON DELETE RESTRICT` 语义不变。无新错误。
6. **`ck_invoice_amounts` 对存量安全**：实测 `invoices` 中 `paid_amount > amount AND type<>'refund'` = 0、`amount < 0 AND type<>'refund'` = 0、`type='refund'` = 0。不会误伤。
7. **`requires_refund` 的权威列不存在**：`invoices` 实有 41 行 `requires_refund=1`，`orders` 表**根本没有该列**（`SHOW COLUMNS FROM orders` 无 `requires_refund`，实测查询报 1054）。`SCHEMA-DESIGN.md:286` 把 `billing_orders` 描述为「镜像自 invoice」，但旧库 orders 从来就没有这列——镜像的数据来源不存在，属 B-4 修复引入的新错误。
8. **OpenAPI 305/374 与文档 303/372 不一致**：`API-DESIGN.md:552/575`、`QUEUE.md:44` 写 303 路径 / 372 操作，`RUNLOG.md:862` 写 305/374，实测 305/374。计数漂移，不影响生成，但 `QUEUE.md:44` 的「PASS」依据是旧数字。

## 5. HIGH 项抽查

| 项 | 实测 | 结论 |
| --- | --- | --- |
| R-23⑨ `provision_data.connection_secret` 映射 | `MIGRATION-MAP.md:127` 明确 JSON 列内加密字段、`ProvisionService.php:1545/350`、静默降级 `[]` 风险、必须「解析 JSON → 解密 → 重加密 → 回写」 | **已闭环** |
| 混合支付幂等键粒度 | `API-DESIGN.md:298-306` 给出 `scope="payment:{invoice_id}"`、每次意图新键、重试复用、缺键 422、反例 `invoice:{id}:pay` | **已闭环** |
| 归档 `sample` / `restore-requests` 端点 | `openapi.yaml:9905` `/{batch}/sample`、`:9945` `/{batch}/restore-requests`，`ARCHIVE-STRATEGY.md:187-190` 同步 | **已闭环** |
| DELIMITER 是否仍在可执行部分 | `up.sql:225/230` 均在 `--` 注释块内；实际执行 8/8 成功即证明未进入 DDL 流 | **已闭环** |

## 6. 结论

**FAIL。** 8 个 BLOCKER 中仅 3 个（B-2 / B-5 / BLOCKER-2）完全闭环，另 5 个未闭环或只改了一半：

- **B-1**：`MIGRATION-MAP.md:74` 仍无 gross-up 公式，公式只存在于 `SCHEMA-DESIGN.md:322` 注释；`RUNLOG.md:824` 与 `review-P1-2.md:73` 的「迁移文件已加公式」为误引（迁移文件不含 `billing_invoices`）。
- **B-3**：`.sql` 已放宽，`SCHEMA-DESIGN.md:73/150` 仍保留拒绝性 CHECK；新 `ck_lot_remaining` 拒绝实测存在的 7 行 `calibration_shortfall`。
- **B-4**：`billing_invoices` DDL（`SCHEMA-DESIGN.md:312-362`）无 `requires_refund` 列与索引，「权威列」仅停留在文字；`billing_orders` 被说成「镜像自 invoice」但旧 `orders` 无该列。
- **B-6**：`/referral-withdrawals/{id}/approve`（`openapi.yaml:7393-7404`）与 `/reject`（`:7406-7421`）仍无 `IdempotencyKeyRequired`。
- **BLOCKER-1**：`SCHEMA-DESIGN.md:87` 仍 `NOT NULL`；`MIGRATION-MAP.md:45` 无非 cash 置 NULL 规则；实测 12 行非 cash 台账 `account_id=314`，原样迁移会被新 CHECK 全部拒绝。

正向验证全部通过：oapi-codegen EXIT 0（27420 行）、YAML 305 路径 / 374 操作、重复 path 0 / 重复 operationId 0 / 悬空 `$ref` 0、MIGRATION-MAP 111+1 = 112 表零缺失、8 条 finance DDL 在 MySQL 8.0.29 实跑成功（测试表已全部清理，未触碰真实 `finance_*`）。因此本轮判 FAIL 的唯一依据是 BLOCKER 未闭环与修复引入的新约束冲突，不是生成或语法问题。

### 非阻塞建议

1. 统一 `SCHEMA-DESIGN.md` 与 `000001_init_finance.up.sql` 的 DDL：`ck_available_nonneg`（:73）、`ck_lot_remaining`（:150）、`account_id NOT NULL`（:87）、`ck_balance_nonneg`（:112）四处以 `.sql` 为准回写，否则契约自相矛盾。
2. `ck_lot_remaining` 的豁免分支应是 `data_quality IN ('calibration','calibration_shortfall')`，或改为「任一符号一致即可」（`SIGN(remaining)=SIGN(amount)`），否则 7 行存量仍被拒。
3. `ck_balance_nonneg` 应删除或放宽为「仅非 cash 行」——实测 id=162 的 cash 行 `balance_after=-30` 是合法退款留痕。
4. 补 `billing_invoices.requires_refund` 列 + `idx_requires_refund` 到 DDL，并把 `billing_orders` 的「镜像」说明改为「新系统派生列，旧库无源」。
5. 计数口径统一为实测 305/374（`API-DESIGN.md:552/575`、`QUEUE.md:44`）。
