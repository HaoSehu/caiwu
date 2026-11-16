---
reviewer: 冷启动复审会话（第 8 轮红队最终验收）
date: 2026-11-16
verdict: PASS
---

# review-P0-14 — 第 8 轮红队最终验收

> 只读审查。被审：`reconstruction/docs/` 7 份文档。代码核对只读 `backend/`。
> 冻结校验：审查开始与结束各取一次 sha256，全部一致，审查期间文档未改动：
> `b533e353` ASSUMPTIONS / `cb92c421` CAPABILITY-MATRIX / `60c8adc8` DECISIONS / `81b651ae` DOMAIN-MODEL / `5a856684` LEDGER / `d218c48f` QUEUE / `e6889d57` RUNLOG。

## 1. 第 6 轮两条实质问题

### (a) 失败姿态分类 —— 已区分，且回源属实

`DOMAIN-MODEL.md:581`（R-23）现文明确分两类，原「三类」伪分类已删除：

- **(A) 静默退化类**：解密失败不抛错、返回空值/原文，会被误判为「本来就没配置」。
- **(B) 显式抛错类**：`Crypt::decryptString` 的 `DecryptException` 向上抛。

回源核实 3 处指定点 + 1 处补充，全部与文档一致：

| 文档断言 | 源码实况 | 结论 |
| --- | --- | --- |
| `PluginConfigRepository.php:399-403` → `return []` | `:400-403` `try { decrypt } catch (\Throwable) { return []; }`（`decodeSecrets`） | 属实 |
| `ServiceStatusSyncService.php:849-853` → `return []` | `:849-853` catch 分支 `return [];`（`readCachedConnection`） | 属实 |
| `ServiceTransformService.php:603-607` → `return $directConnection` | `:605-608` catch 分支 `return $directConnection;`（静默部分降级） | 属实 |
| 补充：`AdminMfaService.php:230-240` → `return null`（有 `Log::error`） | `:229-238` `Log::error('[管理员双因素] 密钥解密失败…')` 后 `return null;` | 属实 |

「显式抛错类」也有实测对照：`EncryptedApiSecret.php:24-37` 注释明写「解密失败不捕获，向上抛 `DecryptException`，绝不回退密文原文」；`MessageConfigurationRepository.php:96`、`MessageRepository.php:151` 均无 catch。分类是实证的，不是推断。

**非阻塞观察（off-by-one）**：`DM:581`、`CM:65`、`CM:418`、`QUEUE:34` 四处写「静默退化 **6 处**」，但同句枚举为 ①~⑦ 共 **7 项**（`Setting` / `LegacyEncrypted` / `PluginConfigRepository` / `UpstreamBindingWriter` / `ServiceStatusSyncService` / `ServiceTransformService` / `AdminMfaService`）。数字标签少 1，枚举本身正确。不影响两类姿态的实质区分，也不在任何主口径（246/30/34）内。

### (b) R 引用 —— 无悬空；QUEUE 主题全部匹配；另有 3 处散文交叉引用未随重编号更新

**悬空引用：0。** 全库扫描 `R-\d{2}`：DOMAIN-MODEL 定义 R-01~R-30，`min=1 / max=30`，连续无缺、无重复；所有引用指向的编号都存在于登记表。命中的 `R-00x` 全是 `ADR-001` 正则子串误匹配；`R-31` 只出现在 `LEDGER.md:112`、`RUNLOG.md:609` 的历史叙述（「重编号 R-01~R-31」），记录的是已废弃编号，不指向现存风险。

**QUEUE 各任务 R 引用主题逐条比对：全部匹配。**

| 任务 | 引用 | 目标风险主题 | 结论 |
| --- | --- | --- | --- |
| `P1-DEAD-TABLES` | R-19 / R-20 | 半死表 / 软删语义 | 匹配 |
| `P1-FK-ORDER` | R-21 | ETL 外键拓扑序 | 匹配 |
| `P2-PROC-SUPERVISION` | R-10 | 四常驻进程守护 | 匹配 |
| `P4-INDEPENDENT-SITE` | R-17 | console-v5 独立站点 | 匹配 |
| `P1-ENCRYPTED-SECRETS` | R-23 | 加密列迁移 | 匹配 |
| `P1-ETL-DESIGN` | R-03 | 对账存量差异 | 匹配 |
| `P0-DOMAIN` | R-01~R-30 | 范围表述 | 匹配 |

