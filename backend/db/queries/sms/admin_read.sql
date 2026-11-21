-- sms 域：管理端只读查询（第一批 10 个端点）
--
-- 对应端点（api/openapi.yaml）：
--   GET  /api/v1/admin/sms/accounts                        adminListSmsAccounts
--   GET  /api/v1/admin/sms/accounts/{user_id}              adminGetSmsAccount
--   GET  /api/v1/admin/sms/templates                       adminListSmsTemplates
--   GET  /api/v1/admin/sms/monitor/overview                adminGetSmsMonitorOverview
--   GET  /api/v1/admin/sms/monitor/events                  adminListSmsMonitorEvents
--   GET  /api/v1/admin/sms/channels                        adminListSmsChannels
--   GET  /api/v1/admin/sms/channels/{id}                   adminGetSmsChannel
--   GET  /api/v1/admin/sms/channel_routes                  adminListSmsChannelRoutes
--   POST /api/v1/admin/sms/channel_routes/resolve_preview  adminPreviewSmsChannelResolution
--   GET  /api/v1/admin/sms/pricing                         adminGetSmsPricing
--
-- 适配器：`cmd/adapter/sms_admin_read.go`（`SmsAdminReadRepo`）。
--
-- # 与生成物的关系
--
-- 本文件登记全部语句供协调者统一 `sqlc generate`；当前适配器使用**逐字等价**
-- 的手写参数化 SQL（先例见 `db/queries/sms/sms_message.sql` 与
-- `cmd/adapter/sms_message.go`：本批硬约束不允许改 `db/gen/**`）。
-- 生成后可按 `TODO(sqlc)` 逐条替换，列集与参数顺序不变。
--
-- # 可选过滤只走 `(? = '' OR col = ?)`，不用 sqlc.narg
--
-- `db/queries/sms/sms.sql` 的文件头记录过实测结论：MySQL 引擎的 sqlc 对
-- `col = COALESCE(narg, col)` 的推断取决于语句里有没有同名列的其它引用，
-- 一旦判成 `column reference is ambiguous`，会让**整个仓库**的
-- `sqlc generate` 失败。本文件因此统一用「占位符重复 + 空串短路」的写法
-- （与 `templateListWhere` 同一形态），既避开歧义，又让适配器只需按顺序
-- 传同一个值。
--
-- # 两套量纲（硬约束）
--
-- `total_count` / `success_count` / `failed_count` / `blocked_count` /
-- `billable_count` / `remaining_count` / `quantity` 都是**条数**；
-- `balance_cost_cents` / `unit_price_cents` / `available_cents` 是**金额（分）**。
-- 本文件任何语句都不得把两者相加、相比或互相换算——
-- 「全额 ÷ 单价 = 条数」的折算是领域层（`paygAvailableMessages`）的事。
--
-- # 列裁剪（管理端同样适用）
--
-- 管理端能看到运营字段，但**凭据与密文永远不出 SQL**：
--   · `platform_secrets.ciphertext` / `key_id` 不选，只选 `id` 用于
--     判定「是否已配置」（`ps.id IS NOT NULL`）；
--   · `sms_message_recipients.recipient` / `recipient_hash` 不出现在任何语句；
--   · `sms_accounts.notify_email`（PII）与 `sms_channels.price_cents_per_segment`
--     （成本口径）不在本批列集里；
--   · `sms_signatures.remark` 之外的上游密钥字段（provider_*）不选。

