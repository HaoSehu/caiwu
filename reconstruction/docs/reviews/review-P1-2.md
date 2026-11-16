---
reviewer: 冷启动审查会话（P1 第二道：红队）
date: 2026-11-16
batch: P1
verdict: FAIL
---

# P1 红队审查（第二道）

> **基线说明（必读）**：审查期间第一道审查（`review-P1-1.md`）的 6 项修复于 **07:55** 落盘（`SCHEMA-DESIGN` / `MIGRATION-MAP` / `API-DESIGN` / `openapi.yaml` 全部被改写，OpenAPI 由 269 路径/332 操作 → **303 路径 / 372 操作**）。本报告**以 07:55 之后的版本为准**重新核对，初版（07:20~07:30）发现的问题若已被 B-1~B-6 覆盖，只标注「已被第一道覆盖」，不重复计入。
>
> **本次核查完成度（如实）**：
> - **已完成**：112 表覆盖的机械比对（脚本 diff）、MIGRATION-MAP 处置计数、金额转换伪代码、R-23 十类加密点的逐点映射、双台账去重（读了 `RebuildFinanceLedgerCommand.php` 的插入逻辑）、软删逐表清单、finance 域迁移 SQL（全文）、billing 三表 CHECK 与 gross-up 语义（读了 `Money::catalogAmountOf`、`CheckoutService`、`AdminManualEntryV2Service`、`FinanceDocumentService`）、OpenAPI 的 security 全枚举 / 悬空 `$ref` / 重复 operationId / 幂等键覆盖 / Money 与负数语义、归档保留期与端点存在性、P0 R-01~R-30 在 P1 的逐条去向。
> - **未完成**：未实跑 `oapi-codegen`（第一道声称生成成功，本次未复验）；未逐个域审阅迁移文件（当前只有 finance 域）；未逐条核对 372 个操作的全部响应码（抽样）；未验证 450 个 NOT NULL 列的实测计数；未做 175 个 schema 与旧表列的全量 diff（只对 invoices/payments/orders/ledger/users 做了列级 diff）。

---

## 1. 数据迁移

### 1.1 112 表覆盖：**属实**
用脚本从 `docs/DATABASE.md` 抽 `BASE TABLE` 表名（111 张），与 `MIGRATION-MAP.md` 各表格的首列做**集合差**：

```
db tables 111 / mm tables 114
MISSING in MIGRATION-MAP: []
EXTRA: sms_signature_blacklists（live 独有，符合声明）+ 两个误命中（'alipay'/'balance' 来自分流规则表）
```

**无遗漏、无拼错。** 处置计数也自洽：MIGRATE 89 + MIGRATE+标记 1 + REDESIGN 4 + ARCHIVE 11 + DROP-WITH-LOG 4 + DROP 3 = 112。

**但**：`finance_ledger_account_type_normalizations` 在 §1 被判 **ARCHIVE** 并计入 §0 的 ARCHIVE=11，同时在 §12「丢弃清单」里再次出现并被计入「合计丢弃 7 张表」。同一张表被算进两个互斥类别，§0 与 §12 的口径互相打架（数字本身没崩，因为 §12 是另一套分类，但读者无法判断它到底「归档」还是「丢弃」）。LOW。

### 1.2 金额转换：**规则可执行，但缺驱动层前提（新问题）**
`MIGRATION-MAP §1` 的伪代码覆盖了正负（含 `"-12.30" → -1230`），符合第一道 B-1 的负值要求。**缺口**：

1. **未规定取数方式**。Go 的 `database/sql` 若用 `Scan(&float64)` 或 `sqlx` 默认映射，`DECIMAL(12,2)` 已在驱动层变成 `float64`，文档再怎么写「禁 float 中转」也没用了。必须明写「DECIMAL 列一律 `Scan(&string)`（或 `rawBytes`），禁止任何 `float32/float64` 中间变量」，并给出 Go 侧可编译的 `parseDecimalToCents(string) (int64, error)`。当前只有类似 PHP 的伪代码。
2. **未覆盖的语法形态**：`"12.5"`（一位小数）、`"12"`（无小数点）、`"+12.30"`、`"-0.00"`、空串/NULL、MySQL 返回的前导空格。`decimal(12,2)` 理论上总是两位，但 `SUM()`、`CAST`、以及 `provision_data` 里的字符串金额不受此保证。
3. **校验和本身可能失真**：§13.3「`SUM(amount_cents)` 旧（从 DECIMAL 重算）vs 新」如果「重算」发生在应用层且经过 float，校验和会跟被校验对象一起错。应在 SQL 侧用 `SUM(CAST(... AS DECIMAL(18,2)))` 出旧值，再与 `SUM(amount_cents)` 比较。

### 1.3 加密列「非回退值」判定：**只有方向，没有可执行判据（新问题）**
`MIGRATION-MAP §13.3` 写「逐列尝试解密，结果非空串/非密文/非 `[]`」，`R-23` 写「解密 → 判断是否为原密文/空值 → 与原明文语义比对」。问题是：

