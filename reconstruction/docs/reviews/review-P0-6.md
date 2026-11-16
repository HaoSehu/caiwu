---
reviewer: 冷启动复审会话（第二道第 4 轮，红队）
date: 2026-11-16
verdict: FAIL
---

# review-P0-6 — 第 4 轮红队复审（B-2/B-4 闭环 + 4 处修正 + 5 风险入册 + 反向攻击）

> 被审：`reconstruction/docs/` 7 份文档，01:39 快照（单次采样，本轮只读）。
> md5：`MATRIX 64aa8aa3…` / `DOMAIN 7a84cbca…` / `QUEUE 62ae7ad7…` / `DECISIONS 3bea407b…` / `ASSUMPTIONS 7af426c5…` / `LEDGER fe3e117d…` / `RUNLOG cd68e37a…`。
> 代码核对点均为只读（`backend/`、`docs/DATABASE.md`）。

---

## 1. B-2 / B-4 闭环验证

### B-2 残留：失败告警 —— **未闭环（单点登记）**

| 检查位置 | 结果 |
| --- | --- |
| `QUEUE.md:40` `P1-ALERTING` | **有**。写明了规则「连续 N 次失败 → activity_logs + 管理端红点」，并自述「原提议未落地」 |
| `CAPABILITY-MATRIX.md` | **无**。全文无「告警能力」条目；§开头「必须补齐」清单（`:52-62`）**未收录**；`C-BIL-009b`(:121) 只把「不告警」写成旧系统现状，没有给新系统要求 |
| `DOMAIN-MODEL.md` | **无**。仅 `R-21`(:580) 顺带出现「无告警」三字，语境是调度时点漂移，与 B-2 无关 |

上轮最小修正要求是「补『连续 N 次失败 → 审计 + 管理端可见』**能力/任务**」。形式上 QUEUE 一条已满足字面，但：

- 判定标准要求「三处齐备」；B-1、B-5 都是「能力 + 模型 + 任务」三层，只有 B-2 退化成 QUEUE 单行；
- 直接后果是**矩阵的「新系统必须补齐」清单少了一条**（现在是 7 条，漏掉告警应为 8 条），P1 按矩阵排期时不会看到它；
- 一旦 `mix-restore-replay` 挂掉，`C-BIL-009b`（人工重放）只能靠人主动打开页面才发现，与「告警」无关。**根本风险仍然敞着**。

**判定：未闭环。** 需补 `C-OPS-*` 或 `C-AUT-*` 能力行 + 模型侧一句不变量，或明确承认「告警并入 `P2-CROSS-CUT` 可观测性」并写进矩阵。

### B-4 残留：ADR-001 澄清 —— **已闭环**

`DECISIONS.md:33-39` 新增独立小节「⚠ 本决策的适用边界（红队第 3 轮 B-4 要求澄清）」，原文命中三点：

1. 「本决策**只涉及 `frontend-console-v5` → `frontend-user-v4-console` 的合并**」；
2. 「**官网 `frontend-user-v3-www` 仍是独立部署站点，本决策不涉及它，也不改变它与用户中心之间的跨站登录态问题**」，并回指 `C-IDN-023` 与 `DOMAIN-MODEL` §3.4.1；
3. 「`utils/userCenter.ts` 的『跨 SPA 跳转』消失，**不等于**『跨站登录态共享』消失——这是两件事」。

`:41` 原「按类型筛选」已改写为 `:49`「**不能简单按 `product_type` 筛选**——…按**一级菜单 code**（`first_product_groups.code`）分组…前 5 个一级菜单，第 6 个固定为『其他服务』」，与 `DOMAIN-MODEL` R-15、`C-SVC-001` 口径一致。

**判定：闭环，且质量高于上轮要求的「补一句」。**

---

## 2. 上轮 4 处错误的修正质量

### 2.1 `C-IDN-025`（Sanctum TTL）—— **改准了，未引入新错误**

`CAPABILITY-MATRIX.md:245` 现表述：旧系统**有** 24h 过期与 idle 超时，缺的是「禁用即吊销」；并显式加注「**注：不是『Sanctum 无 TTL』**」。

逐条回源：

