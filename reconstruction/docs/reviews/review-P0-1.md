---
reviewer: 冷启动审查会话（第一道：设计与正确性）
date: 2026-11-16
verdict: FAIL
---

## 1. 方法与命令

只读审查，未修改任何被审文件。审查期间文档仍在被并发改写，故先锁定快照：

```
md5(CAPABILITY-MATRIX.md) 首次 bb7116a8… → 终稿 80d9a040…   (审查中变更)
md5(DOMAIN-MODEL.md)      首次 55efaf05… → 终稿 60ba393f…   (审查中变更)
md5(ASSUMPTIONS/QUEUE/DECISIONS/LEDGER/RUNLOG) 稳定
```

主要命令：

- 证据抽查：`sed -n 'a,bp' backend/<file>` 逐条比对；`grep -n` 定位函数/常量真实行号。
- 计数复核：`grep -cE '^\\| C-…'`、`find|wc -l`、`grep -c "Route::"`、`grep -cE "public const …"`。
- ADR-001 复现（只读，未恢复工作区）：
  `git ls-tree -r eeb397b1 -- frontend-console-v5/src`（71 文件）→ `git archive eeb397b1` 解到临时目录
  → 对每个文件按**同名 basename** 在 `frontend-user-v4-console/src` 全树中做 sha256 比对
  → 结果 SAME 29 / EVOL 37 / NONE 5（NONE = `api/console.ts`、`config/product.ts`、`layout/AppLayout.vue`、`shell/NotFound.vue`、`utils/userCenter.ts`）。
- `git merge-base --is-ancestor eeb397b1 HEAD` → **NOT-ANCESTOR**（与文档一致）。
- VNC 解码器：`git ls-tree eeb397b1 -- frontend-console-v5/public/core` = 42 文件；与 `frontend-user-v4-console/public/vnc/core` 逐文件 sha256 → **42/42 字节一致**；两侧 `public/vnc`（57 文件）路径集合完全相同，`public/vendor/pako` 亦已迁入 `public/vnc/vendor/pako`。
- E2E：`git archive eeb397b1 -- frontend-console-v5/e2e` 后抽取 `test('…')` 名，与 user-v4 全量 88 个用例名比对 → console-v5 共 21 条，17 条精确命中，未命中的 4 条全部来自 `shell.spec.ts`（与文档一致）。
- 无法实测项：live 库（本机无 `mysql` 客户端）、`php artisan`（`backend/vendor` 缺失），故涉及 live 库行数/列数的结论以 `docs/DATABASE.md`（生成于 2026-11-15 12:47:49，已核对该时间戳）为替代证据，并在表中标注「未能独立复现」。

---

## 2. 证据抽查表（21 条）

