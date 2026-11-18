---
status: draft-for-review
updated: 2026-11-17
owner: P1 独立设计（OPS-MISC）
phase: P1
tasks: [P1-SMS-CHANNEL, P1-ALERTING, P1-FK-ORDER, P1-DB-DOC-EXPORT]
risks: [R-21, R-24, R-29]
---

# OPS-MISC — 短信渠道管理 / 关键任务告警 / 外键迁移顺序 / 表结构导出

> 本文覆盖四个 P1 任务：`P1-SMS-CHANNEL`（C-SMS-025 / R-29）、`P1-ALERTING`（C-OPS-010 / R-24）、
> `P1-FK-ORDER`（R-21）、`P1-DB-DOC-EXPORT`。
>
> **取证口径**：无法访问 live 库本机执行（无 mysql 客户端、`backend/vendor` 缺失），
> 所有结构事实取自 `docs/DATABASE.md`（由 `backend/scripts/export_database_structure.php` 于
> `2026-11-15 12:47:49` 直连 `information_schema` 生成）与 git 历史中的真实源码。
> 凡本文出现的计数，均给出可复跑命令；**引用前必须当场复测**（ADR-012：文档不背数字）。
>
> **本文只做设计**：不写迁移脚本、不改 `api/openapi.yaml`、不改任何既有文档。
> 与既有文档冲突处以本文「差异说明」章节显式列出，交由主会话裁决。

---

## 0. 取证清单与复测命令

### 0.1 源码证据（只读）

| 编号 | 证据 | 关键事实 |
| --- | --- | --- |
| E-1 | `backend/app/Services/Sms/SmsChannelService.php:36-140` | 解析链 ①显式选择 → ②租户路由 → ③全局路由 → ④**抛 42207 硬失败**；`:138` `MATCH_PHONE_PREFIX => false`（该匹配类型永远不命中） |
| E-2 | 同上 `:73-88` | 显式选择三重校验：`allow_channel_choice` + 通道 `status` + 上游可用（`assertUpstreamAvailable`） |
| E-3 | 同上 `:93-130` | 路由查询：`user_id = me OR user_id IS NULL`，`ORDER BY CASE WHEN user_id IS NULL THEN 1 ELSE 0 END, priority, id`；**规则指向的上游不可用时跳过而非报错** |
| E-4 | 同上 `:146-161` | `provider_key` 为空或不可解析即 42207，错误文案面向「平台运维」 |
| E-5 | 同上 `:168-186` | `optionsForUser` 只列 `status=true` 且上游可用的通道，仅返回 `id`/`name`（不含成本价） |
| E-6 | `backend/app/Models/SmsChannel.php` / `SmsChannelRoute.php` | 字段与语义；通道表同时存在「平台 channel_id」与「上游 provider_channel_id（0=由上游选默认）」两层语义 |
| E-7 | `git show afc94157` | 提交「下线管理端短信通道接口与权限码」删除了 `SmsChannelController`（223 行）、`SaveSmsChannelRequest`、`AdminSmsChannelResource`、`/v2/admin/sms/channels` 路由组、权限码 `sms_channel.manage`，并删除通道相关测试 |
| E-8 | `git show afc94157^:backend/routes/v2-admin.php:649-658` | 旧路由：`GET/POST /sms/channels`（写限流 20/min）、`PUT /sms/channels/{id}`（20/min）、`POST /{id}/disablings`、`/{id}/enablings`、`POST /{id}/test-sends`（10/min） |
| E-9 | `git show afc94157^:.../SmsChannelController.php:186-196` | 写时校验用 `SmsUpstreamResolver::isKnownProvider`（**存在性**，允许「先建通道、后装插件」），发送时用 `isAvailable`（**可用性**） |
| E-10 | `git show afc94157^:.../SmsChannelController.php`（全文） | **旧管理端从未提供通道路由（`sms_channel_routes`）的维护入口**；git 全历史中不存在任何 `SmsChannelRouteController` |
| E-11 | `backend/database/migrations/2026_11_12_000001_create_sms_service_tables.php:168-206` | 两表结构；`sms_channels` 有 `code` 唯一、`(status,priority)` 与 `provider_key` 索引；`sms_channel_routes` 有 `(status,priority)`、`(user_id,status)`、`channel_id` 索引；**两表均无外键**（`docs/DATABASE.md` 该两节「外键约束」为「无」） |
| E-12 | `backend/app/Services/Sms/SmsSendService.php:131-141, 255-277` | 通道在**批次级**解析一次，逐号投递复用同一通道；`provider_channel_id=0` 时不传 `channel` 参数 |
| E-13 | `backend/app/Http/Controllers/Client/V2/Sms/SmsTestSendController.php:86-89` | 租户在线测试的 `channels` 选项即 `optionsForUser` 输出（租户可见通道清单的唯一出口） |
| E-14 | `backend/app/Services/Finance/MixPaymentService.php:259-305` | 重放循环：单条失败只写 `details.last_replay_error` / `details.last_replay_at`，**继续下一条、不抛出** |
| E-15 | `backend/app/Console/Commands/ReplayMixRestoreCommand.php:27-42` | **无论回补了多少条、无论是否有 `last_replay_error`，命令恒返回 `self::SUCCESS`** |
| E-16 | `backend/app/Services/Automation/Heartbeat/TickSlot.php:13` + `CoreScheduledTaskProvider.php:171-183` | `TickSlot::SECONDS = 900`；`mix-restore-replay` 用 `everyTicks(1)` = **每 15 分钟**一次，而该任务注释写「每 5 分钟一次」（注释与实现不一致） |
| E-17 | `CoreScheduledTaskProvider.php:190-202` | 同类缺陷先例：`finance-ledger-audit` 若不显式带 `--strict` 则「永远退出 0」——告警必须校验「危险条件下是否非零退出」，而不是只看有没有 exit code |
| E-18 | `backend/app/Services/Sms/SmsAnomalyService.php:31-40` | 智能检查的去重范式：四类规则、`UNIQUE (user_id, rule_code, window_start)`、观察期写 `suppressed`、无邮箱写 `no_channel` —— 告警去重可直接沿用该范式 |
| E-19 | `backend/database/migrations/2026_11_15_000003_create_sms_signature_blacklists.php` | **live 库独有表**（`docs/DATABASE.md` 未收录）：`keyword` NOT NULL 无默认值、`match_type` 默认 `contains`、`UNIQUE (match_type, keyword)` |
| E-20 | `reconstruction/internal/platform/errs/errs.go:78,116` | `SMS_CHANNEL_UNAVAILABLE` 已存在，映射 HTTP 422 —— 与旧 42207/422 一致，新系统复用该码 |
| E-21 | `reconstruction/api/openapi.yaml:6925-7167, 12045-12152` | 已定义 `/admin/sms/channels`（5 路径）、`/admin/sms/channel-routes`（4 路径）；**但 `SmsChannel` schema 用 `driver`/`enabled`/`credentials`，`SmsChannelRouteInput` 用 `scope`/`signature_id`/`template_id`/`category`，与实表字段完全不同**（见 §1.9） |
| E-22 | `reconstruction/api/openapi.yaml:8313-8395, 13569-13615` | `/admin/alerts` 列表 + `acknowledge` + `resolve`、`Alert` schema（`kind` 8 个枚举、`severity` 3 档、`status` 3 态）、`DashboardSummary.open_alerts` |
| E-23 | `backend/scripts/export_database_structure.php:18-120, 374` | 旧导出脚本：只读 `information_schema`；输出路径硬编码 `dirname($basePath).'/docs/DATABASE.md'`；导出 `TABLE_ROWS`/`AUTO_INCREMENT`/`CREATE_TIME`/`UPDATE_TIME` 等易变字段；保留 `<!-- BEGIN:MANUAL -->` 区间 |
| E-24 | `reconstruction/internal/platform/archive/archive.go:19-60` | 平台层已有的「白名单守卫」范式（`permanentTables`）与「守卫必须可单测」的立场，导出脚本的只读守卫照此实现 |
| E-25 | `reconstruction/internal/platform/audit/audit.go:134-160` | `audit.Redact` 已实现身份证/银行卡/手机号/邮箱脱敏，可直接复用于导出脚本的注释与默认值 |

### 0.2 复测命令（结构计数）

```bash
# 表 / 列总数
grep -c '^### 2\.' docs/DATABASE.md
awk -F'|' '/^\| [0-9]+ \| `/ && NF==12 {n++} END{print n}' docs/DATABASE.md

# NOT NULL 且无默认值（旧口径 450）
awk -F'|' '/^\| [0-9]+ \| `/ && NF==12 { gsub(/^ +| +$/,"",$5); gsub(/^ +| +$/,"",$6); if($5=="否" && $6=="—") n++ } END{print n}' docs/DATABASE.md

