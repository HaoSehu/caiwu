---
reviewer: 冷启动复审会话（P1 第 4 轮最终验收）
date: 2026-11-16
batch: P1
verdict: PASS
---

# P1 最终验收（第 4 轮）

> **审查窗口**：2026-11-16 08:20 ~ 08:34。
> **快照说明（必须如实记录）**：开工时 `.tmp/rev5/frozen.sha256` 全部 OK；审查过程中
> `MIGRATION-MAP.md`（08:32:13）、`SCHEMA-DESIGN.md`（08:31:51）、`RUNLOG.md` 再被改写，
> 复审结束时这 3 个文件的哈希已与冻结清单不符（`sha256sum -c` → 3 FAILED）。
> 我随后**按改写后的当前版本重新逐条复核**了本报告涉及的全部结论，实质内容未变：
>
> | 文件 | 冻结哈希 | 复审结束实测 |
> | --- | --- | --- |
> | `api/openapi.yaml` | `73df0de4…b27ef12` | `73df0de4…b27ef12` ✔ |
> | `db/migrations/000001_init_finance.up.sql` | `2132874e…396c944d4` | `2132874e…396c944d4` ✔ |
> | `db/migrations/000001_init_finance.down.sql` | `1b435d32…12ca36` | 同 ✔ |
> | `docs/MIGRATION-MAP.md` | `6227bf7d…de11906` | `14eb4d7d…2a52647a` ✘（内容复核一致） |
> | `docs/SCHEMA-DESIGN.md` | `8a9e2b6c…fcfb136ab` | `6d24a23e…ac72865d` ✘（内容复核一致） |
> | `docs/RUNLOG.md` | `79b87b31…0ce9aa` | `0613ded3…ee7594cb` ✘（仅追加记录） |
>
> 「冻结」这一前提在本窗口内再次不成立（与 `review-P1-4.md` §7 同一模式）。
> 本轮结论对当前版本有效；若后续再改，需以本报告 §1 的复核点为锚重跑。

---

## 1. H1/H2/H3 验收

### H1 —— `MIGRATION-MAP §13.0` 门禁 3 改口 + 给 SQL：**通过**

`MIGRATION-MAP.md:362`（当前版本）原文：

> | 3 | `Σ 批次 remaining` = `Σ 账户 available_amount` | **⚠ 旧系统无此检查**（红队 P1 H1 实测：`LedgerConsistencyCheck.php` 与 `finance:audit-ledger-consistency` 中 `funding_lots`/`remaining` 零命中）。**必须新建独立校验脚本**：`SELECT a.user_id, a.available_amount, COALESCE(SUM(l.remaining_amount),0) FROM finance_accounts a LEFT JOIN finance_funding_lots l ON l.account_id=a.id GROUP BY a.id HAVING a.available_amount <> COALESCE(SUM(l.remaining_amount),0)` …

独立复核「旧命令确实不查 funding_lots」：

```
$ grep -c "funding_lots" backend/app/Console/Commands/AuditLedgerConsistencyCommand.php
0
$ grep -c "funding_lots" backend/app/Services/System/LedgerConsistencyCheck.php
0
$ grep -c "finance_funding_lots" backend/app/Console/Commands/FinanceHotStandbyDriftCommand.php
2
```

→ 原论断成立；**覆盖该口径的命令其实是 `finance:hot-standby-drift`**（`FinanceHotStandbyDriftCommand.php:19-65`，
三方比对里明确有 `SUM(remaining_amount) GROUP BY account_id`）。门禁 3 现在写的是「必须新建独立校验脚本」，
方向正确（比挂错命令安全），但**没有指出已有 `finance:hot-standby-drift` 已实现该比对**——属 MINOR，见 §6-M3。

我把文档给的 SQL **原样拿到真实库执行**（只读）：

```
doc SQL OK rows=0
mysql version: 8.0.29
```

→ SQL 语法可执行、当前存量**零漂移**。

### H2 —— 清除写入点 + 生命周期列：**通过（但有两处需 P3 前定稿的语义缺口，不构成 FAIL）**

① `openapi.yaml:10001-10052`：