| # | 文档引用 | sed 实际输出摘要 | 判定 |
| --- | --- | --- | --- |
| 1 | `Core/FinanceAccountService.php:17-24`（DOMAIN-MODEL 114） | 「唯一现金余额写口…1. 先锁 users 再锁 finance_accounts…」 | 命中 |
| 2 | `FinanceAccountService.php:246-256`（DOMAIN-MODEL 114 / C-FIN-002） | `lockAccount()`：`User::query()->lockForUpdate()` → `accountFor(…, true)` → 返回 `[account, Money::toCents(...)]` | 命中 |
| 3 | `FinanceAccountService.php:276-298`（同上） | `persistBalance()`：`where('version',$version)->update([...])`，`$affected !== 1` 抛 40900/409 | 命中 |
| 4 | `FinanceAccountService.php:158-187`（DOMAIN-MODEL 122 关键约束 4） | `withVersionRetry()`，`config('finance.version_retry_attempts', 3)`，只重试「账户余额已被并发修改」 | 命中 |
| 5 | `FinanceAccountService.php:300-330`（DOMAIN-MODEL 123 / C-FIN-026） | `syncHotStandby()`，注释「切换期热备…T+7 删除 cash_balance 前须先关闭 finance.hot_standby」 | 命中（实际函数体止于 331 行） |
| 6 | `FinanceLedgerService.php:13-24`（DOMAIN-MODEL 115） | 「唯一台账写口…credit / debit / restore」三类写入说明 | 命中 |
| 7 | `FinanceLedgerService.php:218-223`（DOMAIN-MODEL 119） | `assertInTransaction()`：`transactionLevel() < 1` 抛 `LogicException('资金台账写入必须在数据库事务内执行')` | 命中 |
| 8 | `FundingLotAllocator.php:15-20`（DOMAIN-MODEL 116） | 「FIFO 顺序固定按批次主键升序（不按创建时间：历史回放存在空时间）」 | 命中 |
| 9 | `FundingLotAllocator.php:88-94`（DOMAIN-MODEL 120） | `if ($remaining !== 0 && $strict) throw … '资金批次余额不足…' 40900,409` | 命中 |
| 10 | `FundingLotAllocator.php:42-48`（FIFO 实现，C-FIN-006 引 `:29-97`） | `->where('remaining_amount','>',0)->orderBy('id')->lockForUpdate()` | 命中 |
| 11 | `FundingLotAllocator.php:185-187`（DOMAIN-MODEL 116「回补不超原入账」） | `if ($lotRemaining + $take > $lotCredited) throw '批次恢复金额超过原始入账' 409` | 命中 |
| 12 | `FundingLotAllocator.php:210-222`（DOMAIN-MODEL 121 关键约束 3） | `markRefundedBySource` docblock：「restore 表示这笔钱从未花掉…markRefunded 表示确实花掉了、事后退回…只写证据链…不动批次剩余」 | 命中 |
| 13 | `FinanceIdempotencyService.php:16-26`（DOMAIN-MODEL 127） | 四条语义逐条对上（同键同 hash 重放 / 异 hash 409 / failed 重试 / ack_pending 409） | 命中 |
| 14 | `FinanceIdempotencyService.php:22-24`（DOMAIN-MODEL 136 硬约束） | 「约束：必须在业务事务之外调用…若把本方法包在业务事务里…退化成没有幂等」（实为 :23） | 命中（行号 ±1） |
| 15 | `app/Support/Money.php:85-100`（DOMAIN-MODEL 145） | `toCents()` 走 `number_format(self::round($value), SCALE, '.', '')` + `explode('.')` + 整数拼接，注释明示 `0.29*100` 与 2^53 两个坑 | 命中 |
| 16 | `Money.php:110-120`（DOMAIN-MODEL 146） | `formatCents()`：`intdiv($absolute,100).'.'.str_pad($absolute%100…)`，注释「不经过 float…0.01 漂移」 | 命中 |
| 17 | `Money.php:62-69`（DOMAIN-MODEL 148） | `round()` / `add()` 返回 `float`（`catalogAmountOf` 实际在 :59，文档区间偏 3 行） | 命中（行号 ±3） |
| 18 | `Messaging/MessageRepository.php:19`、`:54-55`（C-NTF-002） | docblock「record() 必须在业务事务内调用（投递任务即事务 Outbox）」；`if (DB::transactionLevel() < 1) throw new LogicException('消息任务必须与业务事务一起记录')` | 命中 |
| 19 | `MessageRepository.php:68-70`（DOMAIN-MODEL 326） | 「用加锁读而非普通一致读：MySQL REPEATABLE READ 下…」+ `->lockForUpdate()->first()` | 命中 |
| 20 | `AuthenticateOpenApi.php:36-40`（DOMAIN-MODEL 313-315 / C-IDN-016~018） | :36 九步顺序；:37 签名先于 nonce；:38 「前五类失败对外一律返回 40100」 | 命中 |
| 21 | `routes/v2-client.php:45-53`（DOMAIN-MODEL 211-212 / C-BIL-012/013） | :45 注释「限流放在验签之前」；:48-49 `throttle:60,1` + `verify.alipay.callback`；:50-51 注释「不属第三方网关编码，直接 404」+ `whereIn` | 命中 |
| 22 | `routes/v2-client.php:185/189/190/191/192/194`（C-BIL-004/005/007/006/015、C-FIN-014） | 逐行命中 `POST /invoices`、`pay/balance`、`pay/mix`、`pay/alipay`、`alipay/status`、`GET /ledger` | 命中 |
| 23 | `SmsSendService.php:27-31`、`:35-36`（DOMAIN-MODEL 336/346） | 9 步链路注释；「计费口径：按受理成功条数…上游 blocked/failed 一律不计平台费」 | 命中 |
| 24 | `SmsPackageService.php:17-25`（C-SMS-010/011） | 三条硬规则：FEFO / 可用性以 expires_at 为准不看 status / 流水只增 | 命中 |
| 25 | `AuthService.php:659-679`（C-IDN-004b） | `$lockedUser->tokens()->delete()`（659）、`security.password.update` 审计（661-670）、`dispatchPasswordChangedAlert`（673-679） | 命中 |
| 26 | `2026_11_15_000003_create_sms_templates_table.php:33`（C-SMS-008） | `$table->boolean('is_platform')->default(false)->comment('是否平台预置免审核模板')` | 命中 |
| 27 | `2026_11_12_000001_create_sms_service_tables.php:246`（DOMAIN-MODEL 349） | `$table->unique(['user_id','idempotency_key'],'sms_messages_user_idem_unique')` | 命中 |
| 28 | `2026_10_20_000008_create_finance_refunds_table.php:10-18`（DOMAIN-MODEL 104） | 「退款到余额一条通道…manual_mark 行以 funds_moved=0 + data_origin=legacy_manual_mark 只读保留…不参与可退额计算」 | 命中 |
| 29 | `scripts/export_database_structure.php:374`（ASSUMPTIONS 83） | 第 374 行 `$target = dirname($basePath).'/docs/DATABASE.md';` | 命中 |
| 30 | `重构任务文档.md:142`（ADR-002 / ASSUMPTIONS 64） | 「工程骨架已就绪（`Makefile`…`docs/ENGINEERING.md`），必须复用并按需扩展，不得另建一套」 | 命中 |
| 31 | `PaymentGatewayInterface.php:12-36`（DOMAIN-MODEL 243「显式声明 8 个方法」） | 实为 **9 个** `public function`（key/name/isEnabled/matchesMerchantId/supportsAction/precreate/query/verifyNotify/buildNotifyResponse） | **不符（数字）** |
| 32 | `AuditLedgerConsistencyCommand.php:19-21`（DOMAIN-MODEL 187） | 「账实不符属于存量业务数据问题，不在此自动修复」（:17-19 之间，:19 为「建议注册为每日调度」） | 基本命中（±2 行） |

