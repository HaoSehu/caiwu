---
reviewer: 冷启动审查会话（P1 第一道：设计与正确性）
date: 2026-11-16
batch: P1
verdict: FAIL
---

# review-P1-1 — P1 设计与正确性审查

> 只读审查。被审：`reconstruction/api/openapi.yaml`、`reconstruction/docs/{API-DESIGN,SCHEMA-DESIGN,MIGRATION-MAP,ARCHIVE-STRATEGY,DECISIONS}.md`、`reconstruction/db/migrations/000001_init_finance.up.sql`。
> 交叉核对只读 `docs/DATABASE.md`、`backend/`（旧实现取证）、`reconstruction/docs/{CAPABILITY-MATRIX,DOMAIN-MODEL,QUEUE}.md`。
> 所有结论均附 `file:line`；命令回执见 §1。

---

## 1. P1 完成条件验证（含自己跑的 oapi-codegen 回执）

### 1.1 OpenAPI 可被 `oapi-codegen` 成功生成 —— PASS（自己跑过，不采信文档）

```
$ cd /e/caiwu
$ ~/go/bin/oapi-codegen.exe -generate types,chi-server -package api \
    reconstruction/api/openapi.yaml > /tmp/v.go 2>/tmp/v.err
EXIT:0
--- STDERR ---            （空）
--- STDOUT LINES ---
25109 /tmp/v.go
```

- 工具版本：`oapi-codegen v2.8.2`（`~/go/bin/oapi-codegen.exe --version`）。
- 生成物抽样计数：`^type` 704 行（含别名）、`^func` 898、`// xxx defines model` 290、`type X = ` 55、结构体 366。与 `QUEUE.md:44` 声称的「25109 行 / 366 类型 / 898 函数」吻合。
- **EXIT:0，无 stderr。完成条件达成。**

### 1.2 MIGRATION-MAP 覆盖全部业务表 —— PASS

用脚本从 `docs/DATABASE.md` §1.1 表清单提取表名，与 `MIGRATION-MAP.md` 行首反引号表名比对：

```
DATABASE.md tables: 111
MIGRATION-MAP row names: 121（其中 112 行为表行，另 3 行是 gateway_key 分流表）
MISSING (0)
EXTRA rows not in DATABASE.md: ['balance','alipay','sms_signature_blacklists']
```

- 111/111 全覆盖；`sms_signature_blacklists` 为 live 库独有表（ADR-003 / `ASSUMPTIONS.md:79-80`），已显式列入 `MIGRATION-MAP.md:157`。**112 张 = 111 + 1，达成。**
- 处置计数实测：MIGRATE 89 / ARCHIVE 11 / REDESIGN 4 / DROP-WITH-LOG 4 / DROP 3 / MIGRATE+标记 1 = 112。

### 1.3 两条完成条件的判读

字面两条均达成。但 P1 交付物的**设计正确性**存在 §2/§3/§4 所列的硬伤（金额语义、能力覆盖虚报、ETL 拓扑错误），按判 FAIL 标准中「金额精度错误 / 财务恒等式… / 把未完成写成完成」判 FAIL。

### 1.4 文档计数与实物不符（小）

`QUEUE.md:44` 写「268 路径 / 331 操作」，实测（PyYAML 与 grep 双向核对）为 **269 路径 / 332 操作 / 175 schema**。`API-DESIGN.md` 与 `openapi.yaml` 的这份台账数字有 1 的漂移，虽不致命，但属回执与实物不一致。

---

## 2. API 设计

### 2.1 资源命名 —— PASS（基本）

- 资源用名词复数；旧动词子资源如 `/cancellations` 已废弃，`openapi.yaml:404` 明确写出替代关系。
- 动作式端点只保留「无法用 PATCH 表达的一次性状态变更」：`/invoices/{id}/cancel`、`/refunds`、`/ack-pending-operations/{id}/resolve`、`/signatures/{id}/approve`。列表见 §2.2 抽查。符合 `API-DESIGN.md:238-240` 的自定规则。
- 嵌套层级抽查未发现 >2 层（`/users/{id}/services/{service_id}/tracking-records` 是 2 层资源 + 1 层动作，可接受）。

### 2.2 状态码 —— PASS（有 1 处系统性偏差）

实测状态码分布：`200:211 / 201:50 / 202:24 / 204:47 / 304:1 / 401:24 / 403:28 / 404:41 / 409:94 / 410:1 / 422:85 / 429:14 / 502:4 / 503:1`。

- 201 用于创建（50 处）、204 用于无返回体状态变更（47 处）、202 用于异步受理（24 处）、409 用于状态冲突（94 处）、422 用于校验（85 处）——语义正确。
- **偏差**：`API-DESIGN.md:103` 规定「创建成功 201（附 `Location` 头）」，但 50 个 201 中**只有 1 个**带 `Location`（`openapi.yaml:368`，`POST /client/invoices`）。其余 49 个（如 `openapi.yaml:3756-3767` 退款、充值、建工单、建 NAT 规则）均无 `Location`。属契约自相矛盾。
- 11 个 DELETE 全部 204，符合约定。

### 2.3 错误模型 —— PASS

- `Problem` schema（`openapi.yaml` components）为 RFC 9457 结构，`code` 有正则 `^(FIN|BIL|CAT|PRV|UPS|IDN|NTF|TKT|CNT|SVC|PLG|SMS|MKT|REF|OPS|AUT|PLT)_[A-Z_]+$`，`DOMAIN_REASON` 格式强制。
- 6 个公共错误响应（`Unauthenticated/Forbidden/NotFound/Conflict/UnprocessableEntity/TooManyRequests`）全部 `application/problem+json`；脚本扫描 331 个 operation 的**所有非 2xx 响应**，`content` 不是 problem+json 的为 **0**。
- `IDN_SIGNATURE_INVALID` 单一码约束在 `API-DESIGN.md:175` 明确，未细化——安全要求保留。