```
/api/v1/admin/invoices/{id}/refund-requirement:
  delete:
    operationId: adminClearRefundRequirement
    parameters:
      - $ref: '#/components/parameters/IdempotencyKeyRequired'
    requestBody: required, {resolution: refunded|offset_by_credit_note|written_off, evidence(minLength 10)}
    responses: 204 / 409
```

`IdempotencyKeyRequired` 定义在 `components.parameters`（`pattern: '^[A-Za-z0-9_-]{16,128}$'`，`required: true`）✔。
生成代码里确实有 DEL 路由与 handler（见 §3）。

② `SCHEMA-DESIGN.md:356-377`：`requires_refund` + `requires_refund_state`（none/flagged/in_progress/resolved/offset/cleared）
+ `requires_refund_at` + `requires_refund_cleared_at` + `requires_refund_note` + `idx_requires_refund (requires_refund_state, created_at)`
+ `ck_refund_state` ✔。

**但有一条我在真实约束上实测出来的语义冲突，必须写进 P3 前置**：

```
OK    flagged (1,'flagged')
OK    in_progress (1,'in_progress')
OK    resolved (1,'resolved')
OK    offset (1,'offset')
REJECT cleared WITH flag off (0,'cleared'): 3819 Check constraint 'ck_refund_state' is violated
OK    cleared WITH flag kept on (1,'cleared')
OK    cleared fallback state=none flag off (0,'none')
```

`ck_refund_state` 是 `(state='none' AND flag=0) OR (state<>'none' AND flag=1)`，
**因此「把 `requires_refund` 清成 0 的同时把 state 置为 `cleared`」被数据库拒绝**。
端点名叫「清除 requires_refund 标记」，字面语义与 CHECK 冲突；两种可落地解释都缺文档裁决：

- 解释 A：`cleared` 保留审计痕（flag 仍为 1），运营筛选必须改查 `requires_refund_state`。
  但 `openapi.yaml:3950` 的运营筛选参数仍是布尔 `requires_refund`，`idx_requires_refund` 也已改成按 state 建，
  **筛选列与索引列错位**。
- 解释 B：清除 = `state='none', flag=0`，则枚举值 `cleared` 永远不可达（死枚举）。

同时 `MIGRATION-MAP` 的 `invoices` 行只写「`requires_refund` 原样搬」，**没有给 `requires_refund_state` 的 ETL 映射规则**。
按文档字面执行（state 取默认 `none`、flag 原样）实测：

```
LITERAL-DOC ETL invoices: ok=3052 fail=41
  id=1295: SQLSTATE[HY000]: General error: 3819 Check constraint 'ck_refund_state' is violated.
  ...
```

即 **41 行（requires_refund=1）会在 P5 首次迁移时硬失败**。这是「文档缺一条映射规则」，不是「契约错误」：
按「flag=1 → state='flagged'」补齐后 3093/3093 全过（§2）。属 HIGH 文档缺口，不改变 H2「已具备清除写入点」的结论。

### H3 —— `normal → new` 归一：**通过**

`MIGRATION-MAP.md:74`（当前版本）含：

> **⚠ `type` 必须归一（红队 P1 H3）**：实测旧库 `type` 分布为 `renew` 1912 / **`normal` 749** / `new` 308 / `recharge` 115 / `deduction` 6 / `referral_credit` 3。新 `ck_invoice_type` **不接受 `normal`**。归一规则（与旧 `InvoiceType::normalize` 一致，`InvoiceType.php:34-37` 无条件 `normal → new`）：`new.type = CASE WHEN old.type = 'normal' THEN 'new' ELSE old.type END` …

我独立核对了引用依据 `backend/app/Constants/InvoiceType.php`：

```php
/** 兼容旧值 normal → new */
public static function normalize(string $type): string
{
    return $type === 'normal' ? self::NEW_PURCHASE : $type;
}
```

→ 无条件归一，引用正确。真实库 `normal` = 749，与文档一致（§2）。

---

## 2. 真实数据兼容性（含 SQL 回执）

**方法**：`backend/.env` 凭据 PDO 直连 `idc`（MySQL 8.0.29），`SET SESSION sql_mode='STRICT_ALL_TABLES,NO_ENGINE_SUBSTITUTION'`；
只建 **TEMPORARY 表**（前缀 `__gentest4_`），复制 `SCHEMA-DESIGN` 的全部新增 CHECK；逐行按 ETL 规则转换后插入；结束 `DROP TEMPORARY TABLE`。
**未对任何真实表执行写操作**。