**结论**：31 条可核引用中，**0 条编造**；2 条为行号漂移 ±1~3（不影响事实）；1 条为方法数量数错（8 → 实为 9）。

### 复核后仍「无法独立复现」的数值声明

| # | 声明 | 文件 | 我实测 |
| --- | --- | --- | --- |
| V1 | 「`console-v5/public/core/`（**115 文件**解码器）」 | `DECISIONS.md:28`、`CAPABILITY-MATRIX.md:477` | `git ls-tree eeb397b1 -- frontend-console-v5/public/core` = **42**；115 是**整个 `public/`** 的文件数（42 core + 14 vendor/pako + 57 vnc + vnc.html + favicon）。迁移到 `public/vnc/core` 的恰好 42 个，**42/42 字节一致** |
| V2 | 「金额列全部 DECIMAL(12,2)（实测 **47 个**金额类列）」 | `DOMAIN-MODEL.md:144,156` | `docs/DATABASE.md` 中 `decimal(12,2)` = **56** 列（无 float/double 列，此项为真）；「47」在可得的只读证据里找不到对应口径 |
| V3 | 「管理端路由 **83 条 path**」 | `CAPABILITY-MATRIX.md:38`、§17.1「83 路由」 | `grep -c "path:" frontend-admin-v4/src/router/modules/admin/*.ts` = **81**（含模板字面量共 82，其中 1 条是构造出来的 integrations 路径） |
| V4 | 「live 库 112 表 / 1544 列 / 508 索引 / 114 外键 / 0 CHECK」 | `DOMAIN-MODEL.md:27-29`、`DECISIONS.md:91` | 本机无 mysql 客户端，**未能独立复现**；间接证据成立：`docs/DATABASE.md` 头记 111/1536/505/114，且 `sms_signature_blacklists` 迁移文件确实存在、mtime 2026-11-15 13:51 晚于文档生成时间 12:47:49 |

