---
reviewer: 冷启动复审会话（第一道第 5 轮）
date: 2026-11-16
verdict: FAIL
---

# review-P0-7 — 第一道第 5 轮复审（第 4 轮 6 条验证 + 红队 6 条验证 + 残留扫描）

> 审查对象：`reconstruction/docs/` 下 7 份冻结文档。
> 冻结核验：会话开始与结束各取一次 `md5sum`，两次完全一致：
> `AS 399e63aa…` / `CM e9ad4035…` / `DE 3410d23e…` / `DM 10ffc116…` / `LE 109bf892…` / `QU 5f18aa6f…` / `RU fe058bde…`。冻结成立。
> 代码核对点全部只读（`backend/`、`backend/plugins/`）。

---

## 1. 第 4 轮第一道 6 条验证

| # | 上轮问题 | 实测 | 判定 |
| --- | --- | --- | --- |
| **1** | N-4 未闭合（「12 域」「第 13 个」） | `grep -n "12 域\|第 13 个\|第13个" ASSUMPTIONS.md DECISIONS.md` → **零命中**（退出码 1，历史记录段亦无）。`ASSUMPTIONS.md:123` 已为「不新开第 17 个限界上下文…不计入 **16 个能力域**统计」；`DECISIONS.md:113` =「不新开第 **17** 个限界上下文（16 + 1 `platform`）」 | **已落实** |
| **2** | 「6 条 vs 7 条」不一致 | `CAPABILITY-MATRIX.md:52` 现写「**9 条**」；紧随表格 `:56-64` 逐行列出 **9 行**（012b/015b/023b/009b/031b/031c/031d/004b/010）。**但正文实际带「新系统必须补齐」标记的能力行是 10 行**（多出 `C-OPS-011`，`CM:417`）——引导句与表格自洽，却与正文不自洽 | **原 6/7 问题已消，但改成了新的 9/10 不一致** |
| **3** | R-28 误读第 ④ 级 | `backend/app/Services/Sms/SmsChannelService.php:18-22` 逐行：① 租户显式选择 → ② 租户路由 → ③ 全局路由 → **④ 抛 42207 —— 没有可用通道就不能发**；`:24-26` 明写「第 ④ 级是破坏性的、刻意的…旧实现『没有通道就用上游默认通道』…现在一律硬失败」。`DOMAIN-MODEL.md:588` 与 `CAPABILITY-MATRIX.md:369` 均已改为「④ 抛 42207 硬失败」，且补了「不得引入静默回落」 | **已落实（两处成文一致）** |
| **4** | R-26 臆断 `ALIPAY_NOTIFY_URL` | `grep -in alipay backend/.env` → **零命中**；`backend/config/alipay.php:14` = `'notify_url' => env('ALIPAY_NOTIFY_URL', '')`；`plugins/gateways/ali_pay/lib/AlipayClient.php:67-76` 空值时回退 `rtrim(config('app.url'),'/').'/api/v2/client/payment/alipay/notify'`。`DOMAIN-MODEL.md:586` 已改为「`.env` 中不存在该键…由网关插件逐笔传入」。**但 `QUEUE.md:37` 仍原样保留「`ALIPAY_NOTIFY_URL` 当前指向旧域」** | **部分落实（DOMAIN 已改，QUEUE 未改）** |
| **5** | R-27 遗漏 `###`+md5 legacy | `DOMAIN-MODEL.md:587` 现已写三层：① 保留 bcrypt；② **必须实现 `###`+md5 legacy 校验**（引 `AuthService.php:650`、`:1112`、`ClientLoginFlowService.php:87`）；③ 登录成功惰性 rehash（`&$needsPasswordRehash`）。回源：`AuthService.php:650` =「ZJMF 迁移用户（###md5）…」注释；`:1100-1107` 为 `verifyPassword` 先走 `LegacyPasswordVerifier`；`:1112` =「旧哈希（ZJMF ###md5）」注释；`ClientLoginFlowService.php:87` = 调用 `verifyClientPassword`；`:1169-1170` = `Hash::make` 惰性重写。三处引用真实。**但 `QUEUE.md:38` 仍只写「`users.password` 是 Laravel bcrypt…保留 bcrypt 校验 + rehash」，无 `###`+md5** | **部分落实（DOMAIN 已改，QUEUE 未改）** |
| **6** | LEDGER 台账失真 | ① 产物表 `:45-52`：CM 记 581（实 **586**）、DM 记 598（实 **600**）、RUNLOG 记 563（实 **646**）、LEDGER 记 138（实 **143**）、AS 208 ✅、QUEUE 77 ✅、DECISIONS 119 ✅；合计记 **2284**，实 **2379**（差 95）；`wc -c` 记 209,397，实 **221,814**。② 审查状态 `:129` 第 4 轮第二道仍写「**进行中**」，`:133` 仍写「红队**未出报告**」——而 `reviews/review-P0-6.md`（20,651 字节，verdict FAIL）已存在。③ `:131`「共 **5** 份 FAIL 报告」实际 6 份（P0-1~P0-6 全 FAIL）。④ 打回记录 `:103-109` 有 **7 行**（批次表列名要求 7 行，形式上满足），但缺「第 4 轮·第二道（红队）」。⑤ 批次表 `:19-20` 打回次数仍为 **0** | **未落实：行数表 4/7 错、审查状态仍停在红队未跑、报告数与打回记录均缺第 4 轮红队** |