- **「非密文」不可机械判定**。Laravel `Crypt` 的输出是无前缀的 base64(JSON{iv,value,mac})，一个**合法明文**（尤其手机号、主机名）也可能恰好通过 base64 形状检查；反之，`LegacyEncrypted` 的失败姿态是**原样返回密文**，而它的密文与新解出的明文在类型上无法区分。文档没有给出判定函数。
- **`ServiceTransformService` 的静默降级返回的是对象（`$directConnection`），不是空值**，`[]`/空串/`null` 三选一的判据完全抓不到它。

**建议**（P5 可直接落地）：对每个加密列，ETL 先**只解密不重加密**算出 `base64_shape_ratio`，再对抽样值做业务正则（证件号 `^\d{17}[\dXx]$`、手机号 `^1\d{10}$`、主机名 `^[a-z0-9.-]+$`）；判定「疑似回退」= 解密失败 **或** 解密成功但值匹配 base64 形状 **且** 不匹配任何业务正则。文档必须把这个判据写死，否则 P5 只能靠人眼。

### 1.4 双台账去重：**规则缺失（新问题，可执行但文档没写）**
`MIGRATION-MAP §1` 只写「先做行级比对，确认 708 行中哪些是 `finance_ledger_entries` 的子集」。**没有去重键**。我读了 `RebuildFinanceLedgerCommand::copyLedger()`（`backend/app/Console/Commands/RebuildFinanceLedgerCommand.php:265-307`），实际可执行的规则是现成的：

- 由旧表重建来的行：`new.id = account_transactions.id`、`new.entry_no = 'LG' || account_transactions.id`；
- 原生行：`entry_no` 为 `FL...`；
- 旧命令自己的对账断言是 `finance_ledger_entries WHERE entry_no LIKE 'LG%' 的行数 == account_transactions 行数`（`:532`）。

因此去重键应为 **`(id, entry_no='LG'+id)`**，而不是「按金额/时间猜子集」。文档应把这条写明，并要求 P5 先跑 `SELECT COUNT(*) FROM finance_ledger_entries WHERE entry_no LIKE 'LG%'` 与 708 对齐。当前写法会让 P5 自造一个去重算法，重复计数风险真实存在。

### 1.5 `finance_ledger_entries.account_id` 的 NOT NULL 是硬矛盾（**新 BLOCKER，见 §6**）
- 旧表：`account_id bigint unsigned **可空**`，注释「finance_accounts.id；**返利等非现金子账户为空**」（`docs/DATABASE.md` §2.24 字段 3）。
- 旧代码：`$accountId = $accountType === 'cash' ? (...) : **null**`，且注释警告「历史行此前被回填成现金账户 id，按 account_id 聚合会把返利流水混入现金视图」（`RebuildFinanceLedgerCommand.php:280-286`）。
- 新 schema 与迁移：`account_id BIGINT UNSIGNED **NOT NULL**` + `FOREIGN KEY ... REFERENCES finance_accounts(id)`（`SCHEMA-DESIGN.md:87`、`000001_init.finance.up.sql:28,52`）。
- 实际存量：`finance_ledger_entries` 中 `referral 6 / referral_available 3 / referral_frozen 3`（`DOMAIN-MODEL.md:113`）≈ **12 行**必须 `account_id = NULL`。

**结论**：这 12 行要么 ETL 直接失败，要么被迫挂到现金账户上——后者正是旧代码注释里明令禁止的「返利混入现金视图」缺陷。P1 没有任何文字处理这个矛盾。

### 1.6 软删：**已覆盖，口径正确**
`MIGRATION-MAP §15` 给出逐表清单（`users` / `products` / `coupons` / `content_articles` 迁并保留，交易四表无软删），与 `docs/DATABASE.md:812,976,3006,5117` 实测的 `deleted_at` 分布**完全一致**，且与 `2026_10_25` 移除交易表软删的迁移吻合。此项通过。

---

## 2. 财务不变量

### 2.1 `billing_invoices` CHECK 能表达恒等式：**能，且 gross-up 已正确**
约束形式合法（无子查询），`payable = amount - discount - member_discount` 可表达。**B-1 修复正确**：我复核了 `backend/app/Support/Money.php:59` 的 `catalogAmountOf() = amount + discount + member_discount_amount`，与 `000001_init_finance.up.sql:224-238` 的 gross-up 公式逐项一致；`CheckoutService.php:280-285` 也证实旧 `amount` 落库的是折后应付价。**B-2 修复正确**：`FinanceDocumentService.php:154-160` 与 `AdminManualEntryV2Service.php:348` 均以 `Money::format(-$amount)` 生成红字账单，新 `ck_invoice_amounts` 的 `type='refund' AND payable_cents <= 0` 分支足以容纳。

