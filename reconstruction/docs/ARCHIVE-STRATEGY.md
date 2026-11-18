---
status: draft-for-review
updated: 2026-11-16
owner: Claude Code 会话（编排 + 执行）
phase: P1
---

# ARCHIVE-STRATEGY — 数据归档策略

> **本文是 P1 的归档设计**。旧系统已有成熟的两阶段归档机制，新系统**必须保留其语义**，不得因重构而丢弃归档能力。
> 依据：《重构任务文档》第二节「归档：超保留期数据按月归档到冷存储，归档操作留审计，归档数据可恢复」；P1 要求「设计归档策略：保留期、冷存储路径、恢复方式（旧系统存在归档表与审计账本，不得直接丢弃）」。

---

## 1. 旧系统现状（取证）

`db:logs:archive-v2`（`DatabaseArchiveLogsV2Command.php`）是**高质量的归档实现**，新系统必须继承其设计而非重写：

| 项 | 旧实现 | 证据 |
| --- | --- | --- |
| 模式 | **两阶段**：暂存导出 `.part` → 校验 → 发布 manifest → **显式清除** | `DatabaseArchiveLogsV2Command.php:14`（`$description`） |
| 分阶段选项 | `--execute`（导出+校验+发布）/ `--purge`（源数据分块删除）/ `--cleanup`（清过期归档文件） | `:15-19` |
| **可恢复性校验** | `--restore-dry-run --batch-id=<id>`：「按 manifest 只读校验归档物可恢复性，**不导入数据**」 | `:17` |
| 保留期 | 可配（`--retain-days` / `--file-retain-days`），默认取后台设置 | `:20-21` |
| 白名单表 | `--table` 可重复指定，**只处理白名单表** | `:22` |
| 审计 | `archive_audit_logs`（552 行）：按批次记录表名、模式、行数、产出文件、**校验值** | `docs/DATABASE.md` 表注释 |
| 明细 | `archive_items`（0 行）：按批次记录源数据边界、导出删除进度、各阶段时间戳 | 同上 |
| 别名 | `db:archive-logs-v2` 保留为 alias，防运维脚本静默失败 | `:29` |

**关键设计优点（必须继承）**：

1. **导出与删除分离**：先导出并校验，再单独执行 purge。任一步失败不丢数据。
2. **manifest 驱动**：归档物有 manifest，`--restore-dry-run` 可只读验证可恢复性。
3. **批量审计**：批次级留痕（表名/行数/校验值/时间戳）。
4. **白名单**：只处理明确列出的表，避免误伤。

**已知不足（新系统需补）**：

| 不足 | 说明 |
| --- | --- |
| 只覆盖日志表 | 不覆盖业务数据（订单/账单/台账） |
| 冷存储路径硬编码 | 未抽象为可配置的存储后端 |
| 无自动化恢复演练 | 有 `--restore-dry-run` 但无定期执行与告警 |
| 无跨归档物查询 | 归档后查不到历史数据，需人工找文件 |

---

## 2. 新系统设计

### 2.1 保留期矩阵

| 数据类别 | 表（旧名） | 在线保留 | 归档保留 | 依据 |
| --- | --- | --- | --- | --- |
| **财务（永久）** | `finance_ledger_entries`、`finance_funding_lots`、`finance_consumptions`、`finance_refunds`、`finance_refund_allocations` | **永久** | — | 红线：财务数据可被独立脚本重算验证 |
| **交易（永久）** | `invoices`、`invoice_items`、`orders`、`payments`、`payment_callbacks`、`recharge_records` | **永久** | — | 同上 |
| **账户（永久）** | `finance_accounts`、`user_accounts`（referral 四列） | **永久** | — | 同上 |
| **审计（≥1 年在线）** | `activity_logs`、`archive_audit_logs` | 13 个月 | 永久（冷存储） | 任务文档：审计保留 ≥1 年 |
| **审计（≥1 年在线）** | `admin_login_logs` | 13 个月 | 永久 | 同上 |
| **日志（90 天）** | `api_call_logs` | 90 天 | 5 年 | 旧系统 90 天清理（`open-api-call-log-prune`） |
| **日志（6 个月）** | `gateway_logs`、`message_logs`、`message_recipients`、`message_delivery_attempt_logs` | 6 个月 | 3 年 | 排障需要 |
| **日志（3 个月）** | `schedule_run_logs`、`schedule_task_runs`、`integration_plugin_runtime_logs` | 3 个月 | 1 年 | 量大（28k+），排障价值递减 |
| **归档账本（永久）** | `archive_items` | 永久 | — | 元数据，量小 |