---

## 3. 五项核查结论

### 核查 1 — 证据真实性：**PASS**

32 条抽查覆盖 `Finance/Core/*`（4 个文件全查）、`SmsSendService.php`、`MessageRepository.php`、`Money.php`、`AuthenticateOpenApi.php`、`SmsPackageService.php`、`AuthService.php`、路由、迁移、导出脚本、任务文档。**未发现任何一条把不存在的内容写成存在**。行号漂移 ≤3 行属可接受；唯一实质错误是 `PaymentGatewayInterface` 方法数 8（实为 9），不影响该处结论（「必须显式声明方法集，禁 `__call()`」）。

### 核查 2 — 财务不变量准确性：**PASS**

§2.1 声称的全部结构性约束均与代码一致：

- **唯一写口**：`FinanceAccountService`（锁序 `users`→`finance_accounts`，:248-256）、`FinanceLedgerService`、`FundingLotAllocator` 三处确有排他写口注释与实现。
- **锁序**：`lockForUpdate()` 先 `User` 后 `FinanceAccount`，逐字命中 `:246-256`。
- **FIFO 按批次主键**：`orderBy('id')`（:47），而非 `created_at`，DOC 表述正确。
- **事务内写台账**：`assertInTransaction()` 抛 `LogicException`（:218-223）；`debit` 在 `append` 前即校验。
- **幂等外壳在事务外**：`FinanceIdempotencyService:22-24` 注释 + `execute()` 中 `claim`→`callback`→`safeFinish` 顺序（:40-84）一致；`ack_pending` 走 409 拒绝（:120-124），与文档表述完全一致。
- **DECIMAL(12,2) + 字符串定点转换**：`Money::toCents()` **确实不做 float 乘法** —— 走 `number_format(...)` 字符串 + `explode('.')` + 整数拼接；`formatCents()` 用 `intdiv`/`%` 拼字符串。`grep "float(|double(" database/migrations/*.php` = 0；`app/Models` 中 `=> 'float'` 金额 cast = 0。
- 唯一需要更正的是**计数口径**：金额列不是 47 而是 56（见 V2），但这不改变「全 DECIMAL、无 float 列」的事实判断。

### 核查 3 — 范围决策落实：**FAIL（轻）**

- **三端口径统一**：`CAPABILITY-MATRIX.md`、`DOMAIN-MODEL.md`、`QUEUE.md`、`ASSUMPTIONS.md`、`DECISIONS.md` 正文均已收敛为三端；「四端」仅出现在 ADR-001 的历史备选与「旧文档只读不改」的说明中（`DECISIONS.md:22,34,37`、`DOMAIN-MODEL.md:514`），属允许的历史记录。**通过**。
- **ADR-001 论证可复现性：数值可复现，但有一处来源标注错误。** 29/37/5 三数在 basename 级 sha256 比对下**精确复现**（SAME 29 / EVOL 37 / NONE 5，且 5 个 NONE 文件名与文档列表逐一相同）；17 个 E2E 用例名逐条匹配、4 条 shell 未匹配也与文档一致；`eeb397b1` 确非 `main` 祖先；VNC 解码器 42 个文件字节一致、路径集合完全相同。
- 但 `DECISIONS.md:28` 与 `CAPABILITY-MATRIX.md:477` 把 **42** 个文件写成 **115**（115 是整个 `public/` 目录计数）。这不推翻结论（42 个 core 文件确实全部迁移），但「论证可复现」这一条要求数字本身先站得住。

