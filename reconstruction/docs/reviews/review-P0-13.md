---
reviewer: 冷启动复审会话（第 8 轮最终验收）
date: 2026-11-16
verdict: PASS
---

# P0 文档最终验收（第 8 轮）

冻结校验（sha256 前 8 位）全部与存档一致，本轮期间文档未改动：
ASSUMPTIONS `b533e353` / CAPABILITY-MATRIX `cb92c421` / DECISIONS `60c8adc8` / DOMAIN-MODEL `81b651ae` / LEDGER `5a856684` / QUEUE `d218c48f` / RUNLOG `e6889d57`。

## 1. 第 6 轮两条实质问题闭环验证

### (a) 失败姿态分类 —— 已闭环

`DOMAIN-MODEL.md:581`（R-23）已明确分为两类，原标题「三类」已改：

- **(A) 静默退化类**：解密失败不抛错、返回空值/原文。
- **(B) 显式抛错类**：`Crypt::decryptString` 的 `DecryptException` 向上抛。

逐处回源核实 4 个（要求 ≥3），全部与文档一致：

| 引用 | 文档断言 | 源码实况 | 结论 |
| --- | --- | --- | --- |
| `PluginConfigRepository.php:399-403` | `return []` | `:402` `catch (\Throwable) { return []; }` | 属实 |
| `ServiceStatusSyncService.php:849-853` | `return []` | `:852` `catch (\Throwable) { return []; }`（`readCachedConnection`） | 属实 |
| `ServiceTransformService.php:603-607` | `return $directConnection` | `:607` catch 分支 `return $directConnection;` | 属实 |
| `AdminMfaService.php:230-240` | `return null`（有 `Log::error`） | `:237` `return null;`，`Log::error('[管理员双因素] 密钥解密失败…')` 在 `:231` | 属实 |

**非阻塞观察**：R-23 该行标注「共 6 处实测」，但 A 类实际枚举 ①~⑦ 共 7 项；`QUEUE.md:34` 同样写「静默退化 6 处」而并列 7 项。属标签与枚举的 off-by-one，不影响两类姿态的实质区分，亦不在四项主口径内，不构成进入 P1 的阻碍。

### (b) R 引用错位 —— 已闭环

程序化扫描全部 7 个 `.md`：

- DOMAIN-MODEL 定义 R-01~R-30 共 **30 条**，`min=1 / max=30`，**无缺口、无重复**。
- 跨文档所有 `R-\d{2}` 引用：**无悬空引用**。
  - 扫描命中的 `R-00` 全部是 `ADR-001` 的子串误匹配（正则 `R-\d{2}` 命中 `ADR-001`），非真实引用。
  - 扫描命中的 `R-31` 仅出现在 `LEDGER.md:112`、`RUNLOG.md:609` 的历史叙述（「重编号 R-01~R-31」），记录的是已废弃的旧编号，不是指向现存风险。
- QUEUE 各任务的 R 主题逐条比对**全部匹配**：`P1-DEAD-TABLES`→R-19/R-20、`P1-FK-ORDER`→R-21、`P1-ENCRYPTED-SECRETS`→R-23、`P2-PROC-SUPERVISION`→R-10、`P4-INDEPENDENT-SITE`→R-17、`P1-ETL-DESIGN`→R-03；`P0-DOMAIN` 的 `R-01~R-30` 为范围表述。**无明显主题错配**。

## 2. 三项主口径严格相等

| 口径 | 命令 | 期望 | 实测 | 结果 |
| --- | --- | --- | --- | --- |
| 能力条 | `grep -cE '^\| C-[A-Z]{3}-[0-9]{3}[a-z]? \|'` | 254 | **254** | ✅ |
| 风险条 | `grep -c '^\| R-'` | 30 | **30** | ✅ |
| 任务条 | `grep -cE '^\| P[0-9]-'` | 34 | **34** | ✅ |

程序化逐域求和（字符串前缀）：