-- ─────────────────────────────────────────────────────────────
-- 1. 租户短信账户（adminListSmsAccounts）
-- ─────────────────────────────────────────────────────────────
--
-- 列表需要 SmsAccount 的全部字段，而其中四个是**读时聚合**：
--   · package_messages        资源包可用余量（条）
--   · used_messages_this_month 本月按量扣费条数（条）
--   · price_per_message_cents 对 1 条生效的单价（分/条）
--   · balance_cents           现金余额（分）
-- 旧库为避免 N+1 用 bulkMetrics 一次聚合；这里改成**相关子查询**：一条语句、
-- 代价上界为「本页行数 × 索引点查」（LIMIT 最大 100），比每行 4 次往返好。
--
-- 单价两级的优先级（租户专属 > 全局阶梯）在 SQL 里各取一条，Go 侧再选：
-- 与 `GetTenantSmsUnitPriceCents` / `GetGlobalSmsUnitPriceCents` 的口径一致
-- （同 `min_count` 取 id 最大）。**不能**写成 COALESCE 套两层子查询——
-- 迁移文件头记录过它会触发 sqlc 的歧义判定。
--
-- 参数顺序（严格按出现顺序）：
--   1  now（资源包未过期判据）
--   2  month_start（本月按量起点）
--   3  now, 4 now（租户单价生效窗口）
--   5  now, 6 now（全局单价生效窗口）
--   7-9  status_mode（'' / 'active' / 'other'）
--   10 q（空串=不过滤）, 11-12 LIKE 模式串, 13 q（精确 user_id）
--   14 limit, 15 offset
--
-- name: ListAdminSmsAccounts :many
SELECT a.id, a.user_id, a.status, a.payg_enabled, a.billing_status,
       a.pricing_rule_id, a.allow_channel_choice, a.allow_template_submit,
       a.observation_until, a.created_at,
       CAST(COALESCE((SELECT SUM(p.remaining_count) FROM sms_resource_packs AS p
            WHERE p.user_id = a.user_id AND p.status = 'active'
              AND p.expires_at > ? AND p.remaining_count > 0), 0) AS SIGNED) AS package_messages,
       CAST(COALESCE((SELECT SUM(c.quantity) FROM sms_payg_charges AS c
            WHERE c.user_id = a.user_id AND c.status IN ('charged','waived')
              AND c.created_at >= ?), 0) AS SIGNED) AS used_messages,
       (SELECT r.unit_price_cents FROM sms_pricing_rules AS r
            WHERE r.scope = 'tenant' AND r.user_id = a.user_id AND r.status = 1
              AND r.min_count <= 1
              AND (r.effective_from IS NULL OR r.effective_from <= ?)
              AND (r.effective_to IS NULL OR r.effective_to > ?)
            ORDER BY r.min_count DESC, r.id DESC LIMIT 1) AS tenant_price_cents,
       (SELECT r.unit_price_cents FROM sms_pricing_rules AS r
            WHERE r.scope = 'global' AND r.user_id IS NULL AND r.status = 1
              AND r.min_count <= 1
              AND (r.effective_from IS NULL OR r.effective_from <= ?)
              AND (r.effective_to IS NULL OR r.effective_to > ?)
            ORDER BY r.min_count DESC, r.id DESC LIMIT 1) AS global_price_cents,
       (SELECT f.available_cents FROM finance_accounts AS f
            WHERE f.user_id = a.user_id AND f.currency = 'CNY' LIMIT 1) AS balance_cents
FROM sms_accounts AS a
LEFT JOIN identity_users AS u ON u.id = a.user_id
WHERE (? = '' OR (? = 'active' AND a.status = 'active')
             OR (? = 'other' AND a.status <> 'active'))
  AND (? = ''
       OR u.account LIKE ? ESCAPE '!'
       OR u.display_name LIKE ? ESCAPE '!'
       OR CAST(a.user_id AS CHAR) = ?)
ORDER BY a.id DESC
LIMIT ? OFFSET ?;

-- name: CountAdminSmsAccounts :one
-- 与 ListAdminSmsAccounts **逐字同 WHERE**（不含 SELECT 里的聚合参数）。
-- 参数：status_mode ×3、q ×4（空串 / LIKE ×2 / 精确 ID）。
SELECT COUNT(*)
FROM sms_accounts AS a
LEFT JOIN identity_users AS u ON u.id = a.user_id
WHERE (? = '' OR (? = 'active' AND a.status = 'active')
             OR (? = 'other' AND a.status <> 'active'))
  AND (? = ''
       OR u.account LIKE ? ESCAPE '!'
       OR u.display_name LIKE ? ESCAPE '!'
       OR CAST(a.user_id AS CHAR) = ?);