**遗留（MEDIUM）**：`paid_cents BETWEEN 0 AND payable_cents` 对非红字账单成立的前提是「旧库不存在 `paid_amount > amount`」。文档没有给出预检 SQL。建议 P5 dry-run 第一条就查：
`SELECT COUNT(*) FROM invoices WHERE paid_amount > amount AND type <> 'refund'` —— 必须为 0，否则 ETL 会在 CHECK 上炸。

### 2.2 `ck_payment_gateway`：**用黑名单，加网关不需要改迁移（这点是对的）**
它阻止 `balance/manual/free` 三个字面量，新增网关**不需要**碰 CHECK——这比白名单好。

**但「DB 强制支付边界」的说法被高估（MEDIUM）**：`gateway_key VARCHAR(32) NOT NULL` 没有任何白名单或枚举，所以 `balence`、`wechatx`、`alipay_f2f `（尾空格）、空串之外的一切拼写错误都会**静默进入 payments**。P0 的红线是「只有第三方资金流入进 payments」，而这条 CHECK 只能拦住**拼写完全正确**的三条非第三方值。旧系统至少还有 `PaymentBoundaryAuditService` 的事后审计；新系统把审计前移成 CHECK 后，反而失去了「未知值 = 可疑」的信号。

**并且 ETL 的第三方清单与旧代码不一致（新 HIGH）**：
- `MIGRATION-MAP §2` 的分流表写 `alipay / yipay / wechat / stripe / alipay_f2f` → 迁入 payments。
- 旧代码 `PaymentGatewayCode::THIRD_PARTY_GATEWAYS = [alipay, yipay, wechat, stripe]`（`backend/app/Constants/PaymentGatewayCode.php:33-38`），**`alipay_f2f` 不在其中**——它是**插件 key**，经 `normalize()` 折叠成 `alipay`（同文件 `:85-91`）。
- 因此 live 库中 `gateway_key='alipay_f2f'` 的行会被旧审计命令计入「非第三方 66 条」基线。

文档一边把 `alipay_f2f` 列为第三方，一边要求 P5「复核 66 条基线」——**两条要求互相抵消**：按文档迁，基线必然变；按基线迁，`alipay_f2f` 行被落下。必须二选一并写清：建议 **先 `normalize()` 再判定**（即 `alipay_f2f → alipay` 后属于第三方），并把基线更新为新的期望值，而不是沿用 66。

### 2.3 append-only：**应用账号/迁移账号未区分，且迁移文件用了 golang-migrate 不认的语法（新 HIGH）**
`SCHEMA-DESIGN §2.2` 写「REVOKE 业务账号的 UPDATE/DELETE」，`000001_init_finance.up.sql:197-220` 实际落地为**触发器**（REVOKE 被注释掉）。三点问题：

1. **未回答「迁移账号与业务账号是否同一个」**。若同一个，触发器会让任何数据订正（包括 P0 R-03 的 7 条对账差异、calibration 行补写）全部失败；若不同，则文档必须给出账号拆分与授权清单。现在两者都没写。
2. **`DELIMITER $$` 不是 SQL，是 mysql CLI 的客户端指令**。`golang-migrate` 把迁移文件内容直接交给驱动；MySQL 服务端会以语法错误拒绝 `DELIMITER`。即**这套触发器在声明选用的迁移工具里跑不起来**。QUEUE 声称「8/8 执行成功」，那只可能是在 CLI 下验证的——与 `golang-migrate` 目标不符。建议改用单语句触发器（`CREATE TRIGGER ... FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='...'` 不需要 `BEGIN...END`，可省掉 DELIMITER），或干脆只保留 REVOKE 并把账号拆分写进运维手册。
3. `REVOKE ... ON finance_consumption_audit` 引用了**不存在的表**（§2 中该表名为 `finance_consumptions`）。

### 2.4 `balance_after_cents >= 0 OR account_type <> 'cash'`：**是后门，且迁移文件里这个 CHECK 已消失（MEDIUM）**
- `account_type` 是 `VARCHAR(32)` 自由字符串，不是枚举。任何写入方只要把类型写成 `cash `(尾空格)、`cash_legacy`、`referral_x`，就完全绕过余额非负检查。约束对 `cash` 之外的一切**恒真**，等于没有约束。
- 更严重的是**文档与产物不一致**：`SCHEMA-DESIGN.md:112` 有这个 CHECK，而实际执行的 `000001_init_finance.up.sql:25-55` **没有任何 balance 约束**。P1 自述「迁移文件是格式与质量基线」，那么基线里就没有这条不变量。

---

## 3. API 设计

### 3.1 权限：**`security: []` 全部合法（通过）**
脚本枚举全部 372 个操作：`security: []` 共 **34** 个，逐条核对后**全部**属于 healthz/readyz/metrics、`/site/*`、`/client/auth/{login,register,codes,refresh,password/reset,captcha}`、两个 webhook、`/admin/auth/login-as/exchange`。**没有管理员端点漏标安全要求。** 新加的 23 条 `/api/v1/open/*` 全部挂 `hmacAuth`（`components.securitySchemes` 中定义正确）。此项通过，是本次 P1 做得最扎实的一部分。