**非阻塞观察（3 处散文引用未更新，均为「指错但不影响实体内容」）**：

| 位置 | 现写 | 应为 | 影响 |
| --- | --- | --- | --- |
| `DOMAIN-MODEL.md:361` §3.4.1 | 「顺带消除 **R-17** 的 XSS 可读问题」 | **R-18**（跨应用 Cookie/XSS）；R-17 是独立站点 | 同段落上表已完整写出 Cookie/XSS 事实，读者不会被误导到错误结论 |
| `DOMAIN-MODEL.md:577` R-19 行 | 「`sms_channels` 已移出，见 **R-28**」「已单独记为 **R-28**」 | **R-29**（短信通道维护）；R-28 是口令哈希 | R-29 行标题即「短信通道维护能力缺失」，按目录可直达 |
| `DECISIONS.md:49` ADR-001 | 「详见 `DOMAIN-MODEL.md` **R-15**」 | **R-16**（按一级菜单 code 分组）；R-15 是热备列漂移 | 该条同一句内已完整复述分组口径，引用为附加线索 |

这三处与第 6 轮被判 FAIL 的 8 处性质不同：那 8 处全部在 **QUEUE 任务括号**里（排期入口，指错即执行错任务），本轮 QUEUE 已全部正确；这 3 处是正文内的「详见」，所指内容在同一段落或相邻行已写全。不影响 P1 的事实前提，故列为非阻塞。

## 2. 5 条交付标准

| # | 标准 | 是/否 | 依据 |
| --- | --- | --- | --- |
| 1 | 能力矩阵覆盖全部线上功能（三端 + App）？ | **是** | 254 条能力行 − §18 的 8 条 `C-EXT` = **246**；16 个能力域各条均有 `file:line` 证据；三端路由/页面/E2E 实测与文档一致（admin 81 路由名/70 页面/34 spec、console 57 路由/68 页面/22 spec、www 19 路由/38 .vue/7 spec）；`frontend-console-v5` 已裁决并入 user-v4（29 字节一致 + 37 演进 + 17 E2E 用例名一致 + 42 文件 VNC 解码器）；App 64 个 dart 文件、58 条去重 `/v2/client/*` 路径已盘点并判为 P6 前置 |
| 2 | 财务/资金不变量的记录是否准确完整？ | **是** | 15 条不变量（RUNLOG:157-172 逐条带行号）+ DOMAIN §2.1 五小节覆盖：唯一写口（含「第四条写路径 referral 四列」的边界修正）、幂等四态（含 `ack_pending` 无解除路径）、DECIMAL(12,2)×56 列 + `Money::toCents` 字符串定点（`Money.php:85-99` 实测：逐字符判号、整数取分，不经浮点乘）、FIFO 按批次主键（`FundingLotAllocator.php:18` 注释实测）、锁序 `users→finance_accounts`（`FinanceAccountService.php:248` 实测）+ version CAS（`:279-290` 实测）、事务断言（`FinanceLedgerService.php:218-222` 实测）、批次剩余可校验（`:295-302` 实测） |
| 3 | 是否存在编造的证据？ | **否（无编造）** | 5 条指定抽查 + 4 条补充抽查全部精确命中（见 §3）；反向抽查「已撤销的伪证据」也无残留（`mfa_secret` 已正确写为 Crypt 加密，`AdminMfaService.php:103` 属实） |
| 4 | 数字是否严格自洽？ | **是** | 程序化求和：16 域 31+38+24+9+8+26+9+8+10+17+6+25+7+7+13+8 = **246**，= 254−8，= DOMAIN 域表合计，= QUEUE/CM 自称；风险行 `^\| R-` = **30**（R-01~R-30 连续）；QUEUE 任务 `^\| P[0-9]-` = **34**（PASS 2 / DOING 4 / TODO 20 / BLOCKED 8，与统计行逐项相等）；路由 385+165+37+20 = **607** 实测相符 |
| 5 | 关键风险是否有可执行的 QUEUE 落点？ | **是** | 全部「会丢钱/上不了线」级风险均有命名落点：R-23→`P1-ENCRYPTED-SECRETS`、R-25→`P1-REQUIRES-REFUND`、R-26→`P1-REFUND-REVOKE`、R-30→`P1-REQUIRES-REFUND-LIFECYCLE`、R-24→`P1-ALERTING`、R-27→`P7-CUTOVER`、R-28→`P1-PASSWORD-HASH`、R-29→`P1-SMS-CHANNEL`、R-03→`P1-ETL-DESIGN`、R-10→`P2-PROC-SUPERVISION`、R-19/R-20→`P1-DEAD-TABLES`、R-21→`P1-FK-ORDER`、R-17→`P4-INDEPENDENT-SITE`。其余风险（R-04~R-08、R-11~R-16、R-18、R-22）处置列均指到具体阶段/机制（如 R-18→`P1-SSO` 的 HttpOnly 方案、R-16→`C-SVC-001` 已补分组口径），且风险登记表本身就是 P1 的输入 |