-- name: GetAdminSmsAccount :one
-- 单租户账户详情：与列表**同一套聚合子查询**（口径必须一致，否则列表与
-- 详情会对同一个租户给出两个「还能发多少条」）。
-- 无行 = 尚未开通 → 适配器翻译成 sms.ErrAdminAccountNotFound → 404。
--
-- 参数：now、month_start、now×2（租户单价窗口）、now×2（全局单价窗口）、user_id。
SELECT a.id, a.user_id, a.status, a.payg_enabled, a.billing_status,
       a.pricing_rule_id, a.allow_channel_choice, a.allow_template_submit,
       a.observation_until, a.created_at,
       CAST(COALESCE((SELECT SUM(p.remaining_count) FROM sms_resource_packs AS p
            WHERE p.user_id = a.user_id AND p.status = 'active'
              AND p.expires_at > ? AND p.remaining_count > 0), 0) AS SIGNED) AS package_messages,
       CAST(COALESCE((SELECT SUM(c.quantity) FROM sms_payg_charges AS c
            WHERE c.user_id = a.user_id AND c.status IN ('charged','waived')
              AND c.created_at >= ?), 0) AS SIGNED) AS used_messages,
       (SELECT r.unit_price_cents FROM sms_pricing_rules AS r
            WHERE r.scope = 'tenant' AND r.user_id = a.user_id AND r.status = 1
              AND r.min_count <= 1
              AND (r.effective_from IS NULL OR r.effective_from <= ?)
              AND (r.effective_to IS NULL OR r.effective_to > ?)
            ORDER BY r.min_count DESC, r.id DESC LIMIT 1) AS tenant_price_cents,
       (SELECT r.unit_price_cents FROM sms_pricing_rules AS r
            WHERE r.scope = 'global' AND r.user_id IS NULL AND r.status = 1
              AND r.min_count <= 1
              AND (r.effective_from IS NULL OR r.effective_from <= ?)
              AND (r.effective_to IS NULL OR r.effective_to > ?)
            ORDER BY r.min_count DESC, r.id DESC LIMIT 1) AS global_price_cents,
       (SELECT f.available_cents FROM finance_accounts AS f
            WHERE f.user_id = a.user_id AND f.currency = 'CNY' LIMIT 1) AS balance_cents
FROM sms_accounts AS a
WHERE a.user_id = ?;

-- ─────────────────────────────────────────────────────────────
-- 2. 模板审核列表（adminListSmsTemplates）
-- ─────────────────────────────────────────────────────────────
--
-- 排序与旧库 `SmsTemplateController::index` 一致：待审（pending）排最前，
-- 其余 id 倒序——审核员第一眼就该看到待处理队列。
--
-- `signature_name` 来自 LEFT JOIN：迁移 000042 新增 `sms_templates.signature_id`，
-- 模板绑定签名后详情页要显示签名原文；签名被删（跨域不建 FK）时为空。
-- 计数语句保留同一个 LEFT JOIN：JOIN 在 PK 上不改变行数，
-- 但能让两条语句的 WHERE 文本**逐字一致**（可被测试直接比对）。
--
-- 参数：status（'' 不过滤）、status、is_platform_mode ×3。
--
-- name: ListAdminSmsTemplates :many
SELECT t.id, t.user_id, t.is_platform, t.name, t.scene, t.content,
       t.variables_json, t.reject_reason, t.status, t.signature_id,
       s.name AS signature_name, t.created_at
FROM sms_templates AS t
LEFT JOIN sms_signatures AS s ON s.id = t.signature_id
WHERE (? = '' OR t.status = ?)
  AND (? = '' OR (? = 'platform' AND t.is_platform = 1)
             OR (? = 'tenant' AND t.is_platform = 0))
