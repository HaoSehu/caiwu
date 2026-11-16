---
reviewer: 冷启动复审会话（第一道第 3 轮）
date: 2026-11-16
verdict: FAIL
previous: FAIL（8 条打回）
---

## 1. 上轮 8 条打回项验证

审查窗口 01:15–01:25，期间对 7 份 md 做了两次 md5 采样，**完全一致**（见 §4），文档冻结成立。

| # | 要求 | 现状 | 判定 |
| --- | --- | --- | --- |
| 1 | VNC 解码器 115 → 42 | `DECISIONS.md:28` =「42 文件…（115 是整个 `console-v5/public/` 的文件总数）」；`CAPABILITY-MATRIX.md:489` =「42 文件 → 42/42 逐字节一致」；`ASSUMPTIONS.md:39` 同口径并补 57 文件路径集合说明 | **已落实** |
| 2 | 管理端路由 83 → 81 | `CAPABILITY-MATRIX.md:38` 已改「81 条静态 path（另有 1 条模板拼接）」；但 **`:425` §17.1 标题仍写「83 路由 / 70 页面 / 34 E2E」**；实测 `grep -h "path: '" .../admin/*.ts \| wc -l` = 81、反引号模板 1 条 | **未落实（残留 1 处）** |
| 3 | 金额列 47 → 56 | `DOMAIN-MODEL.md:166`、`:179` 均已改 56（其中 53 个按命名判断为金额），并注明 float/double = 0 | **已落实** |
| 4 | identity 域能力数与总数自洽 | `DOMAIN-MODEL.md:72` identity 由 21 改为 **25**，但实测矩阵 C-IDN 行 = **26**（C-IDN-001~025 + 004b）；`finance` 仍写 **28**，实测 C-FIN 行 = **31**（新增 012b/015b/023b 未计入域表）。域表 16 行相加 = **236**，与同表下方「共 240 条」及 `CAPABILITY-MATRIX.md:49/:51` 的 240 矛盾 | **未落实** |
| 5 | QUEUE 13→12、风险 8→实值；RUNLOG 同步 | `QUEUE.md:22` 已改「**12 个**跨域调用点、**23 项**风险（R-01~R-22，含 R-09b）」，与实测 12 行跨域表、23 行 R 表一致；但 `RUNLOG.md:240` 仍写「12 处跨域调用点、**14 项**风险」，`RUNLOG.md:113` 仍写「**83 path**」 | **部分落实（RUNLOG 未改）** |
| 6 | 网关接口 8 → 9 个方法 | `DOMAIN-MODEL.md:266` 已列 9 个方法名；实测 `grep -c "public function" PaymentGatewayInterface.php` = 9 | **已落实** |
| 7 | 悬空引用 B-03 | `ASSUMPTIONS.md:206` 已改为「`QUEUE.md` 中 `P0-VENDOR` 任务的 `composer install` 环境授权」；`grep "B-03"` 在 ASSUMPTIONS 零命中 | **已落实** |
| 8 | 文档冻结 | 01:15 与 01:25 两次 md5 完全一致（CM `e02b3a49…`、DM `7c45f19a…`、AS `6398fc06…`、QU `2a1ab409…`、RU `d6003f26…`、DE `3b056dfe…`、LE `36f4cc49…`） | **已落实** |

**小结：8 条中 5 条完全落实，3 条（#2 #4 #5）存在残留/回退。**

## 2. 文档间一致性复验