## 3. 5 条证据抽查

| # | 证据 | 实测 | 结论 |
| --- | --- | --- | --- |
| 1 | `backend/app/Casts/LegacyEncrypted.php:25-26` | `:25` `} catch (DecryptException) {`；`:26` `return (string) $value;`（回退密文原文） | ✅ 精确 |
| 2 | `backend/app/Services/Auth/AdminMfaService.php:103` | `:103` `'mfa_secret' => Crypt::encryptString($secret),` | ✅ 精确 |
| 3 | `grep -rln "Crypt::encryptString" backend/app/ --include=*.php \| wc -l` | 输出 **14**（逐文件 enc/dec 计数均 ≥1，与 R-23 的 14 文件口径一致） | ✅ 精确 |
| 4 | `backend/app/Services/Order/OrderService.php:79-85` | `:79-80` `requires_refund => true` 打标（保持 PAID）；`:83` 关闭在途支付；`:85` `status => OrderStatus::CANCELLED` | ✅ 落在区间内 |
| 5 | `backend/app/Services/Finance/InvoiceRefundService.php:225-227` | `:224-227` `throw_if($order && (int)$order->status !== OrderStatus::PAID, new BusinessException('当前订单状态不支持退款'))` | ✅ 精确（断言在 `:225`，异常在 `:226`） |

补充抽查（防止「只验点名项」）：`ProvisionService.php:1545` `Crypt::encryptString` ✅、`HandlesAdminUserServices.php:1366` ✅、`Setting.php:143-147` catch→`''` ✅、`PruneFinanceOperationsCommand.php:47` 跳过 `ACK_PENDING` ✅、`FinanceIdempotencyService.php:17-24` 四态语义 ✅。

## 4. 结论

**verdict: PASS —— 可交付，进入 P1。**

5 条交付标准全部「是」。第 6 轮两条实质问题均已闭环：失败姿态已按实测分为「静默退化 / 显式抛错」两类并回源核实，R 引用无悬空、QUEUE 主题全部匹配。主口径三项（能力 246、风险 30、任务 34）程序化求和严格自洽，5 条点名证据零编造。

### 非阻塞建议（不影响 PASS，可在 P1 顺手修）

1. **「静默退化 6 处」→ 7 处**：`DM:581`、`CM:65`、`CM:418`、`QUEUE:34` 四处标签与 ①~⑦ 枚举不一致，改数字即可（枚举本身正确）。
2. **3 处散文 R 引用**：`DOMAIN-MODEL.md:361` R-17→R-18；`DOMAIN-MODEL.md:577` R-28→R-29（两处）；`DECISIONS.md:49` R-15→R-16。QUEUE 任务引用已全部正确，这 3 处不影响执行。
3. **LEDGER 行数表过期**：表内记 `RUNLOG 729 / LEDGER 147 / 合计 2467`，当前实测 `RUNLOG 757 / LEDGER 150 / 合计 2498`（其余 5 份一致）；同页括注「末次实测 586/600/646…」也与表体不符。属台账自身的记录陈旧，不影响 P0 任何结论。
4. **R-13 的落点形式**：以能力 `C-OPS-004b` + 门禁第 9 条 enforced，未单列 QUEUE 行；建议 P2 开工前在 `P2-SKELETON` 或独立任务里显式挂上「备份 sha256 + restore 演练」。
