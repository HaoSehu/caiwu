---
reviewer: 冷启动复审会话（第一道第 4 轮）
date: 2026-11-16
verdict: FAIL
---

# review-P0-5 — 第一道第 4 轮复审（N-1~N-6 + 红队 4 处修正 + R-23~R-28 证据）

> 审查对象：`reconstruction/docs/` 下 7 份冻结文档。
> 冻结核验：本次会话开始（01:40）与结束（01:41）两次 `md5sum` **完全一致**：
> `AS 7af426c5…` / `CM 64aa8aa3…` / `DE 3bea407b…` / `DM 7a84cbca…` / `LE fe3e117d…` / `QU 62ae7ad7…` / `RU cd68e37a…`。冻结成立。

---

## 1. N-1~N-6 验证

| # | 上轮问题 | 实测 | 判定 |
| --- | --- | --- | --- |
| **N-1** | 域表 finance 28（实 31）、identity 25（实 26），16 行合计 236 ≠ 总数 | `DOMAIN-MODEL.md:71` = **31**、`:76` = **26**；16 行逐项 = 31/37/24/9/8/26/9/8/10/17/6/25/7/7/11/8，相加 = **243**；文档自称总数已是 **243**（`CM:49/:51`、`DM:89/:595`、`QUEUE:21/:58`、`LEDGER:19/:127`、`RUNLOG:240`）；矩阵逐域实测同为 243（减 §18 的 8 条 C-EXT = 243） | **已落实（且已随能力数 240→243 同步重算）** |
| **N-2** | §17.1 标题仍「83 路由」 | `CAPABILITY-MATRIX.md:440` =「管理端，Arco Design Vue，**81 路由** / 70 页面 / 34 E2E」；全文再无「83 路由」 | **已落实** |
| **N-3** | RUNLOG `:113` 83 path、`:240` 14 项风险 | `RUNLOG.md:113` =「**81 path**」；风险数行现为 `:241`「23 项风险」（原 `:240`，因上段插入而位移）。注：当前实际风险为 **29**，该行是第 3 轮时点的历史值，`RUNLOG.md:487` 已记录「风险 23 → 29」 | **已落实**（口径可自洽，见 §6-X8 建议） |
| **N-4** | 领域总数三口径（12/16/17 行） | 主口径已统一：`DM:37-41`「16 个有业务能力的域 + 1 个纯横切 `platform`，域表 17 行」；`CM:552` §18 标题「16 个能力域」、`:567` 写明「域数口径（唯一）」；`CM:565`「避免新增第 17 个能力域」；`QUEUE:22`、`LEDGER:19` 均「16 个能力域（域表 17 行含 platform）」。**但两处残留**：`ASSUMPTIONS.md:123`「不计入 **12 域**统计」；`DECISIONS.md:113`「不新开**第 13 个**限界上下文」（按现口径应为第 17 个） | **部分落实** |
| **N-5** | `MixPaymentService.php:305-308` 漂移 | `CAPABILITY-MATRIX.md:121`（C-BIL-009b）已改为 `MixPaymentService.php:300-301`；实测 `last_replay_error` 在 `:300`、`last_replay_at` 在 `:301`，`save()` 在 `:303` | **已落实** |
| **N-6** | RUNLOG 残留「金额列 47 个」，须追加更正条目 | `RUNLOG.md:175` 原句保留（单向日志不改写），`:176` 已追加「**更正（2026-11-16，双审后）**：初稿写『47 个金额类列』是错的；实测 `decimal(12,2)` 共 **56 列**……」 | **已落实** |

**小结：6 条中 5 条完全落实，N-4 残留两处口径不一致。**

---

## 2. 第 3 轮红队 4 处错误的修正验证