**小结：6 条中 1、3 完全落实；2 改出新的 9/10 不一致；4、5 只改 DOMAIN-MODEL、QUEUE 原文未动；6 台账仍失真。**

---

## 2. 第 4 轮红队 6 条验证

| # | 红队要求 | 实测 | 判定 |
| --- | --- | --- | --- |
| **B-2 告警三处齐备** | 矩阵能力 + 模型风险 + QUEUE 任务 | `CAPABILITY-MATRIX.md:416` `C-OPS-010`（★★，旧系统只回写字段）；`DOMAIN-MODEL.md:581` `R-30`；`QUEUE.md:40` `P1-ALERTING` | **已闭环（三层齐备）** |
| **「两项→9 条」** | 引导句数字 = 表格行数 | `CM:52`「9 条」vs 表格 `:56-64` **9 行** → 自洽。**但正文 `CM:417` 的 `C-OPS-011` 同样带「新系统必须补齐」标记却未进汇总表**，全量应为 **10 条**；`RUNLOG.md:553` 也自述「后因新增两条改为 9 条」，未把 `C-OPS-011` 计入 | **9=9 自洽，但与正文 10 条互斥（新不一致）** |
| **R-23 扩展到四种失败姿态** | 含 `LegacyEncrypted` 返回密文 | `DOMAIN-MODEL.md:583` 标题写「有**三种**不同的失败姿态」，正文却编号 ①空串 ②`EncryptedApiSecret` ③`LegacyEncrypted` 回退密文 ④`mfa_secret`（**四个编号**）；处置段又写「区分**三类**失败姿态」；`RUNLOG.md:554` 自述「重写为**四种**失败姿态」。回源 `LegacyEncrypted.php:23-27` 确为 `catch (DecryptException) { return (string) $value; }`，行为描述属实。**且红队 §5 / 最小修正第 4 条要求「列全 12 列 / 9 表」，现文档仍只列 settings + api_keys + mfa_secret + LegacyEncrypted 3 表**；`message_deliveries.payload_encrypted`（`MessageRepository.php:104/151` 抛异常）、`message_configurations.configuration_encrypted`（`:83/96` 抛异常）、4 张 `*_plugin_*`/`service_connection_snapshots` 的 `secret_json`（`PluginConfigRepository.php:399-402` catch→`return []`）**全部未入 R-23** | **姿态描述已补「回退密文」但计数自相矛盾；9 表/12 列未扩展** |
| **R-18 改 5 张并移出 sms_channels** | QUEUE `P1-DEAD-TABLES` 同步 | `DOMAIN-MODEL.md:577` 标题「**5 张表**」，表名 `schedule_run_logs`/`message_logs`/`message_recipients`/`gateway_logs`/`experience_templates`，并注明 `sms_channels` 已移出；`QUEUE.md:30` 同为「**5 张**」且同 5 个表名，并显式写「`sms_channels`/`sms_channel_routes` 不在此列」 | **已落实（两处一致）** |
| **R-26 的「26 项 QUEUE」删除** | — | `DOMAIN-MODEL.md:586` 现为「**33 项** QUEUE」；全文 `grep "26 项"` 仅剩 RUNLOG 历史记录（`:465`、`:557`） | **已落实** |
| **R-29 / R-30 证据真实** | `OrderService.php:74-84`、`InvoiceRefundService.php:225-227` | R-29 引 `OrderService.php:74-84`：实测 `:73-85` 分支内 `:79-81` 打 `requires_refund=true`、`:85` 置 `CANCELLED`（注释 `:74-77` 解释保持账单 PAID）。`InvoiceRefundService.php:224-227` 实测 `throw_if($order && status !== PAID, '当前订单状态不支持退款')`，行号逐字命中。R-30 引 `MixPaymentService.php:300-301`，实测 `last_replay_error` 在 `:300`、`last_replay_at` 在 `:301` | **证据真实** |