ORDER BY CASE WHEN t.status = 'pending' THEN 0 ELSE 1 END,
         t.id DESC
LIMIT ? OFFSET ?;

-- name: CountAdminSmsTemplates :one
-- 与 ListAdminSmsTemplates **逐字同 WHERE**。
SELECT COUNT(*)
FROM sms_templates AS t
LEFT JOIN sms_signatures AS s ON s.id = t.signature_id
WHERE (? = '' OR t.status = ?)
  AND (? = '' OR (? = 'platform' AND t.is_platform = 1)
             OR (? = 'tenant' AND t.is_platform = 0));

-- ─────────────────────────────────────────────────────────────
-- 3. 全局监控（adminGetSmsMonitorOverview）
-- ─────────────────────────────────────────────────────────────
--
-- **条数与金额两套量纲**：前 5 列是条数，只有 `charge_cents` 是金额（分）。
-- 不得把任何一个计数列与金额相加。
--
-- SUM(INT UNSIGNED) 在 MySQL 里是 DECIMAL：先 CAST 成 SIGNED 再扫 int64，
-- 禁止经 float64（与 sms.sql 的口径一致）。
--
-- name: SumSmsMonitorOverview :one
SELECT CAST(COALESCE(SUM(m.total_count), 0) AS SIGNED)        AS total,
       CAST(COALESCE(SUM(m.success_count), 0) AS SIGNED)      AS success,
       CAST(COALESCE(SUM(m.failed_count), 0) AS SIGNED)       AS failed,
       CAST(COALESCE(SUM(m.blocked_count), 0) AS SIGNED)      AS blocked,
       CAST(COALESCE(SUM(m.billable_count), 0) AS SIGNED)     AS billable_count,
       CAST(COALESCE(SUM(m.balance_cost_cents), 0) AS SIGNED) AS charge_cents
FROM sms_messages AS m
WHERE m.created_at >= ? AND m.created_at <= ?;

-- name: SumSmsMonitorByChannel :many
-- 按通道分组的条数。`channel_id` 可空（历史批次的「渠道默认」）；
-- 名称取批次里的快照列——通道被改名/删除后仍能解释历史数据。
--
-- name 用 MAX() 满足 ONLY_FULL_GROUP_BY（同组快照理论上相同）。
SELECT m.channel_id,
       MAX(m.channel_name_snapshot) AS channel_name,
       CAST(COALESCE(SUM(m.total_count), 0) AS SIGNED)  AS total,
       CAST(COALESCE(SUM(m.failed_count), 0) AS SIGNED) AS failed
FROM sms_messages AS m
WHERE m.created_at >= ? AND m.created_at <= ?
GROUP BY m.channel_id
ORDER BY total DESC, m.channel_id ASC;