### 2.4 金额字段 —— PASS（无漏网 float）

```
grep -nE "(amount|balance|price|fee|total|cost|discount|paid|refund)[a-z_]*:" openapi.yaml | grep -v _cents
→ 命中项经逐条核对：total/total_pages/total_items（计数）、paid_at（时间）、
  fee_bp/discount_bp（万分比整数）、requires_refund*（布尔/原因）、refunds（数组）
```

- 全文件 `type: number` 出现 **0 次**；`float/double/decimal` 仅出现在「禁止 float」的说明文字（`:5579, :7274, :8767, :9282, :11001, :11555`）。
- `Money` 定义为 `integer`（`openapi.yaml:8746-8750`）。
- **备注（非 FAIL）**：`LedgerEntry.change_cents` 实际可用 `direction + amount_cents` 表达有符号变动（`LedgerEntry` 有 `direction: credit|debit`），API 侧不落负数；DB 侧 `change_cents` 允许负数（`SCHEMA-DESIGN.md:91`）。两侧语义需在 P3 明确，当前设计未写清映射。

### 2.5 分页 —— PASS

按「列表端点（非 `{id}` 路径、且带 Page 参数）」口径脚本解析 `allOf` 后统计：

```
paginated GET: 56   proper envelope (data+meta+links): 56
```

`PagedEnvelope`（`openapi.yaml` components）含 `data/meta/links`，`PageMeta` 含 `page/page_size/total/total_pages`。**56/56 一致。**

### 2.6 幂等 —— **FAIL（ADR-006 被自己违反）**

`ADR-006`（`DECISIONS.md`）明确：建账单、支付、退款、调账、**核销** 五类**必须** `Idempotency-Key`。实测资金类写操作：

| 端点 | 有键 | 判定 |
| --- | --- | --- |
| `POST /client/invoices`（建账单） | 是（`:355`） | ✅ |
| `POST /client/invoices/{id}/payments`（支付） | 是（`:1838`） | ✅ |
| `POST /admin/{invoices,orders}/{id}/refunds`（退款） | 是（`:3800`、`:3906`） | ✅ |
| `POST /admin/finance/accounts/{id}/manual-adjustments`（调账） | 是（`:4121`） | ✅ |
| `POST /admin/users/{id}/manual-{invoices,orders}` | 是 | ✅ |
| **`POST /admin/finance/ack-pending-operations/{id}/resolve`（核销）** | **否**（`openapi.yaml:502` 无 `IdempotencyKeyRequired`） | ❌ 违反 ADR-006 |
| **`POST /admin/referral-withdrawals/{id}/payment-confirmations`**（确认打款，资金状态迁移） | **否**（`:7185`） | ❌ |
| **`POST /admin/referral-withdrawals/{id}/approve` / `reject`**（冻结→待提现） | **否**（`:7147`） | ❌ |
| `POST /admin/finance/stuck-payments/{id}/replay`（重放预扣，会再次动账） | 否（`:4003`） | ❌ 应为资金类 |

「核销」是 ADR-006 逐字列出的必需要求，`ack-pending-operations/{id}/resolve` 却无键——这是 ADR 与契约的硬冲突。

---

## 3. Schema 设计（财务优先）

### 3.1 金额精度 —— PASS（schema 层）

- `DOCS/SCHEMA-DESIGN.md:22` 原则 2；`reconstruction/db/migrations/000001_init_finance.up.sql` 全表金额均 `BIGINT ... _cents`。
- `grep -niE "decimal|float|double" reconstruction/db/migrations/*.sql` → 0 命中。
- 无 `DECIMAL`/`float` 残留（`SCHEMA-DESIGN` 中的 `DECIMAL` 只出现在「旧表 → 新表」说明里）。

### 3.2 财务恒等式 —— PASS（列存在）／**FAIL（与旧数据语义不兼容，见 3.8）**

- `SCHEMA-DESIGN.md:335-343` 有 `ck_invoice_amounts CHECK (payable_cents = amount_cents - discount_cents - member_discount_cents AND payable_cents >= 0 AND paid_cents BETWEEN 0 AND payable_cents)`。
- 恒等式**本身**存在且正确。问题在 ETL 未提供维持该恒等式的变换（§3.8）。

### 3.3 支付边界 —— PASS

- `billing_payments` 有 `ck_payment_gateway CHECK (gateway_key NOT IN ('balance','manual','free'))`（`SCHEMA-DESIGN.md:375`）。DB 层前移，符合 P0 红线。
- 备注（非 FAIL）：`NOT IN` 是黑名单，不是白名单；拼写错误的网关键（如 `alipya`）可通过。P3 落表时建议改为 `IN ('alipay','yipay','wechat','stripe','alipay_f2f')`。

### 3.4 append-only 强制 —— **设计 PASS，产物 FAIL（声称与实物不一致）**

- 设计：`SCHEMA-DESIGN.md:114-124` 给出 REVOKE + 触发器方案，`:550` 自检写「append-only 强制 ✅ 台账 REVOKE + 触发器方案」。
- 实物：`reconstruction/db/migrations/000001_init_finance.up.sql` 中 `grep -n "REVOKE\|TRIGGER"` → **0 命中**。台账表只有注释 `COMMENT='…append-only，禁止 UPDATE/DELETE'`（`:53`），无任何强制手段。
- 这是「把未完成写成完成」的具体实例（自检表打 ✅，交付物没有）。

### 3.5 加密列 fail-fast —— PASS（设计层）