> **判定原则**：涉及钱的永不在线删除；涉及责任追溯的至少在线 13 个月。

### 2.2 冷存储布局

```
s3://caiwu-archive/<env>/<domain>/<table>/<yyyy>/<mm>/<batch_id>/
├── manifest.json          # 批次元数据（表名、行数、校验和、schema 版本、时间范围）
├── data.ndjson.gz         # 数据（每行一个 JSON 对象，NDJSON）
├── checksum.sha256        # data 的 sha256
└── schema.json            # 导出时的列定义快照（保证未来可解析）
```

**manifest.json 结构**：

```json
{
  "batch_id": "202611-0001",
  "env": "prod",
  "table": "activity_logs",
  "schema_version": "v1",
  "row_count": 32281,
  "min_id": 1,
  "max_id": 1192772,
  "time_range": { "from": "2025-10-01T00:00:00+08:00", "to": "2025-11-01T00:00:00+08:00" },
  "exported_at": "2026-11-16T03:00:00+08:00",
  "checksum": { "algorithm": "sha256", "value": "a3f2..." },
  "storage": { "backend": "s3", "path": "s3://caiwu-archive/prod/ops/activity_logs/2026/11/202611-0001/" },
  "restorable": true,
  "restore_verified_at": "2026-11-16T03:05:00+08:00"
}
```

**存储后端抽象**（新系统必须支持配置切换）：

| 后端 | 配置 |
| --- | --- |
| S3 兼容（阿里云 OSS / 腾讯 COS / MinIO） | `ARCHIVE_STORAGE_BACKEND=s3` + endpoint/bucket/credentials |
| 本地文件系统 | `ARCHIVE_STORAGE_BACKEND=fs` + `ARCHIVE_FS_ROOT=/var/archive` |

> 复用 P0 的 `plugin` 能力接口：`ObjectStorageProvider`（旧系统 `media.storage` 插件已具备）。

### 2.3 归档流程（四阶段，与旧系统对齐）

```
① 导出（export）
   - 按保留期筛选：WHERE created_at < now() - retain_days
   - 分块（chunk 1000 行）写 NDJSON → 压缩
   - 边写边算 sha256
   - 上传到 <storage>/.../data.ndjson.gz + checksum.sha256
   - 写 manifest.json（含 schema.json 快照）
   - 状态：staged

② 校验（verify）
   - 重新下载 data.ndjson.gz，计算 sha256 与 manifest 比对
   - 解析行数，与 manifest.row_count 比对
   - 抽样 100 行做「JSON 反序列化 + 字段完整性」检查
   - 通过 → status=published；失败 → 保留源数据，告警

③ 清除（purge）
   - **仅对 published 批次**执行
   - 按主键区间分块 DELETE（每块 1000 行，避免长事务）
   - 每块删除前复核：该块主键范围已在 manifest 的 [min_id, max_id] 内
   - 全部完成 → status=purged

④ 演练（drill，每月）
   - 随机选一个已 purged 批次
   - `restore --dry-run`：只读校验可恢复性（不导入）
   - 或 `restore --to-temp-db`：恢复到临时库，比对行数与校验和
   - 结果写入 RUNLOG；失败即告警
```

**关键约束（红线）**：

| # | 约束 |
| --- | --- |
| 1 | **财务与交易表永不执行 purge**（保留期矩阵中的「永久」类） |
| 2 | `purge` 只能对 `status=published` 的批次执行 |
| 3 | 每块删除前必须复核主键范围 |
| 4 | 归档操作**必须写审计**（`archive_audit_logs`） |
| 5 | 归档物删除（`cleanup`）只对已 `purged` 且超过文件保留期的批次 |
| 6 | **恢复演练失败即视为归档不可用**，必须告警并停止后续 purge |

### 2.4 CLI 设计

```bash
# 导出 + 校验（不删除）
./caiwu-etl archive export --table=activity_logs --retain-days=395 --json

# 清除已发布批次
./caiwu-etl archive purge --batch-id=202611-0001 --json

# 可恢复性校验（只读）
./caiwu-etl archive restore-check --batch-id=202611-0001 --json

# 恢复到临时库（演练）
./caiwu-etl archive restore --batch-id=202611-0001 --target-dsn="..." --dry-run

# 清理过期归档文件
./caiwu-etl archive cleanup --file-retain-days=1825 --json
```