| 断言 | 代码实测 | 判定 |
| --- | --- | --- |
| `config/sanctum.php:6` `expiration=1440` = 24h | 逐字命中（该行注释亦写「默认 24 小时（分钟）」） | ✅ |
| `AppServiceProvider.php:144-166` idle 超时自动 `delete()` | 逻辑在 `:141-163`（`authenticateAccessTokensUsing` 起 `:141`，`$accessToken->delete()` 在 `:157`） | ✅ 实质正确，行号上限多 3 行（`:166` 已是下一个方法注释），属漂移不属编造 |
| `EnsureClientAuthenticated.php:26-28` 仅在下次请求拒绝 | 命中：`:27-29` 判 `status !== 1` 直接 403；全文件**无** `tokens()->delete()` | ✅ |
| 封禁动作不吊销 token | `AdminUserActionV2Service::updateStatus` → `UserService::toggleStatus`（`UserService.php:233-238`）**只 `update(['status'=>…])`**，无 token 操作 | ✅ |
| 「最长可存活至 refresh token 到期（7d）」 | 7d 指**新系统**拟定的 refresh（`DOMAIN-MODEL.md:344`），非旧系统 | ✅ 口径自洽 |

**这是本轮质量最好的一处修正**：既删掉了编造，也把「缺失的是什么」说清了。

### 2.2 「两项必须补齐」—— **仍然写错（改成了新的不一致）**

`CAPABILITY-MATRIX.md:52` 写「**其中 6 条**是『新系统必须补齐』」，但紧随的表格（`:54-62`）逐条列出 **7 条**：`C-FIN-012b`、`C-FIN-015b`、`C-FIN-023b`、`C-BIL-009b`、`C-BIL-031b`、`C-BIL-031c`、`C-OPS-004b`。

`RUNLOG.md:463` 同一句里自相矛盾：「实际已 **6 条**（012b/015b/023b/009b/031b/031c/004b **共 7 条**）」。

上轮要求「改为 6 条并逐条列出」——列出做了，**计数词没跟着改**，且 7 才是正确值（6 是笔误，照抄了上轮的「增至 6 条」）。判定：**修正未完成，产生标题与表格互斥**。

### 2.3 QUEUE 轮次表述 —— **已统一**

`:22`「第 1~3 轮双审 FAIL…待第 4 轮复审」、`:24`「已完成 3 轮…待第 4 轮复审」、`:60`「3 轮均 FAIL…待第 4 轮复审」三处一致。上轮点名的 `:24`/`:53` 矛盾已消解。

残留 1 处轻度不一致：`:23` `P0-DECISIONS` 仍写「**待双审**」，读起来像一轮未审。不构成矛盾，建议顺手改。

### 2.4 数字自洽 —— **主口径一致，两处计数错**

| 检查 | 实测 | 判定 |
| --- | --- | --- |
| 能力行数 | `grep -cE "^\| C-[A-Z]+-[0-9]{3}[a-z]? "` = **251**；减 §18 的 8 条 `C-EXT` = **243** | ✅ |
| 逐域分项 | FIN 31 / BIL 37 / CAT 24 / PRV 9 / UPS 8 / IDN 26 / NTF 9 / TKT 8 / CNT 10 / SVC 17 / PLG 6 / SMS 25 / MKT 7 / REF 7 / OPS 11 / AUT 8，程序求和 = **243** | ✅ |
| `DOMAIN-MODEL` 域表 16 行 | 程序求和 = **243** | ✅ |
| 风险编号 | `R-01~R-22 + R-09b + R-23~R-28` = **29** 行，无跳号无重号 | ✅ |
| QUEUE | 33 行；PASS 1 / DOING 4 / TODO 20 / BLOCKED 8 = 33，与统计行一致 | ✅ |
| **MATRIX:52** | 写 6，实列 7 | ❌ 见 2.2 |
| **半死表计数** | R-18 标题「6 张表」实列 7 个表名（5 + `sms_channels` + `sms_channel_routes`）；`QUEUE:30` 亦写「6 张」 | ❌ |
| **R-26 内嵌数字** | 「**26 项** QUEUE 无任何…条目」，QUEUE 现为 **33** | ❌ 新风险文案未随扩容更新 |
| RUNLOG 历史口径 | `:240`/`:248` 称该快照 243，`:249` 修订轨迹写「→**240**」，`:487` 又说本轮 240→243 | ⚠ 单向日志内部不自洽（可接受，但应补一句订正） |