- `SCHEMA-DESIGN.md:26` 原则 6 明确「解密失败必须 fail-fast」；`MIGRATION-MAP.md` §13.2 规则 5 要求「旧 APP_KEY 解密 → 新密钥重加密 → 逐条校验非回退值」。与 P0 `C-OPS-011` 对应。
- 注：`SCHEMA-DESIGN.md:551` 写「新系统无静默回退（见 §4.1 说明）」，但 §4.1（`:408-440`）并未逐列写出 fail-fast 行为，只给了列定义。属引用悬空（内容由原则 6 兜底）。

### 3.6 referral 四列拆表 —— PASS

- `SCHEMA-DESIGN.md:444-467` `referral_accounts` 独立表，四列改名 `_cents`，独立 `version`，`ck_referral_nonneg`。
- `MIGRATION-MAP.md:48` 明确「四列是独立资金真源，不得按 cash_balance 一并丢弃」，并指向 P0 B-3。

### 3.7 `password_algo` 支持 legacy md5 —— PASS

- `SCHEMA-DESIGN.md:416-417` `password_algo VARCHAR(24) DEFAULT 'bcrypt' COMMENT 'bcrypt / legacy_zjmf_md5（登录后惰性 rehash）'`；`:440` 明确迁移规则。对应 P0 R-28。

### 3.8 财务 schema 与旧数据的三个不可执行约束 —— **FAIL（金额/恒等式正确性）**

以下均为「CHECK 存在，但按 MIGRATION-MAP 现有规则迁数据必然失败」：

**(a) `billing_invoices` 的「目录价」语义与旧库相反，且 MIGRATION-MAP 未给换算规则**

- 旧系统 `invoices.amount` 是**应付价**，不是目录价：
  - `backend/app/Services/Finance/CheckoutService.php:282-284`：`'amount' => $payableAmount, 'discount' => $discountAmount, 'member_discount_amount' => …`；
  - `backend/app/Services/Finance/InvoiceService.php:141` 注释：「订单金额即应付价（所有链路统一口径），不再按目录价语义反推扣减折扣列」；
  - 目录价由 `backend/app/Support/Money.php:59-62` `catalogAmountOf() = amount + discount + member_discount` 反算。
- 新 schema `SCHEMA-DESIGN.md:317-320`：`amount_cents = 目录价`，`payable_cents = amount - discount - member_discount`。
- `MIGRATION-MAP.md:69` 对 `invoices` 只写「金额列 → 分」；`orders` 同（`:68`）。**没有**「`payable_cents = 旧 amount`；`amount_cents = 旧 amount + 旧 discount + 旧 member_discount_amount`」的 gross-up 规则。
- 后果：按现有规则直搬，要么 3150 张账单全部违反 `ck_invoice_amounts`（当 payable 取新值），要么应付额被**重复扣减一次折扣**（当 payable 取 amount−discount），任选其一都是资金口径错误。

**(b) 负数红字账单无法落入新 schema**

- 旧系统红字冲抵**生成负数账单**：`backend/app/Services/Admin/V2/AdminManualEntryV2Service.php:253`「复用现有 refund 类型生成负数红字账单（amount/paid_amount 取负）」，且 `origin_invoice_id` 关联原单。
- 新 `billing_invoices`（`SCHEMA-DESIGN.md:307-343`）：无 `origin_invoice_id` 列，`ck_invoice_amounts` 要求 `payable_cents >= 0`，`amount_cents` 为无符号语义的 BIGINT（未声明可负）。
- `MIGRATION-MAP.md:69` 未提负数账单、未提 `origin_invoice_id`（旧列见 `docs/DATABASE.md` invoices 字段 5）、未提 `refund_amount/refund_method`、`fulfillment_pending/cleared` 等列的映射。**新 schema 无法承载旧数据中的红字账单与冲抵血缘。**

**(c) 负余额/负批次被新 CHECK 拒绝，ETL 无处置规则**

- 旧 `finance_accounts.available_amount` 注释：「**允许负值以保留历史异常**」（`docs/DATABASE.md:1120`；代码 `backend/app/Services/Finance/Core/FinanceAccountService.php:45,197` `allow_negative`）。
- 新 `finance_accounts`：`ck_available_nonneg CHECK (available_cents >= 0)`（`SCHEMA-DESIGN.md:73`）。
- 旧 `finance_funding_lots.amount` 注释：「**仅校准批次可为负**」（`docs/DATABASE.md:1213`）。
- 新 `finance_funding_lots`：`ck_lot_remaining CHECK (remaining_cents BETWEEN 0 AND amount_cents)`（`:151`）。当 `amount_cents < 0` 时，`0 BETWEEN 0 AND -500` 恒为 false，**负数校准批次永远插不进去**。
- `MIGRATION-MAP.md` 全文没有「负余额如何落地（迁移为零？建 calibration 行？显式改符号？）」的裁决。`SCHEMA-DESIGN.md:79` 仅写「旧系统允许 allow_negative 仅存量兼容，新系统默认禁止」，没有给存量处置。

> 这三条是「财务恒等式/金额精度」层面的硬伤，按判 FAIL 标准成立。

### 3.9 设计文档与已产出迁移的漂移（小）

`SCHEMA-DESIGN.md` 定义了 `ck_balance_nonneg`（`:112`）与 `ck_ack_pending_has_trace`（`:204-206`），但 `000001_init_finance.up.sql` 只有 6 个 CHECK，这两个**不存在**（`grep -c CHECK` = 6，逐个列出于 §3.1）。迁移声称「实测在 MySQL 8.0.29 上 8/8 执行成功」，执行成功不代表与设计一致。

### 3.10 `requires_refund` 列落错表（与 API 契约冲突）—— **FAIL（契约一致性）**