# 拆分：其中 auto_increment（107）与非 AI（343）
awk -F'|' '/^\| [0-9]+ \| `/ && NF==12 { gsub(/^ +| +$/,"",$5); gsub(/^ +| +$/,"",$6); if($5=="否" && $6=="—"){ if($8 ~ /auto_increment/) ai++; else rest++ } } END{print "ai="ai, "rest="rest}' docs/DATABASE.md

# 生成列（STORED GENERATED 必须排除出 INSERT 列清单）
grep -n 'STORED GENERATED' docs/DATABASE.md

# 外键总数（114）与按「子列可空性」拆分
python - <<'PY'
import re
L=open('docs/DATABASE.md',encoding='utf-8').read().split('\n')
cur=None;cols={};fks=[];i=0
while i<len(L):
    m=re.match(r'^### 2\.\d+ `(.+)`$',L[i])
    if m: cur=m.group(1)
    if L[i].strip()=='#### 字段':
        j=i+2
        while j<len(L) and L[j].startswith('|'):
            c=[x.strip() for x in L[j].split('|')]
            if len(c)==12 and c[2].startswith('`') and c[2]!='`字段`': cols[(cur,c[2].strip('`'))]=c[4]
            j+=1
    if L[i].strip()=='#### 外键约束':
        j=i+2
        while j<len(L) and L[j].startswith('|'):
            c=[x.strip() for x in L[j].split('|')]
            if len(c)==8 and c[1].startswith('`') and c[1]!='`约束名`': fks.append((cur,c[2].strip('`'),c[3].strip('`'),c[6].strip('`')))
            j+=1
    i+=1
