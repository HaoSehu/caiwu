---
reviewer: 冷启动复审会话（第 6 轮红队最终）
date: 2026-11-16
verdict: FAIL
---
# review-P0-10 — 第 6 轮红队最终复审

> 被审：`reconstruction/docs/` 7 份文档（02:14 快照）。本轮只读，代码核对只读 `backend/`。
> 判据：只列**真正阻碍进入 P1** 的问题（数字不自洽 / 证据编造 / 关键风险缺失），不挑措辞。

**总判**：上轮 5 处缺陷**修好 2.5 处，未闭环 2.5 处**，且本轮修正**新引入 2 处硬伤**（重复风险行 R-25、`mfa_secret 明文入库` 为伪证据）。按「数字必须严格自洽、证据不得编造」的硬标准，判 **FAIL**。

---

## 1. 上轮 5 处缺陷闭环验证

### 1.1 N-6 在 QUEUE 层是否落地 —— ⚠ 部分闭环
| 要求 | 实测 | 判定 |
| --- | --- | --- |
| `P1-ENCRYPTED-SECRETS` 扩展为多姿态 | `QUEUE.md:34` 已写「**四种失败姿态**」，点名 `LegacyEncrypted` **返回密文原文**、行号 `:25-26` 正确、覆盖 3 表 3 列 | ✅ |
| 点名 LegacyEncrypted 回退密文 | 已逐字命中「密文形似 Base64 会被当证件号展示，最难排查」 | ✅ |
| `C-OPS-011` 有落点 | `QUEUE.md:34` 末句「对应 `C-OPS-011`」 | ✅ |
| 列出 8 处存储点 | ❌ **未列**。QUEUE 只给「四种姿态」＋指向 `C-OPS-011` 的指针，8 处存储点清单仍只在 R-23；且 R-23 的「8 处」本身不准（见 §2.2） | ⚠ |
| 姿态分类正确 | ❌ QUEUE 把 `admin_users.mfa_secret` 列为第 ④ 种姿态；`C-OPS-011` 却断言它「不经 Crypt、明文入库」——两者互相矛盾，且后者是**伪证据**（见 §2.1） | ❌ |

### 1.2 N-7 在 QUEUE 层是否落地 —— ✅ 闭环
- `QUEUE.md:38` 新增 `P1-REQUIRES-REFUND-LIFECYCLE`，明确「对应 `C-BIL-031d`」；`QUEUE.md:35` 交叉指向它。
- 三件事齐备：① 明写 `OrderService.php:79-85` 是**确定路径**（先打标→置 CANCELLED）＋ `InvoiceRefundService.php:225-227` 要求 PAID；② 明写「**退款成功后必须清除 `requires_refund`**」＋「全仓无 `= false` 写入点」；③ 状态机「打标 → 处理中 → 已退款/已冲抵 → 清除」。
- 回源核实：`OrderService.php:80` 打标、`:85` 置 `CANCELLED`，属实；`InvoiceRefundService.php:224` `throw_if`、`:225` 条件、`:226` 异常，内容属实（行号漂移 1，可接受）。

### 1.3 P7-CUTOVER「指向旧域」是否已删 —— ✅ 已删
`QUEUE.md:37` 现写「`.env` 无 `ALIPAY_NOTIFY_URL`；`config/alipay.php:14` 为空串回退，实际由 `AlipayClient::resolveNotifyUrl` 逐笔拼接——**不得沿用「指向旧域名」的旧描述**」。`grep -n "旧域" QUEUE.md` 唯一命中是该句的**禁止性措辞**，不是被证伪的断言。DOMAIN-MODEL R-28 同口径。**闭环**。