能力/风险/QUEUE 三个**主口径**是自洽的（243 = 243 = 243，29，33）；失败的是「必须补齐」与「半死表」两个**子口径**，而这两个恰好是上轮点名要求修的两处。

---

## 3. 5 个新风险的入册完整性

| 风险 | 模型（R-xx） | 能力（C-xxx） | QUEUE | 完整性 |
| --- | --- | --- | --- | --- |
| **N-1 加密列** | R-23（`:582`） | —（无能力，合理：属迁移约束） | `P1-ENCRYPTED-SECRETS`（`:34`） | **有缺陷**：四步齐全（旧 KEY 解密 → 重加密 → 逐条校验可解密 → 新系统 fail-fast），**且两处都点明「解密失败静默返回空串」**；但清单**只覆盖 3 个列族**，见下方 |
| **N-2 requires_refund** | R-24（`:583`） | `C-BIL-031b`（`:144`） | `P1-REQUIRES-REFUND`（`:35`） | ✅ 三处齐备，含「只打标不退款」「无法枚举」 |
| **N-3 退款回收** | R-25（`:584`） | `C-BIL-031c`（`:145`） | `P1-REFUND-REVOKE`（`:36`） | ✅ 三处齐备，**明写「买包→退款→包还在」套利路径** |
| **N-4 切流** | R-26（`:585`） | —（合理） | `P7-CUTOVER`（`:37`） | ✅ 条目齐备，含在途支付单 + `ALIPAY_NOTIFY_URL`；**但该句证据是错的**，见 §4 |
| **N-5 口令哈希** | R-27（`:586`） | —（合理） | `P1-PASSWORD-HASH`（`:38`） | ✅ 两处齐备，**明写「惰性重哈希（rehash）」** |
| **短信通道** | R-28（`:587`） | `C-SMS-025`（`:366`） | `P1-SMS-CHANNEL`（`:39`） | **矛盾未解**：R-28 说「这不是半死表」，但 R-18（`:577`）**仍把它列在「功能半死 / 已停写但仍在读的 6 张表」里**，QUEUE:30 也仍写「6 张半死表」。上轮明确要求「从半死表移出」，**未执行** |

### N-1 的具体缺口（本轮新发现问题）

R-23 与 `P1-ENCRYPTED-SECRETS` 的清单是：`settings` 敏感项、`api_keys.secret_ciphertext`、`admin_users.mfa_secret`。

实际使用 Laravel `Crypt`（APP_KEY/AES）的列还有 **9 张表 12 个列**：

| 表（行数） | 列 | 实现 | 解密失败行为 |
| --- | --- | --- | --- |
| `users`（508） | `id_card` | `LegacyEncrypted`（`User.php:47`） | **catch 后 `return (string) $value` —— 把密文当明文返回** |
| `verification_histories`（124） | `id_card` | `LegacyEncrypted`（`VerificationHistory.php:28`） | 同上 |
| `sms_message_recipients`（0） | `recipient` | `LegacyEncrypted`（`SmsMessageRecipient.php:81`） | 同上 |
| `message_configurations`（33） | `configuration_encrypted` | `MessageConfigurationRepository.php:83/96` | `JSON_THROW_ON_ERROR`，**抛异常（fail-loud）** |
| `message_deliveries`（91） | `payload_encrypted` | `MessageRepository.php:104/151` | 抛异常（fail-loud） |
| `integration_plugin_configs`（8） | `secret_json` | `PluginConfigRepository.php:387/399-402` | **catch → `return []`，静默空** |
| `integration_plugin_bindings`（10） | `secret_json` | `PluginBindingResolver.php:830-833` | **catch → `return []`，静默空** |
| `supplier_plugin_bindings`（2） | `secret_json` | 同上 | 静默空 |
| `service_connection_snapshots`（195） | `secret_json`（含服务器密码） | 同上 | 静默空 |

后果：按现文档执行 ETL，508 个会员的证件号、124 条实名历史、195 条连接凭据、20 条插件凭据全部变成不可解密内容。其中 `LegacyEncrypted` 的失败模式**比 R-23 写的「空串」更糟**——它把密文原样当明文交给上层，页面会显示一串 Base64 当作身份证号，既不报错也不为空，排查时完全看不出问题。

