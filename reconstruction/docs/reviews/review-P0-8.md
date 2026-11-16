---
reviewer: 冷启动复审会话（第二道第 5 轮，红队）
date: 2026-11-16
verdict: FAIL
---

# review-P0-8 — 第 5 轮红队复审（N-6/N-7 入册 + 第 4 轮 6 条修正 + 反向攻击）

> 被审：`reconstruction/docs/` 7 份文档，01:58 快照（单次采样，本轮只读，文档已冻结）。
> 代码核对均为只读（`backend/`）。行号以当前工作区为准。

**总判**：第 4 轮点名的 6 条修正，**4 条改对、2 条只改了一半或改出新错**；N-6/N-7 在「风险」与「能力」两层已入册且质量不低，但**任务层缺失/陈旧**（`C-OPS-011`、`C-BIL-031d` 均无 QUEUE 落点）。另有 3 处**本轮修正新引入的不一致**（9 vs 10、三种 vs 四种、33 项自斥）。按判定标准判 **FAIL**。

---

## 1. N-6 / N-7 入册完整性

### N-6 `LegacyEncrypted` 返回密文

| 要求 | 实测 | 判定 |
| --- | --- | --- |
| R-23 扩展到多种失败姿态 | `DOMAIN-MODEL.md:583` 标题写「**有三种**不同的失败姿态」，正文却用 `①②③④` 列了 **4 项**（空串 / EncryptedApiSecret 抛错 / LegacyEncrypted 回退密文 / MFA） | ⚠ **标题与正文自斥**（详见 §3） |
| 点明 3 表 3 列 | 逐字命中：`users.id_card`、`verification_histories.id_card`、`sms_message_recipients.recipient`；`User.php:47`、`VerificationHistory.php:28`、`SmsMessageRecipient.php:81` 回源属实 | ✅ |
| 有对应能力 `C-OPS-011` | `CAPABILITY-MATRIX.md:417` 存在，★★，内容覆盖 3 表 3 列 + `EncryptedApiSecret` | ✅ |
| 有对应 QUEUE 任务 | **无**。`grep -n "OPS-011" QUEUE.md` 零命中；唯一相关任务 `P1-ENCRYPTED-SECRETS`（`QUEUE.md:34`）**仍是第 3 轮原文**：只列 `settings` / `api_keys.secret_ciphertext` / `admin_users.mfa_secret` 三个列族，只提「解密失败静默返回空串」，**完全没提 `LegacyEncrypted`、没提「回退密文」、没提 3 表 3 列** | ❌ **任务层陈旧** |
| 点明「密文像合法 Base64，会当证件号展示」 | 逐字命中：R-23「密文看起来像合法 Base64，会当证件号/手机号展示」；C-OPS-011 亦复述 | ✅ |

**结论**：N-6 的**风险层 + 能力层齐备且关键后果点到了**（Base64 这点是全文最有价值的一句）；但**任务层没有落点**——`C-OPS-011` 是一条悬空能力，P1 按 QUEUE 排期时执行的是 `P1-ENCRYPTED-SECRETS`，而它仍然只覆盖 3 个列族、仍然把失败姿态写成「只有空串」。按判定标准「任何一条只是提了一句而无可执行落点 = FAIL」，**N-6 判未完整入册**。

附带：`LegacyEncrypted.php:29-31` 这一行号引用**不准**。实测 `catch` 在 `:25`、`return (string) $value;` 在 `:26`，`:29-31` 是空行 + `set()` 起始。断言内容属实，行号漂移 3 行，R-23 与 C-OPS-011 两处沿用了同一错行号。

### N-7 `requires_refund`

| 要求 | 实测 | 判定 |
| --- | --- | --- |
| R-29 写清 ① 哪些订单状态组合一键退款不可行 | `DOMAIN-MODEL.md:589` 有「`InvoiceRefundService.php:225-227` 要求订单 PAID」+「不可行的给出替代路径（如手工冲抵）」，但**把已知路径写成了假设**：「**若某条路径**把订单置为 CANCELLED 再打标」 | ⚠ 见下 |
| ② 退款后必须清除标记 | 明写「退款成功后必须清除 `requires_refund`（否则自动续费永久失效）」 | ✅ |
| ③ 生命周期状态机 | 明写「打标 → 处理中 → 已退款/已冲抵 → 清除」 | ✅ |
| 有 `C-BIL-031d` | `CAPABILITY-MATRIX.md:148` 存在，★★，标题即含「清除」，并写明「全仓无 `= false` 清除点」「永久阻断 AutoRenewService」 | ✅ |
| 有 QUEUE 任务 | **无**。`grep -n "031d" QUEUE.md` 零命中；`P1-REQUIRES-REFUND`（`:35`）只写「对应 `C-BIL-031b`」，**无生命周期、无清除要求** | ❌ **任务层缺失** |