### 1.4 「必须补齐」引导句数字 vs 表格行数 —— ❌ 仍不相等（上轮缺陷 #4 未修）
- `CAPABILITY-MATRIX.md:52` 引导句写「**9 条**」；
- 其下汇总表**恰 9 行**（`C-FIN-012b/015b/023b`、`C-BIL-009b/031b/031c/031d`、`C-OPS-004b/010`）；
- 但全矩阵带「【新系统必须补齐】」标记的能力实为 **10 条**（`grep -c "【新系统必须补齐"` = 10），**`C-OPS-011` 带标记却不在汇总表**。
- `RUNLOG.md:605` 声称「表格补 `C-OPS-011`、`C-BIL-031d`……核对表体」——**实际只补了 `C-BIL-031d`，`C-OPS-011` 未补入表**。引导句与表体都是 9，但相对真实清单 10 仍漏项，且 RUNLOG 的修正记录与事实不符。

### 1.5 R-23 与三处文档口径 —— ❌ 未统一，且残留旧行
| 位置 | 计数措辞 | 行号 | 判定 |
| --- | --- | --- | --- |
| `DOMAIN-MODEL.md:581` R-23 | 「三类失败姿态」（①~⑧ 明确为存储点） | `:25-26` 正确 | ✅ 本行已改对 |
| `CAPABILITY-MATRIX.md:417` C-OPS-011 | 「三类」 | `:25-26` | ✅（但 mfa 断言错，见 §2.1） |
| `DOMAIN-MODEL.md:583` **R-25** | 「**有三种**」正文 ①②③④ **四项** | **`:29-31`**（错） | ❌ **旧版本原样残留** |
| `QUEUE.md:34` | 「四种失败姿态」 | `:25-26` | ❌ 与「三类」冲突 |
| `RUNLOG.md:554/603` | 「四种」 | — | ❌ 与「三类」冲突 |

R-23 本行虽已统一为「三类」，但**R-25 是同一主题的重复行、且是修正前的旧文本**（三种/四项/错行号全在）。三处口径（三类 / 四种 / 三种）**并未统一**。`RUNLOG.md:606` 声称「统一为三类」——**未在 R-25 与 QUEUE 上执行**。

---

## 2. 反向攻击：新错误 / 编造 / 旧数字残留

### 2.1 【硬伤】`admin_users.mfa_secret 明文入库` 是伪证据
- 文档断言（`CAPABILITY-MATRIX.md:417`、`DOMAIN-MODEL.md:581` R-23）：「`admin_users.mfa_secret` **不经 Crypt**（仅 `$hidden`，**明文入库**）」；
- 实测：`app/Services/Auth/AdminMfaService.php:103` **`'mfa_secret' => Crypt::encryptString($secret)`**；`:230` `Crypt::decryptString($ciphertext)`；迁移注释 `2026_10_21_000026_add_mfa_columns_to_admin_users.php:12` 明写「mfa_secret：TOTP 密钥**经 Crypt 加密后的密文**」。
- 结论：`mfa_secret` **确有 Crypt 加密**（只是加密在 Service 层而非 Model cast）。文档所谓「无 cast = 明文」的推断是**错误且危险**的：它恰是 8 处存储点中最容易被漏掉的一处，却被文档**主动排除出风险范围**。同时 QUEUE 把 mfa 列为第 ④ 姿态，与「不经 Crypt」直接矛盾。
- 判据命中：**「某条证据编造」→ BLOCKER**。

### 2.2 【硬伤】`grep -rln "Crypt::encryptString" app/` 实测 **14 个文件**，文档称「8 处」
- 文档（`DOMAIN-MODEL.md:581`、`CAPABILITY-MATRIX.md:417`）：「至少 **8 处**存储点（`grep -rln ... 实测`）」；
- 实测 `grep -rln "Crypt::encryptString" backend/app/` = **14 个文件**。即便按「存储点」去重，也至少含 `services.provision_data.connection_secret`（`ProvisionService.php:1545`、`HandlesAdminUserServices.php:1366`）与 `admin_users.mfa_secret`（`AdminMfaService.php:103`）三处**未被 R-23 ①~⑧ 收录**的真实存储点。
- 「至少 8」字面不假，但冠以「grep 实测」即暗示等于 grep 结果，**与实测 14 不符**；且漏列 mfa，导致 §2.1 的错误顺势产生。