### 3.2 越权 / 可枚举：**client 段无 `{user_id}`，通过**
全部 `/client/*` 路径的路径参数只有 `{id}`、`{payment_id}`、`{ticket}`、`{rule_id}`，**不存在** `/client/users/{id}` 这类可枚举他人资源的路径。`/client/services/{id}`、`/client/tickets/{id}`、`/client/orders/{id}` 都声明了 403+404。

**但有一处与自身规范冲突（MEDIUM）**：`API-DESIGN §1.7` 明写「client 资源归属校验（越权返回 403，**不得返回 404 以掩盖**）」，而 `/client/invoices/{id}`、`/client/invoices/{id}/payments/{payment_id}`、`/client/payments/{id}` 只声明 `200/404`，**没有 403**。同一份文档里三条相邻端点两套口径，P3 会择优（大概率照抄 404）实现。

### 3.3 混合支付幂等键语义：**未定义（新 HIGH）**
`POST /client/invoices/{id}/payments` 同时承载 `channel=balance`、`channel=<gateway>`、`channel=<gateway>+mix{balance_cents,gateway}` 三种形态，服务端唯一键是 `(scope, actor_type, actor_id, request_key)`。

**文档从未回答**：「同一账单先余额付一半、再网关付一半」的两次请求**必须使用两个不同的键**。如果客户端复用同一个键（例如把它理解成「本次账单支付的幂等键」），第二次会被判定为「同键异 payload → 409 `FIN_IDEMPOTENCY_CONFLICT`」，用户看到的是「支付冲突」而不是第二笔支付。这个语义必须在 `API-DESIGN §1.5` 写死：

> 幂等键的粒度 = **一次支付意图**（一次 `POST payments`），不是「一张账单」。混合支付分两步 = 两个键。`scope` 中含 `invoice_id` 还不足以区分，建议 `scope = invoice_pay:{invoice_id}:{attempt_no}` 或直接要求客户端每次新键。

### 3.4 `Idempotency-Key` 客户端落地：「不传会怎样」有，「重试怎么复用」没有（新 HIGH）
- 「不传」：ADR-006 + `API-DESIGN §1.5` 明确 `422 PLT_IDEMPOTENCY_KEY_INVALID`，契约里 `IdempotencyKeyRequired` 是 `required: true`。**清楚。**
- 「重试时如何复用同一个键」：**三处文档都没有**。而这恰恰是幂等键存在的唯一理由。如果 App/三个 SPA 在每次 `fetch` 重试时重新 `crypto.randomUUID()`，网络抖动就会造成**重复扣款**，且服务端完全无法察觉（两个合法键、两次合法请求）。必须在 `API-DESIGN` 增补：「键随请求体一同持久化（内存 + 本地存储），直到收到**终态**响应（200/201/4xx）才丢弃；超时/5xx/网络错误重试必须复用原键。」

### 3.5 契约本身的技术缺陷（新 MEDIUM）
1. **`nullable: true` 出现在 OpenAPI 3.1 文件里共 8 处**（如 `CreatePaymentRequest.mix`、`ClientProfile.member_level`、`GatewayPayload`）。`nullable` 是 **3.0 关键字**，3.1 已移除；ADR-005 选 3.1 的理由正是要用 `type: ['x','null']`。oapi-codegen 大概率忽略 `nullable`，于是 `mix` 会被生成为**非指针结构体**——而它恰恰是混合支付的可选分支。应统一改为 `type: ['object','null']`。
2. **`Money` 定义了 `minimum: 0`，却用于 `LedgerEntry.balance_after_cents`**。B-3 刚刚确认「允许负余额 / 校准批次可为负」，契约却仍宣称余额永不为负——**第一道的 B-3 修复没有传导到 OpenAPI**。负余额用户的流水页会在 schema 校验下不可表达（或前端按 `>=0` 断言渲染出错）。需要拆出 `MoneySigned`（`type: integer`，无 minimum）用于 `balance_after_cents`、`change_cents`、红字账单金额。
3. **归档端点与归档文档不一致（见 §4.3）**。

---

## 4. 归档策略

### 4.1 财务/交易表「永久在线」但无分区/冷热方案（新 HIGH）
`ARCHIVE-STRATEGY §2.1` 把 6 张交易表 + 5 张财务表 + 2 张账户表全部定为**永久在线、永不 purge**。全仓 `grep -i partition` = **0 命中**，也没有任何「按月分区 / 归档到只读库 / 物化汇总」的设计。

按当前增速（`invoices` 3,150、`finance_ledger_entries` 733，业务刚起量）5 年内不会爆，但**审计扫描（`finance-ledger-audit`）、对账、`GET /admin/finance/ledger-entries` 的分页**都会随行数线性劣化。文档应至少给出：① `finance_ledger_entries` / `platform_audit_logs` 按 `created_at` 的 RANGE 分区方案（MySQL 8.0 支持，且不影响「永久在线」语义）；② 或明确写出「容量达到 N 行时启动只读副本分流」的触发条件与责任人。当前状态是「识别了增长，但没给处置」。