`docs/DATABASE.md:5107` 已自述 `id_card`「加密存储（LegacyEncrypted）」，`reconstruction/docs/` 里**零引用**。这是「丢数据」级，且与 N-1 同源、属 N-1 修得太窄。

---

## 4. 反向攻击：新错误 / 新矛盾

### 4.1 新证据错误（1 条，实质）

| # | 断言 | 实测 | 判定 |
| --- | --- | --- | --- |
| 1 | `DOMAIN-MODEL:585` R-26 与 `QUEUE:37` `P7-CUTOVER`：「`ALIPAY_NOTIFY_URL` 当前指向**旧域名**」 | `backend/.env` **无该变量**；`backend/.env.example:230` 是注释行 `# ALIPAY_NOTIFY_URL=`；`config/alipay.php:14` 默认 `''`；`AlipayClient::resolveNotifyUrl()`（`:64-72`）在为空时 fallback 到 `rtrim(config('app.url'),'/').'/api/v2/client/payment/alipay/notify'`。本仓 `.env` 的 `APP_URL` 是 `http://127.0.0.1:8000`，`.env.example` 是 `http://api.example.test` | ❌ **证据不成立**。真实风险（切流回调指向）仍然成立，但「指向旧域」是臆测；实际风险是「未显式配置、依赖 `APP_URL` 隐式拼接」，这比文档写的更需要人确认生产 `.env` |

这是本轮唯一一处**新编造**。量级不大（不改变结论），但上轮的判定标准正是「不是改成新错误」，必须记。

### 4.2 新矛盾

| # | 矛盾 | 位置 |
| --- | --- | --- |
| 1 | 半死表清单与短信通道定性**直接冲突**：R-18 把 `sms_channels`/`sms_channel_routes` 列为「半死表」，R-28 同一份文档写「**这不是『半死表』**，是运行时在用的能力缺口」 | `DOMAIN-MODEL:577` vs `:587`（亦波及 `QUEUE:30` vs `:39`） |
| 2 | 「6 条」vs 实列 7 条 | `MATRIX:52` vs `:54-62`；`RUNLOG:463` 句内自斥 |
| 3 | R-26 说「26 项 QUEUE」，实际 33 项 | `DOMAIN-MODEL:585` vs `QUEUE:57` |
| 4 | 「6 张半死表」vs 表名逐个 7 个 | `DOMAIN-MODEL:577`、`QUEUE:30` |

### 4.3 是否有 BLOCKER 被悄悄降级？

未发现。R-23~R-28 全部保留「会丢钱 / 上不了线」的定性，没有被写成「可选优化」；`C-BIL-031b/031c`、`C-SMS-025` 均为 ★★，与其它必补项同级。**这一点是干净的。**

### 4.4 新风险 R-23~R-28 证据抽查（6 条全测）

| # | 引用 | 实测 | 判定 |
| --- | --- | --- | --- |
| R-23 | `Setting.php:125` 加密 / `:144` 解密 / `:145-146` 静默空 | 逐行命中；`:146` 即 `return '';`。`AdminMfaService.php:103` `Crypt::encryptString` 亦命中 | ✅ |
| R-24 | `RetryFailedProvisionCommand.php:38`/`:47`/`:188-199`；管理端无筛选；前端零引用 | 三处行号逐字命中（`:38` 即「只标记不退款」）；`ListInvoicesRequest` 规则无 `requires_refund`；`grep -rn requires_refund frontend-admin-v4/src` = **0** | ✅ |
| R-25 | `InvoiceRefundService.php:91` 含 `UPGRADE`；`SmsPackTransaction.php:39` `TYPE_REVOKE` 无调用方；短信包/流量包走 upgrade | `:91` 命中；全仓 `TYPE_REVOKE` 仅 Model 常量 + Resource 文案；`InvoicePaidOrchestrator` 有 `UPGRADE_KIND_SMS_PACKAGE`/`UPGRADE_KIND_TRAFFIC_PACKAGE` | ✅ |
| R-26 | `ALIPAY_NOTIFY_URL` 指向旧域 | **不成立**（见 4.1） | ❌ |
| R-27 | `users.password` 为 Laravel bcrypt | `docs/DATABASE.md:451`/`:5083`「登录密码哈希（框架 hashed 转换）」；仓内**无** `config/hashing.php`，按框架默认即 bcrypt | ✅（措辞宜改为「框架默认 bcrypt（未自定义 hashing 配置）」） |
| R-28 | `SmsChannelController.php` 已删；`SmsChannelService.php:36-140` 有解析链 | git 工作区 `D` 状态命中；解析链 `:47`(`resolveForSend`)/`:73`/`:93`/`:132` 均在区间内 | ✅（但「运行时在用」与两张表 live **0 行**有张力，见 4.5） |

