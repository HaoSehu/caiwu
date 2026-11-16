---
reviewer: 冷启动复审会话（第二道第 3 轮，红队）
date: 2026-11-16
verdict: FAIL
previous: FAIL（4 BLOCKER + 1 建议）
---

# review-P0-4 — 红队复审（B-1~B-5 闭环验证 + 反向攻击）

> 审查对象：`CAPABILITY-MATRIX.md`、`DOMAIN-MODEL.md`、`DECISIONS.md`、`QUEUE.md`、`LEDGER.md`、`RUNLOG.md`
> 基线：本会话开始时（01:27）md5 采样，审查期间（01:27–01:29）**三次采样完全一致**，冻结成立：
> `MATRIX dbdc2e50…` / `DOMAIN 3b1c58bc…` / `QUEUE 7d82af3f…` / `DECISIONS 3b056dfe…` / `ASSUMPTIONS 6398fc06…` / `RUNLOG 0b69e5b2…` / `LEDGER 4f748c40…`。
> **注意**：`review-P0-3.md` 落盘于 01:26:24，而 `DOMAIN-MODEL.md`(01:26:47)、`MATRIX/QUEUE/LEDGER/RUNLOG`(01:27:32) 均在其**之后**被改写。即「第 3 轮冻结」是在第一道报告出稿后又被抬起的——第一道报告对当前基线部分失效。这是第 2 轮已指出的流程问题**再次发生**。

---

## 1. B-1~B-5 闭环验证

| # | 上轮 BLOCKER | 闭环证据（file:line） | 判定 |
| --- | --- | --- | --- |
| **B-1** | `ack_pending` 无解除路径 | ① 能力：`CAPABILITY-MATRIX.md:72` `C-FIN-012b`（admin，★★，「双人复核 + 审计」，证据 `PruneFinanceOperationsCommand.php:17`/`:47` 跳过该状态）② 任务：`QUEUE.md:25` `P1-ACK-PENDING`（TODO，明写「对应 `C-FIN-012b`」）③ 模型：`DOMAIN-MODEL.md:153-160` 列「全系统没有任何解除路径」，并回指 `C-FIN-012b` | **闭环**（三处互指） |
| **B-2** | 对账差异无运营面 + 滞留预扣无人工兜底 | ① 能力：`MATRIX:84` `C-FIN-023` 触发方已由 `admin` 改为 **system**（「原标 admin 是证据错误」）；`:85` `C-FIN-023b`（admin，★★）；`:109` `C-BIL-009b`（admin，★★）；另补 `C-FIN-015b`（`:76`）② 任务：`QUEUE.md:26` `P1-FIN-OPS` 三项齐全 ③ 模型：`DOMAIN-MODEL.md:112` 明写「只有写入方、没有处理方」「原 C-FIN-023 标 admin 是证据错误」 | **主体闭环，但「失败告警」子项未落**：上轮必补动作第 3 条「连续 N 次失败 → activity_logs + 管理端红点」在矩阵、模型、QUEUE 三处 `grep "告警\|红点\|连续"` **零命中**（`C-BIL-009b` 只把「不告警」写进旧系统现状，没有给新系统要求）。告警缺失 = 重放任务静默挂掉时仍无人知道，B-2 的根本风险只关了 2/3 |
| **B-3** | `user_accounts.referral_*` 独立资金真源 | ① 模型：`DOMAIN-MODEL.md:107` 新增独立真源行（含「可提现余额直接丢失」）；`:115-127` 新增「唯一写口真实边界」表，第 4 条 = 推荐奖励四列（`ReferralService` 直写、行锁+version、**不在** `FinanceAccountService` 内）；`:174` 明写 **float 反例**（`:389`/`:705-706`/`:1117`/`:1129` 全是 `round((float)…)`）② 能力：`MATRIX:86` `C-FIN-024` 已升 ★★，触发方 system ③ 任务：`QUEUE.md:27` `P1-REFERRAL-LEDGER`（要求纳入同一套锁+version+审计、「列入 ETL 必迁清单」） | **闭环（主体）**；残留：上轮要求的「R-13 扩展为『三张台账 + 一张余额表』」**未做**——`DOMAIN-MODEL.md:572` 的 R-13 内 `referral` 命中数为 **0**；`QUEUE.md:38` `P1-ETL-DESIGN` 仍只写带出 7 条对账差异，未把推荐四列写进 ETL 任务本身。「列入 ETL 必迁清单」目前只是 `P1-REFERRAL-LEDGER` 说明里的一句话，没有落到 ETL 任务的可执行条目 |
| **B-4** | 跨站 SSO 完全未覆盖 | ① 能力：`MATRIX:229` `C-IDN-023`（client / system，★★）② 模型：`DOMAIN-MODEL.md:346` 新增 `§3.4.1`，含两端 `.env` 证据、`shared/runtime/session.ts:5-13`、后果与推荐方案（HttpOnly Cookie / 统一身份子域）③ 任务：`QUEUE.md:28` `P1-SSO` | **未完全闭环**：上轮必补动作第 3 条「ADR-001『影响』补一句『合并仅涉及 console-v5→user-v4，www 跨站登录态不在合并范围』」**没有做**。`DECISIONS.md` 全文 `grep "www\|官网\|跨站\|登录态\|SSO"` 只命中 `:19` 的三端清单，ADR-001 里仍是 `:31`「合并后消除跨 SPA 跳转」与 `:41`「同一 SPA 内服务列表按类型筛选」两句 **未澄清/未修订**。B-4 指出的正是 ADR-001 把「跳转」误当「登录态」；模型层写对了，决策层仍留原话，等于把矛盾留在权威文档里 |
| **B-5** | VNC 守护方式写反 | ① `MATRIX:295` `C-SVC-007` 已改为「Relay 为独立 WebSocket 常驻进程，守护靠进程管理器而非心跳」「`vnc:ensure-relay` 是**手工**命令、**未注册到心跳**」② `DOMAIN-MODEL.md:563` R-09 已改写并标注「原文档写反了（红队 B-5）」，要求 P2 提供真正的进程守护 + liveness ③ 新增 `DOMAIN-MODEL.md:564` R-09b「四常驻进程守护与开机自启零提及」+ `QUEUE.md:32` `P2-PROC-SUPERVISION`（挂门禁第 10 条） | **闭环**（三处措辞已改 + 守护缺失已登记为风险与任务） |