- 旧实际列在 **`invoices`**（`docs/DATABASE.md` invoices 字段 25；`orders` 表无此列——脚本核对 `requires_refund' in orders == False`）。
- `SCHEMA-DESIGN.md:287,296,302` 把它放进 **`billing_orders`**，并在 `:495` 用 `GET /admin/orders?requires_refund=1` 说明索引。
- 但 API：筛选参数在 **`/admin/invoices`**（`openapi.yaml:3846-3852`），字段在 **`AdminInvoice`**（`openapi.yaml:9484-9487`），`Invoice` schema 本身没有该字段（`Invoice props` 列表实测无 `requires_refund`）。
- 结果：`GET /admin/invoices?requires_refund=1` **在新 schema 中没有可查询的列与索引**；而 `AdminInvoice.requires_refund` 在 `Invoice` 基类上无定义。这是 P0 `C-BIL-031b/031d` 的运营闭环端点，列放错表意味着能力无法实现。
- 另：`SCHEMA-DESIGN.md:495` 的查询示例写 `/admin/orders`，`openapi.yaml:3846` 写在 `/admin/invoices`——两份文档互相打架。

---

## 4. MIGRATION-MAP

### 4.1 金额转换禁 float —— PASS

`MIGRATION-MAP.md:50-60` 给出正反例（`(int)(floatval(..)*100)` 禁止 vs 字符串定点解析），符合 P0 §2.1.4。§13.2 规则 4 再次强调。

### 4.2 加密列处理 —— PASS

§13.2 规则 5：旧 `APP_KEY` 解密 → 新密钥重加密 → 逐条校验非回退值。§13.3 校验清单有「加密列可解密：逐列尝试解密，结果非空串/非密文/非 `[]`」。覆盖 P0 R-23 的四种失败姿态。

### 4.3 丢弃清单 —— PASS

§12 表列明 7 张表、行数、理由、用户影响；`personal_access_tokens` 43 条明确标注「**43 个 token 作废，用户需重新登录**（需提前公告）」。`verification_challenges` 理由「短期数据」偏弱（未说明为何不迁），但不构成数据风险（0 行且仅存 HMAC 摘要）。

### 4.4 ETL 拓扑序 —— **FAIL（外键顺序写错）**

`MIGRATION-MAP.md:276`：

```
products → product_groups → product_releases
```

- 旧 `products.product_group_id` 外键指向 `third_product_groups`（`docs/DATABASE.md:3022`），`third → second → first`（`docs/DATABASE.md` 各级 fk）。**产品组必须先于 products**，当前顺序插入 products 会直接 FK 失败。
- `:277` `orders → invoices → …` 遗漏 `services`：旧库存在环 `services.invoice_id → invoices`（`:3903`）、`invoices.service_id → services`（`:1930`）、`orders.service_id → services`（`:2651`）、`services.order_id → orders`。这个环在纯顺序插入下不可满足，必须说明「先插空 service_id / 后补 UPDATE」或 `SET NULL` 两阶段策略。文档只写「违反顺序会直接 FK 失败」，没有给环的解法。
- `finance` 段顺序本身正确（`users → accounts → entries → lots → consumptions`，与 `:266-274` 一致）。
- 另 `MIGRATION-MAP.md:68` 把 `requires_refund` 归到 `orders`（旧列在 invoices，见 §3.10）。

### 4.5 7 条对账差异 —— PASS

`MIGRATION-MAP.md:44` 明确「7 条存量差异必须显式带出，ETL 报告中逐条列明（P0 R-03）」。

### 4.6 软删逐表裁决 —— PARTIAL

§13.2 规则 7 要求「软删行必须显式裁决：迁或弃，不得默认全迁」，但**没有给出** `users/products/coupons/content_articles` 四张表的逐表结论，而是推给 P5。`QUEUE.md:30` `P1-DEAD-TABLES` 仍 TODO。P1 要求是「逐表裁决」，当前只是「要求逐表裁决」——未完成。

### 4.7 内部数字自相矛盾（可信度问题）

- §0 分类表（`MIGRATION-MAP.md:22-25`）：MIGRATE 约 78 / REDESIGN 约 18 / ARCHIVE 约 6 / DROP 约 10（合计 112）。
- 逐行实测：MIGRATE 89 / ARCHIVE 11 / REDESIGN 4 / DROP-WITH-LOG 4 / DROP 3 / MIGRATE+标记 1。REDESIGN 18 vs 4、ARCHIVE 6 vs 11 差异显著。
- §14 自检（`:319`）写「30 项风险…R-31 均有对应处置」，但 P0 最终编号是 **R-01~R-30**（`DOMAIN-MODEL.md` 实测最大 R-30；`review-P0-14.md:37` 明确「R-31 只出现在历史叙述，不指向现存风险」）。**引用不存在的 R-31**（另见 `:68`、`SCHEMA-DESIGN.md:302`、`ARCHIVE-STRATEGY.md:200`）。

### 4.8 章节交叉引用错误（证据准确性）

- `MIGRATION-MAP.md:28`：`finance_ledger_account_type_normalizations` 标 **ARCHIVE**；`:260` 又列入 **丢弃清单**并写「必须归档」。归档≠丢弃，同一表两种处置。
- `MIGRATION-MAP.md:48` 把「双表并存」归为 **R-13**；R-13 实为「备份缺恢复演练」（`DOMAIN-MODEL.md:571`），双表并存是 **R-14**（`:572`）。
- `MIGRATION-MAP.md:74` 把「refunds manual_mark」归为 **R-11/R-25**；R-11 是迁移工具绕写口（`:569`），R-25 是 `requires_refund`（`:583`）。正确应为 R-12。
- `SCHEMA-DESIGN.md:28` 把「112 表字符集一致」归为 **R-22**；R-22 实为「调度配置时点漂移」（`:580`）。