### 2.1 存量基线（实测）

```
ledger count: 734
noncash: 12   -> referral 6 / referral_frozen 3 / referral_available 3，account_id 全为 314
lots: 91      -> calibration_shortfall 7（全部负值）/ replayed 60 / calibration 24（2 行负值）
invoices: 3093 -> renew 1912 / normal 749 / new 308 / recharge 115 / deduction 6 / referral_credit 3
requires_refund=1: 41（全部 status=1 已支付）
finance_ledger_entries id=162: account_type=cash, change_amount=-30.00, balance_after=-30.00
```

> 注：文档基线里 `finance_ledger_entries` 写 733、真实 734（多出的是 id=162 那类迁移补录行）。
> 不影响兼容性结论，但 P5 的「行数一致」校验会以旧库实时 `COUNT(*)` 为准，应把文档数字修正。

### 2.2 转换后插入结果（含 CHECK）

```
LEDGER rows=734
LEDGER ok=734 fail=0
LEDGER noncash-with-account (must be 0): 0
LEDGER id=162: {"change_cents":-3000,"balance_after_cents":-3000}
LEDGER sum(change_cents)=11237422  sum(balance_after_cents)=116885584

LOTS rows=91
LOTS ok=91 fail=0
LOTS negative remaining: 9        （calibration_shortfall 7 + calibration 2，均被 LIKE 'calibration%' 豁免）

INVOICES rows=3093
INVOICES ok=3093 fail=0
INVOICES type counts: {"new":1057,"recharge":115,"renew":1912,"deduction":6,"referral_credit":3}
INVOICES flagged: 41
INVOICES normal leftover (must 0): 0
INVOICES sum payable_cents: 8989068
OLD sum(amount) yuan = 89890.68
```

要点：

- **无任何 FAIL**（`TOTAL FAIL=0`）。要求的 4 组关键数据全部覆盖：734 行台账（含 12 行非 cash=314）、91 行批次（含 7 行 `calibration_shortfall` 负值）、
  3093 行账单（含 749 行 `normal`、41 行 `requires_refund=1`）、id=162 的 `balance_after=-30.00`。
- 金额校验和精确对上：`8989068` 分 = 旧库 `SUM(amount)`=`89890.68` 元。`normal→new` 后 `normal` 残留 0，`new` 从 308 变 1057（+749）。
- `ck_invoice_amounts`（`payable = amount - discount - member_discount` 且 `paid_cents BETWEEN 0 AND payable_cents`）在 **3093/3093** 行成立；
  旧库 `paid_amount > amount` 的行数为 **0**，`amount<0` 的行数为 **0**，`origin_invoice_id` 非空行数为 **0**。
- **未被真实数据覆盖的约束（如实标注）**：`ck_origin_invoice` 与 `ck_invoice_amounts` 的 `type='refund'` 分支在旧库 **0 行**，
  只有合成数据能触发，本轮未构造（不影响存量兼容性，但属 P3 需单测覆盖的分支）。
- 非 cash 置 NULL 后，`ck_ledger_account_by_type` 0 违反；`ck_funding_lots` 的 `calibration%` 豁免覆盖了全部 9 行负值。

### 2.3 门禁 3 / 门禁 2 的真实库状态

```
LOTS sum(remaining_cents)=10000950
ACCT sum(available_amount)*100=10000950.00
GATE3 mismatched accounts: 0
doc SQL（原样）OK rows=0
```

→ 门禁 3 当前**确实全绿**，且新 SQL 可用。

门禁 2 我用命令的真实判据复算（`LedgerConsistencyCheck::cashBalanceSumMismatches` 的口径，含归一表排除）：

```
sum mismatches (normalization excluded): 0
snapshot mismatches (raw, includes normalization rows): 161
cash-only snapshot mismatches excluding normalization entries: 0
```

→ 命令在真实库上 `--strict` 不会因存量数据报红；161 条是归一表副本行造成的假阳性，命令已内建排除（`LedgerConsistencyCheck.php:114-132`），口径正确。
**注意**：我第一版检查把 `SUM(balance_after)` 与 `SUM(available_amount)` 直接比较得到 `1168855.84 vs 100009.50`，
那是我自己的口径错误（`balance_after` 是快照不是可加量），**不构成任何发现问题**，详见 §5。