**B 项小结：B-1、B-5 完全闭环；B-2、B-3 主体闭环但各缺 1 个上轮明确点名的动作；B-4 缺 ADR-001 澄清这一处（决策层原文未动）。**

---

## 2. MEDIUM 项处理情况

| 上轮 MEDIUM | 现状 | 判定 |
| --- | --- | --- |
| 会员封禁 + 封禁后会话失效 | `MATRIX:230` `C-IDN-024`（`PATCH /users/{user}/status` = `routes/v2-admin.php:163`，已核实行号逐字命中）；`:231` `C-IDN-025`（system）；`QUEUE.md:29` `P1-SESSION-REVOKE` | **已登记**，但 `C-IDN-025` 的证据有**新错误**（见 §3-2） |
| 服务运维 6 组 | `MATRIX:303` `C-SVC-015` transfers（`:171`）、`:304` `C-SVC-016` custom-hostnames（`:166`）/refresh-statuses（`:168`）/remote-status（`:151`）、`:305` `C-SVC-017` tracking-records（`:154`/`:177`）/operation-logs（`:153`）。**6 组逐行核对全部命中**。`C-SVC-015` 标 ★★ 并注明「改持有人，重写口」 | **已闭环** |
| 流量包购买 | `MATRIX:301` `C-SVC-013`，证据 `routes/v2-client.php:240-242` 逐字命中（GET/quote/orders），标 ★★ | **已闭环** |
| 6 张半死表 + 软删语义 | `DOMAIN-MODEL.md:577` R-18（`schedule_run_logs` 28,358 / `message_logs` 394 / `message_recipients` 48 / `gateway_logs` 42 / `experience_templates` 5 / `sms_channels`+`sms_channel_routes`，行数与 `docs/DATABASE.md` 全部一致）；`:578` R-19 软删表与 2026-10-25 移除交易四表软删；`QUEUE.md:30` `P1-DEAD-TABLES` | **已闭环** |
| （附带）运营只能改库维护短信通道 | R-18 把 `sms_channels`/`sms_channel_routes` 作为「半死表」登记，但这两张表是**运行时在用**（`SmsChannelService.php:73-130` 解析链），不是「停写」。**「管理端无通道维护能力」这一能力缺口仍未登记为能力或任务** | **仍未闭环**（被错误归入半死表清单） |

---