-- ─────────────────────────────────────────────────────────────
-- 4. 异常事件（adminListSmsMonitorEvents）
-- ─────────────────────────────────────────────────────────────
--
-- 四个 kind 各自对应一个真实来源，**同一条源行只出现在一个 kind 下**：
--
--   guard            ← sms_guard_events（逐次命中，hit_at）
--   anomaly          ← sms_anomaly_events（rule_code <> 'quota_blocked'）
--   quota_exhausted  ← sms_anomaly_events（rule_code = 'quota_blocked'）
--   upstream_blocked ← sms_messages（status = 'blocked'，整批被上游拦截）
--
-- `anomaly` 与 `quota_exhausted` 因此**不重叠**：同一条事件不会在两个筛选
-- 下都出现，列表条数与配对总数才不会互相对不上。
--
-- # 单条 UNION ALL 同时服务「不筛 kind」与「筛某个 kind」
--
-- 每个分支自带 `(? = '' OR ? = '<kind>')`：kind 为空时四个分支全开
-- （跨来源合并，按时间倒序），否则只留一个分支。计数语句用**逐字相同**
-- 的分支与谓词，所以「列表条数」与「配对总数」永远一致。
--
-- 实测约束：sqlc 的 MySQL 引擎**不支持「派生表 + 外层 WHERE」**
-- （会把外层别名判成 `table alias "ev" does not exist`，让整个仓库
-- `sqlc compile` 失败）；顶层 `UNION ALL ... ORDER BY ... LIMIT` 则可以。
-- 所以这里写成顶层 UNION，而不是 `SELECT ... FROM ( ... ) AS ev WHERE ...`。
--
-- 事件 ID 加来源前缀（`guard:12`）：跨来源裸 id 会撞车，前端把它当 key 时
-- 会出现重复行。排序用 (created_at DESC, event_id DESC)：同一毫秒内的顺序
-- 也确定，翻页不会重复也不会漏。
--
-- detail 只写规则与计数，**不含号码**（`recipient_masked` 也不选）。
--
-- 参数顺序（严格按出现顺序）：kind ×2、kind ×2、kind ×2、kind ×2、
-- 然后 limit、offset。
--
-- name: ListSmsMonitorEvents :many
SELECT CONCAT('guard:', g.id) AS event_id,
       'guard' AS kind,
       CAST(g.user_id AS CHAR) AS user_id,
       CAST(NULL AS CHAR) AS channel_id,
       CONCAT('规则 ', g.rule_code, ' 命中：上限 ', g.limit_value,
              '，实际 ', g.current_value) AS detail,
       g.hit_at AS created_at
FROM sms_guard_events AS g
WHERE (? = '' OR ? = 'guard')
UNION ALL
SELECT CONCAT('anomaly:', e.id), 'anomaly',
       CAST(e.user_id AS CHAR), CAST(NULL AS CHAR),
       CONCAT('规则 ', e.rule_code, '：观测值 ', e.metric_value,
              '，阈值 ', e.threshold),
       e.created_at
FROM sms_anomaly_events AS e
WHERE e.rule_code <> 'quota_blocked' AND (? = '' OR ? = 'anomaly')
UNION ALL
SELECT CONCAT('quota_exhausted:', e.id), 'quota_exhausted',
       CAST(e.user_id AS CHAR), CAST(NULL AS CHAR),
       CONCAT('规则 ', e.rule_code, '：观测值 ', e.metric_value,
              '，阈值 ', e.threshold),
       e.created_at
FROM sms_anomaly_events AS e
WHERE e.rule_code = 'quota_blocked' AND (? = '' OR ? = 'quota_exhausted')
UNION ALL
SELECT CONCAT('upstream_blocked:', m.id), 'upstream_blocked',
       CAST(m.user_id AS CHAR), CAST(m.channel_id AS CHAR),
       CONCAT('批次 ', m.message_id, ' 被上游拦截 ', m.blocked_count, ' 条'),
       m.created_at
FROM sms_messages AS m
WHERE m.status = 'blocked' AND (? = '' OR ? = 'upstream_blocked')
ORDER BY created_at DESC, event_id DESC
LIMIT ? OFFSET ?;

-- name: CountSmsMonitorEvents :one
-- 与 ListSmsMonitorEvents **逐字同分支、同谓词**（只投影常量列，省掉
-- CONCAT / CAST 的拼接开销）。参数同样是 kind ×8。
SELECT COUNT(*)
FROM (
    SELECT g.id AS src_id FROM sms_guard_events AS g
    WHERE (? = '' OR ? = 'guard')
    UNION ALL
    SELECT e.id FROM sms_anomaly_events AS e
    WHERE e.rule_code <> 'quota_blocked' AND (? = '' OR ? = 'anomaly')
    UNION ALL
    SELECT e.id FROM sms_anomaly_events AS e
    WHERE e.rule_code = 'quota_blocked' AND (? = '' OR ? = 'quota_exhausted')
    UNION ALL
    SELECT m.id FROM sms_messages AS m
    WHERE m.status = 'blocked' AND (? = '' OR ? = 'upstream_blocked')
) AS ev;