以上不影响结论方向，但「证据编号」是本项目审查的核心口径，多处错引应打回。

---

## 5. 归档策略

### 5.1 保留期矩阵覆盖 P0 半死表 —— PASS

`ARCHIVE-STRATEGY.md:51-62` 矩阵含 `message_logs`、`message_recipients`、`gateway_logs`、`schedule_run_logs`；`experience_templates` 经 `MIGRATION-MAP.md:107` 裁决为「迁移（运行时在用，非半死表）」。R-19 五张表全部有明确去向。财务/交易表标「永久、永不 purge」（`:45-49`，红线 `:145`）。

### 5.2 恢复演练满足门禁第 9 条 —— PASS（设计层）

`ARCHIVE-STRATEGY.md:136-141` 四阶段含每月 `restore --dry-run` / `--to-temp-db` 比对行数与校验和；`:190` 明确「恢复演练失败即视为归档不可用」并停止后续 purge；`:183` 每月 1 日调度。同时 `QUEUE.md` 的 `P2-BACKUP-VERIFY` 覆盖备份侧（对应 `C-OPS-004b`）。

### 5.3 继承两阶段归档语义 —— PASS

`ARCHIVE-STRATEGY.md:14-30` 明确继承 `DatabaseArchiveLogsV2Command` 的「暂存导出 → 校验 → 发布 manifest → 显式清除」四段；`--restore-dry-run`、白名单表、批次审计（`archive_audit_logs`）均保留。`archive_audit_logs`（552 行）与 `archive_items` 标永久（`:205`）。

### 5.4 小不一致

`ARCHIVE-STRATEGY.md:172-177` 设计了 `GET /log-archives/{batch}/sample` 与 `POST /log-archives/{batch}/restore-requests`，但 `openapi.yaml` 只有 `/log-archives` 与 `/log-archives/{batch}/restore-check`（`:7678, :7706`）。设计章节与契约不同步。

---

## 6. 与 P0 一致性

### 6.1 246 条能力是否都有端点 —— **FAIL（`API-DESIGN.md:526` 的「未覆盖：无」是虚报）**

脚本比对 `CAPABILITY-MATRIX.md` 的 254 个能力 ID（含 §18 补充 8 条；254−8=246）与 `API-DESIGN.md` / `openapi.yaml` 的提及：

```
矩阵能力 ID：254（246 + §18 补充 8）
API-DESIGN 未提及：147 条
两者均无：144 条
```

「未提及」不等于「无端点」，因此逐条抽查高优先级能力对应的**实际路由**：

| 能力 | 优先级 | 旧系统证据 | P1 端点 | 判定 |
| --- | --- | --- | --- | --- |
| `C-IDN-006` 管理员登录 TOTP 第二步 | ★★ | `backend/routes/v2-admin.php:56` `POST /login/mfa` | `openapi.yaml` 全文无 `/admin/auth/login*`（仅 `login-as/exchange`） | ❌ 缺 |
| `C-IDN-007` 管理员绑定/解绑 MFA | ★★ | `v2-admin.php:67-69` `/auth/mfa/{setup,enable,disable}` | 无 | ❌ 缺 |
| `C-EXT-003` 管理员查看实名记录、解绑 | — | `v2-admin.php:205` `/verifications/{user}/unbindings` | 无 admin verification 端点（仅 client 6 条） | ❌ 缺 |
| `C-BIL-030` 管理员手工冲正 | ★★ | `v2-admin.php:118` `/users/{user}/invoices/{invoice}/manual-reversal` | 无（`openapi.yaml:4424` 只有建单，无冲正） | ❌ 缺 |
| `C-CAT-014` CPU 型号/实例规格目录 | ★ | `v2-admin.php:229-230,274-275` | 无（grep `cpu-model`/`instance-spec` 零命中） | ❌ 缺 |
| `C-TKT-006` 管理员召回工单回复 | ★ | `v2-admin.php:225` `/replies/{replyId}/recalls` | 只有 assign/close/reopen/replies，无 recall | ❌ 缺 |
| `C-PLG-006` 插件按域绑定 | ★★ | `/integration-plugins/{plugin}/tasks` | 只有 `/integration-plugins`、`/{id}/config|status|upgrade|scans|runtime-logs`，无 bindings | ❌ 缺 |
| `C-OPS-008` 数据库版本账本 | ★ | `system_installation` | `GET /admin/database/status` 描述含「schema 版本账本」（`:7732`） | ✅ 间接覆盖 |

- **至少 7 条能力（含 4 条 ★★）在 P1 契约中无端点**，因此 `API-DESIGN.md:526`「**未覆盖：无。246 条能力全部有对应端点**」为**不实陈述**，`QUEUE.md:44` 据此判 `P1-API-DESIGN = PASS` 属门禁放宽。
- 另 `API-DESIGN.md:544-548`（§5 自检）仍写「OpenAPI 待产出」「MIGRATION-MAP 待产出」，与已产出状态矛盾——同一文档内自检表未同步。

### 6.2 开放 API 段整体缺失 —— FAIL（承诺了但没做）

- `API-DESIGN.md:190` 与 `:534`（D-1）明确选定**独立 `/api/v1/open/*`**，并写「见待补章节」；**该章节不存在**，`openapi.yaml` 中 `/open` 路径数 = **0**。
- `CAPABILITY-MATRIX.md:240-244` 的 `C-IDN-016/017/018/019/020`（HMAC 验签 9 步、nonce 顺序、统一错误码、8 个 scope、调用留痕）全部无端点。
- OpenAPI 仅有 `hmacAuth` securityScheme（`:8565`）与 1 个使用点（`/client/messages/{id}/receipt`，`:3695`），即 HMAC 只用于内部回执，未用于开放 API。
- 旧系统 `backend/routes/open-v1.php` 有 37 条路由（服务查询/运维/网络/计费/短信），P1 契约**完全未建模**。这是 16 域之外唯一整段缺失。