### 核查 4 — 文档间一致性：**FAIL**

| 指标 | CAPABILITY-MATRIX | DOMAIN-MODEL | QUEUE | 实测 | 结论 |
| --- | --- | --- | --- | --- | --- |
| 能力条数 | 226（:49,:51,:545） | 226（:85,:536）但 domains 表 `identity` 写 **21**（:72） | 226（:21,:42） | 严格正则 234 行 − C-EXT 8 = **226** | DM 表内各行相加 = **225**，与自身「共 226」矛盾 |
| 路由 607 | 607（385+165+37+20） | — | — | 385/165/37/20 逐项命中，合计 607 | 一致 |
| Service 341 | 341 / 23 目录 | — | — | `find app/Services -name '*.php'` = 341；一级目录 = 23 | 一致 |
| 表 112 | 112 | 112（F3/ADR-003） | 112（`MIGRATION-MAP.md` 须覆盖 112） | 间接（见 V4） | 一致 |
| 跨域调用点 | — | 表内 12 行 | **13**（:22） | 12 行 | QUEUE 与 RUNLOG（「12 处」）互斥 |
| 风险项 | — | R-01…**R-16**（16 项） | **8 项**（:22） | 16 | QUEUE 严重过期（RUNLOG 亦写 14） |
| 财务不变量 | — | 2.1.1 表 11 行 + 2.1.2 五条约束 | 15 条 | 口径不可机械复算 | 三方（DM/LEDGER/QUEUE）同为 15，暂不判错 |

另：
- `QUEUE.md` 统计「PASS 1 / DOING 4 / TODO 4 / BLOCKED 8 = 17」。按表格实际状态计数：PASS 1、DOING 4（CAPABILITY/DOMAIN/DECISIONS/DUAL-REVIEW）、TODO 4（APP-INVENTORY/SKELETON/DB-DOC-EXPORT/ETL-VERIFY）、BLOCKED 8 → **一致**（表格 17 行，与「共 17 项」一致）。
- `ASSUMPTIONS.md` 汇总表 A-01…A-10 与正文段落 **一一对应**（A-01/A-02/A-03/A-04/A-05/A-06/A-07/A-08/A-09/A-10 十节全部存在，无孤立行）。**通过**。唯一小瑕疵：末句引用「B-03 的 `composer install`」，而 B-03 只存在于 `RUNLOG.md`，`QUEUE.md` 里对应的是 `P0-VENDOR`，属悬空交叉引用。

### 核查 5 — 门禁是否放宽：**PASS**

- 文档状态自述诚实：`CAPABILITY-MATRIX.md`/`DOMAIN-MODEL.md` 为 `draft-for-review`、`ASSUMPTIONS.md`/`QUEUE.md` 为 `needs-review`；`CAPABILITY-MATRIX.md:550` 明确「P0 整体仍不能判 PASS —— 两道冷启动审查尚未执行」。
- **未发现「未完成写成已完成」**：`C-OPS-004b` 被显式标注「新系统必须补齐，旧系统不满足」（:378），并附 `DatabaseBackupTaskService.php:121` 只有 `markCompleted(taskId, filename, sizeBytes)`、无 sha256/无 restore 的真实依据；`C-IDN-004b` 标注「旧系统已有但矩阵初版漏记」。
- **推断已标注为未确认**：领域事件清单（`DOMAIN-MODEL.md` §4 前有「未确认：旧系统事件没有统一的类型目录，上述是从调用点反推」），`ASSUMPTIONS.md` A-07 同口径；能力矩阵 3 处「未确认」（C-FIN-027 / C-UPS-007 / C-IDN-001）与自检行「共 3 处」**数量吻合**。
- `QUEUE.md` 上线条件明写「未具备」，`P6-APP`「未完成不得宣布上线」，`P0-DUAL-REVIEW` 处于 DOING 且注明第 1 次被误判终止（RUNLOG F-13 有完整复盘，未掩饰）。