**小结：6 条中 B-2、R-18、R-26「26 项」、R-29/R-30 证据落实；R-23 只补了一半（缺 9 表/12 列且「三种/四种」自斥）；「9 条」与正文 10 条互斥。**

---

## 3. 数字一致性实测（程序化）

```
grep -cE '^\| C-[A-Z]{3}-[0-9]{3}[a-z]? \|' CAPABILITY-MATRIX.md  → 254
grep -c '^| C-EXT-' CAPABILITY-MATRIX.md                          → 8      （254 − 8 = 246）
grep -c '^| R-' DOMAIN-MODEL.md                                   → 31
grep -cE '^\| P[0-9]-' QUEUE.md                                   → 33
```

| 指标 | 文档自称 | 实测 | 判定 |
| --- | --- | --- | --- |
| 能力总条数 | 246（CM:49/:51、DM:89/:597、QUEUE:21/:22/:58、LEDGER:19/:94/:138、RUNLOG:240/:248） | 254 − 8 = **246** ✅ | 一致 |
| 逐域分项 | 31/38/24/9/8/26/9/8/10/17/6/25/7/7/13/8（CM:50、DM 域表） | 程序逐域：FIN 31 / BIL 38 / CAT 24 / PRV 9 / UPS 8 / IDN 26 / NTF 9 / TKT 8 / CNT 10 / SVC 17 / PLG 6 / SMS 25 / MKT 7 / REF 7 / OPS 13 / AUT 8；**程序求和 = 246** ✅ | 一致 |
| DOMAIN-MODEL 域表 16 行 | 16 行相加 | 程序解析域表 16 行：**246** ✅（`platform` 行为「不适用」，不计） | 一致 |
| 三处是否同一数字 | 246 = 246 = 246 | 矩阵 246、域表 246、各文档自称 246 ✅ | **严格相等** |
| 风险行数 | 31（QUEUE:22「R-01~R-30 + R-09b」） | `grep -c '^| R-'` = **31**；编号 R-01…R-30 + R-09b 无缺号无重号。**但 `R-30` 被插在 `R-21` 与 `R-22` 之间**（`DM:581`），排序异常（不影响计数） | 一致（排序待整理） |
| QUEUE 项数 | 33（QUEUE:57） | `grep -cE '^\| P[0-9]-'` = **33** ✅ | 一致 |
| QUEUE 状态分布 | PASS 1 / DOING 4 / TODO 20 / BLOCKED 8 = 33 | 逐行 awk 统计 = **PASS 1 / DOING 4 / TODO 20 / BLOCKED 8 = 33** ✅ | 一致 |
| LEDGER 产物行数 | 2284（LEDGER:52/:54） | `wc -l` = 208/586/119/**600**/143/77/**646** = **2379**；CM/DM/RUNLOG/LEDGER 四项各差 5/2/83/5 行 | **不一致** |
| RUNLOG 5.1 产物表 | DM 537 / DECISIONS 111（RUNLOG:259-260） | 实 600 / 119 | 不一致（同属「实测回执」，历史段但仍写实测值） |

**结论：能力 / 风险 / QUEUE 三个主口径严格自洽且三项能力数 246=246=246；失败集中在 LEDGER 与 RUNLOG 的行数「实测」表。**

---

## 4. 「修一处留一处」残留扫描

用 `grep -rn` 扫 240/243/251/23 项/26 项/6 张/驱动默认/指向旧域/2284/537/111 等旧值（排除 RUNLOG 明确标注的历史轨迹段）：

| # | 残留 | 位置 | 性质 |
| --- | --- | --- | --- |
| **L-1** | **`ALIPAY_NOTIFY_URL` 当前指向旧域** | `QUEUE.md:37`（`P7-CUTOVER`） | 第 4 轮已判定为臆断，DOMAIN-MODEL:586 已改，**QUEUE 未改**——与本轮任务 §1-#4 直接冲突 |
| **L-2** | `users.password` 是 Laravel bcrypt…保留 bcrypt + rehash（无 `###`+md5） | `QUEUE.md:38`（`P1-PASSWORD-HASH`） | 第 4 轮要求三层，R-27 已改，**QUEUE 未改** |
| **L-3** | 「`sms_channels`/`sms_channel_routes` 运行时在用」无「live 0 行 / 无维护入口」限定 | `QUEUE.md:39`（`P1-SMS-CHANNEL`） | 红队 §4.5 / 最小修正第 2 条要求改口径；`DOMAIN-MODEL.md:588` 已补「live 0 行」，QUEUE 未补 |
| **L-4** | `P1-ENCRYPTED-SECRETS` 仍只列 `settings`/`api_keys`/`mfa_secret`，无 `LegacyEncrypted`、无 9 表/12 列 | `QUEUE.md:34` | 红队最小修正第 4 条明确要求扩列；R-23 改宽后 **QUEUE 未同步**（`grep -c LegacyEncrypted QUEUE.md` = 0） |
| **L-5** | `P0-APP-INVENTORY` 仍 `TODO`「**已初步取到** 58 条…需与 `v2-client.php` 165 路由做覆盖比对」 | `QUEUE.md:41`（并 `:52` 以其为前置阻塞 P6） | 与 `ASSUMPTIONS.md:154/:204`「**已完成盘点**（57 条命中，见 §17.5）」、`LEDGER.md:96`「已盘点」、`CAPABILITY-MATRIX.md:538`「与 **141** 条去重路由比对，57 命中」正面冲突；「165」是 `Route::` 行数口径，实际比对基准是 141 |
| **L-6** | 「23 项风险」行无更正注记 | `RUNLOG.md:241` | 第 4 轮 X-8 明确要求追加 23→31 更正（N-6 同标准）；现仍为「23 项风险」，无注记 |
| **L-7** | 台账行数 581/598/563/138、合计 2284 | `LEDGER.md:45-52`、`:54` | 自述「实测」但与 `wc -l` 实测（586/600/646/143，合计 2379）不符 |
| **L-8** | 审查状态「第 4 轮·第二道 进行中」「红队未出报告」「共 5 份 FAIL」 | `LEDGER.md:129`、`:133`、`:131` | `review-P0-6.md` 已落盘（FAIL，20.6 KB），应为 6 份 FAIL、第 4 轮两道均 FAIL |
| **L-9** | 「9 条必须补齐」汇总表漏 `C-OPS-011` | `CAPABILITY-MATRIX.md:52` vs `:56-64` vs `:417` | 正文 10 条标记 vs 汇总 9 条 |
| **L-10** | R-23 标题「三种失败姿态」与四个编号 / 处置「三类」并存 | `DOMAIN-MODEL.md:583` | 与 `RUNLOG.md:554`「四种失败姿态」互斥 |

另核对但**未命中**（历史轨迹段属预期保留，不计残留）：`MATRIX:52` 的「6 条」已消失；QUEUE 的「待第 3 轮」「26 项」已消失；`AS/DECISIONS` 的「12 域」「第 13 个」已消失；`DOMAIN-MODEL` 无「驱动默认」（仅 RUNLOG 历史段引用）。

---

## 5. 格式

- `grep -n '``' reconstruction/docs/*.md`：仅命中 `DOMAIN-MODEL.md` 的 8 行（`:43 :67 :260 :264 :384 :388 :460 :522`），全部为 ``` 代码围栏，4 对齐全。
- 单反引号损坏检测（逐行剥离代码块后检查剩余反引号）：7 文件 **bad_lines = 0**。
- **新发现**：`CAPABILITY-MATRIX.md:148` 表格单元以「`… → **清除****`」结尾，出现四连星号 `****`，渲染后会在「清除」后多出一个孤立 `*`。属 Markdown 加粗闭合错误（7 文件中仅此 1 处）。
- 其余格式无异常。

---

## 6. 新发现问题

| # | 问题 | 位置 | 影响 |
| --- | --- | --- | --- |
| **N-1** | 第 4 轮点名的两处臆断只改了 DOMAIN-MODEL，QUEUE 原文未动（`ALIPAY_NOTIFY_URL` 指向旧域、bcrypt-only） | `QUEUE.md:37`、`:38` | 同一事实在文档间仍相反；QUEUE 是 P1/P7 排期依据，照旧口径实现会重复上轮被否的错误 |
| **N-2** | R-23 的收口仍停在 3 个列族 + 3 张 `LegacyEncrypted` 表，红队要求的 9 表/12 列未落；`message_deliveries`/`message_configurations`/4 张 `secret_json` 表仍未入册；`P1-ENCRYPTED-SECRETS` 亦未同步 | `DOMAIN-MODEL.md:583`、`CAPABILITY-MATRIX.md:417`、`QUEUE.md:34`；代码 `MessageRepository.php:104/151`、`MessageConfigurationRepository.php:83/96`、`PluginConfigRepository.php:399-402` | ETL 按现文档执行，仍会漏迁 91 条投递载荷、33 条消息场景配置、195 条连接凭据等加密列；「解密失败」的第三种形态（catch→`[]`）未建模 |
| **N-3** | 「9 条必须补齐」与正文 10 条互斥（漏 `C-OPS-011`） | `CAPABILITY-MATRIX.md:52` vs `:56-64` vs `:417` | 与上轮「6 vs 7」同类：改汇总表但没回头数正文标记数 |
| **N-4** | LEDGER 审查状态仍停在「第 4 轮红队进行中」，报告数 5 而非 6，打回记录缺第 4 轮红队，批次表打回次数仍 0 | `LEDGER.md:19-20`、`:103-109`、`:129`、`:131`、`:133` | 台账是验收依据；按现台账会误判「红队尚未运行」，也无法从台账还原真实打回次数 |
| **N-5** | `P0-APP-INVENTORY` 仍 `TODO` 且写「已初步取到、待比对」，与三处「已完成」相反 | `QUEUE.md:41`、`:52`；`ASSUMPTIONS.md:154/:204`；`LEDGER.md:96`；`CAPABILITY-MATRIX.md:538` | P6 被一个实际已完成的任务 BLOCKED；且「165 路由」与「141 去重路由」两个比对基准未说明口径 |
| **N-6** | RUNLOG `:241` 的「23 项风险」未按第 4 轮 X-8 追加更正注记（当前实为 31） | `RUNLOG.md:241` | 违反 N-6 已确立的「单向日志不改写但须追加更正」标准，同一标准未对 X-8 执行 |
| **N-7** | R-30 插在 R-21 与 R-22 之间 | `DOMAIN-MODEL.md:581` | 编号顺序不连续（R-21 → R-30 → R-22），检索与引用易误读 |
| **N-8** | `C-BIL-031d` 加粗未闭合（`****`） | `CAPABILITY-MATRIX.md:148` | 渲染出一个孤立星号 |

---

## 7. 结论

**verdict: FAIL**

### 已真正落实的（回源逐行确认）

- **N-4 完全闭合**：`ASSUMPTIONS.md:123`、`DECISIONS.md:113` 均为「第 17 个 / 16 个能力域」，`grep "12 域|第 13 个"` 零命中。
- **R-28 改准**：`SmsChannelService.php:18-22` 第 ④ 级确为「抛 42207」，`DOMAIN-MODEL.md:588` 与 `CAPABILITY-MATRIX.md:369` 两处成文一致，并补了「不得静默回落」。
- **R-26 在 DOMAIN-MODEL 改准**：`.env` 无 `ALIPAY_*` 键、`config/alipay.php:14` 空串回退、`AlipayClient.php:67-76` 回退 `APP_URL`——结论与代码一致；「26 项 QUEUE」已删。
- **R-27 在 DOMAIN-MODEL 改准**：三层（bcrypt + `###`md5 + 惰性 rehash）与 `AuthService.php:650/:1100-1107/:1112`、`ClientLoginFlowService.php:87`、`:1169-1170` 逐条对得上。
- **B-2 三层齐备**：`C-OPS-010` + `R-30` + `P1-ALERTING`。
- **R-18 为 5 张且 QUEUE 同步**，`sms_channels` 已移出。
- **R-29 / R-30 证据真实**（`OrderService.php:73-85`、`InvoiceRefundService.php:224-227`、`MixPaymentService.php:300-301`）。
- **主数字严格相等**：能力 246（254 − 8 C-EXT）= 域表 16 行程序求和 246 = 各文档自称 246；风险 31 行；QUEUE 33 项且 PASS 1 / DOING 4 / TODO 20 / BLOCKED 8 完全吻合。
- **格式**：反引号无损坏（仅合法代码围栏）。

### 判 FAIL 的硬理由（按严重度）

1. **LEDGER 台账仍失真**（第 4 轮第 6 条的主诉）：`LEDGER.md:45-54` 行数表 4/7 错、合计 2284 vs 实 2379；`:129`/`:133` 仍称红队「进行中/未出报告」，而 `review-P0-6.md` 已落盘且 FAIL；`:131` 报告数 5 应为 6；`:103-109` 打回记录缺第 4 轮红队；`:19-20` 打回次数仍 0。
2. **两处被否证据在 QUEUE 原样复活**：`QUEUE.md:37`「`ALIPAY_NOTIFY_URL` 当前指向旧域」、`:38`「bcrypt-only」——「修一处留一处」的典型。
3. **R-23 扩宽未完成**：9 表/12 列的加密列族（`message_deliveries`、`message_configurations`、4 张 `secret_json` 表）仍未入册，`QUEUE.md:34` 也未同步；且同一行内「三种」与四个编号、「三类」并存。
4. **「9 条」与正文 10 条互斥**（漏 `C-OPS-011`），属上轮「6 vs 7」的同类复发。
5. **APP 盘点状态自相矛盾**：`QUEUE.md:41` 仍 TODO「初步取到」，而三处文档写「已完成（57/58 命中）」。
6. **RUNLOG:241 未按 N-6 标准追加 23→31 更正**（X-8 遗留）。

### 最小修正清单（下一轮可直接验收）

- [ ] `QUEUE.md:37` 删除「指向旧域」，改为「`.env` 未配置 `ALIPAY_NOTIFY_URL`，`AlipayClient` 回退 `APP_URL` 拼接，生产值需人工核实」；
- [ ] `QUEUE.md:38` 补 `###`+md5 legacy 校验（对齐 `DOMAIN-MODEL.md:587`）；
- [ ] `QUEUE.md:34` 扩到 9 表/12 列并点明 `LegacyEncrypted` 回退密文、4 张 `secret_json` 表 catch→`[]`；`DOMAIN-MODEL.md:583` 统一为「四种」或把 ②④ 从「失败姿态」改写为「列族」；
- [ ] `CAPABILITY-MATRIX.md:52` 改「10 条」，汇总表补 `C-OPS-011` 一行；
- [ ] `LEDGER.md` 行数表按 `wc -l`（586/600/646/208/143/77/119，合计 2379）重测；`:129` 第 4 轮第二道改 **FAIL**；`:131` 改「6 份 FAIL」；打回记录补第 8 行（第 4 轮·第二道）；批次表打回次数改为真实值；
- [ ] `QUEUE.md:39` 改「机制在位、live 0 行、无维护入口」；`:41` 的 `P0-APP-INVENTORY` 改 PASS 或注明「已完成盘点，仅剩覆盖比对」并统一 141/165 口径；
- [ ] `RUNLOG.md:241` 追加「更正（2026-11-16）：风险 23 → 31」；
- [ ] `DOMAIN-MODEL.md:581` 把 R-30 移到 R-29 之后（或重编号）；
- [ ] `CAPABILITY-MATRIX.md:148` 修正 `**清除****` 的加粗闭合。

以上仍属订正与措辞，不动任何架构结论；全部改准后可判 PASS。