| # | 红队指出的错误 | 现状 | 判定 |
| --- | --- | --- | --- |
| 1 | `C-IDN-025` 原写「Sanctum 无 TTL」属编造 | 已改为准确表述（`CM:245`）：「旧系统**有** token 过期与空闲超时（`config/sanctum.php:6` `expiration=1440` 分钟=24h；`AppServiceProvider.php:144-166` idle 超时自动 `delete()`），但**封禁动作本身不吊销已签发 token**：`EnsureClientAuthenticated.php:26-28` 只在下次请求时拒绝（403）……**注：不是「Sanctum 无 TTL」——它有 24h 过期与 idle 超时；缺的是「禁用即吊销」**」。回源核对：`sanctum.php:6` `expiration => env(...,1440)`、`:7` `idle_timeout 10800`；`AppServiceProvider.php:141-166` 为 `authenticateAccessTokensUsing` 块（`:157` `$accessToken->delete()`）；`EnsureClientAuthenticated.php:27-28` 为 status 判定 + 403。**行号区间起点各漂 1~3 行（144 vs 141、26 vs 27），事实成立** | **已改准** |
| 2 | 「两项必须补齐」写小 | 已改为表格逐条列出，**表内 7 行**（012b/015b/023b/009b/031b/031c/004b），与 `grep "新系统必须补齐"` 的 7 个 ID 一致。**但**引导句 `CM:52` 仍写「其中 **6 条**是……」；`RUNLOG.md:463` 更在同一句内自相矛盾：「实际已 **6 条**（…共 **7 条**）」 | **未改准（数字仍少 1）** |
| 3 | QUEUE 轮次表述不统一 | `QUEUE.md:22`「第 1~3 轮双审 FAIL…待第 4 轮复审」、`:24`「已完成 3 轮…待第 4 轮复审」、`:60`「3 轮均 FAIL…待第 4 轮复审」。全文 `grep "待第 3 轮"` **零命中** | **已落实** |
| 4 | 数字侧无问题（自述） | 本轮独立复测见 §4：能力 243=243、风险 29=29、QUEUE 33=33、状态分布一致 | **自述成立** |

**小结：4 处中 3 处改准，第 2 处（补齐条数）把 2 改成 6，但实为 7，仍未改准。**

---

## 3. 新增风险 R-23~R-28 证据核查