### 6.3 §18 补充能力（C-EXT-001~008）

- C-EXT-001/002/004 有 client 端点；C-EXT-003 缺（见上）；C-EXT-005（邮件）、C-EXT-006（对象存储）、C-EXT-007（登录安全告警）、C-EXT-008（登录风控）为 system/scheduler 类，无 HTTP 端点属可接受，但 P1 文档未说明「它们由内部任务实现、不对外暴露」——`API-DESIGN.md` §3 表格只统计 16 域，§18 的 8 条被排除在「246」之外，导致「未覆盖：无」在口径上成立、在实质上是漏项。

### 6.4 P0 30 项风险的 P1 处置

| 风险 | P1 是否有处置 | 证据 |
| --- | --- | --- |
| R-03 7 条对账差异 | ✅ | `MIGRATION-MAP.md:44` |
| R-11 迁移工具独立入口 | ✅ | `ARCHIVE-STRATEGY.md:165`（`caiwu-etl` 独立二进制） |
| R-12 refunds 3 行不丢 | ✅ | `MIGRATION-MAP.md:74` |
| R-14 三台账并存 | ✅ | `MIGRATION-MAP.md:48`（但错引 R-13） |
| R-19 半死表 | ✅ | §5.1 |
| R-20 软删 | PARTIAL | §4.6 |
| R-21 FK 拓扑 | ❌ | §4.4 顺序错误 |
| R-23 加密列 | ✅ | §4.2 |
| R-26 退款回收权益 | ✅ | `openapi.yaml:3900-3906`（退款须回收权益） |
| R-28 口令三层 | ✅ | §3.7 |
| R-29 短信通道 | ✅ | `/admin/sms/channels`、`/channel-routes` 共 5 路径 |
| R-30 requires_refund 生命周期 | PARTIAL | 有筛选与退款，但列落错表（§3.10），无清除/冲抵状态机端点 |

R-01/02/05/06/07/08/09/10/13/15/16/17/18/22/24/25/27 多为 P2/P3/P7 任务或设计性风险，P1 无对应段落属可接受，但 `MIGRATION-MAP.md:319` 声称「30 项风险 ✅ 均有对应处置」明显夸大（至少 R-21 为反例）。

### 6.5 P0 新增能力专项

| 能力 | 端点 | 判定 |
| --- | --- | --- |
| C-FIN-012b | `/admin/finance/ack-pending-operations` + `/{id}/resolve` | ✅（但缺幂等键） |
| C-FIN-015b | `/admin/finance/ledger-entries`（含 user_id/type/时间筛选） | ✅ |
| C-FIN-023b | `/admin/finance/reconciliation-diffs` + `/{id}/resolve` | ✅ |
| C-BIL-009b | `/admin/finance/stuck-payments` + `/{id}/replay` | ✅（缺幂等键） |
| C-BIL-031b | `/admin/invoices?requires_refund=1` + `/admin/{invoices,orders}/{id}/refunds` | PARTIAL（筛选项无底层列，§3.10） |
| C-BIL-031c | 退款描述强制权益回收（`openapi.yaml:3898-3905`） | ✅（契约层） |
| C-BIL-031d | 有筛选+退款，无「标记清除/手工冲抵」端点 | ❌ 生命周期未闭合 |
| C-OPS-010 | `/admin/alerts` + `acknowledge|resolve` | ✅ |
| C-OPS-011 | 仅 MIGRATION-MAP §13.2 规则 5（迁移校验），无端点（本身是 system 能力） | ✅ |
| C-IDN-023 | 无端点（SSO 设计缺失，QUEUE `P1-SSO` TODO；`API-DESIGN.md:205` 只写 JWT 吊销） | ❌ |
| C-IDN-024 | `PATCH /admin/users/{id}/status` | ✅ |
| C-IDN-025 | `API-DESIGN.md:205` 明确「禁用即吊销全部 jti」 | ✅（设计层） |
| C-SMS-025 | `/admin/sms/channels`（5 路径） | ✅ |

---

## 7. 门禁

### 7.1 是否把「未完成」写成「PASS」—— 是（3 处）

1. **`API-DESIGN.md:526`「未覆盖：无。246 条能力全部有对应端点」**——至少 7 条能力无端点（§6.1），开放 API 整段缺失（§6.2）。`QUEUE.md:44` 据此判 `P1-API-DESIGN = PASS`。
2. **`SCHEMA-DESIGN.md:550`「append-only 强制 ✅ 台账 REVOKE + 触发器方案」**——产出迁移中 `REVOKE`/`TRIGGER` 为 0（§3.4）。
3. **`SCHEMA-DESIGN.md:548-549`「财务恒等式 ✅ / 支付边界 ✅」**——`billing_*` 表尚未产出任何迁移文件（`reconstruction/db/migrations/` 仅 2 个 finance 文件），✅ 只存在于设计文本，且设计本身与旧数据语义冲突（§3.8）。

### 7.2 `SCHEMA-DESIGN` 的「只产出 finance 域迁移」是诚实还是掩盖 —— **诚实**