### 4.2 `activity_logs` / `schedule_task_runs` 归档后如何在线查（新 HIGH）
`§2.6` 明确「不提供在线全文检索归档——成本过高。抽样 + 恢复足够」。但任务书要求「运营要查 2 年前的操作记录」，而设计只给了：

- `GET /admin/log-archives/{batch}/sample?limit=100`（**前 100 行**，不是检索）；
- `POST .../restore-requests`（恢复到**临时库**，需要 DBA 参与）。

也就是说运营查 2 年前一条记录 = 找到批次 → 请求恢复 → 等 DBA → 在临时库查。**这不是产品能力，是运维流程**。建议至少给一个「按 `actor_id`/`target`/时间范围在冷存储上做 NDJSON 流式 grep」的异步导出能力，或明确写「2 年以上查询 SLA = 人工工单」，并让业务方签字。

### 4.3 归档文档承诺的端点，契约里没有（新 HIGH）
`ARCHIVE-STRATEGY §2.6` 承诺三个端点，`openapi.yaml` 实际只有前两个中的列表：

| 文档承诺 | 契约实际 |
| --- | --- |
| `GET /admin/log-archives` | ✅ 存在 |
| `GET /admin/log-archives/{batch}/sample` | ❌ **不存在** |
| `POST /admin/log-archives/{batch}/restore-requests` | ❌ **不存在**（只有 `.../{batch}/restore-check`，语义是「只读校验」不是「恢复」） |

P3 按契约实现，就会做出一个「只能看批次列表、不能看内容、不能恢复」的归档页——恰好是文档自己批评旧系统的那个缺陷（§1「无跨归档物查询」）。

### 4.4 每月 restore-check 失败后的补救（新 HIGH）
`§2.3 ④` + 约束 6：「恢复演练失败即视为归档不可用，必须告警并**停止后续 purge**」。这解决了「继续删」的问题，但**没有解决「已经删掉的那批怎么救」**：

- 归档物是已 purge 数据的**唯一副本**；
- §2.2 的 S3 布局与 §2.3 流程**没有要求多副本、跨区复制、或对象锁（Object Lock/WORM）**；
- `cleanup` 会在 `file-retain-days` 后删除归档物本身。

因此「某次 restore-check 失败」时，如果失败原因是对象损坏/被误删，**没有任何退路**。建议补：① 归档物写入后立即跨区复制（或至少双后端）；② 开启 S3 Object Lock（合规模式）覆盖 `file-retain-days`；③ `cleanup` 前置条件是「该批次最近一次 restore-check 通过」。

---

## 5. P0 30 项风险在 P1 的处置核对

> 说明：P0 登记表为 **R-01~R-30**（`DOMAIN-MODEL.md §6`）。P1 文档中出现的 **`R-31` 是悬空引用**（见 §6）。