| 风险 | 文档声称 | 回源实测 | 判定 |
| --- | --- | --- | --- |
| **R-23** 加密列迁移断点 | `Setting.php:145-146` 解密失败 `catch (\Throwable) { return ''; }`；`:125` 加密、`:144` 解密；`api_keys.secret_ciphertext`、`admin_users.mfa_secret` | `Setting.php:125` = `ENCRYPTED_PREFIX.Crypt::encryptString($raw)`；`:144` = `Crypt::decryptString(...)`；`:145` = `} catch (\Throwable) {`；`:146` = `return '';`。`SENSITIVE_KEYS`（`:28-36`）含 `alipay_private_key`/`alipay_public_key`/`sms_access_key`/`sms_secret_key`/`email_password`。`2026_11_11_000001_create_api_keys_table.php:33` 有 `secret_ciphertext`；`2026_10_21_000026_add_mfa_columns_to_admin_users.php:12,33` 明写「TOTP 密钥经 Crypt 加密」 | **证据真实（逐行命中）** |
| **R-24** `requires_refund` 只打标不退款 | `RetryFailedProvisionCommand.php:38` 注释「只标记不退款」；管理端无筛选 | `:38` =「打标是幂等纯标记写入（无资金动作、无上游调用，**只标记不退款**）」；`:47` 为 `--stale-minutes` 选项；`:188-199` 为 `markStalePendingInvoices` docblock 与查询（含 `:203 where('requires_refund', false)`）。`ListInvoicesRequest.php` 与 `frontend-admin-v4/src` 中 `requires_refund` **零命中** | **证据真实** |
| **R-25** 退款不回收权益 | `InvoiceRefundService.php:91` 白名单含 `UPGRADE`；`SmsPackTransaction::TYPE_REVOKE` 无调用方 | `:89-92` `in_array(... [NEW_PURCHASE, RENEW, **UPGRADE**], true)`，`UPGRADE` 在 `:91`。`grep -rn TYPE_REVOKE backend/app/` 仅 2 处：`Models/SmsPackTransaction.php:39`（常量定义）、`Resources/.../SmsPackTransactionResource.php:25`（文案映射）。`InvoicePaidOrchestrator.php:46/49` 有 `UPGRADE_KIND_TRAFFIC_PACKAGE` / `UPGRADE_KIND_SMS_PACKAGE`，`ServiceTrafficPackageService.php:181/248/358` 使用 `OrderType::UPGRADE` | **证据真实** |
| **R-26** 切流/在途一致性 | 「`ALIPAY_NOTIFY_URL` 指向旧域名」（`DM:585`；`QUEUE:37` 重复「当前指向旧域」） | `config/alipay.php:14` = `'notify_url' => env('ALIPAY_NOTIFY_URL', '')`；**`backend/.env` 中无任何 `ALIPAY_*` 键**（`grep -in alipay backend/.env` 零命中），`.env.example:230` 为注释行；`plugins/gateways/ali_pay/lib/AlipayClient.php:65-77` 在为空时回退到 `config('app.url') . '/api/v2/client/payment/alipay/notify'`，而 `.env:4 APP_URL=http://127.0.0.1:8000`。**「指向旧域名」在本仓库无任何依据** | **证据不实**（切流风险本身成立，但该句是臆断） |
| **R-27** 口令哈希兼容 | 「`users.password` 是 Laravel **bcrypt** 哈希」（`DM:586`）；`QUEUE:38` 同口径 | 仓库中 **不存在 `backend/config/hashing.php`**（`backend/config/` 只有 24 个配置文件，无 hashing.php），无法据代码确认 driver；`Hash::check` 仅说明走框架默认。**更重要的是**：`User.php:64`/`AdminUser.php:38` 是 `'password' => 'hashed'`，但 `AuthService.php:1100-1109` 先走 `LegacyPasswordVerifier`，`ZjmfLegacyPasswordVerifier.php:18-25` 明确处理 `###` + 32 位 md5 的旧哈希，成功后置 `$needsPasswordRehash=true`，`AuthService.php:1169-1170` 惰性重写为 `Hash::make`。即存量里**确有一批非 bcrypt 的 md5 口令** | **前提不完整/不可验证**：bcrypt 无仓库依据，且遗漏了更致命的 `###`md5 兼容要求（R-27 的处置「保留 bcrypt + rehash」不足以覆盖） |
| **R-28** 短信通道维护缺失 | `sms_channels`/`sms_channel_routes` 存在；`SmsChannelService.php:36-140` 有「显式选择 → 租户路由 → 全局路由 → **驱动默认**」解析链；管理端维护路由已删 | 表存在（`2026_11_12_000001_create_sms_service_tables.php:168-205`）；`SmsChannelService.php` 187 行，class 在 `:36`，`resolveForSend` `:47`、`resolveExplicit` `:73`、`resolveByRoutes` `:93`、`matches` `:132`。**但解析链是**：① 租户显式选择 → ② 租户路由 → ③ 全局路由 → **④ 抛 42207 硬失败**；类注释 `:20-27` 明写「第 ④ 级是破坏性的、刻意的：旧实现『没有通道就让上游用它自己配的默认通道』……现在没有通道一律硬失败」。**「驱动默认」这一级不存在，且正是被刻意删除的行为**。管理端控制器确已删除（`Controllers/Admin/V2/Sms/` 下无 `SmsChannelController.php`） | **部分不实**：表/服务/删控制器为真；「驱动默认」为假（`CM:366` 与 `DM:587` 两处都写错） |

**小结：R-23/R-24/R-25 证据逐行属实；R-26 的「指向旧域名」、R-28 的「驱动默认」为两处不实陈述；R-27 的前提在仓库中无法证实且遗漏了 legacy md5 路径。**