-- ─────────────────────────────────────────────────────────────
-- 5. 通道（adminListSmsChannels / adminGetSmsChannel）
-- ─────────────────────────────────────────────────────────────
--
-- 凭据在 `platform_secrets`（owner_kind='sms_channel'，secret_name='credentials'）。
-- 这里只做 **EXISTS 判定** `secrets_configured`：不选 ciphertext、不选 key_id。
-- 「无行 = 未配置」是该表的核心语义（000030 的表注释），所以这里用 EXISTS
-- 而不是 LEFT JOIN —— LEFT JOIN 在唯一键上虽然等价，但 EXISTS 少了
-- 「同一个 id 的多列被扫进同一行」的阅读负担，也天然去重。
--
-- `driver` 就是 `provider_key`（迁移 000042 的判定：可用现有列等价推导，
-- 不加列）；`enabled` 由 `status` 推导。两者都在 DTO 层映射，SQL 里不改名——
-- 一旦 SQL 里起别名，生成物的字段名就会与领域模型分叉。
--
-- 参数：enabled（'' 不过滤）、enabled、enabled、driver（'' 不过滤）、driver。
--
-- name: ListAdminSmsChannels :many
SELECT c.id, c.code, c.name, c.provider_key, c.status, c.priority,
       c.endpoint, c.updated_at,
       EXISTS (SELECT 1 FROM platform_secrets AS ps
               WHERE ps.owner_kind = 'sms_channel' AND ps.owner_id = c.id
                 AND ps.secret_name = 'credentials') AS secrets_configured
FROM sms_channels AS c
WHERE (? = '' OR (? = 'enabled' AND c.status = 1)
             OR (? = 'disabled' AND c.status = 0))
  AND (? = '' OR c.provider_key = ?)
ORDER BY c.priority ASC, c.id ASC;

-- name: GetAdminSmsChannel :one
-- 单个通道；无行 = 不存在（适配器翻译成 sms.ErrAdminChannelNotFound → 404）。
SELECT c.id, c.code, c.name, c.provider_key, c.status, c.priority,
       c.endpoint, c.updated_at,
       EXISTS (SELECT 1 FROM platform_secrets AS ps
               WHERE ps.owner_kind = 'sms_channel' AND ps.owner_id = c.id
                 AND ps.secret_name = 'credentials') AS secrets_configured
FROM sms_channels AS c
WHERE c.id = ?;

-- ─────────────────────────────────────────────────────────────
-- 6. 通道路由（adminListSmsChannelRoutes / 解析预览的数据来源）
-- ─────────────────────────────────────────────────────────────
--
-- 列表**不分页**（契约无 page/page_size 参数）：路由是「最小配置集」，
-- 一个平台通常只有个位数到几十条，分页反而让运营看不到全貌。
--
-- `scope` 由 `user_id IS NULL` 推导（000042 的「不加列」判定）：
--   user_id IS NULL → global；否则 tenant。
--
-- 通道名走 LEFT JOIN（通道删除受外键 RESTRICT 保护，理论上不会有孤儿，
-- 但 LEFT JOIN 让「真有孤儿」时仍能列出该路由，而不是凭一条配置把整页打没）。
--
-- 参数：scope（'' 不过滤）、scope、user_id（0 不过滤）、user_id、
--      channel_id（0 不过滤）、channel_id。
--
-- name: ListAdminSmsChannelRoutes :many
SELECT rt.id, rt.user_id, rt.channel_id, rt.priority,
       rt.signature_id, rt.template_id, rt.category,
       rt.match_type, rt.match_value, rt.status, rt.created_at,
       ch.name AS channel_name
FROM sms_channel_routes AS rt
LEFT JOIN sms_channels AS ch ON ch.id = rt.channel_id
WHERE (? = '' OR (? = 'tenant' AND rt.user_id IS NOT NULL)
             OR (? = 'global' AND rt.user_id IS NULL))
  AND (? = 0 OR rt.user_id = ?)
  AND (? = 0 OR rt.channel_id = ?)