### 2.3 【硬伤】R-25 是 R-23 的重复行，风险总数 31 实为 30 个不同主题
- `DOMAIN-MODEL.md:581`（R-23）与 `:583`（R-25）**标题同为「加密列迁移断点」、正文同为 `Crypt`/`APP_KEY`/3 表 3 列**，是同一条风险的**新旧两版并存**；R-25 是修正前的旧文本（三种/四项/`:29-31`）。
- 后果：`grep -cE "^\| R-"` = 31、编号连续无跳号无重号**表面成立**，但**风险登记表里有 1 行是重复的陈旧副本**。这直接使「31 项风险」这一主口径失真（真实不同风险 = 30），也让「R-23 已改对」的结论被 R-25 的旧文本抵消。
- 判据命中：**「某个数字不自洽」→ BLOCKER**。

### 2.4 【中等】R-28 仍写「33 项 QUEUE 无任何切换条目」，而 QUEUE 现有 34 项且含 `P7-CUTOVER`
- `DOMAIN-MODEL.md:586` 首句原样为「**33 项** QUEUE 无任何『切换窗口 / 在途支付单 / 回调地址迁移』条目」；
- QUEUE 实测 34 项（`grep -cE "^\| P[0-9]-"` = 34），且 `QUEUE.md:37` `P7-CUTOVER` 内容正是这四项。
- `RUNLOG.md:613` 声称「改为『需设计：…』不再声称『无任何条目』」——**DOMAIN-MODEL 正文未改**，RUNLOG 记录了未发生的修正。
- 判据：旧数字（33 vs 34）残留 + 自斥句未消，属**上轮缺陷 #3 未修**。

### 2.5 主口径程序化求和
| 指标 | 文档值 | 实测 | 判定 |
| --- | --- | --- | --- |
| 能力总数 | 246 | 域内行 254 − §18 `C-EXT` 8 = 246；16 域分项自行相加 = 246 | ✅ |
| 风险总数 | 31 | R-01~R-31 连续无跳号/重号，**但 R-25 与 R-23 同主题重复** | ❌ 实为 30 个不同风险 |
| QUEUE 总数 | 34 | `grep -cE "^\| P[0-9]-"` = 34；PASS 2 / DOING 4 / TODO 20 / BLOCKED 8 = 34 | ✅ |
| 「必须补齐」计数 | 9 | 表 9 行，标记能力 10 条（漏 `C-OPS-011`） | ❌ |
| 旧数字残留（240/243/29/30/26 项） | — | 活跃文档零命中，仅 RUNLOG 历史条目保留（日志可接受） | ✅ |

### 2.6 指定 5 条证据逐条实测
| 断言 | 实测 | 判定 |
| --- | --- | --- |
| `LegacyEncrypted.php:25-26` = `catch (DecryptException) { return (string) $value; }` | `:25` catch、`:26` return，逐字命中 | ✅ 真实 |
| `grep -rln "Crypt::encryptString" app/` = 8 处 | 实为 **14 个文件** | ❌ 不符（§2.2） |
| `admin_users.mfa_secret` 无加密 cast | 无 cast 属实，**但 Service 层 `Crypt::encryptString` 加密**，「明文入库」为假 | ❌ 半真半假（§2.1） |
| `OrderService.php:79-85` 先打标再置 CANCELLED | `:80` 打标、`:85` 置 CANCELLED | ✅ 真实 |
| `InvoiceRefundService.php:225-227` 要求订单 PAID | `:224` `throw_if(`、`:225` 条件 `!== PAID`、`:226` 异常 | ✅ 真实（漂移 1） |

---

## 3. 独立判断：可否交付进入 P1

**否。** 下列问题会**直接误导 P1 的 API/数据模型设计**，不是措辞瑕疵：

1. **`mfa_secret` 被错误排除**：P1 若照 `C-OPS-011` 设计「不加密 mfa」，会与真实代码（Service 层 Crypt 加密）冲突；在 P5 ETL 中按文档处置会漏迁/错判这列密文。
2. **重复风险 R-25**：风险登记表含陈旧副本，「31 项」主口径失真；R-25 又带着已纠正的错误行号与「三种/四项」，任何以风险表为输入的下游都会读到互相矛盾的同一风险。
3. **「必须补齐」9 vs 10、R-28「33 项」**：两处均在上轮点名为 FAIL 硬项，本轮声称已修但**实际未改**（RUNLOG 记录了未发生的修正）。文档自身「已完成修正」的叙述不可信。