---

## 4. 数字一致性实测

| 指标 | 文档自称 | 实测命令与结果 | 判定 |
| --- | --- | --- | --- |
| 能力总条数 | 243（CM:49/:51、DM:89/:595、QUEUE:21/:58、LEDGER:19/:127、RUNLOG:240） | `grep -cE '^\| C-[A-Z]{3}-[0-9]{3}[a-z]? \|' CM` = **251**；`grep -c '^| C-EXT-'` = **8**；251 − 8 = **243** ✅ | **一致** |
| 逐域分项 | 31/37/24/9/8/26/9/8/10/17/6/25/7/7/11/8 | 逐域实测：FIN 31 / BIL 37 / CAT 24 / PRV 9 / UPS 8 / IDN 26 / NTF 9 / TKT 8 / CNT 10 / SVC 17 / PLG 6 / SMS 25 / MKT 7 / REF 7 / OPS 11 / AUT 8 / EXT 8 = 251 ✅ | **一致** |
| DOMAIN-MODEL 域表 16 行 | 16 行相加 = 243 | 逐行取数相加 = **243**（含 `platform` 行为「不适用」，不计入 16 行） | **一致** |
| 风险行数 | 29（QUEUE:22「R-01~R-28 + R-09b」） | `grep -c '^| R-' DM` = **29**；编号 R-01~R-28 连续无跳号 + R-09b ✅ | **一致** |
| QUEUE 项数 | 33（QUEUE:57 自称实测 33） | `grep -cE '^\| P[0-9]-' QUEUE` = **33** ✅ | **一致** |
| QUEUE 状态分布 | PASS 1 / DOING 4 / TODO 20 / BLOCKED 8 = 33（QUEUE:57） | 逐行统计 = **PASS 1 / DOING 4 / TODO 20 / BLOCKED 8 = 33** ✅ | **一致** |
| 跨域调用点 | 12（QUEUE:22、RUNLOG:241、DM §5） | DM §5 表 12 行 ✅ | **一致** |
| 财务不变量 | 15（QUEUE:22） | §2.1.1 表 11 数据行 + §2.1.2 写口边界表 4 行 = 15（口径为合并计数，与上轮同判） | **不判错** |
| 领域数量 | 16 + 1 platform（DM:37-41、CM:552/:567、QUEUE:22、LEDGER:19） | 主口径一致；残留 `AS:123`「12 域统计」、`DE:113`「第 13 个限界上下文」 | **两处残留** |
| 补齐项条数 | CM:52「6 条」 | 表内 **7 行**；`grep -c "新系统必须补齐"` 的 7 个唯一 ID = 7 | **不一致（少 1）** |

---

## 5. 格式