### 4.5 顺带指出的证据张力

`C-SMS-025`/R-28/QUEUE:39 均称 `sms_channels`/`sms_channel_routes`「运行时在用」，但 `docs/DATABASE.md:118-119` 两表**估算行数均为 0**。「代码有解析链」≠「数据在用」。能力缺口（无法维护通道）成立，但定性应改为「机制在位、当前无数据、运营无维护入口」，否则与 R-18 把它判为「半死」的直觉互相拉扯。

---

## 5. 仍未被识别的风险

### N-6（新，会丢数据）— `LegacyEncrypted` 解密失败**返回密文**，是第三种静默失败

R-23 只建模了「静默返回空串」。实际存在第三种、也是最难排查的模式：

`app/Casts/LegacyEncrypted.php:22-28` `get()` 中 `catch (DecryptException) { return (string) $value; }` —— 解密失败时**把密文原样返回**，注释亦承认「后者为兼容历史明文数据，解密失败时回退原文」。

后果：ETL 若用错 KEY 或未迁移 `users.id_card`，后台会员详情、实名审核页会显示一串密文当证件号；`sms_message_recipients.recipient` 导出给合规查看时同样是密文。既不报错、也不为空，**新系统的 fail-fast 要求完全覆盖不到它**（fail-fast 只针对"空串"）。P1 必须明确：`LegacyEncrypted` 语义在新系统里**不得沿用**，且 ETL 需对 `id_card` 做「解密后必须匹配证件号格式」的校验，而不是只判非空。

建议并入 R-23，并把 `P1-ENCRYPTED-SECRETS` 的列清单扩到 §3 的 12 列 / 9 表。

### N-7（新，卡住运营 + 二次丢钱）— `C-BIL-031b` 的「一键退款」对 4 个 `requires_refund` 产生方中的 2 个**不可实现**

`requires_refund=true` 有四个写入方：

| # | 写入点 | 同时把订单置为 | 能否走 `InvoiceRefundService` |
| --- | --- | --- | --- |
| 1 | `InvoicePaidOrchestrator.php:675`（履约重试耗尽） | 保持 PAID | ✅ |
| 2 | `RetryFailedProvisionCommand.php:203` 扫描 → 同上 | 保持 PAID | ✅ |
| 3 | `ServiceRenewService.php:1425/1488`（续费履约失败） | 保持 PAID | ✅ |
| 4 | `OrderService.php:74-84`（管理员对已付手工单取消） | **改为 CANCELLED** | ❌ |

`InvoiceRefundService.php:224-227`：`throw_if($order && $order->status !== PAID, '当前订单状态不支持退款')`。第 4 类（订单已 CANCELLED、账单仍 PAID 且带 `requires_refund`）**无法通过 `C-BIL-031b` 设计的入口退款**，只能走红字冲抵。文档把 `C-BIL-031b` 写成「筛选 + 一键退款」，未区分这两类。

另有二次效应：部分退款走 `markInvoicePartiallyRefunded`，账单**状态保持 PAID**，`requires_refund` 也不会被清（全仓无 `requires_refund => false` 写入点）。于是 `AutoRenewService::hasBlockingRequiresRefundInvoice`（`:233-244`，条件是 `status=PAID && requires_refund=true`）会**永久阻断该服务的自动续费**，而筛选器里它又永远显示为待处理。

建议：`C-BIL-031b` 拆成「可退款类」与「仅可红字冲抵类」，并在退款成功后显式清 `requires_refund`。

### 其它