## 3. 反向攻击：修正是否引入新错误

### 3.1 数字与结构自洽

| 检查 | 结果 |
| --- | --- |
| 能力行数 | `grep -cE "^\| C-[A-Z]+-[0-9]{3}[a-z]? "` = **248**；减 §18 的 8 条 `C-EXT` = **240** ✅ |
| 逐域分项 | FIN 31 / BIL 35 / CAT 24 / PRV 9 / UPS 8 / IDN 26 / NTF 9 / TKT 8 / CNT 10 / SVC 17 / PLG 6 / SMS 24 / MKT 7 / REF 7 / OPS 11 / AUT 8 = **240** ✅ |
| `DOMAIN-MODEL` 域表 | 16 行相加 = **240**（本轮已修正，上一轮残留的 236 已消解）✅ |
| 风险编号 | R-01~R-22 + R-09b，共 **23 行**，无跳号、无重号 ✅ |
| QUEUE | 26 项；PASS 1 / DOING 4 / TODO 13 / BLOCKED 8 = 26，与统计行一致 ✅ |

### 3.2 新引用的真实性抽查（≥5 条，全部回源）

| # | 引用 | 实测 | 判定 |
| --- | --- | --- | --- |
| 1 | `C-IDN-024`：`routes/v2-admin.php:163` = `PATCH /users/{user}/status` | 逐字命中，且位于 `permission:user.manage` 组内 | ✅ |
| 2 | `C-SVC-013`：`v2-client.php:240-242` 流量包三连 | 逐字命中；`app/Services/ClientServiceConsole/ServiceTrafficPackageService.php` 存在 | ✅ |
| 3 | `C-SVC-016/017`：`:166`/`:168`/`:151`/`:153`/`:154`/`:177` | 六行全部逐字命中 | ✅ |
| 4 | `C-FIN-012b`：`PruneFinanceOperationsCommand.php:17`/`:47` | 注释「ack_pending…不参与 TTL 清理」与 `where('status','!=',STATUS_ACK_PENDING)` 均在 | ✅ |
| 5 | `C-FIN-024`：`ReferralService.php:389/705-706/1117/1129` 直写 + float | 四行全部命中，均为 `round((float)…)`；`AccountService.php:59-61` 拒现金放行 referral 亦命中 | ✅ |
| 6 | `C-IDN-025`：「**Sanctum 无 TTL**」→「封号后用户仍可刷新 **7 天**」 | **不成立**。`config/sanctum.php:6` `'expiration' => env('SANCTUM_TOKEN_EXPIRATION', 1440)`（默认 **24 小时**）；`:7` `idle_timeout` 默认 10800 秒；`AppServiceProvider.php:143-166` 注册 `authenticateAccessTokensUsing`，空闲超时即 `$accessToken->delete()`；`docs/DATABASE.md:2819` `personal_access_tokens.expires_at` 带索引。旧系统 token 最长 24h、空闲 3h 即失效 | ❌ **编造/错误证据** |

**这是本轮修正引入的实质性错误**：为支撑 C-IDN-025，把「旧系统封号不生效」的窗口夸大为 7 天，并给出与代码相反的 TTL 论断。能力本身（封禁需即时吊销）成立，但证据链是错的，且「7 天」会让 P1 误判风险量级。

### 3.3 「为了通过而把问题写小」的迹象

1. `CAPABILITY-MATRIX.md:52`：「**其中两项**是『新系统必须补齐』而非旧系统已有能力：C-OPS-004b、C-IDN-004b」。实际带「新系统必须补齐」标签的条目有 **6 条**：`C-FIN-012b`(:72)、`C-FIN-015b`(:76)、`C-FIN-023b`(:85)、`C-BIL-009b`(:109)、`C-OPS-004b`(:391)，再加已升格的 `C-FIN-024`。**新增了 4 个必须补齐的财务运营能力，统计口径却还停留在修正前**——这是把「新系统要补的东西」写小了。
2. `QUEUE.md:22` 已改为「第 1~3 轮双审 FAIL…待第 4 轮复审」，但同文件 `:24`「两轮已完成…待第 3 轮复审」、`:53`「两轮均 FAIL…待第 3 轮复审」**自相矛盾**（本会话正是第 3 轮）。修正时只改了其中一处。
3. `DECISIONS.md:41` 仍写「同一 SPA 内服务列表按**类型**筛选」，与 `DOMAIN-MODEL.md:570` R-15「不能只用 product_type，须按一级菜单 code 分组」直接冲突。上轮已点名（MEDIUM #8），本轮未修。