> **为何用独立二进制 `caiwu-etl`**：P0 R-11 要求「迁移工具必须有独立的、显式的绕行通道，且不能与业务代码共用同一入口」。归档同属数据搬迁，同样适用。

### 2.5 调度

| 任务 | 频率 | 说明 |
| --- | --- | --- |
| `archive export`（日志类） | 每日 03:00 | 按保留期筛选 |
| `archive verify` | 紧随 export | 校验后发布 |
| `archive purge` | 每日 04:00 | 只处理 published |
| `archive cleanup` | 每月 1 日 | 清理超期归档文件 |
| **`archive restore-check`** | **每月 1 日** | **恢复演练（门禁第 9 条）** |
| 告警 | 连续 2 次失败 | 写 `activity_logs` + 管理端红点 |

> 对齐旧系统：`log-archive` / `log-capacity-guard` / `log-archive-health` 三个核心任务（P0 `C-AUT-*`）。

### 2.6 归档数据的可查询性（新系统增强）

旧系统归档后数据不可查（需人工找文件）。新系统应提供：

| 能力 | 设计 |
| --- | --- |
| 归档目录查询 | `GET /api/v1/admin/log-archives`（列表，含批次、表名、行数、时间范围、状态） |
| 归档内容抽样 | `GET /api/v1/admin/log-archives/{batch}/sample?limit=100`（从冷存储流式读前 N 行） |
| 恢复请求 | `POST /api/v1/admin/log-archives/{batch}/restore-requests`（异步任务，恢复到临时库） |

> **红队 P1 HIGH 修正**：原文档只写了「能力设计」，**未落到 OpenAPI**。上述三个端点已补入 `api/openapi.yaml`（`/admin/log-archives`、`/{batch}/sample`、`/{batch}/restore-requests`）。
>
> **注意**：不提供「在线全文检索归档」——成本过高。抽样 + 恢复足够。

### 2.7 归档物的耐久性（红队 P1 HIGH）

**问题**：归档物是唯一副本，若冷存储损坏，数据永久丢失。

| 措施 | 设计 |
| --- | --- |
| **冗余** | S3 后端启用版本控制 + 跨区域复制（至少同区域 2 副本）；FS 后端要求 RAID 或定期 rsync 到第二位置 |
| **Object Lock** | S3 启用 WORM（Write-Once-Read-Many）保留策略，防止误删/勒索软件；保留期 = 归档保留期 |
| **校验和双存** | `checksum.sha256` 同时存于冷存储**和**数据库 `platform_archive_audit_logs` 表，防止归档物与清单同时被篡改 |
| **恢复演练失败的处理** | 若 `restore-check` 失败：① **立即停止后续 purge** ② 告警 ③ 从副本恢复该批次 ④ 在 `RUNLOG.md` 记录 |

> **红线**：`archive_audit_logs` 的校验值**必须与归档物分离存储**。若两者在同一存储桶，一次误删会同时丢失数据与证明。

---

## 3. 与 P0 风险的对应

| P0 风险 | 归档策略如何处置 |
| --- | --- |
| R-19（5 张半死表） | `schedule_run_logs` / `message_logs` / `message_recipients` / `gateway_logs` 明确进入归档范围，**不丢弃** |
| R-23（加密列） | 归档物中含加密列时，**保持密文原样**（不重加密），manifest 记录 `encrypted_columns`；恢复时用当时密钥 |
| R-30（`requires_refund` 生命周期） | 订单/账单永久在线，不归档，避免标记状态与退款记录脱节 |
| 门禁第 9 条（备份可恢复） | §2.3 ④ 恢复演练 + 每月执行 |

---

## 4. P1 完成条件自检

| 条件 | 状态 |
| --- | --- |
| 保留期定义 | ✅ §2.1 矩阵（财务永久 / 审计 13 月 / 日志 90 天~6 月） |
| 冷存储路径 | ✅ §2.2（S3 布局 + manifest 结构） |
| 恢复方式 | ✅ §2.3 ④ + §2.4 CLI |
| 旧归档表与审计账本不丢弃 | ✅ `archive_audit_logs`（552 行）永久保留；`archive_items` 永久 |
| 归档操作留审计 | ✅ §2.3 约束 4 |
| 恢复演练 | ✅ 每月 + 门禁第 9 条 |