---

## 4. 打回项

| # | 问题 | 文件:行 | 最小修正 |
| --- | --- | --- | --- |
| 1 | VNC 解码器文件数写成 115，实为 42（115 是整个 `public/`） | `DECISIONS.md:28`、`CAPABILITY-MATRIX.md:477`、`ASSUMPTIONS.md:39`（同处口径） | 改为「`public/core/`（42 文件，逐字节一致）」，并可选补一句「`public/vnc/` 整树 57 文件路径集合一致、`public/vendor/pako` 亦已迁入」 |
| 2 | 管理端路由数 83，实测 81（含模板拼接 82） | `CAPABILITY-MATRIX.md:38`、`:411`、§17.1 | 统一改为 81，或注明「81 静态 + 1 动态拼接」 |
| 3 | 金额类列「47 个」，`docs/DATABASE.md` 中 `decimal(12,2)` 为 56 | `DOMAIN-MODEL.md:144`、`:156` | 改 56，或改为「56 个 `decimal(12,2)` 列，其中 52 个按命名判断为金额列」并保留「需逐列确认语义」 |
| 4 | `identity` 能力数 21 与总计数 226 不自洽（逐域相加 = 225） | `DOMAIN-MODEL.md:72`（对比 `CAPABILITY-MATRIX.md:50` 的 22） | 改为 22（含 C-IDN-004b） |
| 5 | QUEUE 写「13 个跨域调用点、8 项风险」，实为 12 / 16 | `QUEUE.md:22` | 改为 12 / 16；同时把 `RUNLOG.md:240`「12 处跨域调用点、14 项风险」改为 12 / 16 |
| 6 | `PaymentGatewayInterface` 方法数 8，实为 9 | `DOMAIN-MODEL.md:243` | 改 9（并列出 9 个方法名） |
| 7 | 悬空引用 B-03（只存在于 RUNLOG） | `ASSUMPTIONS.md:206` | 改为「`P0-VENDOR` 的 `composer install` 环境授权」 |
| 8 | 审查期间文档被并发改写（md5 在审查窗口内变化两次） | `CAPABILITY-MATRIX.md`、`DOMAIN-MODEL.md` | 双审结束前冻结文档；本报告结论对应终稿 md5 `80d9a040…` / `60ba393f…`；若再改动需重跑本报告第 2、4 节 |

**非打回、但须知晓**：live 库 112/1544/508/114/0 四组数字本机无法独立复现（无 mysql 客户端），仅由 `docs/DATABASE.md` 头 + 迁移文件时间戳间接支撑；ADR-003 已自述「P1 须在生产库复核」，该门禁未被放宽。

---

## 5. 结论

**FAIL（可快速修复，非结构性）。**

五项核查结果：①证据真实性 **PASS**（32 条抽查 0 编造）；②财务不变量 **PASS**（锁序、FIFO 按主键、事务内台账、幂等外壳在事务外、`toCents` 字符串定点全部与代码一致）；③范围决策 **FAIL（轻）**（三端口径已统一，29/37/5 与 17 个 E2E 用例可精确复现，但把 42 写成 115）；④文档间一致性 **FAIL**（identity 21 vs 226、跨域 12 vs 13、风险 16 vs 8、路由 81 vs 83）；⑤门禁 **PASS**（未把未完成写成已完成，推断均标「未确认」，自评 `needs-review` 诚实）。

打回项共 8 条，全部为数字/引用订正，预计 20 分钟内可闭合；不涉及重新取证、不推翻任何架构结论。修正并重跑 §2/§4 后，本审查可转为 PASS。