**核心精度问题（N-7 的「改偏」）**：`OrderService.php` 的实际行为是 `:79-81` 先置 `requires_refund=true`、`:85` 再把**订单**置 `CANCELLED`（账单留 PAID）。也就是说「订单 CANCELLED + 账单 PAID + 已打标」**不是假设，正是这条已知路径**。R-29 把它拆成 ②「账单保持 PAID 只打标」+ 后半句「若某条路径把订单置为 CANCELLED」，读起来像两条不同路径，**掩盖了第 4 轮红队已经点名的那条不可退款组合**。要求①「写清哪些组合不可行」因此只是形式上满足。

**证据核对**：`InvoiceRefundService.php:224-227`（文档写 225-227，漂移 1 行）`throw_if($order && status !== PAID)` 属实；`AutoRenewService.php:233-244` `hasBlockingRequiresRefundInvoice` 条件 `status=PAID && requires_refund=true` 属实；全仓确无 `requires_refund => false` 写入点（唯一 `= false` 是 `RetryFailedProvisionCommand.php:203` 的**查询条件**，非清除）属实。

**结论**：N-7 风险层三件事**写得比 N-6 完整**（②③ 都有），但同样**没有 QUEUE 落点**，且①被写成假设。**判未完整入册**。

---

## 2. 第 4 轮 6 条修正验证

| # | 要求 | 实测 | 判定 |
| --- | --- | --- | --- |
| 1 | B-2 告警三处齐备（`C-OPS-010` + R-30 + `P1-ALERTING`） | 矩阵 `:416` 有 `C-OPS-010`；`DOMAIN-MODEL.md:581` 有 R-30（含「连续 N 次 → activity_logs + 红点」）；`QUEUE.md:40` 有 `P1-ALERTING`（含同一规则）。三层齐备 | ✅ |
| 2 | 「两项→N 条」引导句与表格行数相等 | 引导句写 **9 条**，表体实测 **9 行**——字面 9=9 **相等**。**但**：全矩阵带「【新系统必须补齐】」标记的能力实为 **10 条**（`grep -c` 实测 10），`C-OPS-011` **不在**这张汇总表里。数字对上了，**清单漏了一条** | ⚠ **形式相等、实质漏项** |
| 3 | R-18 改 5 张、`sms_channels` 移出、R-28 保留非半死定性、QUEUE 同步 | R-18 `:577` 标题「5 张」且表内恰 5 张；括注「`sms_channels` 已移出，见 R-28」；R-28 `:588` 明写「这不是半死表，是运行时在用的能力缺口」；`QUEUE.md:30` 写「5 张」并显式排除 `sms_channels`/`sms_channel_routes` | ✅（措辞小瑕，见 §3） |
| 4 | R-26 的「26 项 QUEUE」已删 | 已删；`grep "26 项"` 仅残留于 RUNLOG 历史记录。R-26 现写「33 项 QUEUE」 | ⚠ 改出了新逻辑错误（见 §3.3） |
| 5 | 半死表定性冲突彻底解决 | R-18 不再含 `sms_channels`；R-28 定性唯一且与 QUEUE 一致。**冲突已解**。唯一残留：R-28/QUEUE 仍写「运行时在用」，而 live 0 行，未按第 4 轮要求改为「机制在位、live 0 行、无维护入口」 | ✅（实质解决，措辞未采纳） |
| 6 | R-26 改为「`.env` 无此键、由 `AlipayClient::resolveNotifyUrl` 逐笔拼接」 | R-26 **已改对**：`.env` 无 `ALIPAY_*` 键属实（仅 `.env.example:230` 注释行）；`config/alipay.php:14 = env('ALIPAY_NOTIFY_URL','')` 属实；`AlipayClient::resolveNotifyUrl`（`:67-78`）确有「config 优先、否则 `APP_URL` + `/api/v2/client/payment/alipay/notify`」逐笔拼接。**但** `QUEUE.md:37` `P7-CUTOVER` **仍写「`ALIPAY_NOTIFY_URL` 当前指向旧域」**——同一句被证伪的断言原封未动 | ❌ **只改了一半** |

---

## 3. 反向攻击：新错误 / 新矛盾 / 旧数字残留

### 3.1 「必须补齐」9 vs 实际 10 —— 与第 4 轮同型的漏项

`CAPABILITY-MATRIX.md:52` 引导句「其中 **9 条**是『新系统必须补齐』」，汇总表 9 行；但 `:417` `C-OPS-011` 自身也标了「【新系统必须补齐】」。`grep -c "【新系统必须补齐"` = **10**。新增 `C-OPS-011` 时**忘了并入汇总表并同步计数**。这与第 4 轮被打回的「6 vs 7」是**同一类错误**，只是从「数错行数」变成「新增项未入表」。P1 若按汇总表排期，会看不到加密列迁移校验。