### 2.4 清理

三条 TEMPORARY 表均已 `DROP`；校验脚本放在 `.tmp/rev6*`，复审结束已删除。真实表零改动。会话级连接断开后临时表自动消失。

---

## 3. oapi-codegen 与结构验证

### 3.1 oapi-codegen（v2.8.2，`~/go/bin/oapi-codegen.exe`）

```
$ ~/go/bin/oapi-codegen.exe -generate types,chi-server -package api reconstruction/api/openapi.yaml > /tmp/v.go 2>/tmp/v.err
EXIT:0
27597 /tmp/v.go
$ head -20 /tmp/v.err   （空）
```

生成物确实包含新端点（不是只在 schema 里）：

```
11708:// (DELETE /api/v1/admin/invoices/{id}/refund-requirement)
10398: AdminClearRefundRequirement(w, r, id string, params AdminClearRefundRequirementParams)
27593: r.Delete(options.BaseURL+"/api/v1/admin/invoices/{id}/refund-requirement", wrapper.AdminClearRefundRequirement)
```

枚举也生成正确：`AdminClearRefundRequirementJSONBodyResolution` = `refunded | offset_by_credit_note | written_off`。

### 3.2 YAML 结构（PyYAML + 自写解析）

```
openapi: 3.1.0
paths: 306   operations: 375
missing operationId: 0
duplicate operationIds: []
total refs: 1246   dangling (包含非本地 $ref): 0
components.schemas: 175   parameters: 10   responses: 6
tags used: 28 个（admin-ops … webhooks）
duplicate YAML mapping keys: 0
```

`$ref` 是我手写逐段解析（不依赖 PyYAML 的隐式行为）+ 重复键检测（自定义 Loader），`$ref` 悬空 0、重复键 0。

> 规模数字与文档不一致：`API-DESIGN.md:575` 写「303 路径 / 372 操作」、`QUEUE.md:44` 写「27310 行 Go」，
> 当前实测 306 路径 / 375 操作 / 27597 行。属 MINOR 滞后，不影响两条完成条件。

---

## 4. 独立判断：能否进入 P2

**P1 完成条件（任务文档原文）逐条判定**：

| # | 条件 | 判定 | 证据 |
| --- | --- | --- | --- |
| 1 | OpenAPI 3.1 可被 `oapi-codegen` 成功生成 | **达成** | `EXIT:0`，27597 行，新端点 handler + chi 路由均在产物内；`openapi: 3.1.0` |
| 2 | `MIGRATION-MAP.md` 覆盖全部业务表 | **达成** | 真实库 `information_schema` 112 张基表，逐个以 `` `表名` `` 在文档中出现，**missing = 0**；文档自述亦为 112/112 |

**三条 HIGH 闭环**：H1 闭环（改口 + SQL + 实跑 0 漂移）；H2 闭环（端点 + 幂等键 + 生命周期列 + CHECK，服务端生成代码已验证）；
H3 闭环（归一规则 + 749 行实测 + 依据无误）。

**真实数据**：734/734、91/91、3093/3093 全部通过，`TOTAL FAIL=0`。

→ **允许进入 P2。**

给 P2/P3/P5 的开工注意（不构成 P1 FAIL，但必须在实现前定稿）：

1. **P5 必读**：`MIGRATION-MAP` 的 `invoices` 行缺 `requires_refund_state` 映射。按文档字面迁移会有 **41 行** 触发
   `ck_refund_state` 硬失败。可直接采用本轮已验证的规则：`state = CASE WHEN requires_refund=1 THEN 'flagged' ELSE 'none' END`，
   `requires_refund_at = updated_at`（仅 flag=1 时），`cleared_at = NULL`。
2. **P3 必读**：`ck_refund_state` 不允许 `(flag=0, state='cleared')`。实现 `DELETE /refund-requirement` 前必须二选一并回写文档：
   A) 终态写 `(flag=0, state='none')`，`cleared` 仅作审计中间值；B) 保留 flag=1、终态 `cleared` 并**把运营筛选改为按 state**。
   现状是端点名（清除标记）/ 筛选参数（布尔 `requires_refund`）/ 索引（按 `requires_refund_state`）三者口径不一致，
   若照搬旧 `AutoRenewService` 的 `where('requires_refund', true)` 判据，标记仍会永久阻断续费。