- `grep -n '``' reconstruction/docs/*.md`：仅命中 `DOMAIN-MODEL.md` 的 8 行（`:43 :67 :260 :264 :384 :388 :460 :522`），全部为 ``` 代码围栏，4 对齐全。
- 单反引号损坏检测（`grep -nP '(?<!`)``(?!`)'`）：7 文件 **零命中**。
- 其余 6 份文档 `` 计数 = 0。
- **通过。**

---

## 6. 新发现问题（若有）

| # | 问题 | 位置 | 影响 |
| --- | --- | --- | --- |
| **X-1** | R-28 与 C-SMS-025 把通道解析链写成「显式选择 → 租户路由 → 全局路由 → **驱动默认**」。实际第 ④ 级是**抛 42207 硬失败**，且类注释明写「旧实现『没有通道就用上游默认通道』是**刻意删除**的行为」 | `DOMAIN-MODEL.md:587`（R-28）、`CAPABILITY-MATRIX.md:366`（C-SMS-025） | 把「刻意 fail-closed 的设计」写成「有兜底默认」，与全项目的 fail-closed 立场相反；P1 若照此实现会重新引入「不知从哪家进货就先把货发了」的成本失控风险 |
| **X-2** | R-26 与 QUEUE 写「`ALIPAY_NOTIFY_URL` 当前指向旧域名」。实测 `.env` 中无任何 `ALIPAY_*` 键，`config/alipay.php:14` 默认为空，`AlipayClient.php:65-77` 回退到 `APP_URL`（`http://127.0.0.1:8000`） | `DOMAIN-MODEL.md:585`、`QUEUE.md:37` | 证据是臆断（切流需切换回调地址的结论仍成立，但理由不成立），属「把推断写成事实」 |
| **X-3** | R-27 的前提「`users.password` 是 Laravel bcrypt」在仓库中无法验证（**无 `backend/config/hashing.php`**），且遗漏了 `ZjmfLegacyPasswordVerifier` 的 `###`+md5 存量路径与 `AuthService.php:1169` 的既有惰性 rehash | `DOMAIN-MODEL.md:586`、`QUEUE.md:38` | 新系统只保留 bcrypt 校验仍会让那批 md5 用户登录失败；这是比「bcrypt cost 不同」更硬的上线阻塞 |
| **X-4** | 「新系统必须补齐」引导句写 **6 条**，紧跟的表列 **7 条**；`RUNLOG.md:463` 同一句内「实际已 6 条（…共 7 条）」自相矛盾 | `CAPABILITY-MATRIX.md:52`、`RUNLOG.md:463` | 上轮红队点名「把问题写小」，修完仍少算 1 条 |
| **X-5** | 域数口径残留两处旧表述：「不计入 **12 域**统计」（AS:123）、「不新开**第 13 个**限界上下文」（DE:113，按现口径应为第 17 个） | `ASSUMPTIONS.md:123`、`DECISIONS.md:113` | N-4 的「单一口径」未完全闭合，P1 拆包时仍会出现 12/13/16/17 四种说法 |
| **X-6** | LEDGER「本批产物清单（实测行数）」整表过期：CM 记 504（实 **581**）、DM 记 485（实 **598**）、RUNLOG 记 303（实 **563**）、AS 记 198（实 **206**）、LEDGER 记 121（实 **132**）、QUEUE 记 55（实 **77**）、合计 1666（实 **2157**）；「审查执行状态」仍写「第 2 次…进行中」；打回次数仍记 0 | `LEDGER.md:45-51`、`:117-122`、`:19` | 台账自称「实测」，实际全部过期，属于同类数字失真；台账是验收依据，失真会误导后续审计 |
| **X-7** | A-08「`app_flutter` 的 API 调用清单**未取证**」与 `CAPABILITY-MATRIX.md` §17.5/§19、`RUNLOG` §补充取证 3（58 条去重路径、57 条命中）直接冲突 | `ASSUMPTIONS.md:152-158`、`LEDGER.md:95` | 同一事实在文档间相反，违反 A-08 自身「若不成立须改写」的要求 |
| **X-8** | `RUNLOG.md:241`「23 项风险」与当前 **29** 不一致（`:487` 已记录「风险 23 → 29」，但该行本身未加更正注记） | `RUNLOG.md:241` | 按 N-6 的同一标准（单向日志不改写但须追加更正），这里也应补一条注记 |

---

## 7. 结论

**verdict: FAIL**

已确认落实的：

- **N-1 完全落实**：finance=31、identity=26，16 行相加 = 243 = 文档自称总数 = 矩阵实测总数（251 − 8 条 C-EXT）。
- **N-2 落实**：§17.1 标题已是 81 路由。
- **N-3 落实**：RUNLOG `:113` 已 81 path、风险数行已 23（并有 23→29 的后续记录）。
- **N-5 落实**：`MixPaymentService.php:300-301` 正确。
- **N-6 落实**：`:176` 已有「更正（2026-11-16，双审后）」条目。
- **红队 4 处中的 1、3 已改准**：`C-IDN-025` 现在准确表述「有 24h + idle 超时，缺的是禁用即吊销」；QUEUE 轮次三处统一为「待第 4 轮」。
- **三项数字自洽**：能力 243 = 243、风险 29 = 29、QUEUE 33 项且状态分布 PASS 1 / DOING 4 / TODO 20 / BLOCKED 8 完全吻合。
- **格式**：无反引号损坏，通过。
- **R-23 / R-24 / R-25 证据逐行属实**。