| # | 风险 | P1 处置 | 状态 |
| --- | --- | --- | --- |
| R-01 | 骨架缺失 | ADR-002，P2 | N/A（P2） |
| R-02 | console-v5 缺失 | ADR-001，三端 | N/A（P1 外） |
| R-03 | 7 条对账差异 | MIGRATION-MAP §1 逐条列明 + `/admin/finance/reconciliation-diffs` 查询/处理端点 | **已覆盖** |
| R-04 | `cash_balance` 热备双写取哪个为准 | **P1 四个文档全文 `grep cash_balance` = 0 命中**（仅 DOMAIN-MODEL 提及） | **未处置 → HIGH** |
| R-05 | 短信状态机最复杂 | 16 表全量迁移（结构层面）；「状态机 golden case」无 P1 产物、QUEUE 无对应任务 | **部分** |
| R-06 | 插件能力声明格式不一 | `integration_plugins` 标 REDESIGN，但「旧能力→新接口→验收用例」对照表未产出 | **部分** |
| R-07 | 无统一事件目录（P1 须定稿） | **P1 无事件目录**；DOMAIN-MODEL §4 仍写「未确认，P1 必须定稿」 | **未处置 → HIGH** |
| R-08 | 调度槽位去重 | `schedule_ticks` 迁移并保留历史序号；15 分钟去重的表结构/唯一键未给 | **部分** |
| R-09 | VNC relay 常驻 | P2 | N/A |
| R-10 | 进程守护 | P2 | N/A |
| R-11 | 迁移工具绕过唯一写口 | 独立 `caiwu-etl` 二进制（ARCHIVE §2.4）；独立于业务 handler | **已覆盖** |
| R-12 | 旧 `refunds` 3 行 manual_mark | `funds_moved=0` + `data_origin` 只读保留（但**风险编号引错**，写成 R-11/R-25） | **已覆盖**（引用错） |
| R-13 | 缺恢复演练能力 | `/admin/database/backups/{id}/verify`、`/restore-drill` + `log-archives/{batch}/restore-check` | **已覆盖** |
| R-14 | 双台账（708 vs 733） | 「先做行级比对」；**去重键未给**（见 §1.4） | **部分 → HIGH** |
| R-15 | 热备漂移、重建绕过内核 | **P1 未要求迁移前跑 `finance:hot-standby-drift`**；§13.2 九条规则无此项 | **未处置 → BLOCKER** |
| R-16 | 按一级菜单 code 分组 | `catalog_product_groups` 单表 + `level` + `code` | **已覆盖** |
| R-17 | console 独立站点 | ADR-001 显式记录代价；QUEUE P4 待确认 | 已记录（P4） |
| R-18 | Cookie 共享/XSS 可读 | API-DESIGN 仅给 JWT + Redis，**refresh token 存放与跨站方案未设计**；QUEUE P1-SSO/P1-SESSION-REVOKE 均 TODO | **未处置 → HIGH** |
| R-19 | 5 张半死表 | `schedule_run_logs`/`message_logs`/`message_recipients`/`gateway_logs` → ARCHIVE；`experience_templates` → MIGRATE | **已覆盖** |
| R-20 | 软删语义 | MIGRATION-MAP §15 逐表裁决（与实测分布一致） | **已覆盖** |
| R-21 | 外键插入拓扑序 + 450 NOT NULL | §13.1 九级拓扑，**并处理了 `services ↔ orders` 环（两阶段）** | **已覆盖**（本次修得对） |
| R-22 | 调度时点漂移 | P1 未涉及；且 `SCHEMA-DESIGN:28` 把字符集问题误标为「R-22」 | 未处置（P2）/ **引用错** |
| R-23 | 加密列 10 类 / 7 处静默退化 | 9 类有映射；**`services.provision_data.connection_secret`（⑨）在 MIGRATION-MAP 的 `services` 行完全未提**，新 schema 也无承载该 JSON 的列 | **部分 → HIGH** |
| R-24 | 关键任务失败无告警 | P1 文档无；QUEUE P1-ALERTING TODO | **未处置 → MEDIUM** |
| R-25 | `requires_refund` 无法枚举 | `/admin/invoices?requires_refund=` + 一键退款端点 | **已覆盖** |
| R-26 | 退款不回收权益 | `CreateRefundRequest.revoke_entitlements`（默认 true）+ `no_revoke_justification` + 409「权益回收失败」 | **已覆盖**（做得好） |
| R-27 | 切流/在途一致性 | P7；API 提到 notify_url 逐笔生成（未设计规则） | 已登记（P7） |
| R-28 | 口令 legacy md5 | `password_algo` + 惰性 rehash | **已覆盖** |
| R-29 | 短信通道维护缺失 | `/admin/sms/channels`、`channel-routes`、`resolve-preview` | **已覆盖** |
| R-30 | `requires_refund` 生命周期/无清除点 | 列已加、筛选/退款已通；**「退款成功后清除标记」的状态机与清除点未在 P1 任一处设计**；QUEUE P1-REQUIRES-REFUND-LIFECYCLE TODO | **部分 → HIGH** |

**结论**：30 项中 **已覆盖 12 项**、**部分 6 项**、**未处置 6 项（R-04/R-07/R-15/R-18/R-22/R-24）**、N/A 6 项。P1 自检表写的「R-11/13/19/20/21/23/25/28/31 均有对应处置」既**漏了大多数风险**，又**引用了不存在的 R-31**。

---

## 6. 发现（按严重度）

### BLOCKER（新，未被第一道 B-1~B-6 覆盖）

**BL-1 `finance_ledger_entries.account_id NOT NULL` 与旧数据契约直接矛盾，ETL 必炸或污染现金视图**
- 证据：旧列可空 + 注释「返利等非现金子账户为空」（`docs/DATABASE.md` §2.24 字段 3）；旧重建代码对非 cash 行**强制置 null** 并警告不得回填（`RebuildFinanceLedgerCommand.php:280-286`）；存量有 **12 行** referral 类（`DOMAIN-MODEL.md:113`）。
- 新：`account_id BIGINT UNSIGNED NOT NULL` + FK（`SCHEMA-DESIGN.md:87`、迁移 `:28,52`）。
- 后果：12 行无法迁；若强行挂现金账户，则「返利流水混入现金视图」，`Σ 台账 = Σ 账户余额` 门禁与用户端流水都会错。**P1 全文未提及此冲突**。
- 修法：`account_id` 改回 `NULL` 并删除该 FK（或改为仅对 `account_type='cash'` 的软约束 + 触发器校验），同时在 MIGRATION-MAP 写明「非 cash 行 account_id 置 NULL」。