- `SCHEMA-DESIGN.md:543-553` 自检表把 `golang-migrate 迁移文件` 标 `⏳ 骨架已产出 1 个域；其余 13 个域待后续批次`，并写「诚实标注：本批只产出 finance 域…不是遗漏」。
- `QUEUE.md:45-46` 确有 `P1-SCHEMA = DOING`（剩余 13 域）与 `P1-SCHEMA-REST = TODO`（billing/catalog/…/platform，按域分批 ≤400 行 diff）。
- 因此这一项**不构成掩盖**；P1 的完成条件原文只要求「OpenAPI 可生成 + MIGRATION-MAP 覆盖全部业务表」，未要求全部迁移文件落地。判 FAIL 的依据不是「13 域未产出」，而是 §3.8/§3.10/§6.1/§6.2 的正确性与虚报问题。

### 7.3 QUEUE 自身状态矛盾（影响门禁可信度）

- `QUEUE.md:21-24` 的 `P0-CAPABILITY / P0-DOMAIN / P0-DECISIONS / P0-DUAL-REVIEW` 仍为 **DOING**，且 `P0-DUAL-REVIEW` 描述「已完成 6 轮…待第 7 轮复审」。
- 但同文件统计段写「**P0 双审：第 8 轮双审均 PASS**…P0 已完成」。
- 实物：`reconstruction/docs/reviews/review-P0-14.md` 头部 `verdict: PASS`（第 8 轮）。即：事实是 P0 已过审，QUEUE 的行状态**陈旧未更新**。反向的陈旧（把完成写成未完成）不构成放宽，但说明 QUEUE 的台账不可作为门禁依据。
- 统计行「PASS 2 / DOING 4 / TODO 21 / BLOCKED 8，共 35」与实测「36 行：PASS 5 / DOING 5 / TODO 22 / BLOCKED 4」不符。

---

## 8. 打回项

按严重度排序（**BLOCKER** = 必须修正后才能判 PASS；**MAJOR** = 应在本批修正；**MINOR** = 建议修正）。

| # | 级别 | 问题 | 证据 | 修正要求 |
| --- | --- | --- | --- | --- |
| B-1 | **BLOCKER** | `billing_invoices` 的 `amount_cents` 定义为「目录价」，与旧库 `amount`（应付价）相反，MIGRATION-MAP 未给 gross-up 规则。按现有规则迁移必然违反 `ck_invoice_amounts` 或重复扣减折扣 | `SCHEMA-DESIGN.md:317-343`；`CheckoutService.php:282-284`；`InvoiceService.php:141`；`Money.php:59-62`；`MIGRATION-MAP.md:69` | 在 `MIGRATION-MAP.md` 增加显式变换：`payable_cents = 旧 amount`，`amount_cents = 旧 amount + 旧 discount + 旧 member_discount_amount`，并加校验「`SUM(payable_cents)` 旧 vs 新一致」 |
| B-2 | **BLOCKER** | 负数红字账单（`refund` 类型、`amount/paid_amount` 取负、`origin_invoice_id` 关联原单）新 schema 无列、CHECK 拒绝 | `AdminManualEntryV2Service.php:253`；`SCHEMA-DESIGN.md:307-343`；`MIGRATION-MAP.md:69` | 新 schema 增 `origin_invoice_id` 与负数语义（或拆红字表）；CHECK 支持红字；MIGRATION-MAP 补该列映射 |
| B-3 | **BLOCKER** | 负余额/负校准批次被新 CHECK 拒绝，ETL 无处置规则（`available_cents >= 0`、`remaining BETWEEN 0 AND amount_cents`） | `docs/DATABASE.md:1120,1213`；`SCHEMA-DESIGN.md:73,151`；`FinanceAccountService.php:45,197` | 明确存量负值处置（迁零+calibration 行 / 放宽 CHECK / 单独表），并写入 MIGRATION-MAP 必守规则与校验 |
| B-4 | **BLOCKER** | `requires_refund` 列放进 `billing_orders`，但 API 在 `/admin/invoices` 筛选、字段在 `AdminInvoice`；旧库该列在 `invoices`。运营闭环 `C-BIL-031b` 在新 schema 无索引支撑 | `SCHEMA-DESIGN.md:287,296,302,495`；`openapi.yaml:3846,9484`；`docs/DATABASE.md` invoices 字段 25 | 列与索引移到 `billing_invoices`（或两表都建并说明派生），同步 `SCHEMA-DESIGN` §5 索引示例的路径 |
| B-5 | **BLOCKER** | `API-DESIGN.md:526` 虚报「未覆盖：无」；开放 API `/api/v1/open/*` 整段缺失（`C-IDN-016~020`，旧 37 路由），管理员登录/MFA（`C-IDN-006/007`）等至少 7 条能力无端点，`QUEUE.md:44` 仍判 PASS | `API-DESIGN.md:190,526,534`；`openapi.yaml` 无 `/open`；`v2-admin.php:53,56,67-69`；`CAPABILITY-MATRIX.md:240-244` | 补齐开放 API 段与缺失能力端点，或在 §3 逐条列出「暂缓 + 理由 + 承接任务」并把 `P1-API-DESIGN` 降为 DOING；删除「未覆盖：无」 |
| B-6 | **BLOCKER** | ADR-006 要求「核销」等资金类写操作强制幂等键，`ack-pending-operations/{id}/resolve`、`referral-withdrawals/{id}/payment-confirmations|approve|reject`、`stuck-payments/{id}/replay` 均无 `Idempotency-Key` | `DECISIONS.md` ADR-006；`openapi.yaml:502,7147,7185,4003` | 给上述端点加 `IdempotencyKeyRequired` |
| M-1 | **MAJOR** | ETL 拓扑序写错：`products → product_groups` 反了（products FK 指向 third_product_groups）；`services` 缺失且与 invoices/orders 成环未说明 | `MIGRATION-MAP.md:276-278`；`docs/DATABASE.md:1930,2651,3022,3903` | 改为 `product_groups(1→2→3) → products → releases`；补 services 环的两阶段插入策略 |
| M-2 | **MAJOR** | `SCHEMA-DESIGN.md:550` 声称 append-only 有 REVOKE + 触发器，实际迁移 0 命中；`ck_balance_nonneg`、`ck_ack_pending_has_trace` 设计有、迁移无 | `SCHEMA-DESIGN.md:112,204,550`；`000001_init_finance.up.sql` grep 结果 | 迁移补 REVOKE/触发器与两条 CHECK，或把自检改为「设计已定、迁移待补」 |
| M-3 | **MAJOR** | 多处 P0 风险编号错引 + 引用不存在的 R-31（P0 最终为 R-01~R-30） | `MIGRATION-MAP.md:48,68,74,319`；`SCHEMA-DESIGN.md:28,302`；`ARCHIVE-STRATEGY.md:200`；`review-P0-14.md:37` | 逐一改正：R-13→R-14、R-11/R-25→R-12、R-22→（字符集无对应风险，删引用）、R-31→R-30 |
| M-4 | **MAJOR** | MIGRATION-MAP §0 处置计数与逐行实测严重不符（REDESIGN 18 vs 4、ARCHIVE 6 vs 11、DROP 10 vs 7）；`finance_ledger_account_type_normalizations` 同时标 ARCHIVE 与丢弃 | `MIGRATION-MAP.md:22-25,260` | 用脚本重算并统一处置语义 |
| M-5 | **MAJOR** | 软删未逐表裁决（只写「必须裁决」，把结论推给 P5） | `MIGRATION-MAP.md:289`；`QUEUE.md:30` | 对 `users/products/coupons/content_articles` 四表逐表写出迁/弃结论 |
| M-6 | **MAJOR** | 201 只有 1/50 带 `Location`，与 `API-DESIGN.md:103` 自定规则冲突 | `openapi.yaml:368` vs 其余 49 处 | 统一：要么全部补 `Location`，要么改规则为「仅创建顶层资源时附」 |
| m-1 | MINOR | 路径/操作计数 268/331 vs 实测 269/332 | `QUEUE.md:44` | 更新台账 |
| m-2 | MINOR | ARCHIVE-STRATEGY §2.6 设计的 `sample`/`restore-requests` 端点未进 OpenAPI | `ARCHIVE-STRATEGY.md:172-177`；`openapi.yaml:7678,7706` | 补端点或删设计 |
| m-3 | MINOR | `SCHEMA-DESIGN.md:551` 引用「§4.1 说明」但 §4.1 无 fail-fast 逐列说明 | `SCHEMA-DESIGN.md:408-440,551` | 补写或改引用到原则 6 |
| m-4 | MINOR | QUEUE 统计行（PASS 2/DOING 4/TODO 21/BLOCKED 8=35）与实测（5/5/22/4=36）不符；P0 行状态未随第 8 轮 PASS 更新 | `QUEUE.md:21-24,77-79` | 更新 |