print('FK total',len(fks))
print('hard(NOT NULL child)',sum(1 for t,c,r,d in fks if t!=r and cols.get((t,c))=='否'))
print('soft(nullable child)',sum(1 for t,c,r,d in fks if t!=r and cols.get((t,c))=='是'))
print('self',sum(1 for t,c,r,d in fks if t==r))
PY
```

---

## 1. 短信渠道管理端设计（C-SMS-025 / R-29）

### 1.1 缺口定性（与既有文档对齐后的准确表述）

| 项 | 事实 | 依据 |
| --- | --- | --- |
| 通道表 | `sms_channels` 结构存在、**live 估算 0 行** | E-11、`docs/DATABASE.md` 2.87 |
| 路由表 | `sms_channel_routes` 结构存在、**live 估算 0 行**、**无任何外键** | E-11 |
| 运行时读 | 两条表**只在发送链路被读**（`resolveByRoutes` / `optionsForUser`），全仓无业务写入口 | E-1、E-3、E-5 |
| 管理端写 | 通道的写在 2026-11-15 被整体删除；**通道路由从来就没有管理入口** | E-7、E-10 |
| 「在用」的准确含义 | **机制在位、当前无数据、运营无维护入口**。不发短信时无感；一旦售卖出量且通道未配，`42207` 直接拦住全部发送 | E-1、E-4 |

> 定性统一为：**能力缺口（不是半死表）**。`P1-DEAD-TABLES` 不包含这两张表，本文不改变该结论。

### 1.2 新 schema（`sms` 域迁移，结构必须建）

沿用 E-11 的字段语义，**补齐三处约束**，其余不改名（避免 ETL 与查询双套映射）：

```sql
CREATE TABLE sms_channels (
  id                       BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  code                     VARCHAR(32)  NOT NULL COMMENT '平台内唯一通道编码',
  name                     VARCHAR(64)  NOT NULL,
  provider_key             VARCHAR(64)  NOT NULL COMMENT 'upstream 域插件 key，必须可解析',
  provider_channel_id      INT          NOT NULL DEFAULT 0 COMMENT '上游通道 ID；0=不传，由上游选默认',
  status                   TINYINT(1)   NOT NULL DEFAULT 1,
  priority                 SMALLINT UNSIGNED NOT NULL DEFAULT 100,
  weight                   SMALLINT UNSIGNED NOT NULL DEFAULT 100 COMMENT '见 §1.7：当前无分流实现',
  price_cents_per_segment  INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '成本单价（分/条），仅成本核算',
  daily_cap                INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '见 §1.7：当前无执行点',
  supports_regions_json    JSON NULL,
  last_health_at           DATETIME(3) NULL,
  created_at               DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at               DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_sms_channels_code (code),
  KEY idx_sms_channels_status_priority (status, priority),
  KEY idx_sms_channels_provider (provider_key),
  CONSTRAINT ck_sms_channels_priority CHECK (priority >= 0),
  CONSTRAINT ck_sms_channels_provider_nonempty CHECK (provider_key <> '')
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='平台可用发信通道；provider_key 指向一个售卖上游';

CREATE TABLE sms_channel_routes (
  id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id     BIGINT UNSIGNED NULL COMMENT 'null=全局规则',
  channel_id  BIGINT UNSIGNED NOT NULL,
  priority    SMALLINT UNSIGNED NOT NULL DEFAULT 100,
  match_type  VARCHAR(24) NOT NULL DEFAULT 'all' COMMENT 'all / signature（phone_prefix 见 §1.4）',
  match_value VARCHAR(128) NOT NULL DEFAULT '',
  status      TINYINT(1) NOT NULL DEFAULT 1,
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_sms_routes_status_priority (status, priority),
  KEY idx_sms_routes_user_status (user_id, status),
  KEY idx_sms_routes_channel (channel_id),
  CONSTRAINT fk_sms_routes_channel FOREIGN KEY (channel_id)
    REFERENCES sms_channels (id) ON DELETE RESTRICT,
  CONSTRAINT fk_sms_routes_user FOREIGN KEY (user_id)
    REFERENCES identity_users (id) ON DELETE RESTRICT,
  CONSTRAINT ck_sms_routes_match CHECK (
    (match_type = 'all'       AND match_value = '')
    OR (match_type = 'signature' AND match_value <> '')
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='通道路由规则；解析见 SmsChannelService 口径';

-- 同一作用域内不允许出现两条完全相同的规则（旧表允许重复，导致「哪条生效」不可解释）
CREATE UNIQUE KEY uk_sms_routes_scope_rule
  ON sms_channel_routes (user_id, match_type, match_value, priority);
```

三处补齐的理由：

1. **`fk_sms_routes_channel`**：旧表无外键，删通道会留下悬空路由（`resolveByRoutes` 里 `$channel instanceof SmsChannel` 为假时静默跳过，E-3）。悬空规则会长期占用优先级槽位且无人察觉 —— 加 FK 后「删被引用的通道」由数据库直接拒绝（对应 OpenAPI 的 409 语义）。
2. **`fk_sms_routes_user`**：租户注销/删除后规则不应继续命中他人；`SET NULL` 会把它**静默变成全局规则**，把「某租户专线」扩散成「所有租户共用」——这是危险的语义漂移。因此采用 `RESTRICT` + 注销流程显式清理（`DELETE FROM sms_channel_routes WHERE user_id=?` + 审计）。fail-closed：宁可注销流程因残留规则而失败，也不静默放宽路由范围。
3. **`uk_sms_routes_scope_rule`**：`user_id` 为 NULL 时 MySQL 唯一索引不约束重复行，因此额外在应用层做「同作用域同规则」检查（见 §1.5）。

> `sms_signature_blacklists`（E-19）不属于本任务，但 ETL 建表清单必须包含它；本文 §3 已单列。

### 1.3 API 设计（管理端）

统一 `/api/v1`，problem+json，权限码沿用旧风格（`API-DESIGN` D-2 尚未裁决命名风格，此处不引入第二种）。

| 方法 | 路径 | 依赖权限 | 说明 |
| --- | --- | --- | --- |
| GET | `/admin/sms/channels` | `sms_channel.list` | 分页；筛选 `status`、`provider_key`；`sort=-priority` 默认 `priority,id` |
| POST | `/admin/sms/channels` | `sms_channel.manage` | 创建；`provider_key` 必须 `isKnownProvider` 否则 422 |
| GET | `/admin/sms/channels/{id}` | `sms_channel.list` | 详情（含 `upstream_available` 只读判定） |
| PATCH | `/admin/sms/channels/{id}` | `sms_channel.manage` | 局部更新 |
| POST | `/admin/sms/channels/{id}/test-sends` | `sms_channel.manage` | 测试发送；**不写售卖批次、不计费**；限流 10/min |
| GET | `/admin/sms/channel-routes` | `sms_channel.list` | 分页；筛选 `scope`(tenant/global)、`user_id`、`channel_id`、`status` |
| POST | `/admin/sms/channel-routes` | `sms_channel.manage` | 创建；校验通道启用、`match_type` 枚举、作用域必填一致性 |
| PATCH | `/admin/sms/channel-routes/{id}` | `sms_channel.manage` | 局部更新 |
| DELETE | `/admin/sms/channel-routes/{id}` | `sms_channel.manage` | 删除（纯配置数据，物理删）；审计留全量快照 |
| POST | `/admin/sms/channel-routes/resolve-preview` | `sms_channel.list` | 给定 `user_id` + `signature_id`，返回命中层级与通道，用于上线自检 |

**刻意不提供**：

| 不提供 | 理由 |
| --- | --- |
| `DELETE /admin/sms/channels/{id}` | 通道被 `sms_channel_routes.channel_id` 引用（新 FK `RESTRICT`）；且历史 `sms_messages.channel_name_snapshot` 记录的是名称快照，删通道会让运营无法回溯「当时走的哪家」。改为 `status=false` 停用（旧实现也只有 disable/enable，E-8）。若确需删除，仅在「无路由引用且无任何 `sms_messages.channel_id` 引用」时允许，且必须二次确认 + 审计 |
| `PUT /admin/sms/channels/{id}` 全量替换 | 局部更新避免「漏传字段被写成默认值」把 `price_cents_per_segment` 清零 |
| 任何「回落到上游默认通道」的开关 | E-1 类注释明示这是**刻意删除的有害行为**；不得以任何形式复活 |

**字段契约**（对外，`snake_case`，金额后缀 `_cents`，ID 为字符串）：

```
SmsChannel { id, code, name, provider_key, provider_channel_id, status,
             priority, weight, price_cents_per_segment, daily_cap,
             supports_regions, last_health_at, upstream_available,
             upstream_known, created_at, updated_at }
SmsChannelRoute { id, scope, user_id, channel_id, channel_name, priority,
                  match_type, match_value, status, created_at, updated_at }
```

- `upstream_known`（存在性，E-9）与 `upstream_available`（可用性，E-2）**分开返回**：前者用于表单即时校验，后者用于列表红/绿状态。只给一个布尔值会让运营无法区分「插件没装」和「插件装了但没启用」。
- `price_cents_per_segment` 仅管理端可见（旧 `AdminSmsChannelResource` 明示：平台进货价泄漏会影响议价空间）。**租户端任何接口都不得出现该字段**。
- `scope` 为派生字段：`user_id IS NULL ? "global" : "tenant"`；写入时 `scope=tenant` 必须带 `user_id`，`scope=global` 必须不带（否则 422）。

### 1.4 解析链在新系统的实现规则（逐级可测）

```
① 租户显式选择（请求带 channel_id）
   要求：sms_accounts.allow_channel_choice = true
        且 通道 status = true
        且 provider_key 可解析（isAvailable）
   失败：SMS_CHANNEL_UNAVAILABLE(422)，文案区分三种原因（E-2 的三条分支）
② 租户路由（user_id = 当前租户，status=true，priority 升序）
③ 全局路由（user_id IS NULL，status=true，priority 升序）
   ②③ 合并排序键：(user_id IS NULL) ASC, priority ASC, id ASC   ← 与 E-3 完全一致
   命中后若上游不可用：跳过该规则，继续下一条（E-3 的既定行为，不报错）
④ 全部落空：SMS_CHANNEL_UNAVAILABLE(422)，**禁止任何默认通道兜底**
```

`match_type` 处置（本文的核心裁决）：

| 类型 | 旧实现 | 新系统 |
| --- | --- | --- |
| `all` | `true` | 保留 |
| `signature` | 比较 `match_value === signature.normalized_name` | 保留（归一化算法必须与签名域同源：去 `【】〖〗` 与空白、`mb_substr(...,64)`） |
| `phone_prefix` | **恒 `false`**（E-1 `:138`） | **不实现**：写入 API 直接拒绝该枚举值（422 文案：「号码前缀路由需要按号码解析，当前批次级解析不支持」）。**不允许**保留一个永远不命中的可创建枚举——那是「配了但不生效」的静默失败，比报错更糟 |

**关键约束**：通道解析发生在**批次级**（E-12），逐号投递复用同一通道。若将来引入号码前缀分流，必须先把投递循环改成「按号码分组后逐组解析」，属于功能变更，不在 P1 范围。

### 1.5 权限、审计、限流、幂等

| 项 | 设计 |
| --- | --- |
| 权限码 | `sms_channel.list` / `sms_channel.manage`（`manage` 隐含 `list`，对齐旧 `impliedPermissions` 风格）。旧码 `sms_channel.manage` 在 E-7 被删，需在新权限目录中**重新登记**，并且**不下发给任何内置角色**（默认仅 `super_admin` 可授权；通道指向的是「从哪家进货」，属成本敏感配置） |
| 审计 | 每次写（create/update/disable/enable/delete-route/test-send）必写 `platform_audit_logs`：`action = sms.channel.create|update|disable|enable|test_send`、`sms.channel_route.create|update|delete`；`detail` 记录**变更前后值**（route 删除记录全量快照），`result=success/failure`。测试发送额外记录 `provider_key`、`provider_channel_id`、是否成功、上游返回码（电话号码必须脱敏） |
| 限流 | 通道写 20/min（沿用 E-8 额度）、测试发送 10/min、路由写 60/min。限流键按管理员主体，不按 IP |
| 幂等 | CRUD 不强制幂等键（可重复提交由唯一约束兜底）；但 `POST /channels` 必须靠 `uk_sms_channels_code` 返回 409 而非静默创建第二条。测试发送**不写** `sms_messages`、**不扣**任何额度（E-8 语义），因此不需要幂等键 |
| 删除语义 | 路由物理删（配置数据，审计留快照）；通道只允许停用（§1.3） |
| 缓存 | `optionsForUser` 是租户高频读路径，可缓存 `(account.allow_channel_choice, 通道列表, 上游可用性)`；**上游可用性变化必须使缓存失效**（插件启用/停用事件驱动），否则运营「已启用插件」后租户仍看不到通道。缓存 TTL 不得长于 60s 作为兜底 |

### 1.6 前端（admin / Arco）交互要点

| 页面 | 要点 |
| --- | --- |
| 通道列表 | 列：编码 / 名称 / 上游（`provider_key` + 可用性徽标）/ 上游通道 ID / 优先级 / 状态 / 最近健康检查 / 操作。可用性徽标三态：`可用`（绿）、`未启用`（黄，插件已装未启用）、`未安装`（红）。**不展示成本价给非财务角色**（若权限码细分，需额外角色；P1 先只对 `super_admin` 展示） |
| 通道表单 | `provider_key` 用下拉（数据源=已安装插件中声明短信发送能力者）+ 允许手填（E-9 允许先建后装）；提交时 422 文案必须指向「先在集成插件里安装并启用」而不是泛化的「校验失败」 |
| 测试发送 | 必须填「测试号码」+「上游已审核通过的签名」（E-8 的 `testSend` 语义）；成功回显上游 `request_id` 并刷新 `last_health_at` |
| 路由列表 | 分组展示（租户规则 / 全局规则），显示解析顺序序号；同作用域同规则重复时高亮提示 |
| 解析预览 | 选租户 + 签名 → 展示 `matched_level`（`tenant_explicit` / `tenant_route` / `global_route` / `none`）与命中的 `route_id`；`none` 时红字提示「该租户当前发不出短信」 |
| 视觉 | 遵循「平实列表流」：无渐变头、无浮卡、无发光（项目记忆约束） |

### 1.7 死列处置（必须显式，不得假装它们是功能）

| 列 | 全仓读点 | 裁决 |
| --- | --- | --- |
| `weight` | **无**（除模型 fillable/casts） | 新系统**不实现权重分流**；表单设只读并加提示「保留字段，当前不参与分流」。若不打算实现，建议在 `sms` 域迁移中删除该列；**但删除会让 ETL 映射与旧结构 diff 变大**，P1 选择保留 + 只读 |
| `daily_cap` | **无** | 同上：保留列、只读、提示「保留字段，当前无执行点」。**不得**在 UI 上暗示它会限流 |
| `supports_regions_json` | **无** | 保留、只读（JSON 展示），不参与解析 |
| `last_health_at` | 仅旧 `testSend` 写入（已删） | 新系统只在测试发送成功时写入；列表以其为空提示「从未验证」 |

> 理由：把「没有实现点的字段」包装成可配置开关，是让运营配置一个永不生效的旋钮——与 §1.4 拒绝 `phone_prefix` 同一原则（fail-closed，不建静默无效配置）。

### 1.8 上线与迁移检查

| # | 检查 | 判定 |
| --- | --- | --- |
| 1 | ETL 迁移两表时**保留全部列**（旧 14 + 9 列，含无人读的死列） | 结构 diff = 0（除新增 FK/CHECK） |
| 2 | 建 FK 之前先查孤儿：`SELECT COUNT(*) FROM sms_channel_routes r LEFT JOIN sms_channels c ON c.id=r.channel_id WHERE c.id IS NULL` | 必须 0；旧库 0 行，必然 0 |
| 3 | `provider_key` 非空 | `CHECK (provider_key <> '')` 已加；迁移前复核 |
| 4 | 上线自检：用一个真实租户 + 真实签名调 `resolve-preview` | 返回 `resolved=true` 且 `matched_level != none` |
| 5 | 无通道时的行为 | 发送返回 `SMS_CHANNEL_UNAVAILABLE`(422)，**不是 500，也不是「静默走默认」** |

### 1.9 与 `api/openapi.yaml` 的差异（必须修正，本文不改文件）

| 位置 | 现状（E-21） | 必须改为 |
| --- | --- | --- |
| `SmsChannel` schema | `code,name,driver,enabled,priority,secrets_configured,endpoint,updated_at` | 与 §1.3 字段契约一致；删除 `driver`/`enabled`/`credentials`/`secrets_configured`/`endpoint`（这些来自「驱动式通道 + 凭据」的旧设想，与实表无关；凭据在**插件**配置里，不在通道行里） |
| `SmsChannelInput` | `required: [code,name,driver]` | `required: [name, provider_key]`；`code` 可省略（旧实现缺省生成 `CH`+随机） |
| `SmsChannelRouteInput` | `scope,user_id,channel_id,signature_id,template_id,category,priority,enabled` | `scope,user_id,channel_id,priority,match_type,match_value,status`；删除 `signature_id`/`template_id`/`category`（表中不存在，解析链也不消费）；**新增 `match_type`/`match_value`（当前 spec 里 0 处出现 `match_type`，照 spec 实现会做出一个无法路由的接口）** |
| `DELETE /channels/{id}` | 已定义 204/409 | 按 §1.3 改为不提供该路径，或明确「仅在无引用时允许」 |

> 修正 `openapi.yaml` 属于 `P1-API-DESIGN` 的后续变更，本文只登记差异。**在修正前，任何按现 spec 生成的 Go 类型都不能直接用于实现本任务**。

---

## 2. 关键任务告警规则（C-OPS-010 / R-24）

### 2.1 旧系统的失败可见性缺口（三层，逐层都能吞掉失败）

| 层 | 缺陷 | 证据 |
| --- | --- | --- |
| L1 业务层 | 单条回补失败只写 JSON 字段 `details.last_replay_error`，循环继续，不聚合、不升级 | E-14 |
| L2 命令层 | 命令**恒退出 0**：`restored` 计数被丢弃，`$json` 分支与普通分支都 `return self::SUCCESS` | E-15 |
| L3 调度层 | 调度只认进程退出码与异常；因此「15 分钟一次、每次都 0 条成功」在监控上与「一切正常」完全等价 | E-15、E-16 |

结论：**只在「任务失败」维度告警不足以覆盖本缺陷**。必须同时具备「任务失败」与「业务状态停滞」两类规则。同类先例：`finance-ledger-audit` 必须显式 `--strict` 才会非零退出（E-17），说明「危险条件下是否真的非零退出」需要逐任务写测试断言，不能凭注释相信。

另外 E-16 暴露一个独立问题：任务注释写「每 5 分钟」，实现是每 15 分钟。**告警阈值不得以注释为输入**，必须以注册表里的实际 `triggers` 为准（`nextDueAfter` 可计算）。

### 2.2 数据模型 `platform_alerts`

```sql
CREATE TABLE platform_alerts (
  id               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  rule_key         VARCHAR(64)  NOT NULL COMMENT '规则键，见 §2.3',
  subject_type     VARCHAR(32)  NOT NULL COMMENT 'schedule_task / backup_batch / recon_check / sms_channel / plugin',
  subject_key      VARCHAR(128) NOT NULL COMMENT '稳定主体标识：task_key / batch_id / check_type / channel_id',
  severity         VARCHAR(16)  NOT NULL DEFAULT 'warning' COMMENT 'info / warning / critical',
  status           VARCHAR(16)  NOT NULL DEFAULT 'open' COMMENT 'open / acknowledged / resolved',
  title            VARCHAR(200) NOT NULL,
  detail_json      JSON NULL COMMENT '结构化明细：连续失败次数、错误摘要、trace_id、样本',
  occurrence_count INT UNSIGNED NOT NULL DEFAULT 1 COMMENT '同一活跃告警内的累计命中次数',
  first_seen_at    DATETIME(3) NOT NULL,
  last_seen_at     DATETIME(3) NOT NULL,
  acknowledged_by  BIGINT UNSIGNED NULL,
  acknowledged_at  DATETIME(3) NULL,
  resolved_by      BIGINT UNSIGNED NULL COMMENT 'NULL 且 resolution=auto_recovered 表示自动恢复',
  resolved_at      DATETIME(3) NULL,
  resolution       VARCHAR(500) NULL,
  created_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  -- 同一主体同时只允许一条「未关闭」告警；resolved 行为 NULL，不参与唯一约束
  active_key VARCHAR(255) GENERATED ALWAYS AS (
    CASE WHEN status IN ('open','acknowledged')
         THEN CONCAT(rule_key, ':', subject_type, ':', subject_key)
         ELSE NULL END
  ) STORED,
  PRIMARY KEY (id),
  UNIQUE KEY uk_platform_alerts_active (active_key),
  KEY idx_platform_alerts_status_sev (status, severity, last_seen_at),
  KEY idx_platform_alerts_rule (rule_key, last_seen_at),
  KEY idx_platform_alerts_subject (subject_type, subject_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='运维告警：活跃告警唯一、自动恢复、append 审计另行落 platform_audit_logs';
```

设计要点：

| 点 | 说明 |
| --- | --- |
| 唯一性 | 用 `active_key` 生成列（MySQL 唯一索引允许多个 NULL），实现「同主体只有一条未关闭告警」；比「先查再插」在并发下可靠 |
| 与 `sms_anomaly_events` 的一致性 | 同样采用「窗口 + 唯一键」去重范式（E-18），不另造一套 |
| 审计 | 告警的创建/确认/关闭/自动恢复**每次都写 `platform_audit_logs`**（旧 `activity_logs` 在新 schema 中的落点，`MIGRATION-MAP` §平台段已映射）。「写 activity_logs」= 写审计；「管理端红点」= `platform_alerts` 的活跃行。两件事都要做 |
| 迁移 | 旧库无对应表，新建；不涉及 ETL 数据 |

### 2.3 规则表

「连续失败」的实现必须**从运行历史推导**，不另存计数器（避免计数器与历史不一致）：按 `task_key` 取最近 N 条 `schedule_task_runs`，`ORDER BY id DESC`，从头数连续 `status='failed'` 的条数。索引 `(task_key, id)` 即可。

| rule_key | 主体 | 判定 | 默认阈值 | 严重级 | 去重 | 恢复 |
| --- | --- | --- | --- | --- | --- | --- |
| `schedule_failure` | `schedule_task` / task_key | 最近连续失败条数 ≥ N | N=3（可按任务覆盖） | critical（关键任务）/ warning（其它） | 活跃告警内 `occurrence_count++` 与 `last_seen_at` 刷新 | 下一次成功即自动 `resolved`（`resolution=auto_recovered`） |
| `schedule_stalled` | `schedule_task` / task_key | 距上次成功 > 2×实际间隔（由 `nextDueAfter` 计算，不看注释） | 2 倍间隔 | critical（关键任务） | 同主体一条 | 出现一次成功即恢复 |
| `schedule_never_ran` | `schedule_task` / task_key | 注册后 → 2 倍间隔内无任何 run 记录 | 2 倍间隔 | critical | 同主体一条 | 首次运行即恢复 |
| `backup_verify_failed` | `backup_batch` / 批次 id | sha256 校验失败 | 1 次 | critical | 按批次 | 该批次重新校验通过 |
| `backup_restore_drill_failed` | `backup_batch` / 批次 id | 恢复演练比对不一致 | 1 次 | critical | 按批次 | 重新演练通过 |
| `reconciliation_diffs_open` | `recon_check` / check_type | open 差异数 > 0 且最老一条 `detected_at` 超过阈值 | 24h（金额级 1h） | critical（金额级）/ warning | 按 check_type | open 数归零 |
| `settlement_stuck` | `recon_check` / `mix_balance_pending_restore` | **`status='open'` 且 `details.last_replay_at` 早于 2 个调度周期（或从未重放）** | 30 分钟 | critical | 按 check_type | 该 check_type 下 open 数归零 |
| `stuck_payments` | `payment` / gateway | 支付单长时间非终态 | 30 分钟 | warning | 按 gateway | 终态 |
| `ack_pending` | `finance_operation` / scope | `ack_pending` 存活超阈值 | 1h | critical | 按 scope | 核销 |
| `quota_exhausted` | `sms_channel` / channel_id | 通道达到日上限或余额不足标志 | 1 次 | warning | 按通道 | 恢复 |
| `plugin_manifest_tampered` | `plugin` / plugin_key | 清单摘要变化 | 1 次 | critical | 按插件 | 人工确认 |
| `sms_no_channel` | `sms_route` / `global` | 解析链 ④ 命中次数（窗口内）> 0 | 1 次/15min | warning | 按窗口 | 出现成功发送 |

**`settlement_stuck` 是本告警设计里最关键的一条**：它绕开 L1/L2/L3 三层缺口，直接盯业务终态——「回补任务退出 0，但滞留资金还在」。判定不依赖任何错误字段，也不依赖任务成败。

**关键任务清单（critical 集）**：`mix-restore-replay`、`finance-ledger-audit`、`finance-account-balance-reconcile`、`hot-standby-drift`、`log-capacity-guard`、`log-archive-health`、`archive export/verify/purge`、`backup-verify`、`restore-drill`。清单必须集中登记在一处（建议 `platform_settings` 的 `alerts.critical_tasks`），**不得散落在各 provider 注释里**。

### 2.4 状态机与 ack / resolve 语义

```
                 ┌──────────── 成功/状态恢复 ────────────┐
                 ▼                                      │
   (无) ──触发──► open ──管理员确认──► acknowledged ──人工关闭──► resolved
                   │                        │
                   └──────── 条件恢复 ───────┴──── 自动关闭 ────► resolved
                                                  (resolution=auto_recovered,
                                                   resolved_by=NULL)
```

| 语义 | 规则 |
| --- | --- |
| `acknowledge` | 只表示「人已看到」，**不改变持续判定**；条件仍成立时每次命中继续 `occurrence_count++`，但**不再重复发通知**（降噪） |
| `resolve` | 必须带 `resolution`（≤500 字）；`resolved_by` 为操作人。条件仍成立时下一次评估会**重新开出新告警**（新 id），这是刻意的：人工误关不应长期掩盖故障 |
| 自动恢复 | 只有「条件消失」才自动 resolve；`acknowledged` 状态下同样自动 resolve |
| 幂等 | 同一评估周期内重复评估同主体：命中已有活跃告警则 `occurrence_count++`，不新建 |
| 红点 | `GET /admin/dashboard` 的 `open_alerts` = `status IN ('open','acknowledged')` 且 `severity IN ('warning','critical')` 的计数（E-22 已有字段）。`acknowledged` 仍计入红点：确认不等于修好 |

### 2.5 指标与日志（`platform/obs`，低基数）

| 指标 | 类型 | 标签 | 用途 |
| --- | --- | --- | --- |
| `caiwu_alerts_active` | Gauge | `severity`, `rule_key` | 活跃告警数；`rule_key` 有界（规则表约十余个） |
| `caiwu_alerts_opened_total` | Counter | `rule_key`, `severity` | 开告警速率 |
| `caiwu_task_consecutive_failures` | Gauge | `task_key` | 连续失败条数；`task_key` 有界（注册任务数） |
| `caiwu_task_last_success_age_seconds` | Gauge | `task_key` | 停滞检测的观测面 |

**禁止**：任何标签出现 `user_id` / 告警 id / 错误文本 / 原始路径（E-18 同类事故：Prometheus 时间序列爆炸）。错误摘要只进 `detail_json` 与结构化日志（`slog`，带 `trace_id`）。

日志要求：每条告警的开/关各一条 `slog.Warn/Info`，字段固定 `rule_key`、`subject_type`、`subject_key`、`severity`、`occurrence_count`、`trace_id`；**不打印**任何 PII（号码、邮箱、证件）。

### 2.6 阈值配置

| 配置项 | 位置 | 默认 |
| --- | --- | --- |
| 连续失败阈值 | `platform_settings` 组 `alerts.schedule_failure`：`{ "default": 3, "overrides": { "mix-restore-replay": 2 } }` | 3；`mix-restore-replay` 为 2（每 15 分钟一次，2 次即 30 分钟滞留） |
| 停滞倍数 | `alerts.schedule_stalled.multiplier` | 2 |
| 对账差异阈值 | `alerts.reconciliation_diffs_open`：金额级 1h / 非金额级 24h | 见 §2.3 |
| 通知渠道 | 复用 `notification` 域（邮件/站内信）；**告警发送失败不得回滚告警落库** | 只记 `warning` 日志 |

配置读取必须走 `platform/settings`（含缓存失效），**不得**在代码里写死阈值字符串。

### 2.7 验收测试清单（每条都要有「危险条件下必须失败」的断言）

| # | 测试 | 断言 |
| --- | --- | --- |
| 1 | 任务连续失败 N 次 | 生成 1 条 `platform_alerts`（`severity=critical`）+ 1 条审计；`occurrence_count` 随再失败递增且**不新增行** |
| 2 | 第 N+1 次成功 | 告警 `resolved`、`resolution=auto_recovered`、`resolved_by IS NULL`；写审计 |
| 3 | `mix-restore-replay` 退出 0 但 0 条回补、且 open 差异超过 30 分钟 | `settlement_stuck` 触发（**这条测试直接覆盖 E-15 的缺陷**） |
| 4 | 任务从未运行（注册后 2 倍间隔） | `schedule_never_ran` 触发 |
| 5 | 人工 `resolve` 后条件仍成立 | 下一周期重新开出新告警（新 id） |
| 6 | `acknowledge` 后继续失败 | 不重复通知，但 `occurrence_count` 增长 |
| 7 | 告警落库成功、通知发送失败 | 告警仍在库、红点仍在；仅日志告警 |
| 8 | 并发两次评估同主体 | 只有一条活跃告警（唯一键生效，第二次命中 `occurrence_count++`） |
| 9 | `dashboard.open_alerts` | 等于活跃且 warning/critical 的计数（含 acknowledged） |
| 10 | 指标标签 | 抓取到的标签集合不含高基数维度（用 `prometheus/testutil` 断言） |

---

## 3. 外键插入拓扑序（R-21）

### 3.1 实测边分类

| 类别 | 数量 | 含义 |
| --- | --- | --- |
| 外键总数 | 114 | `docs/DATABASE.md` 全库外键 |
| 硬边（子列 NOT NULL） | 56 | **必须**先插父表；违反即 FK 失败 |
| 软边（子列可空） | 54 | 可先插 NULL 后回填；是**唯一**能解开环的手段 |
| 自引用 | 4 | `users.referrer_user_id`、`invoices.origin_invoice_id`、`recharge_records.origin_recharge_record_id`、`ticket_replies.quote_reply_id`（**均为可空**，同表内两遍插入：先 `NULL`，再 `UPDATE`） |

### 3.2 两个环与必须延后的边

| 环 | 边 | 处置 |
| --- | --- | --- |
| A `{coupons, coupon_campaigns}` | `coupons.coupon_campaign_id → coupon_campaigns.id`（SET NULL，可空）<br>`coupon_campaigns.last_coupon_id → coupons.id`（SET NULL，可空） | 插入时两条边全写 NULL；插入后一遍 `UPDATE` 回填 |
| B `{invoices, orders, services}` | `invoices.order_id → orders.id`（可空）<br>`invoices.service_id → services.id`（可空）<br>`orders.service_id → services.id`（可空）<br>`services.order_id → orders.id`（可空）<br>`services.invoice_id → invoices.id`（可空） | 同上：**7 条环内边全部可空**，因此可一次性建表 + 插数据 + 统一回填，不需要「先建部分表再加列」的复杂方案 |

> 与 `MIGRATION-MAP` §13.1 的差异：§13.1 称两条环需「先建 A、再建 B、第二遍 UPDATE、最后加 NOT NULL」。实测**环内 7 条边全部可空且最终也不应设 NOT NULL**（旧库就是可空，业务上允许订单无服务、服务无订单）。因此只需要**一遍回填**，不需要在最后加 `NOT NULL`。本文按实测收紧该描述。

### 3.3 完整八层插入顺序（111 表全覆盖；`sms_signature_blacklists` 另见 §3.5）

> 层内顺序自由；层间必须严格递增。由「硬边 + 环边延后」计算得出，任何一层内的表都不依赖同层或更高层。

| 层 | 表 |
| --- | --- |
| **L0**（无依赖） | `activity_logs`、`admin_login_logs`、`api_call_logs`、`api_keys`、`approval_requests`、`archive_audit_logs`、`archive_items`、`automation_logs`、`catalog_attribute_schemas`、`content_categories`、`coupon_campaigns`、`coupons`、`customer_menu_profiles`、`experience_templates`、`failed_jobs`、`finance_ledger_account_type_normalizations`、`finance_operations`、`finance_reconciliation_diffs`、`first_product_groups`、`integration_plugins`、`jobs`、`marketing_product_groups`、`media_files`、`member_levels`、`message_configurations`、`message_deliveries`、`message_delivery_attempt_logs`、`message_recipients`、`message_scene_templates`、`messages`、`migrations`、`notification_templates`、`password_reset_tokens`、`personal_access_tokens`、`product_releases`、`product_types`、`promotion_ambassadors`、`release_events`、`release_rollouts`、`roles`、`schedule_run_logs`、`schedule_ticks`、`service_tracking_records`、`settings`、`sms_accounts`、`sms_anomaly_events`、`sms_channel_routes`*、`sms_channels`、`sms_guard_events`、`sms_message_recipients`、`sms_messages`、`sms_pack_transactions`、`sms_package_skus`、`sms_payg_charges`、`sms_pricing_rules`、`sms_provider_templates`、`sms_resource_packs`、`sms_signatures`、`sms_templates`、`suppliers`、`system_installation`、`system_upgrade_runs`、`verification_challenges` |
| **L1** | `admin_users`、`content_articles`、`integration_plugin_bindings`、`integration_plugin_configs`、`integration_plugin_runtime_logs`、`member_level_group_discounts`、`message_logs`、`schedule_task_runs`、`second_product_groups`、`supplier_plugin_bindings`、`users` |
| **L2** | `account_transactions`、`admin_user_roles`、`finance_accounts`、`message_delivery_attempts`、`notice_reads`、`referral_account_logs`、`referral_withdrawals`、`sessions`、`third_product_groups`、`user_accounts`、`user_coupons`、`user_notifications`、`verification_histories` |
| **L3** | `finance_ledger_entries`、`products` |
| **L4** | `finance_funding_lots`、`invoices`、`marketing_product_group_items`、`orders`、`product_upstream_bindings`、`services` |
| **L5** | `finance_consumptions`、`gateway_logs`、`invoice_items`、`payments`、`referral_rewards`、`service_upstream_bindings`、`tickets` |
| **L6** | `finance_refunds`、`payment_callbacks`、`refunds`、`service_connection_snapshots`、`service_provision_attempts`、`service_runtime_snapshots`、`ticket_replies` |
| **L7** | `finance_refund_allocations`、`recharge_records` |

\* `sms_channel_routes` 在**新 schema** 中会因 §1.2 新增 `channel_id → sms_channels` 与 `user_id → identity_users` 外键而**下沉到 L2**（`sms_channels`→L0，`identity_users`→L1）。旧库无外键，故在旧结构拓扑中位于 L0。ETL 按目标库结构决定顺序：**若先按旧结构加载再补 FK，则 L0 即可；若目标库已带 FK，则必须在 L2**。本文建议前者（先加载、后补约束），理由见 §3.6。

**finance 五级链（任务要求的核心断言）**：

```
L1 users → L2 finance_accounts → L3 finance_ledger_entries
        → L4 finance_funding_lots → L5 finance_consumptions
```

- `finance_ledger_entries.account_id` 可空但 `RESTRICT`（非 cash 行必须为 NULL，见 §3.7 校验 3）；
- `finance_funding_lots` 同时依赖 `accounts` + `entries`（两列均 NOT NULL），故必须在 L3 之后；
- `finance_consumptions` 三列（`account_id`/`lot_id`/`entry_id`）均 NOT NULL，是链尾。

### 3.4 全库分层计数（复测用）

| 层 | 表数 | 其中 NOT NULL 无默认值（非自增）列数 |
| --- | ---: | ---: |
| L0 | 63 | 206 |
| L1 | 11 | 30 |
| L2 | 13 | 30 |
| L3 | 2 | 7 |
| L4 | 6 | 23 |
| L5 | 7 | 20 |
| L6 | 7 | 17 |
| L7 | 2 | 10 |
| 合计 | 111 | 343 |

（另有 107 个 `auto_increment` 主键，见 §3.5。）

### 3.5 「NOT NULL 且无默认值」列的正确处理（450 的正确拆解）

任务与风险登记表的口径是「**450 列**」。复测成立，但**必须拆成三类**，否则 ETL 实现会走偏：

| 类 | 数量 | 处理 |
| --- | ---: | --- |
| A. `auto_increment` 主键 | 107 | **必须显式写入原值**（`MIGRATION-MAP` §13.2 规则 1：保留旧主键，`billing_recharge_records.refund_id` 等依赖它）。不得依赖自增生成新 id。加载后执行 `ALTER TABLE … AUTO_INCREMENT = <max(id)+1>`，或至少断言 `MAX(id)` 与源一致 |
| B. 非自增、无默认值 | 343 | **必须在 INSERT 列清单中**。漏一列即整行失败（严格模式）或被静默写成隐式默认（非严格模式，后果更坏：错值无声入库） |
| C. 生成列（`STORED GENERATED`） | 2 | `activity_logs.context_status`、`activity_logs.context_request_id` —— **禁止出现在 INSERT 列清单**，否则 MySQL 报错。它们不在 450 内（可空、默认 NULL），但**必须被显式识别并排除** |

补充分类（不在 450 内，但同样是陷阱）：

| 类 | 数量 | 处理 |
| --- | ---: | --- |
| `DEFAULT_GENERATED`（`DEFAULT CURRENT_TIMESTAMP`） | 5 | `failed_jobs.failed_at`、`notice_reads.created_at`、`referral_account_logs.created_at`、`ticket_replies.created_at`、`verification_histories.submitted_at`。**必须显式写入源值**，否则历史时间被替换成迁移时刻（审计类表尤其不能丢） |
| `ON UPDATE CURRENT_TIMESTAMP` | 0 | 实测全库无——无需特殊处理（新 schema 有，但那是新表行为） |
| `live` 独有表的额外列 | +1 | `sms_signature_blacklists.keyword`（NOT NULL 无默认值，E-19）。**因此 live 的真实数字是 451，而非 450**；`docs/DATABASE.md` 缺此表（`ASSUMPTIONS` A-02 已登记）。**ETL 开工前必须先用 §4 的新导出命令重刷结构，再生成列清单** |

**迁移前必须扫的历史脏值**（严格模式会直接拒绝）：

```sql
-- 零日期（NO_ZERO_DATE 会拒；旧库可能因宽松模式存过）
SELECT table_name, column_name, COUNT(*) FROM (
  -- 对每个 datetime/timestamp 列生成一条 UNION ALL 子查询，由脚本自动生成
) t GROUP BY table_name, column_name HAVING COUNT(*) > 0;
-- 必须为 0；非 0 时逐行裁决（改 NULL / 改哨兵值 / 保留原样并放宽会话 sql_mode）
```

### 3.6 ETL 实现约束（把上述结论变成不可绕过的机制）

| # | 约束 | 机制 |
| --- | --- | --- |
| 1 | **列清单从源库 `information_schema` 生成**，绝不手写 | 启动时对每张表读 `COLUMNS`（`ORDINAL_POSITION` 排序），按 §3.5 三类过滤。手写清单必然会漏掉 343 列中的某几列 |
| 2 | 生成列自动排除 | `EXTRA LIKE '%GENERATED%' AND EXTRA LIKE '%STORED%'` → 不进入列清单；`DEFAULT_GENERATED` → **进入**清单并取源值 |
| 3 | 目标库反查断言（preflight） | 对每张表：目标库中「NOT NULL 且无默认值」的列集合 ⊆ INSERT 列集合；差集非空即中止。反向断言：INSERT 列集合中不含目标库的 STORED GENERATED 列 |
| 4 | 严格模式显式设置 | 会话执行 `SET SESSION sql_mode='STRICT_ALL_TABLES,NO_ZERO_DATE,NO_ZERO_IN_DATE,ERROR_FOR_DIVISION_BY_ZERO'`；**不得**依赖服务器默认值 |
| 5 | 不全局关闭外键检查 | `SET FOREIGN_KEY_CHECKS=0` **禁止**作为常规手段。若为「先加载后补 FK」而临时关闭：必须 ① 单独事务/阶段 ② 结束后立即 `=1` ③ 对每条 FK 边跑孤儿查询（§3.7 校验 1），任一非 0 即整批失败 ④ 报告中显式记录「本批曾关闭 FK 检查 + 恢复值」 |
| 6 | 环边两阶段 | 环内 7 条边先写 NULL → 全部插入完成后按源值 `UPDATE`；回填后断言「源值非 NULL 者全部非 NULL」 |
| 7 | 自引用两阶段 | 4 张自引用表同上；`users.referrer_user_id` 需在 `users` 全量插入后单独回填 |
| 8 | 幂等可重跑 | 每表每批带 `(source.table, source.min_id, source.max_id, rows, sha256)` 校验和；重跑同批结果一致（`MIGRATION-MAP` §13.2 规则 8） |
| 9 | 金额零 float | 13 个 `decimal(12,2)` 无默认值列（`finance_consumptions.amount`、`finance_funding_lots.amount`、`finance_ledger_entries.change_amount/balance_after`、`finance_refund_allocations.amount`、`finance_refunds.amount`、`invoices.amount`、`orders.amount`、`payments.amount`、`recharge_records.amount`、`referral_account_logs.change_amount`、`refunds.amount`、`services.amount`）一律按**十进制字符串**解析为分，禁止经 `float64` 中转 |
| 10 | 编译期隔离 | ETL 仍在独立二进制 `caiwu-etl`（`cmd/etl`）中，不与业务写口共用入口 |

### 3.7 加载后校验（任一失败即整批失败）

| # | 校验 | SQL 形态 |
| --- | --- | --- |
| 1 | 每条 FK 边无孤儿 | 对 114 条边逐条 `SELECT COUNT(*) FROM child c LEFT JOIN parent p ON p.id=c.<col> WHERE c.<col> IS NOT NULL AND p.id IS NULL` = 0 |
| 2 | 主键完整 | 每表 `COUNT(*)` 与 `COUNT(DISTINCT id)` 相等；`MIN/MAX(id)` 与源一致 |
| 3 | 非 cash 台账行 `account_id` 必须为 NULL | `SELECT COUNT(*) FROM finance_ledger_entries WHERE account_type <> 'cash' AND account_id IS NOT NULL` = 0（`MIGRATION-MAP` §13.1a 的 12 行历史回填） |
| 4 | 环边回填完整 | 对 7 条环内边：源非 NULL 数与目标非 NULL 数相等 |
| 5 | 自引用回填完整 | 同上，4 张表 |
| 6 | 金额校验和 | 每表 `SUM(amount_cents)` = 源 `SUM(CAST(amount AS DECIMAL(18,2))*100)`（整数比较） |
| 7 | 财务恒等式 | `Σ finance_ledger_entries.change_cents`（按 account）= `finance_accounts.available_cents`；`Σ finance_funding_lots.remaining_cents` = 同值（容差 0） |
| 8 | `balance_after` 不重算 | 抽样比对源值（十进制字符串到分）与目标值完全相等 |
| 9 | 生成列可用 | `activity_logs.context_status` 由 `context` 自动派生：抽样断言 `context->>'$.status'` 与目标生成列一致 |
| 10 | 零日期 | 目标库无 `0000-00-00` 残留 |

### 3.8 与其他文档的差异说明（交主会话裁决）

| 文档 | 原文 | 本文实测 | 建议 |
| --- | --- | --- | --- |
| `MIGRATION-MAP` §13.1 | 九级拓扑，且对 `services ↔ orders/invoices` 环要求「最后加 NOT NULL」 | 环内 7 边全可空，**不应加 NOT NULL**；且该九级清单只覆盖有 FK 的 20 张表，其余 91 张无 FK 表未列 | 保留九级叙述作为「关键路径」，另附本文八层全量顺序；删除「最后加 NOT NULL」 |
| `MIGRATION-MAP` §13.1 | — | 未覆盖 `sms_signature_blacklists`（live 独有） | 若纳入，位于 L0（无 FK） |
| `DOMAIN-MODEL` R-21 / `QUEUE` P1-FK-ORDER | 「450 列 NOT NULL 无默认值」 | 450 由文档统计；加 live 独有表后为 451；其中 107 是自增主键、2 个生成列必须排除 | 表述改为「NOT NULL 无默认值列（含自增主键）在 ETL 中必须**显式给值**，生成列必须**显式排除**」，并注明数字以新导出脚本为准 |

---

## 4. 表结构导出脚本设计（P1-DB-DOC-EXPORT）

### 4.1 旧脚本取证与缺陷

`backend/scripts/export_database_structure.php` 的优点（必须继承）：纯 `information_schema` 读取、不含业务行数据、保留人工维护区间（`<!-- BEGIN:MANUAL -->`，E-23）。

| # | 缺陷 | 后果 |
| --- | --- | --- |
| D-1 | 输出路径硬编码 `dirname($basePath).'/docs/DATABASE.md'`（`:374`） | 重跑即覆盖**旧目录只读文件**，违反硬约束；`ASSUMPTIONS` 已因此拒绝重跑 |
| D-2 | 依赖 Laravel 引导与 `backend/vendor` | `P0-VENDOR` 为 BLOCKED（未 `composer install`），脚本当前不可运行 |
| D-3 | 导出 `TABLE_ROWS`、`DATA_LENGTH`、`AUTO_INCREMENT`、`CREATE_TIME`、`UPDATE_TIME` | 这些值随写入/统计漂移 → 每次生成都产生大量无意义 diff，无法用于 CI 门禁 |
| D-4 | 头部写生成时刻 | 文件天然不可字节复现（除前端 `--check` 外无法比对） |
| D-5 | 无 `--check` 模式 | 结构漂移只能靠人眼看 |
| D-6 | 注释/默认值原样输出 | schema 注释可能含 PII 或凭据片段（本次扫描未发现，但机制上无保护） |
| D-7 | 只产出 Markdown | ETL 需要**机器可读**的 schema 做 preflight（§3.6 约束 3），只能反向解析 Markdown |

### 4.2 新命令（并入既有 `caiwu-etl`，不新建二进制）

```bash
# 人类可读结构文档（默认脱敏、默认剔除易变字段、不写时间戳）
caiwu-etl schema export \
  --dsn-env=CAIWU_SCHEMA_DSN \
  --out=reconstruction/docs/DATABASE.md \
  --json-out=reconstruction/docs/schema.json \
  --format=md

# CI 门禁：重新生成后与已提交文件比对，任何 diff 退出 1
caiwu-etl schema export --check --out=reconstruction/docs/DATABASE.md --json-out=reconstruction/docs/schema.json

# 需要容量快照时（人工分析用，不进 git）
caiwu-etl schema export --include-volatile --out=/tmp/DATABASE.volatile.md

# 需要时间戳（发布/存档用）
caiwu-etl schema export --stamp --out=/tmp/DATABASE.stamped.md
```

| flag | 默认 | 说明 |
| --- | --- | --- |
| `--dsn-env` / `--dsn-file` | 必填其一 | **不接受命令行明文 DSN**（避免进 shell 历史/进程列表） |
| `--out` | 必填 | Markdown 输出路径 |
| `--json-out` | 空 | 机器可读 schema（ETL preflight 输入） |
| `--check` | false | 只比对不写；退出码 1 表示漂移 |
| `--include-volatile` | false | 额外输出行数估算/自增值/数据大小/创建更新时间 |
| `--stamp` | false | 在 front-matter 写 `generated_at`（`--check` 会剥离该行再比对） |
| `--redact` | **true** | 脱敏注释与默认值；`--no-redact` 仅供本机排障且拒绝在 `--check` 下使用 |
| `--schema` | 当前库 | 限库名 |
| `--tables` | 全部 | 逗号分隔，排障用 |

退出码：`0` 成功/无漂移；`1` 漂移（`--check`）；`2` 用法错误；`3` 数据库读取失败；`4` 命中只读守卫（见 §4.3）；`5` 输出路径位于禁写目录。

### 4.3 只读保证（三层，缺一不可）

| 层 | 机制 |
| --- | --- |
| 语句层 | 所有 SQL 经白名单守卫：只允许 `SELECT` / `SHOW CREATE TABLE`；守卫拒绝任何含 `INSERT|UPDATE|DELETE|DROP|ALTER|TRUNCATE|CREATE|GRANT|SET GLOBAL|CALL` 的语句，**且守卫本身有单测**（照 `platform/archive` 的立场：删除/写入类守卫必须是可单测的纯逻辑，E-24） |
| 连接层 | 连接串强制 `multiStatements=false`、`readTimeout`/`timeout` 有界；连接后执行 `SET SESSION TRANSACTION READ ONLY` 与 `START TRANSACTION WITH CONSISTENT SNAPSHOT`，保证多表元数据来自同一快照（避免扫描中途 DDL 造成「半新半旧」） |
| 账号层 | 运维手册要求专用只读账号：`SELECT` on `information_schema` + 目标库结构（`SHOW CREATE` 需要 `SELECT` 权限）；**禁止**用应用账号跑导出 |
| 路径层 | `--out` 解析为绝对路径后，若位于 `E:\caiwu\docs\`（旧只读目录）或任何 `backend/`、旧前端目录，立即退出 5。规范路径用 `filepath.EvalSymlinks` + 前缀比较，防 symlink 绕过 |

### 4.4 脱敏

| 对象 | 处理 |
| --- | --- |
| 业务行数据 | **永不读取**（只读 `information_schema` 与 `SHOW CREATE`），机制上不存在泄漏 |
| 表/列注释 | 过 `platform/audit.Redact`（E-25，复用而非另写正则）：身份证、银行卡、手机号、邮箱一律掩码。例如注释里写了示例号码 `13812345678` → `138****5678` |
| 列默认值 | 同上；此外若默认值长度 > 40 且含 `=`/`:`/高熵字符（疑似密钥/令牌），整体替换为 `[redacted]` |
| 生成列表达式 | 保留（无 PII），但过 Redact 兜底 |
| **敏感列清单（新增章节）** | 按列名启发式输出「需在 API/日志层脱敏或加密」的清单，供 §P1-ENCRYPTED-SECRETS 与安全审查使用。高置信集：`users.id_card/phone/email/real_name/alipay_real_name`、`admin_users.password/mfa_secret/mfa_recovery_codes`、`api_keys.secret_ciphertext`、`personal_access_tokens.token`、`password_reset_tokens.token`、`integration_plugin_*.secret_json`、`message_configurations.configuration_encrypted`、`message_deliveries.payload_encrypted`、`service_connection_snapshots.secret_json`、`suppliers.contact_phone/contact_email`、`verification_histories.id_card/real_name`、`sms_accounts.notify_email`、`sessions.payload`、`settings.item_value`（可能含 `enc:` 前缀的密文） |
| 自检 | 生成后对输出文件整体再过一次 Redact 断言：若仍能匹配到身份证/手机号/邮箱模式，则**不落盘并退出 1**（防止注释拼接绕过） |

### 4.5 可重复（字节级）

| 机制 | 说明 |
| --- | --- |
| 稳定排序 | 表按 `TABLE_NAME`；列按 `ORDINAL_POSITION`；索引按 `INDEX_NAME, SEQ_IN_INDEX`；外键按 `CONSTRAINT_NAME, ORDINAL_POSITION`；CHECK 按名字。全部是确定序 |
| 易变字段默认剔除 | D-3 的五类字段仅在 `--include-volatile` 时输出，且该模式**不得**用于 `--check` |
| 时间戳隔离 | `generated_at` 只在 `--stamp` 时写，且固定为 front-matter 的单独一行；`--check` 先剥离该行再比对 |
| 无环境依赖 | 不输出连接串、库名以外的环境信息；不输出 MySQL 版本以外的服务器信息（版本保留：它影响 DDL 语义，属结构事实） |
| 换行与编码 | LF、UTF-8 无 BOM、末尾单换行；Markdown 表格单元格内换行转 `<br>`、`|` 转 `&#124;`（与旧脚本同规则，保证 diff 语义） |
| 双产物一致性 | `--out` 与 `--json-out` 由**同一份内存快照**渲染，保证永不失配；`--check` 两者都比对 |

### 4.6 输出契约

**Markdown**（沿用旧脚本章节，去掉易变字段，新增两节）：

```
front-matter: status/updated/owner
# 当前数据库结构说明
- 数据库 / MySQL 版本 / 表数 / 列数 / 索引数 / 外键数 / CHECK 数
- 说明（只读、无业务数据、生成命令）
## 1. 结构概览
  1.1 表清单（表名/类型/引擎/排序规则/注释）
  1.2 字段类型分布
  1.3 JSON 字段
  1.4 生成列（新增：列名 + 类型 + 表达式摘要）      ← §3.5 类 C 的机器可查清单
  1.5 敏感列清单（新增：表.列 + 处置建议）          ← §4.4
## 2. 表结构明细
  每表：字段（可空/默认值/键/额外/注释）、索引、外键、CHECK
<!-- BEGIN:MANUAL --> ... <!-- END:MANUAL -->   ← 原样保留
```

**JSON**（`--json-out`，ETL 直接消费）：

```json
{
  "database": "idc",
  "server_version": "8.0.29",
  "tables": [{
    "name": "finance_ledger_entries",
    "columns": [
      {"name":"id","type":"bigint unsigned","nullable":false,"default":null,
       "auto_increment":true,"generated":false,"ordinal":1}
    ],
    "indexes": [{"name":"PRIMARY","unique":true,"columns":["id"]}],
    "foreign_keys": [{"name":"fk_ledger_account","columns":["account_id"],
                      "ref_table":"finance_accounts","ref_columns":["id"],
                      "on_delete":"RESTRICT","on_update":"NO ACTION"}],
    "checks": []
  }]
}
```

`nullable=false` 且 `default=null` 且 `auto_increment=false` 且 `generated=false` 的计数，即 §3.5 类 B 的机器口径 —— **ETL preflight 直接用该字段，而不是再抄一遍数字**。

### 4.7 CI 门禁与调度

| 项 | 设计 |
| --- | --- |
| CI job | `make schema-doc-check` → `caiwu-etl schema export --check …`；漂移即失败，输出前 50 行 diff |
| 触发时机 | ① 任何 `db/migrations/**` 变更的 PR；② 每周定时对**只读副本**重跑并比对（防「生产被手工改结构而迁移文件未跟上」） |
| 调度 | 不需要常驻任务；纯 CI/人工触发。**不得**把生产库 DSN 放进 CI secret——CI 只对 staging/只读副本执行 |
| 落盘位置 | `reconstruction/docs/DATABASE.md`（人类）与 `reconstruction/docs/schema.json`（机器）。**禁止**写回 `docs/DATABASE.md` |

### 4.8 迁移路径（不依赖 P0-VENDOR）

```
第 1 步（P1，立刻可做）：在 cmd/etl 实现 schema export，只对**已存在的 docs/DATABASE.md** 做
                         一次性 JSON 化（解析现有 Markdown → schema.json），作为 ETL preflight 的
                         临时输入；此步不连库、不依赖 vendor。
第 2 步（解除 P0-VENDOR 或有只读 DSN 后）：连库重跑，产出权威 schema.json + DATABASE.md，
                         并用 §3.5 命令复核 451 列口径。
第 3 步（P5 前）：CI 接入 schema-doc-check，把「结构漂移」变成红灯。
```

第 1 步的解析器必须显式标注「来源=过期快照」，并在输出 front-matter 写 `source: parsed-from-stale-md`，防止后续误当权威数据。

### 4.9 与 §3 的闭环

§3.5 的「451 而非 450」只有在 §4 的导出脚本能重刷结构后才可验证。因此**任务顺序建议：`P1-DB-DOC-EXPORT` 先于 `P1-FK-ORDER` 的 ETL 落地**（设计可并行，执行必须先后）。本文已把该依赖写入 §3.6 约束 3 与 §3.5 末行。

---

## 5. 未决事项（需主会话 / 业务裁决）

| # | 事项 | 本文建议 | 影响 |
| --- | --- | --- | --- |
| Q-1 | 管理端权限码命名风格（`API-DESIGN` D-2 待定） | 暂用 `sms_channel.list/manage`、`ops_alert.list/manage`，与旧 80 个权限码同风格；D-2 定稿后统一迁移 | 仅命名，不影响行为 |
| Q-2 | `sms_channel_routes.user_id` 的删除策略：`RESTRICT` vs `SET NULL` | `RESTRICT`（注销流程显式清理），避免规则静默变全局 | 注销用户流程需新增一步 |
| Q-3 | `sms_channels.weight` / `daily_cap` / `supports_regions_json` 是否最终删除 | P1 保留只读；若 P2 仍无实现计划，在 P2 schema 迁移中删除 | 影响 ETL 列映射 |
| Q-4 | `openapi.yaml` 的通道/路由 schema 修正归属 | 归 `P1-API-DESIGN` 的后续批次；在修正前不生成 Go handler | 阻塞本任务的实现（非设计） |
| Q-5 | 告警是否接入即时通知（邮件/短信/Webhook） | P1 只做站内 + 邮件（复用 notification 域）；不接短信（短信本身可能是告警对象） | 无 |
| Q-6 | `platform_alerts` 的保留期 | 与审计同档：在线 13 个月，之后归档（`ARCHIVE-STRATEGY` 归入审计类） | 归档白名单需加一张表 |

---

## 6. 自检

| 检查 | 结论 |
| --- | --- |
| 四个任务均有独立章节且可直接落执行卡 | 是（§1/§2/§3/§4） |
| 每条关键断言可追溯到源码行或 `DATABASE.md` 章节 | 是（§0.1 E-1~E-25） |
| 未凭空设计：所有解析链/失败路径来自真实源码 | 是 |
| 计数给出复测命令 | 是（§0.2、§3.4、§4.6） |
| 未修改任何既有文件 | 是（仅新增本文件） |
| 未引入「回落到上游默认通道」「静默跳过」类有害行为 | 是（§1.3、§1.4 显式禁止） |
| 金额一律整数分、禁 float | 是（§3.6 约束 9） |
| 未新增质量豁免 | 不涉及 |
| 与既有文档的冲突已单列 | 是（§1.9、§3.8） |