**BL-2 R-15 的「迁移前必须先跑热备漂移核对」在 P1 缺失，§13.3 的财务恒等式门禁没有前置修复路径**
- 证据：P0 R-15 明确「ETL 取真源前必须先跑 `finance:hot-standby-drift` 确认无未解决漂移」；P1 的 `MIGRATION-MAP §13.2` 九条必守规则**没有这一条**，全文 `grep cash_balance` / `hot-standby` = 0。
- 后果：若 `finance_accounts` 历史上被重建直写绕过内核（P0 原文），ETL 会把漂移后的余额当权威搬过去；而 P1 自己规定的门禁「Σ 台账 = Σ 账户余额」会在迁移后立刻变红——**上线卡在门禁上，且无人知道该修哪边**。
- 修法：在 §13.2 增加规则 0「迁移前运行三方对账（账户余额 / 批次剩余 / 热备列），产出差异清单并由财务签字；差异以 calibration 行显式带入，禁止静默取其一」。

### HIGH（新）

1. **R-04 `cash_balance` 的真源裁决在 P1 完全缺失**。MIGRATION-MAP 的 `user_accounts` 行只处理 referral 四列，对 `cash_balance` 无任何处置（既不迁也不校验）。P0 说「以 `finance_accounts.available_amount` 为真源、`cash_balance` 仅作校验」——P1 必须把这条写成 ETL 断言。
2. **R-07 事件目录未定稿**。P0 要求 P1 定稿并双审，P1 四文档均无；`event_type` 只有「见枚举」占位注释。P3 的 Outbox 消费方（退款→回收权益、账单已付→履约）将无契约可依。
3. **R-23 ⑨ `services.provision_data.connection_secret` 无映射**。已实测该字段经 `Crypt::encryptString` 写入（`ProvisionService.php:350`），170 条服务的主机/账号/密码全在这里；`MIGRATION-MAP` 的 `services` 行只有「金额→分；status 枚举」，新 `provisioning_services` 也未定义承载列。丢了它 = 所有已开通服务在控制台看不到连接信息。
4. **`alipay_f2f` 第三方清单与旧代码冲突**（§2.2），且文档要求「复核 66 条基线」与该清单自相矛盾。
5. **混合支付幂等键语义未定义**（§3.3），复用键会把第二笔支付判成 409。
6. **幂等键「重试复用」未写进客户端契约**（§3.4），网络重试将双重扣款。
7. **归档的 sample / restore-requests 两个端点不在 OpenAPI 中**（§4.3）。
8. **已 purge 的归档物无冗余/无对象锁**，restore-check 失败无退路（§4.4）。
9. **append-only 触发器用了 `DELIMITER`，golang-migrate 无法执行**；REVOKE/触发器谁生效未定；迁移账号与业务账号未区分（§2.3）。
10. **R-30 `requires_refund` 生命周期未设计清除点**。P0 说「无 `= false` 写入点会永久阻断自动续费」；P1 只加了列和筛选，退款成功后是否清标记、谁清、状态机长什么样，均未出现。QUEUE 有任务但仍 TODO。
11. **R-18 跨站登录态/JWT 存放未设计**。API-DESIGN 只写「JWT + Redis 吊销」，refresh token 放哪（HttpOnly Cookie?）、官网↔用户中心如何共享，均无。P0 明说「这是消除 XSS 可读凭证的机会」，P1 未接住。

### MEDIUM（新）

12. **三处风险编号引错，正好落在 P5 最需要对齐的地方**：
    - `MIGRATION-MAP:53` 把双台账标为「P0 R-13」→ 应为 **R-14**（R-13 是备份演练）；
    - `MIGRATION-MAP:98` 把「分组按一级菜单 code」标为「P0 R-15」→ 应为 **R-16**（R-15 是热备漂移）；
    - `MIGRATION-MAP:79` 把 refunds manual_mark 标为「R-11/R-25」→ 应为 **R-12**；
    - `SCHEMA-DESIGN:28` 把字符集标为「R-22」→ R-22 是调度漂移；
    - `MIGRATION-MAP:371` 仍写「**R-31**」——P0 只到 R-30，该编号不存在。
13. **`Money` 的 `minimum: 0` 与负余额/校准批次冲突**（§3.5-2），B-3 修复未传导到契约。
14. **OpenAPI 3.1 文件中仍有 8 处 `nullable: true`**（§3.5-1），包括混合支付 `mix`。
15. **`ck_payment_gateway` 是黑名单**，未知/拼错网关可静默入库（§2.2）。
16. **`ck_balance_nonneg`（文档有、迁移无）且对非 cash 恒真**（§2.4）。
17. **`DELIMITER` 之外，迁移文件与 SCHEMA-DESIGN 已漂移**：迁移缺 `ck_balance_nonneg`、`finance_accounts` 少 `ck_available_nonneg`（这是 B-3 的有意修正，但文档 §2.1 SQL 块未同步删除该行，仍写 `CONSTRAINT ck_available_nonneg`）。P1 自称「迁移文件是基线」，两份真源必须一致。
18. **client 越权响应码自相矛盾**：规范要 403，契约三处只有 404（§3.2）。
19. **`paid_cents <= payable_cents` 的存量前提无预检 SQL**（§2.1）。
20. **`MIGRATION-MAP` 状态迁移写成 `0/1/2/4/5`**，但旧 `status=2`（PARTIAL_PAID）**从不落库**（`InvoiceStatus.php:13-18` 明写「派生展示，不落库」）。迁移映射表照抄了一个不存在的值，P5 会去找 2 并可能误造。
21. **R-24 关键任务告警**：P1 无，QUEUE TODO。