| 指标 | 自称 | 实测 | 判定 |
| --- | --- | --- | --- |
| 能力总条数 | 240（`CAPABILITY-MATRIX.md:49/:51`、`DOMAIN-MODEL.md:85`、`QUEUE.md:21/:51`、`LEDGER.md:19/:93/:127`、`RUNLOG.md:239/:247`） | `grep -cE "^\| C-[A-Z]{3}-[0-9]{3}[a-z]? \|"` = **248**；减去 §18 的 8 条 C-EXT = **240**。逐域：FIN 31 / BIL 35 / CAT 24 / PRV 9 / UPS 8 / IDN 26 / NTF 9 / TKT 8 / CNT 10 / SVC 17 / PLG 6 / SMS 24 / MKT 7 / REF 7 / OPS 11 / AUT 8 = **240** | 矩阵侧自洽；**`DOMAIN-MODEL.md` 域表 = 236，不自洽** |
| DOMAIN-MODEL 域表 vs 矩阵 | 表内 finance 28 / identity 25 | 矩阵 31 / 26；其余 14 行一致；总和 236 vs 240 | **不符** |
| 领域数量 | `DOMAIN-MODEL.md:37`「12 个业务域 + 2 个横切层…通用域 7 个」 | 同文件域表 **17 行** = 核心 2 + 支撑 3 + **通用 9** + 横切 3（`platform` 能力「不适用」，故有能力的域 = **16**）；`QUEUE.md:22`、`LEDGER.md:19` 写「16 域」；`CAPABILITY-MATRIX.md:537/:550` 写「12 域 / 第 13 个域」 | **三方口径不一（新发现遗留矛盾）** |
| 管理端路由 | 81（mat:38） | 81 静态 + 1 模板；但 mat:425 仍 83 | **不符** |
| 金额列 | 56（DM:166/:179） | 与上轮实测一致；`RUNLOG.md:175` 历史条仍 47 | 历史日志，可接受（但未加更正注记） |
| 风险项数 | 23（QUEUE:22） | `grep -cE "^\| R-[0-9]+[a-z]? \|"` = **23**（R-01~R-22 + R-09b） | QUEUE 一致；**RUNLOG:240 仍 14** |
| 跨域调用点 | 12（QUEUE:22、RUNLOG:240、DM §5） | 表 12 行 | **一致** |
| 财务不变量 | 15 条（QUEUE:22、LEDGER） | DM §2.1.1 表 14 行 + §2.1.2 写口边界表 4 行；不可机械复算 | 不判错（口径为合并计数） |
| QUEUE 行数/状态 | PASS 1 / DOING 4 / TODO 13 / BLOCKED 8 = 26 | `grep -cE "^\| P[0-9]-"` = 26；状态计数逐项吻合 | **一致** |
| ASSUMPTIONS 汇总 vs 正文 | A-01~A-10 共 10 行 | 正文 10 个 `## A-xx` 小节，编号全命中（正文顺序为 01/04/02/03/05…，与表序不同，非错误） | **一致** |
| C-OPS「只写不改」等自检 | 「未确认」3 处 | `grep -o 未确认` = 5 次，其中 3 处为条目内标注（C-FIN-027 / C-UPS-007 / C-IDN-001），另 2 次为「已确认（原『未确认』已撤销）」的表述 | **一致** |

## 3. 新增内容证据抽查（13 条）

| # | 引用 | 实测 | 判定 |
| --- | --- | --- | --- |
| 1 | `C-FIN-012b`：`grep -rn "ack_pending\|ACK_PENDING" routes/ app/Http/Controllers/` 零命中 | rc=1，零输出 | **命中** |
| 2 | `C-FIN-012b`：`PruneFinanceOperationsCommand.php:17`、`:47` 跳过该状态 | `:17` 注释「ack_pending…必须保留到人工处理，不参与 TTL 清理」；`:47` `->where('status','!=', FinanceOperation::STATUS_ACK_PENDING)` | **命中** |
| 3 | `C-FIN-015b`/`C-FIN-023b`：`grep -rniE "reconcil" routes/v2-admin.php` 零命中；`grep -n "ledger" routes/v2-admin.php` 零命中 | 两条均 rc=1 | **命中** |
| 4 | `C-FIN-024`/DM §2.1.1：`ReferralService` `:389`、`:705-706`、`:1117`、`:1129` 直写 `user_accounts.referral_*` 且用 float | `:389` frozen `round((float)…+$rewardAmount,2)`；`:705-706` available−/pending+ 两列 float；`:1117` frozen−、`:1129` available−，全部 float | **命中（4/4）** |
| 5 | `C-FIN-024`：`LedgerConsistencyCheck.php:26-32` 四列映射 | `:27-32` `REFERRAL_TYPE_TO_COLUMN` 四个 referral_* 列 | **命中（±1）** |
| 6 | DM §2.1.1：`AccountService.php:59-61` 拒现金放行 referral | `:59-61` `if (array_key_exists('cash_balance',...)) throw`，其余列放行 | **命中** |
| 7 | DM R-09：`VncRelayEnsureCommand.php:14-16`「不再注册到心跳任务，仅保留为手工」 | `:14-18` docblock，原句在 `:16`；全仓 `vnc:ensure-relay` 除命令自身零注册 | **命中（±2）** |
| 8 | `C-IDN-024`：`routes/v2-admin.php:163` = `PATCH /users/{user}/status` | 逐字命中 | **命中** |
| 9 | `C-SVC-016`/`C-SVC-015`/`C-SVC-017`：`:166` custom-hostnames、`:171` transfers、`:153-154`/`:177` tracking/operation-logs、`:151` remote-status、`:168` refresh-statuses | 全部逐行命中 | **命中** |
| 10 | `C-SVC-013`：`routes/v2-client.php:240-242` = 流量包 GET/quote/orders | 三行逐字命中，且 service 文件 `app/Services/ClientServiceConsole/ServiceTrafficPackageService.php` 存在 | **命中** |
| 11 | DM R-18：`ScheduleRunLogService.php:53`「V9-02 已停写」 | `:53` 原句存在（另 `:102`、`:312`、`:357` 同口径） | **命中** |
| 12 | DM R-21：`AutomationScheduleExpression.php:91-110` 静默回退默认值 | `:84-94` `normalizeTime()`：不合规即回落 `$defaultTime`/`'00:00:00'`；`:96-110` `isHeartbeatAlignedTime()` 要求 `minute % 15 === 0`；无日志无告警 | **命中（区间略宽，事实成立）** |
| 13 | `C-BIL-009b`：`MixPaymentService.php:305-308` 只回写 `details.last_replay_error`；`CoreScheduledTaskProvider.php:171` = `mix-restore-replay` | `last_replay_error` 实际在 `:300-303`（漂移 5 行）；`CoreScheduledTaskProvider` 的 `mix-restore-replay` task（`key:` 在第 172 行附近，注释块 168-174）存在 | **基本命中（行号漂移 5 行）** |
| 附 | `C-IDN-023`：两端 `.env:5`/`.env:6` 均 `.coyjs.cn`；`shared/runtime/session.ts:31-40` 非 HttpOnly 自述 | 逐行命中 | **命中** |