### 3.2 R-23「三种失败姿态」正文列 4 项，且 C-OPS-011 又只说「三类」

同一事实在三处数字不同：
- `DOMAIN-MODEL.md:583`：「**有三种**不同的失败姿态：①…②…③…④」——**4 个编号**；
- `CAPABILITY-MATRIX.md:417`：`C-OPS-011` 写「**三类**失败姿态（空串 / 回退密文 / 抛错）」，**漏掉 MFA（log + null）**；
- `RUNLOG.md:554`：「R-23 重写为**四种**失败姿态」。

`AdminMfaService.php:222-239` 实测是第四种姿态：`catch (Throwable)` → `Log::error` → `return null`（fail-soft，不抛错也不回退密文）。文档既没把它算进 C-OPS-011 的「三类」，又在 R-23 正文用 ④ 单列。**修正引入的新不一致**。

### 3.3 R-26 的「33 项 QUEUE 无任何切换条目」自斥

把 26 改成 33 后，句子变成：「**33 项** QUEUE 无任何『切换窗口 / 在途支付单 / 回调地址迁移』条目」。而 `QUEUE.md` 恰有 **33 行**，其中第 37 行就是 `P7-CUTOVER`，内容正是「在途支付单清单、旧回调地址保留窗口、切换静默期、双写或对账补偿」。**同一份 33 项队列里既有该条目，文档又说它没有**。正确写法应是「修正前（32 项时）无此条目」或「其余 32 项无」。改数字时未重读整句。

### 3.4 证据真实性抽查（实测 ≥3 条）

| 断言 | 实测 | 判定 |
| --- | --- | --- |
| `MixPaymentService.php:300-301` 只回写 `last_replay_error` | 逐行命中（`:300` 赋值、`:301` `last_replay_at`） | ✅ 真实 |
| `InvoiceRefundService.php:225-227` 要求订单 PAID | 条件在 `:225`（`:224` 为 `throw_if(` 起），实质正确 | ✅ 真实（行号漂移 1） |
| `EncryptedApiSecret` 用于 `api_keys.secret_ciphertext` | `ApiKey.php:61` 命中；该 cast `get()` 不捕获、直接抛 DecryptException | ✅ 真实 |
| `LegacyEncrypted.php:29-31` `catch → return (string)$value` | 实际在 `:25-26`，`:29-31` 为空行与 `set()`；内容属实、行号错 | ⚠ 行号不准 |
| `SmsPackTransaction::TYPE_REVOKE` 全仓无调用方 | `:39` 定义 + `SmsPackTransactionResource.php:25` 文案映射，无业务调用 | ✅ 真实 |

**未发现凭空编造的 file:line 断言**；本轮新证据内容真实，唯一系统性瑕疵是 `LegacyEncrypted` 的行号漂移。

### 3.5 数字自洽（程序化求和）

| 指标 | 文档值 | 实测 | 判定 |
| --- | --- | --- | --- |
| 能力总数 | 246 | 域内行 **254** − §18 `C-EXT` **8** = **246**；分项 31/38/24/9/8/26/9/8/10/17/6/25/7/7/13/8 求和 = 246 | ✅ |
| 风险总数 | 31 | `^\| R-` 行 **31**（R-01~R-21 + R-09b + R-22~R-30），无跳号无重号 | ✅ |
| QUEUE 总数 | 33 | `^\| P[0-9]-` = **33**；状态 PASS 1 / DOING 4 / TODO 20 / BLOCKED 8 = 33 | ✅ |
| 旧数字残留（240/243/23/29/26/30/36） | — | 活跃文档（MATRIX/DOMAIN/QUEUE/DECISIONS/ASSUMPTIONS/LEDGER）**零命中**；仅 RUNLOG 历史条目保留旧值（属日志，可接受） | ✅ |
| 「必须补齐」计数 | 9 | 表 9 行，但带标记能力 10 条 | ❌（§3.1） |

**三项主口径 246 = 31 = 33 严格自洽**，这是本轮最干净的部分；破口只在「必须补齐」这一子计数。

### 3.6 其它不一致（非致命，但属本轮遗留）

- `QUEUE.md:34` `P1-ENCRYPTED-SECRETS` 仍称只有「空串」一种失败姿态、只列 3 列族——与 R-23/C-OPS-011 的新结论**直接矛盾**，且缺失第 4 轮要求的 12 列 / 9 表口径（`message_deliveries.payload_encrypted`、`message_configurations.configuration_encrypted`、`integration_plugin_configs/bindings.secret_json`、`supplier_plugin_bindings.secret_json`、`service_connection_snapshots.secret_json` 均未入册）。
- `LEDGER.md` 「审查执行状态」仍写第 4 轮第二道「进行中 / 未出报告」，但 `review-P0-6.md` 已落盘并判 FAIL——台账状态滞后一轮。
- `QUEUE.md:30` 与 R-28 仍用「运行时在用」（live 0 行），未采纳第 4 轮要求的「机制在位、live 0 行、无维护入口」。