```
C-FIN 31  C-BIL 38  C-CAT 24  C-PRV 9   C-UPS 8   C-IDN 26  C-NTF 9
C-TKT 8   C-CNT 10  C-SVC 17  C-PLG 6   C-SMS 25  C-MKT 7   C-REF 7
C-OPS 13  C-AUT 8   C-EXT 8
合计 = 254；减去 §18 补充项 8 条 = 246
```

- DOMAIN-MODEL 域表 16 个有能力的域相加：31+38+24+9+8+26+9+8+10+17+6+25+7+7+13+8 = **246**。
- CAPABILITY-MATRIX 自称总数 = **246**（`:49`、`:51`、`:581`），DOMAIN-MODEL `:89`、`:596` 亦为 246。
- 三者严格相等（16 域表 = 矩阵自称总数 = 246 = 254−8）。`platform` 无业务能力、不计入 16，口径自洽。
- 风险编号 R-01~R-30 连续无重复，已在上节确认。

## 3. 5 条证据抽查（全部真实，无编造）

| # | 证据 | 实况 | 结论 |
| --- | --- | --- | --- |
| 1 | `LegacyEncrypted.php:25-26` → `catch (DecryptException) { return (string) $value; }` | `:25` `} catch (DecryptException) {` `:26` `return (string) $value;` | ✅ 精确 |
| 2 | `AdminMfaService.php:103` → `Crypt::encryptString` | `:103` `'mfa_secret' => Crypt::encryptString($secret),` | ✅ 精确 |
| 3 | `grep -rln "Crypt::encryptString" backend/app/ --include=*.php \| wc -l` = 14 | 输出 **14** | ✅ 精确 |
| 4 | `OrderService.php:79-85` → 打标 + 置 CANCELLED | `:79-80` `requires_refund => true` 打标；`:85` `status => OrderStatus::CANCELLED` | ✅ 在区间内 |
| 5 | `InvoiceRefundService.php:225-227` → 要求订单 PAID | `:225` `throw_if(... (int) $order->status !== OrderStatus::PAID, ...)` | ✅ 精确 |

## 4. 格式

- **代码围栏/反引号完整性**：`grep -n '``' *.md`（排除 ```` ``` ```` 围栏）**零命中**，无损坏双反引号。围栏配对：DOMAIN-MODEL 8 个（偶数）、其余 0，全部闭合。
- **大表表头/分隔行列数**（抽查 CAPABILITY-MATRIX、DOMAIN-MODEL、QUEUE、LEDGER 全部表头）：

```
CAPABILITY  row25 4/4  row73 6/6  row113 6/6 ...
DOMAIN      row23 5/5  row69 6/6  row101 5/5 ...
QUEUE       row18 6/6  row75 4/4
LEDGER      row16 9/9  row24 5/5 ...
```

  所有表头与分隔行列数**一一相等**。
- **非阻塞观察**：`DOMAIN-MODEL.md:581`（R-23）数据行为 3 单元格，而表头为 4 列（`# | 风险 | 影响 | 处置`），渲染时「处置」列会空置、后两栏合并在第 3 格。内容完整可读，不影响信息正确性，属排版层面的小瑕疵，不构成格式损坏（表头/分隔行本身一致，反引号无损坏）。

## 5. 结论

**可交付，进入 P1。**

判定依据（严格执行四项，不加主观要求）：

1. 第 6 轮两条实质问题 **均闭环**：R-23 已区分「静默退化 / 显式抛错」两类，4 处回源全部属实；R 引用无悬空、无主题错配。
2. 三项主口径 **严格相等**：254 = 246 + 8、风险 30 条、QUEUE 34 条；16 域表相加 = 矩阵自称总数 = 246；R-01~R-30 连续无重复。
3. 5 条关键证据 **全部真实**，无编造。
4. 格式 **无损坏**：无反引号破坏，各表表头/分隔行列数一致。

四项全部满足，按判定标准给出 **PASS**。前述「6 处 vs 7 项」计数标签与 R-23 行 3 单元格排版两点，属可在 P1 顺手修的非阻塞瑕疵，不改变交付结论。