**结论：13 条新增引用 0 条编造**，2 条行号漂移 ≤5 行，不影响事实。

## 4. 格式完整性

- `grep -n '``' reconstruction/docs/*.md`：仅命中 `DOMAIN-MODEL.md` 的 8 行（`:39 :63 :256 :260 :380 :384 :456 :518`），全部为 ``` 围栏，4 对齐全，**无损坏的双反引号**。
- 其余 6 份文档 `grep -c '``'` = 0。
- **通过。**

## 5. 新发现的问题（若有）

| # | 问题 | 位置 | 影响 |
| --- | --- | --- | --- |
| N-1 | 域表未随新增能力同步：finance 28（实 31）、identity 25（实 26），16 行合计 **236**，与同表下「共 240 条」矛盾 | `DOMAIN-MODEL.md:67`、`:72`、`:85` | 上轮打回项 #4 未真正闭合，只是把 21 改成 25 而未重算 |
| N-2 | §17.1 标题仍写「83 路由」，与 §0 表的 81 冲突 | `CAPABILITY-MATRIX.md:425` | 上轮打回项 #2 未完全闭合 |
| N-3 | RUNLOG 未同步：`:113`「83 path」、`:240`「12 处跨域、14 项风险」 | `RUNLOG.md:113`、`:240` | 上轮打回项 #5 只改了 QUEUE；RUNLOG 自身无更正条目 |
| N-4 | 领域总数三口径：DM 正文「12 业务域 + 2 横切 / 通用域 7 个」vs 同文件域表 **17 行**（核心 2 / 支撑 3 / 通用 9 / 横切 3，其中 `platform` 能力「不适用」，故有能力的域 = 16）vs QUEUE/LEDGER「16 域」vs 矩阵 §18「12 域 / 第 13 个域」 | `DOMAIN-MODEL.md:37`、`CAPABILITY-MATRIX.md:537/:550`、`QUEUE.md:22`、`LEDGER.md:19` | 建模范围口径不唯一，P1 拆包时会产生歧义 |
| N-5 | `MixPaymentService.php` 引用行号漂移 5 行（`:305-308` → 实 `:300-303`） | `CAPABILITY-MATRIX.md:109`（C-BIL-009b） | 轻微，不影响事实 |
| N-6 | `RUNLOG.md:175` 仍留「金额列 47 个」，未加更正注记 | `RUNLOG.md:175` | 单向日志不可改写可接受，但建议追加一条更正条目 |

## 6. 结论

**FAIL。**

- 上轮 8 条打回项：**5 条完全落实**（VNC 42、金额 56、网关 9、B-03、冻结），**3 条残留**：
  - #2 路由 81 —— §17.1 标题仍 83；
  - #4 identity/域表自洽 —— identity 虽改 25 但实为 26，且 finance 仍 28（实 31），域表合计 236 ≠ 240；
  - #5 风险实值 —— QUEUE 已改 23，RUNLOG 仍 14 风险 / 83 path。
- 新增内容证据：13 条抽查 **0 编造**，2 条行号漂移 ≤5 行，可接受。
- 格式：无损坏反引号，通过。
- 新增矛盾：领域总数 12/16 双口径（N-4）。

剩余问题全部为**数字/口径订正**，不涉及重新取证，也不推翻任何架构结论；修完 N-1~N-4 后可直接判 PASS。