ORDER BY CASE WHEN rt.user_id IS NULL THEN 1 ELSE 0 END,
         rt.user_id ASC, rt.priority ASC, rt.id ASC;

-- name: ListSmsRoutesForResolve :many
-- 解析预览的候选集：该租户的路由 + 全局路由，且路由与通道都已启用。
--
-- **不是**「按租户过滤后全量扫」：`user_id = ? OR user_id IS NULL` 让候选集
-- 上界为「该租户规则数 + 全局规则数」。排序在 Go 侧完成（`priority` 升序、
-- 租户优先），因为「同优先级下租户优先」是解析链语义的一部分，
-- 放在 SQL 里会让领域规则散落到两个地方。
--
-- 旧的 `match_type` / `match_value`（all / signature / phone_prefix）
-- 与 000042 新增的 `signature_id` / `template_id` / `category` 一起选中：
-- 前者是历史判定维度，后者是新判定维度，两者并存（见领域层 matchesRoute）。
--
-- name: ListSmsRoutesForResolve :many
SELECT rt.id, rt.user_id, rt.channel_id, rt.priority,
       rt.signature_id, rt.template_id, rt.category,
       rt.match_type, rt.match_value, rt.status,
       ch.name AS channel_name, ch.status AS channel_status
FROM sms_channel_routes AS rt
JOIN sms_channels AS ch ON ch.id = rt.channel_id
WHERE (rt.user_id = ? OR rt.user_id IS NULL)
  AND rt.status = 1
  AND ch.status = 1
ORDER BY rt.priority ASC, rt.id ASC;

-- name: GetSmsSignatureForResolve :one
-- 解析预览要按签名归一化名匹配历史 `match_type='signature'` 规则。
-- 签名不存在（含已删除）时预览仍要能给出「命中哪条通用规则」，
-- 因此调用方在无行时按「无签名上下文」继续，而不是直接 404。
SELECT id, user_id, is_platform, name, normalized_name, status
FROM sms_signatures
WHERE id = ?;

-- ─────────────────────────────────────────────────────────────
-- 7. 定价（adminGetSmsPricing）
-- ─────────────────────────────────────────────────────────────
--
-- 契约 `SmsPricing` 的形状是「一个默认价 + 若干类目价 + 观察期天数」，
-- 而库里的 `sms_pricing_rules` 是**按 min_count 的阶梯 + 按 scope 的两级**。
-- 两者的对应关系（显式记录，不静默编造）：
--
--   default_price_cents ← 全局规则中 `min_count = 0` 那条的单价（旧库
--                         `SmsSettingsController::pricing` 的同一口径：
--                         没有 0 档时给 0 而不是猜一个阶梯价）；
--   rules[]             ← 全局规则按 min_count 升序，`category` 由 SQL 固定
--                         填 'verification' 之外的 NULL 处理见下；
--   observation_days    ← `sms_settings` 的平台默认行（user_id IS NULL，
--                         setting_key = 'observation_days'）。
--
-- TODO(contract): 库里的定价规则**没有类目维度**（`sms_pricing_rules` 只有
-- scope/user_id/min_count/unit_price_cents），契约的 `rules[].category` 因此
-- 无从取值。本批的处理是：**不填 rules**（返回空数组）+ 在 coordinatorTodo
-- 里登记，而不是把阶梯价硬塞进类目枚举（那会让前端以为存在类目差价）。
--
-- name: ListSmsGlobalPricingRules :many
SELECT id, min_count, unit_price_cents, currency, status,
       effective_from, effective_to, created_at
FROM sms_pricing_rules
WHERE scope = 'global' AND user_id IS NULL
ORDER BY min_count ASC, id ASC;

-- name: GetSmsPlatformSetting :one
-- 读平台默认（user_id IS NULL）的某项设置；无行 = 未配置（不是故障）。
SELECT setting_key, value_json
FROM sms_settings
WHERE user_id IS NULL AND setting_key = ?;