判 FAIL 的四条硬理由：

1. **N-4 未完全落实**：`ASSUMPTIONS.md:123` 仍写「不计入 12 域统计」、`DECISIONS.md:113` 仍写「第 13 个限界上下文」，与唯一口径「16 + platform（17 行）」冲突。
2. **红队错误 #2 未改准**：`MATRIX:52` 引导句「6 条」vs 表列 7 条，`RUNLOG:463` 句内自相矛盾——上轮点名「把问题写小」，本轮仍少算 1 条。
3. **R-28 / C-SMS-025 证据不实**：把解析链第 ④ 级写成「驱动默认」，实际是**抛 42207 硬失败**，且该兜底是类注释明示「破坏性的、刻意删除」的行为，两处成文（`DM:587`、`CM:366`）。
4. **R-26 / R-27 证据不成立**：`ALIPAY_NOTIFY_URL` 在 `.env` 中并不存在（「指向旧域名」无依据）；`users.password 是 bcrypt` 无法从仓库验证（无 `config/hashing.php`），且遗漏了确定存在的 `###`+md5 legacy verifier——后者才是更硬的上线阻塞。

另附台账层面的新失真（不单独构成 FAIL，但同一批必改）：`LEDGER.md` 的行数表/审查状态/打回次数全部过期（合计 1666 vs 实际 2157），`ASSUMPTIONS.md` A-08「app_flutter 未取证」与已完成的 58 条盘点正面冲突。

**最小修正清单（下一轮可直接验收）**

- [ ] `CAPABILITY-MATRIX.md:52` 改为「7 条」；`RUNLOG.md:463` 同步去掉句内矛盾；
- [ ] `ASSUMPTIONS.md:123`「12 域统计」→「16 个能力域统计」；`DECISIONS.md:113`「第 13 个限界上下文」→「第 17 个（`verification` 并入 `identity`）」；
- [ ] `DOMAIN-MODEL.md:587` 与 `CAPABILITY-MATRIX.md:366` 删除「→ 驱动默认」，改为「① 租户显式选择 → ② 租户路由 → ③ 全局路由 → ④ 无可用通道即抛 42207（刻意 fail-closed，不回落上游默认通道）」；
- [ ] `DOMAIN-MODEL.md:585` 与 `QUEUE.md:37` 的「`ALIPAY_NOTIFY_URL` 指向旧域名」改为可证陈述（如「`.env` 未配置 `ALIPAY_NOTIFY_URL`，`config/alipay.php:14` 为空，`AlipayClient` 回退到 `APP_URL` 拼接的后端回调路径；切流必须显式设置并保留旧地址窗口」）；
- [ ] `R-27`/`P1-PASSWORD-HASH` 补 `###`+md5 legacy 兼容（`ZjmfLegacyPasswordVerifier.php:18-25`、`AuthService.php:1100-1119`、`:1169-1170`），并删掉无仓库依据的「bcrypt」断言或改注「框架默认（`config/hashing.php` 缺失，按 Laravel 12 默认 bcrypt）」；
- [ ] `LEDGER.md` 行数表与审查状态刷新到当前实测值；`ASSUMPTIONS.md` A-08 改写为「已完成盘点，见 CAPABILITY-MATRIX §17.5」；`RUNLOG.md:241` 追加一条 23→29 的更正注记。

以上均为**订正与措辞**，不推翻任何架构结论；六项全部改准后可判 PASS。