---

## 4. 仍未被识别的风险（新发现，不重复上轮）

| # | 风险 | 证据 | 后果 |
| --- | --- | --- | --- |
| **N-1** | **加密列的迁移是硬断点，文档零提及**：系统里有三类「Laravel `Crypt`（APP_KEY/AES）密文」——`settings` 的敏感项（支付私钥/短信密钥等）、`api_keys.secret_ciphertext`、`admin_users.mfa_secret`。Go ETL 若不实现 Laravel 的序列化+加密格式并复用 APP_KEY，迁过去就是**不可解的密文**；而 `Setting::decodeValue` 对解密失败**静默返回空串**，故障表现为「支付宝私钥为空 / MFA 全部失效」而非报错 | `app/Models/Setting.php:28-36`（SENSITIVE_KEYS 含 `alipay_private_key`/`alipay_public_key`/`sms_access_key`/`sms_secret_key`/`email_password`）、`:110-146`（解密异常 → `''`）；`app/Services/Auth/AdminMfaService.php:103` `Crypt::encryptString`；`docs/DATABASE.md:539`「API Key 明文的加密密文…禁止哈希或回显」；`backend/.env.example:5,30`（APP_KEY / APP_PREVIOUS_KEYS）。全文档 `grep "APP_KEY\|Crypt\|密文\|加密列"` = **0** | 切流后**收不了款、发不出短信、全体管理员 MFA 失效、开放 API 全挂**，且因为静默返回空串，排查会从「配置丢失」开始绕远路。属「上不了线」 |
| **N-2** | **`requires_refund` 是第二个 `ack_pending`：有标记、无队列**。履约放弃后系统只给账单打 `requires_refund=1`（只标记不退款），管理端账单列表**没有该筛选**、前端**没有任何 `requires_refund` 引用**。索引基数显示 3,085 行全表（索引存在但无实际取值统计），说明这是一个真实字段而非预留 | `app/Console/Commands/RetryFailedProvisionCommand.php:38,47,203,232`（打标、等待人工退款）；`app/Http/Requests/Admin/V2/Invoice/ListInvoicesRequest.php:22-40`（**无** requires_refund 过滤项）；`grep -rn "requires_refund" frontend-admin-v4/src` = **0**；`docs/DATABASE.md:1882` 列注释「人工退款标记：1=自动履约已放弃，转人工退款」。全文档 `grep "requires_refund\|待人工退款"` = **0** | 钱已收、货未发、系统自己写明「转人工退款」，但运营**无法枚举**这些账单，只能靠用户投诉逐单查。与 B-1/B-2 同构的「只有写入方、没有处理方」，本轮未被识别 |
| **N-3** | **退款不回收已发放权益（双重得利）**：退款到余额的允许类型是 `new/renew/upgrade`，而短信资源包与流量包都走 **upgrade** kind；退款链路里没有任何撤销资源包/流量包的调用（`SmsPackTransaction::TYPE_REVOKE` 全仓**无调用方**，只有 Resource 里的中文标签） | `app/Services/Finance/InvoiceRefundService.php:87-94`（白名单含 `UPGRADE`）；`InvoicePaidOrchestrator.php:49,502`（`kind=sms_package` 走 upgrade）；`grep -rn TYPE_REVOKE app` → 仅 `Models/SmsPackTransaction.php:39` 与 `Resources/.../SmsPackTransactionResource.php:25`；`grep -rn "revoke" app/Services/ClientServiceConsole/ServiceTrafficPackageService.php` = 0。文档 `C-FIN-016`「退款走唯一入账通道回余额」、`C-BIL-031` 均未提权益回收 | 用户买短信包/流量包 → 申请退款到余额 → 资源仍在。可被反复套利，属**直接丢钱**。文档把退款建模成纯资金动作，缺「退款必须同时回收对应权益」的不变量 |
| **N-4** | **切流/在途一致性完全没有任务**：26 项 QUEUE 里没有任何「切换窗口 / 在途支付单 / 回调地址切换 / 只读冻结」条目；`grep "切流\|cutover\|切换窗口\|在途\|回调地址"` 在 7 份文档中零命中（门禁第 8 条「回滚演练」只存在于任务文档，未落 QUEUE） | `QUEUE.md:20-45` 全表；`backend/config/alipay.php:14` `ALIPAY_NOTIFY_URL` 指向旧 API 域 | 切流瞬间在途支付宝回调落到旧系统（或落空），`ack_pending` 恰好是旧系统为此设计的兜底——而新系统没有等价物；旧系统若先关停则回调永久丢失。属「丢钱 + 上不了线」流程缺口 |
| **N-5** | **密码哈希兼容未建模**：`users/admin_users.password` 是 Laravel `hashed`（默认 bcrypt），Go 侧若自选 argon2id 且不做 bcrypt 校验/惰性重哈希，**全部用户与管理员无法登录**。文档 §3.4 只写 JWT 与 `personal_access_tokens` 丢弃，未提口令列 | `docs/DATABASE.md:451`/`:5083`「登录密码哈希（框架 hashed 转换）」；`AuthService.php:1169-1170` 有 `Hash::make` 重哈希路径；文档 `grep "bcrypt\|argon\|password_hash"` = 0 | 切流后全站登录失败。属「上不了线」，实现约束级但零覆盖 |