也就是说：**架构结论**确实已稳定（N-7、P7-CUTOVER、三项主数字的能力/队列两维都对），但**风险登记表与「必须补齐」子计数仍不自洽、且含一条伪证据**。按「数字严格自洽、证据不得编造」的交付标准，这不足以作为 P1 输入。

---

## 4. 非阻塞建议（不影响 FAIL 判定，但修完应顺手处理）
- `QUEUE.md:24` 报告链接写 `review-P0-1~6.md`，实际已到 `-8`（本轮 `-10`）；「已完成 5 轮」应更新为 6 轮。
- `LEDGER.md`「累计打回 5 轮」与第 1 轮「误判终止」的口径可再明确（终结合计？），非阻塞。
- R-31 与 `C-BIL-031d` 关于 `OrderService.php` 行号一写 `74-84`、一写 `79-85`，建议统一到 `75-85`（含注释与两处写入）。

---

## 5. 结论

**verdict: FAIL**

**做对的（本轮真正闭环）**
- N-7 任务层**完整落地**：`P1-REQUIRES-REFUND-LIFECYCLE` 生命周期 + 清除要求 + `C-BIL-031d`，且 `OrderService.php:79-85` 确定路径回源属实。
- `P7-CUTOVER` 的「旧域」断言**已彻底删除**，改为 `.env` 无键 + `resolveNotifyUrl` 逐笔拼接，DOMAIN/QUEUE 同口径。
- `LegacyEncrypted.php:25-26` 行号**已改对**（R-23、C-OPS-011、QUEUE 三处）。
- 能力 246、QUEUE 34 两维程序化求和**严格自洽**。

**判 FAIL 的四条硬理由**
1. **伪证据**：`admin_users.mfa_secret` 被断言「不经 Crypt、明文入库」，实测 `AdminMfaService.php:103` 用 `Crypt::encryptString` 加密（迁移注释亦证）——这是最易漏的加密存储点，却被排除出风险。
2. **重复风险 R-25**：与 R-23 同主题的陈旧副本仍在风险表中，带错误行号 `:29-31` 与「三种/四项」，令「31 项风险」实为 30 个不同主题、主口径失真。
3. **「必须补齐」9 vs 10 未修**：`C-OPS-011` 带标记却仍不在汇总表；RUNLOG 声称已补，实际未补。
4. **R-28「33 项 QUEUE 无任何…条目」未修**：QUEUE 现 34 项且含 `P7-CUTOVER`；RUNLOG 声称已改，正文未动。

**最小修正（下一轮可直接验收）**
- [ ] 删除 R-25 重复行或将 R-25 重定义为独立风险并重编号，使「31 项」对应 31 个**不同**风险；
- [ ] 修正 `mfa_secret` 表述：它**经 `Crypt::encryptString` 加密**（Service 层），列为第 ④ 存储点与第四种失败姿态（`AdminMfaService` catch→Log→null），全文档统一（R-23、C-OPS-011、QUEUE）；
- [ ] `grep -rln` 数字改为实测 **14 文件 / ≥9 存储点**，并把 `services.provision_data.connection_secret`、`admin_users.mfa_secret` 补入 R-23 清单；
- [ ] 「必须补齐」汇总表补 `C-OPS-011` 一行，计数 9 → **10**，并核对 `grep -c 【新系统必须补齐` = 10；
- [ ] `DOMAIN-MODEL.md:586` R-28 首句删「33 项 QUEUE 无任何…」，改为「需设计：…」（QUEUE 已 34 项且含 `P7-CUTOVER`）；
- [ ] 统一失败姿态口径为「三类/四类」择一并在 R-23、R-25、C-OPS-011、QUEUE、RUNLOG 五处一致；
- [ ] 同步 `QUEUE.md:24` 报告链接与轮次、`LEDGER` 打回轮数。

**报告写入**：`E:\caiwu\reconstruction\docs\reviews\review-P0-10.md`