除上述两条外，**本轮未发现新的 BLOCKER**。已入册的 N-1~N-5、B-1~B-5 覆盖了加密列、人工退款队列、退款回收、切流、口令哈希、ack_pending、对账差异、referral 真源、跨站 SSO、VNC 守护十项主干风险，未发现明显遗漏的「丢钱/丢数据/上不了线」大类。

---

## 6. 结论

**verdict: FAIL**

### 做对的（不是客套，都有回源）

- **B-4 完全闭环**，ADR-001 的边界小节比要求的「补一句」更彻底，且 `:49` 的 product_type 口径已与 R-15/C-SVC-001 对齐；
- **`C-IDN-025` 是本轮最佳修正**：删除编造、给出准确的「24h + idle 3h + 禁号不吊销」，并显式排除「Sanctum 无 TTL」这一误读；token 寿命 7d 的出处（新系统 refresh）在模型里有定义，口径自洽；
- **N-2 / N-3 / N-4 / N-5 四处三件套齐全**，且都点到了关键后果（「无法枚举」「买包→退款→包还在」「在途支付单」「惰性重哈希」），不是潦草一句；
- **主口径数字自洽**：243 = 243 = 243、29 项风险无跳号、33 项 QUEUE 状态分项相加吻合；
- **没有把任何 BLOCKER 降级**。

### 判 FAIL 的五条硬理由

1. **B-2 告警仍未闭环**：只有 `QUEUE:40` 一行；矩阵「必须补齐」清单与领域模型均未收录，与 B-1/B-5 的三层标准不一致，P1 排期看不到它。
2. **上轮第 2 项修正改出了新错误**：`MATRIX:52` 写「6 条」，紧随表格列 **7 条**；`RUNLOG:463` 同句自斥。上轮点名的正是这个数，等于没改准。
3. **短信通道未从半死表移出**，且 `R-18:577` 与 `R-28:587` 在同一份文档里给出**相反定性**——上轮明确要求「移出」，本轮只新增了 R-28，没删 R-18 里的表名。
4. **R-26 / `P7-CUTOVER` 的新证据错误**：`ALIPAY_NOTIFY_URL` 在 `.env` 中不存在、`.env.example` 中被注释，实际是回退到 `APP_URL` 拼接；「指向旧域名」不成立。且 R-26 仍写「26 项 QUEUE」。
5. **N-1 入册太窄**：只列 3 个列族，实际 9 表 12 列依赖 APP_KEY；其中 `LegacyEncrypted` 的解密失败是「返回密文」而非「空串」，最危险的点被漏掉，导致「新系统 fail-fast」这一条**覆盖不到**它。

### 最小修正要求（下一轮可直接验收）

- [ ] 补告警能力行（`C-OPS-*`/`C-AUT-*`）或明确并入 `P2-CROSS-CUT`，并把「必须补齐」清单改为 **8 条**、`MATRIX:52` 的计数词改对；
- [ ] R-18 删去 `sms_channels`/`sms_channel_routes`，只保留被 R-28 明确定性的表；`QUEUE:30` 的「6 张」按实表数订正；R-28/QUEUE:39 的「运行时在用」改为「机制在位、live 0 行、无维护入口」；
- [ ] R-26 与 `P7-CUTOVER`：删「指向旧域名」，改为「未显式配置 `ALIPAY_NOTIFY_URL`，回退 `APP_URL` 拼接，生产值需人工核实」；R-26 内「26 项」→「33 项」；
- [ ] R-23 与 `P1-ENCRYPTED-SECRETS`：列全 12 列 / 9 表，并单列一条「`LegacyEncrypted` 失败返回密文 ≠ 空串，新系统禁止沿用」；ETL 校验从「非空」改为「解密后格式校验」；
- [ ] `C-BIL-031b` 区分「订单 PAID 可退款」与「订单 CANCELLED 仅可红字冲抵」；退款成功后清 `requires_refund`，否则自动续费被永久阻断；
- [ ] （建议）`QUEUE:23` 的「待双审」改为「待第 4 轮复审」；RUNLOG `:240/:248` 的 243 与 `:249` 的 240 补一句订正。

**报告写入**：`E:\caiwu\reconstruction\docs\reviews\review-P0-6.md`