（N-1、N-2、N-3 是「丢钱/上不了线」级；N-4 是流程级；N-5 是兼容级。）

---

## 5. 结论

**verdict: FAIL**

P0 文档本轮修正的**质量整体是真实的**，不是「写进文档就算解决」：

- **B-1 闭环**（能力 C-FIN-012b + 任务 P1-ACK-PENDING + 模型 §2.1.3 缺口，三处互指，含双人复核/审计）；
- **B-5 闭环**（三处措辞已改正，R-09 重写，R-09b + P2-PROC-SUPERVISION 补齐四进程守护）；
- **B-2 / B-3 主体闭环**（能力拆分与触发方订正正确、第四条写路径表与 float 反例准确、任务可执行），但 B-2 的「失败告警」子项零落地，B-3 的「R-13 扩展 + 写进 ETL 任务」仍未做；
- **B-4 未完全闭环**：能力与模型专节已补，但 **ADR-001 没有澄清「合并仅涉及 console-v5→user-v4，www 跨站不在合并范围」**，决策文档仍保留「消除跨 SPA 跳转」「按类型筛选」两句原话，与 R-15、C-IDN-023 冲突。

判 FAIL 的三条硬理由：

1. **B-4 的指定闭环动作缺失**（`DECISIONS.md` 本轮 md5 未变，全文无 www/跨站/登录态）。
2. **修正引入新错误**：`C-IDN-025` 断言「Sanctum 无 TTL / 封号后可刷新 7 天」，与 `config/sanctum.php:6` 的 24h 过期、`AppServiceProvider.php:143-166` 的 3h 空闲删除直接矛盾。
3. **统计口径把问题写小**：`MATRIX:52` 仍称「其中两项是新系统必须补齐」，实际已增至 6 条；`QUEUE` 第 22 行与第 24/53 行的轮次自相矛盾；`DECISIONS:41` 的 product_type 矛盾未随 R-15 修订。

另有 5 项**上轮未覆盖、本轮仍未被识别**的风险，其中 3 项为「丢钱/上不了线」级：加密列（APP_KEY/Crypt）迁移断点（N-1）、`requires_refund` 第二个只写不读的人工退款队列（N-2）、退款不回收短信包/流量包权益（N-3）。

**最小修正要求（下一轮可直接验收）**：

- [ ] `DECISIONS.md` ADR-001「影响」补 www 跨站 SSO 不在合并范围，并修订 `:41` 的 product_type 表述（对齐 R-15）；
- [ ] `C-IDN-025` 删除「Sanctum 无 TTL / 7 天」，改为「最长 24h + 空闲 3h（`config/sanctum.php:6-7`、`AppServiceProvider.php:143-166`），仍需即时吊销」；
- [ ] `MATRIX:52` 改为 6 条并逐条列出；`QUEUE` 轮次口径统一；
- [ ] B-2 补「连续 N 次失败 → 审计 + 管理端可见」能力/任务；B-3 把推荐四列写入 `P1-ETL-DESIGN`（或扩 R-13）；
- [ ] 新增 N-1/N-2/N-3 的能力或任务（加密列迁移、requires_refund 运营面、退款回收权益不变量）。

**报告写入**：`E:\caiwu\reconstruction\docs\reviews\review-P0-4.md`