---

## 4. 仍未被识别的风险

**本轮未发现新的 BLOCKER。** 已入册的 B-1~B-5、N-1~N-7、R-18~R-30 覆盖了 ack_pending、对账差异、referral 真源、跨站 SSO、VNC 守护、加密列、人工退款队列、退款回收、切流、口令哈希、告警等主干「丢钱/丢数据/上不了线」项；本轮独立回源未找到完全没被记录的新大类。

需要说明的是：**「加密列只覆盖 6 表、漏 3 表 6 列」不是新发现**——它在 `review-P0-6.md` 已被明确记录并要求列全 12 列 / 9 表，本轮只是**仍未落实**。同理 `P7-CUTOVER` 的旧域名断言也是上轮已证伪但未清干净。这些属于「未改对」，不属「未识别」，故不重复计入新 BLOCKER。

---

## 5. 结论

**verdict: FAIL**

### 做对的（有回源）

- **告警 B-2 三层彻底闭环**：`C-OPS-010` + R-30 + `P1-ALERTING` 三处齐备，规则一致。
- **半死表冲突真正解决**：R-18 精确到 5 张、`sms_channels` 移出、R-28 定性与 QUEUE 三处一致。
- **R-26 主条已改准**：`.env` 无键、`config/alipay.php:14` 空串回退、`AlipayClient::resolveNotifyUrl` 逐笔拼接，与代码逐行吻合。
- **三项主数字严格自洽**：能力 246、风险 31、QUEUE 33，程序化求和全部通过，活跃文档无旧数字残留。
- **N-6/N-7 的风险层与能力层质量不低**，尤其点明「密文像合法 Base64 会当证件号展示」这一最危险后果。

### 判 FAIL 的四条硬理由

1. **N-6 / N-7 任务层缺失**：`C-OPS-011`、`C-BIL-031d` 在 QUEUE 中无任何落点；`P1-ENCRYPTED-SECRETS` 仍是第 3 轮原文（只 3 列族、只「空串」），与 R-23 新结论矛盾。能力悬空 = 不可执行。
2. **「必须补齐」9 vs 10**：`C-OPS-011` 带标记却未入汇总表，引导句与表体虽都是 9，但漏项，与第 4 轮「6 vs 7」同型。
3. **P7-CUTOVER 仍写「`ALIPAY_NOTIFY_URL` 当前指向旧域」**：这句已被上轮证伪（`.env` 无此键），R-26 改了、QUEUE 没改，修正只做了一半。
4. **两处新引入的自斥**：R-23「三种」正文列 4 项 vs C-OPS-011「三类」vs RUNLOG「四种」；R-26「33 项 QUEUE 无切换条目」而 33 项里就有 `P7-CUTOVER`。

### 最小修正要求（下一轮可直接验收）

- [ ] `QUEUE.md` 新增/改造任务：`P1-ENCRYPTED-SECRETS` 补 `LegacyEncrypted` 3 表 3 列 + 「回退密文 ≠ 空串」+ 12 列/9 表清单，或新增独立 `P1-LEGACY-ENCRYPT-FIX` 对应 `C-OPS-011`；
- [ ] `P1-REQUIRES-REFUND` 补 `C-BIL-031d`：退款/冲抵成功后**清除** `requires_refund`，并写明生命周期状态机，或新增独立任务；
- [ ] 「必须补齐」汇总表补 `C-OPS-011` 一行，计数 9 → **10**，并核对 `grep -c 【新系统必须补齐` = 10；
- [ ] 统一失败姿态计数：R-23 标题与 C-OPS-011 均改为「**四种**（空串 / 回退密文 / 抛错 / MFA-log-null）」，并删去 R-23 中「三种」；
- [ ] `QUEUE.md:37` `P7-CUTOVER` 删「`ALIPAY_NOTIFY_URL` 当前指向旧域」，改为「未显式配置，由 `AlipayClient::resolveNotifyUrl` 按 `APP_URL` 逐笔拼接，生产值需人工核实」；
- [ ] R-26 的「33 项 QUEUE 无…」改为「修正前 32 项无…」，避免与 `P7-CUTOVER` 自斥；
- [ ] R-29 把「若某条路径把订单置为 CANCELLED」改为直指 `OrderService.php:73-85`（先打标、后置 CANCELLED 的确定路径）；
- [ ] `LegacyEncrypted.php:29-31` → `:25-26`（两处）；
- [ ] `LEDGER.md` 审查状态同步到第 4 轮第二道 FAIL、第 5 轮进行中。

**报告写入**：`E:\caiwu\reconstruction\docs\reviews\review-P0-8.md`