---

## 9. 结论

**verdict: FAIL**

**已达成（有回执）**

1. `oapi-codegen v2.8.2` 生成 **EXIT 0**，25109 行 Go、366 类型、898 函数——P1 完成条件第一条**硬达成**。
2. `MIGRATION-MAP.md` 覆盖 **112/112** 张表（111 + `sms_signature_blacklists`），无漏表。
3. 金额字段全 `_cents` + `integer`，全文件 0 个 `type: number`；schema/迁移 0 个 `DECIMAL/float`。
4. 错误模型统一 RFC 9457 + `DOMAIN_REASON` 正则；331 个 operation 的非 2xx 响应 100% problem+json。
5. 分页 56/56 为 `data+meta+links`。
6. `billing_invoices` 恒等式 CHECK、`billing_payments` 网关黑名单、`referral_accounts` 独立表、`password_algo` legacy md5、append-only 设计、加密 fail-fast 原则、7 条对账差异带出、丢弃清单用户影响——均在位。
7. 归档策略继承两阶段语义，保留期矩阵覆盖 R-19 五表，月度恢复演练对上门禁第 9 条。

**判 FAIL 的理由（对应判 FAIL 标准）**

- **金额/恒等式正确性**：`billing_invoices.amount_cents` 的「目录价」定义与旧库「应付价」相反，而 ETL 没有 gross-up 规则（B-1）；负数红字账单无法落地（B-2）；负余额/负校准批次被新 CHECK 拒绝且无处置（B-3）。这三条都会让 P5 的全量迁移在校验或写入阶段失败，或产生资金口径错误。
- **把未完成写成完成**：`API-DESIGN.md:526` 断言 246 条能力全部有端点，实测至少 7 条（含 4 条 ★★）无端点，且开放 API `/api/v1/open/*` 整段缺失；`QUEUE.md:44` 据此判 PASS。`SCHEMA-DESIGN.md:550` 的 append-only ✅ 与产出迁移不符。
- **契约自相矛盾**：`requires_refund` 列在 orders、筛选在 invoices（B-4）；ADR-006 点名「核销」必须幂等键，核销端点却没有（B-6）。

**不构成 FAIL 的项（明确记录，避免下一轮误判）**

- 「只产出 finance 域迁移」是**诚实的分批**，`QUEUE.md:45-46` 有 `P1-SCHEMA-REST`，不是掩盖；P1 完成条件原文也不要求全部迁移文件。
- `experience_templates` 被判「迁移而非半死表」有代码依据（`ProductRegistryController` 在用），与 R-19 的五表口径不冲突。
- 开放 API 的 HMAC 规范串与 9 步判定顺序在 `API-DESIGN.md:210-228` 写得准确（签名先于 nonce、统一错误码），只是缺端点与章节本体。