### LOW
22. ARCHIVE 端点 `restore-check` 语义是「只读校验」，而 `§2.3 ④` 的「演练」还包含 `restore --to-temp-db`；两者是否同一端点未说清。
23. `finance_ledger_account_type_normalizations` 同时计入 ARCHIVE 与「丢弃 7 张表」（§1.1）。
24. 归档保留期矩阵把 `admin_login_logs` 归「审计 ≥1 年」，但 MIGRATION-MAP 判其 **MIGRATE**（非 ARCHIVE）——即该表永不进入归档，与矩阵暗示的「13 个月后归档」不一致。

---

## 7. 打回项（P2 开工前必须闭环）

| # | 项 | 归属 | 判定依据 |
| --- | --- | --- | --- |
| 1 | `finance_ledger_entries.account_id` 改可空 + 去掉 FK + MIGRATION-MAP 写明非 cash 行置 NULL | P1-SCHEMA | BL-1 |
| 2 | §13.2 增加「迁移前热备漂移三方核对」规则与差异带入方式 | P1-ETL-DESIGN | BL-2 |
| 3 | `cash_balance` 的 ETL 处置（校验或丢弃）写入 MIGRATION-MAP | P1-ETL-DESIGN | R-04 |
| 4 | `provision_data.connection_secret` 的映射与目标列 | P1-ENCRYPTED-SECRETS | R-23 ⑨ |
| 5 | 事件目录定稿（至少覆盖 R-26 权益回收、履约触发） | P1（待建任务） | R-07 |
| 6 | 幂等键粒度 + 重试复用规则写入 API-DESIGN §1.5 | P1-API-DESIGN | §3.3/3.4 |
| 7 | `Money` 拆 `MoneySigned`；8 处 `nullable` 改 3.1 语法；client 403 补齐 | P1-API-DESIGN | §3.5 |
| 8 | 归档补 `sample` / `restore-requests` 端点；归档物冗余 + Object Lock + cleanup 前置条件 | P1-ARCHIVE | §4.3/4.4 |
| 9 | append-only 改为 golang-migrate 可执行形式，并写明账号拆分 | P1-SCHEMA | §2.3 |
| 10 | `requires_refund` 生命周期状态机 + 清除点 | P1-REQUIRES-REFUND-LIFECYCLE | R-30 |
| 11 | 修正 5 处风险编号（R-13→R-14、R-15→R-16、R-11/R-25→R-12、R-22 误标、删除 R-31） | P1 全部 | §6-12 |
| 12 | 第三方网关清单与 66 条基线二选一并写清（建议先 normalize） | P1-ETL-DESIGN | §2.2 |
| 13 | 契约与迁移文件互相对齐（`ck_available_nonneg` 等） | P1-SCHEMA | §6-17 |

---

## 8. 结论

**FAIL。**

P1 在**覆盖面**与**契约骨架**上质量明显提升：112 表零遗漏、外键拓扑序（含 `services ↔ orders` 环的两阶段处理）正确、OpenAPI 34 个公开端点全部合规、无悬空 `$ref`、无重复 `operationId`、退款回收权益（R-26）与支付边界建模（R-29）都落地到了契约。第一道的 B-1（gross-up 语义）、B-2（负数红字）、B-5（开放 API 段）经我独立复核**证据成立、修复正确**。

但仍存在 **2 个新 BLOCKER**，都会让 P5 在开工后直接卡住：

1. **`finance_ledger_entries.account_id NOT NULL`** 与旧库可空语义、旧重建代码的「非现金行必须为 NULL」规则正面冲突，12 行 referral 台账无法迁移，强行挂靠会污染现金视图——这是**丢钱级的账务归属错误**。
2. **R-15 的迁移前漂移核对在 P1 缺席**，导致 P1 自己定义的「Σ 台账 = Σ 账户余额」门禁没有前置修复路径，迁移一跑完门禁就是红的——**上不了线**。

此外 6 项 P0 风险（R-04/R-07/R-15/R-18/R-22/R-24）在 P1 **没有任何处置**，其中 R-04/R-07 会直接影响 P5/P3 的开工前提。按「P0 风险无处置即为打回」的判定，即使不谈两个 BLOCKER，这 6 项也足以退回。

**给编排者的最短路径**：先修 §7 的 1~2（BLOCKER），其余 11 项可在 P1 复审前并行补齐；R-05/R-06/R-08 的「部分覆盖」建议明确降级为 P2 任务并写进 QUEUE，而不是留在 P1 自检表里冒充「已覆盖」。