3. **P5 必读**：门禁 3 已有现成实现 `finance:hot-standby-drift`（`--json`/`--repair`，退出码非零即漂移），
   无需另写脚本；文档「必须新建独立校验脚本」可改为「复用该命令 + 新增 `--strict` 语义」。
4. **P5 必读**：文档表格里 40 张表的行数与实时库不符（如 `finance_ledger_entries` 733 vs 734、`services` 170 vs 222），
   行数校验必须以迁移时的实时 `COUNT(*)` 为准，不得用文档数字断言。

---

## 5. 若前轮有误判，在此更正

我本轮是冷启动会话，未参与此前 3 轮，**没有需要为他人更正的误判**；但必须诚实记录我自己在审查过程中的两次自我更正：

1. **我自己的口径错误（已撤销）**：初版核对把 `SUM(balance_after)` 与 `SUM(available_amount)` 比较，得到
   `1,168,855.84` vs `100,009.50`，一度看起来像「台账与账户严重不符」。这是**错的**——`balance_after` 是每笔变动后的快照，
   同账户多行不可加；正确口径是 `SUM(change_amount)`（合计法）或「每账户最新一行快照」。按正确口径复算为 **0 不一致**。
   该数字**不得**作为任何 P1 缺陷引用。
2. **我自己的 SQL 笔误（已撤销）**：首版门禁 3 核对脚本在 `HAVING` 里引用了未分组的 `a.available_amount` 造成 `1054` 报错，
   这是**我的脚本**写错，不是文档 SQL 的问题；文档 SQL 原样执行返回 0 行、无报错。
3. 第 3 轮 `review-P1-4.md` 的结论（两条完成条件通过、8 个 BLOCKER 闭环）我独立复测**成立**；其 §7 关于
   「审查期间文档仍在被改写、冻结前提不成立」的观察在本轮**再次发生**（08:31–08:32 三份文档被改），这是流程问题，
   本轮已改为「改后按当前版本重核实质内容」，结论不受影响。

---

## 6. 结论

**PASS。**

- 两条 P1 完成条件独立复测通过：`oapi-codegen` EXIT 0（27597 行，含新端点路由）；`MIGRATION-MAP` 对真实库 112/112 表全覆盖。
- H1/H2/H3 均已闭环：门禁 3 改口并给出可执行 SQL（真实库 0 漂移）；清除端点 + 幂等键 + 生命周期列 + CHECK 齐备且生成代码可见；`normal → new` 归一规则含 749 行实测依据。
- 真实数据 100% 通过：734/734、91/91、3093/3093，`TOTAL FAIL=0`。

不阻塞 P2，但以下问题已写入 §4 交给 P3/P5（**均不构成 FAIL**）：

| 编号 | 级别 | 问题 |
| --- | --- | --- |
| M1 | HIGH（文档缺口） | `MIGRATION-MAP` 缺 `requires_refund_state` ETL 映射；字面执行 41 行硬失败（本轮已验证正确映射） |
| M2 | HIGH（语义待裁决） | `ck_refund_state` 使 `(flag=0, state='cleared')` 不可达；端点名/筛选参数/索引三处口径不一致，P3 前必须定稿 |
| M3 | MINOR | 门禁 3 的现成实现 `finance:hot-standby-drift` 未被文档引用 |
| M4 | MINOR | 40 张表行数与实时库不符（`ledger 733/734` 等），P5 应以实时 `COUNT(*)` 为准 |
| M5 | MINOR | `API-DESIGN.md`/`QUEUE.md` 规模数字滞后（303/372/27310 vs 实测 306/375/27597） |
| M6 | MINOR | `openapi.yaml` 的 `AdminOrder.requires_refund` 与 `SCHEMA-DESIGN`/`MIGRATION-MAP`「orders 无此列」矛盾 |
| M7 | MINOR | 「文档与契约已冻结」在本审查窗口内再次不成立（3 份文档 08:31–08:32 被改写） |
