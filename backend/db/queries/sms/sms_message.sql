-- sms 域：模板与发送批次（客户端只读）
--
-- 对应端点（api/openapi.yaml）：
--   GET  /api/v1/client/sms/templates                  clientListSmsTemplates
--   GET  /api/v1/client/sms/templates/platform         clientListPlatformSmsTemplates
--   GET  /api/v1/client/sms/templates/{id}             clientGetSmsTemplate
--   GET  /api/v1/client/sms/messages                   clientListSmsMessages
--   GET  /api/v1/client/sms/messages/{id}              clientGetSmsMessage
--   GET  /api/v1/client/sms/messages/{id}/recipients   clientListSmsMessageRecipients
--   GET  /api/v1/client/sms/messages/aggregates        clientGetSmsMessageAggregates
--
-- 数据来源：sms_templates / sms_messages / sms_message_recipients（迁移 000019、000039）。
--
-- ── 列裁剪（硬约束）──────────────────────────────────────────────────────
--
-- `sms_messages` 有 34 列，客户端只允许看到 spec `SmsMessage` 声明的字段。
-- **任何查询都不得 SELECT**：
--   · request_snapshot_json   请求原文快照（可能含号码明文与客户参数）
--   · provider_message_id     上游内部批次号
--   · content_rendered        渲染后正文（可能含验证码）
--   · idempotency_key / request_hash
--   · api_key_id / ip_address / trace_id
--   · error_code / error_message / settlement_status
--   · unit_price_cents / consumed_count / package_consumed（成本口径）
--
-- `sms_message_recipients.recipient` 是**完整号码**，客户端只允许看到
-- `recipient_masked`。下面的查询**逐字不出现** `recipient` / `recipient_hash`
-- 两列（`cmd/adapter/sms_message_test.go` 的 SQL 守卫测试会断言这一点）。
--
-- ── 时间与聚合 ───────────────────────────────────────────────────────────
--
-- DATETIME(3) 按 UTC 存储（DSN 固定 +00:00），SQL 里不做时区转换；
-- `DATE(created_at)` 因此就是 UTC 自然日。
--
-- `SUM(INT UNSIGNED)` 在 MySQL 里是 DECIMAL：一律 `CAST(COALESCE(SUM(...),0)
-- AS SIGNED)` 后扫进 int64，禁止经 float64（与 finance/admin_extra.sql 同做法）。
--
-- ── 说明 ─────────────────────────────────────────────────────────────────
--
-- 本文件登记查询供 sqlc 生成；适配器当前使用等价的手写参数化 SQL
-- （先例：db/queries/billing/admin_extra.sql 与 cmd/adapter/catalog_admin_extra.go）。
-- 原因是 sqlc 对「动态 IN 列表 + 可选时间区间 + 三选一 GROUP BY 表达式」三类
-- 形态的类型推断不稳（GROUP BY 的表达式别名在 MySQL 引擎下会被推成
-- `interface{}`）。协调者统一 `sqlc generate` 后可迁移到生成函数。

-- ─────────────────────────────────────────────────────────────
-- 模板
-- ─────────────────────────────────────────────────────────────

-- name: ListSmsTemplatesForUser :many
-- 租户自建模板列表（**不含**平台模板：平台模板走 ListApprovedPlatformSmsTemplates）。
--
-- 状态映射：spec 的 `pending_review` 对应落库值 `pending`，由服务层翻译后
-- 传入；`status` 为空串表示不过滤。排序 `id DESC`：最新创建的在前。
SELECT id, user_id, is_platform, name, scene, content, variables_json,
       reject_reason, status, created_at
FROM sms_templates
WHERE user_id = ?
  AND is_platform = 0
  AND (? = '' OR status = ?)
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountSmsTemplatesForUser :one
-- ListSmsTemplatesForUser 的配对数。WHERE 必须与列表**逐字一致**。
SELECT COUNT(*)
FROM sms_templates
WHERE user_id = ?
  AND is_platform = 0
  AND (? = '' OR status = ?);

-- name: ListApprovedPlatformSmsTemplates :many
-- 平台预置且已通过的模板（spec：平台模板免审核，可直接用于发送）。
--
-- 调用方传 `limit = 上限 + 1` 以检测越界：多点一条就能区分「恰好等于上限」
-- 与「超过上限」，避免静默截断。
-- 也按 `user_id = 0` 兜底：`is_platform = 1` 与 `user_id = 0` 在写入路径上
-- 同步维护（迁移 2026_11_15_000003 与平台模板种子），两个条件同时成立才算
-- 平台模板——只靠一个标志位时，脏数据会把某租户的模板误当成平台模板下发。
SELECT id, user_id, is_platform, name, scene, content, variables_json,
       reject_reason, status, created_at
FROM sms_templates
WHERE is_platform = 1
  AND user_id = 0
  AND status = 'approved'
ORDER BY id ASC
LIMIT ?;

-- name: GetSmsTemplateForUser :one
-- 单个租户自建模板。越权（他人模板）与不存在同形：查无此行。
-- 平台模板被显式排除（`is_platform = 0`）：详情端点只服务租户自建模板，
-- 与旧实现 SmsTemplateService::findForUserOrFail 同口径。
SELECT id, user_id, is_platform, name, scene, content, variables_json,
       reject_reason, status, created_at
FROM sms_templates
WHERE id = ?
  AND user_id = ?
  AND is_platform = 0;

-- ─────────────────────────────────────────────────────────────
-- 发送批次
-- ─────────────────────────────────────────────────────────────

-- name: ListSmsMessagesForUser :many
-- 租户发送批次列表。
--
-- 过滤：
--   · status_csv 是落库状态的逗号串，交给 FIND_IN_SET 表达「spec 一个状态
--     对应落库多个状态」（failed 覆盖 failed/blocked/unknown）。空串表示不过滤。
--     不做逐行过滤：那会破坏分页（本页条数与配对总数对不上）。
--   · from / to 为闭区间；`? IS NULL` 表达「未传」。
--
-- 模板名称走 LEFT JOIN：sms_messages 只存 template_id，没有名称快照；
-- 模板被删除后名称为 NULL（spec 中 template_name 可选）。
-- 排序 `created_at DESC, id DESC`：最新在前；同毫秒用 id 兜底保证分页稳定。
SELECT m.id, m.message_id, m.signature_id, m.signature_name_snapshot,
       m.template_id, t.name AS template_name, m.status,
       m.total_count, m.success_count, m.blocked_count, m.billable_count,
       m.balance_cost_cents, m.created_at
FROM sms_messages m
LEFT JOIN sms_templates t ON t.id = m.template_id
WHERE m.user_id = ?
  AND (? = '' OR FIND_IN_SET(m.status, ?))
  AND (? IS NULL OR m.created_at >= ?)
  AND (? IS NULL OR m.created_at <= ?)
ORDER BY m.created_at DESC, m.id DESC
LIMIT ? OFFSET ?;

-- name: CountSmsMessagesForUser :one
-- ListSmsMessagesForUser 的配对数。WHERE 必须与列表**逐字一致**。
SELECT COUNT(*)
FROM sms_messages m
WHERE m.user_id = ?
  AND (? = '' OR FIND_IN_SET(m.status, ?))
  AND (? IS NULL OR m.created_at >= ?)
  AND (? IS NULL OR m.created_at <= ?);

-- name: GetSmsMessageForUser :one
-- 单个发送批次。越权与不存在同形：查无此行。
SELECT m.id, m.message_id, m.signature_id, m.signature_name_snapshot,
       m.template_id, t.name AS template_name, m.status,
       m.total_count, m.success_count, m.blocked_count, m.billable_count,
       m.balance_cost_cents, m.created_at
FROM sms_messages m
LEFT JOIN sms_templates t ON t.id = m.template_id
WHERE m.id = ?
  AND m.user_id = ?;

-- name: ListSmsMessageRecipientsByBatch :many
-- 号码级明细（按 seq 升序保持发送顺序）。
--
-- **只读 recipient_masked**：`recipient` 是完整号码（密文或明文），
-- 本查询内的列集不允许出现它，`recipient_hash` 同理（HMAC 可用于关联
-- 同一号码的跨批次行为，属内部风控维度）。
-- 归属判定由调用方先经 GetSmsMessageForUser 完成（batch_id 由该行主键给出），
-- 本查询不再带 user_id（sms_message_recipients 没有该列）。
SELECT id, recipient_masked, status, reason_text, provider_code, billable_count
FROM sms_message_recipients
WHERE batch_id = ?
ORDER BY seq ASC, id ASC
LIMIT ? OFFSET ?;

-- name: CountSmsMessageRecipientsByBatch :one
-- ListSmsMessageRecipientsByBatch 的配对数。WHERE 必须与列表逐字一致。
SELECT COUNT(*)
FROM sms_message_recipients
WHERE batch_id = ?;

-- name: AggregateSmsMessagesByDay :many
-- 按 UTC 自然日聚合。key 为 `YYYY-MM-DD`。
SELECT DATE_FORMAT(m.created_at, '%Y-%m-%d') AS bucket_key,
       CAST(COALESCE(SUM(m.total_count), 0) AS SIGNED)          AS total,
       CAST(COALESCE(SUM(m.success_count), 0) AS SIGNED)        AS success,
       CAST(COALESCE(SUM(m.failed_count), 0) AS SIGNED)         AS failed,
       CAST(COALESCE(SUM(m.blocked_count), 0) AS SIGNED)        AS blocked,
       CAST(COALESCE(SUM(m.billable_count), 0) AS SIGNED)       AS billable_count
FROM sms_messages m
WHERE m.user_id = ?
  AND m.created_at >= ?
  AND m.created_at <= ?
GROUP BY bucket_key
ORDER BY bucket_key ASC;

-- name: AggregateSmsMessagesByTemplate :many
-- 按模板聚合。直发正文批次（template_id IS NULL）归为 key = ''。
-- 排序 `total DESC, bucket_key`：业务上先看量大的模板；
-- key 兜底保证同量级下的顺序确定性（前端图表不会每次抖）。
--
-- `COALESCE(CAST(... AS CHAR), '')` 的**顺序不能反**：若写成
-- `CAST(COALESCE(template_id, 0) AS CHAR)`，NULL 会变成字符串 `"0"`，
-- 前端会把它当成模板 ID 0 去跳转。
SELECT COALESCE(CAST(m.template_id AS CHAR), '')             AS bucket_key,
       CAST(COALESCE(SUM(m.total_count), 0) AS SIGNED)          AS total,
       CAST(COALESCE(SUM(m.success_count), 0) AS SIGNED)        AS success,
       CAST(COALESCE(SUM(m.failed_count), 0) AS SIGNED)         AS failed,
       CAST(COALESCE(SUM(m.blocked_count), 0) AS SIGNED)        AS blocked,
       CAST(COALESCE(SUM(m.billable_count), 0) AS SIGNED)       AS billable_count
FROM sms_messages m
WHERE m.user_id = ?
  AND m.created_at >= ?
  AND m.created_at <= ?
GROUP BY bucket_key
ORDER BY total DESC, bucket_key ASC;

-- name: AggregateSmsMessagesBySignature :many
-- 按签名聚合。未指定签名的批次（signature_id IS NULL）归为 key = ''。
SELECT COALESCE(CAST(m.signature_id AS CHAR), '')            AS bucket_key,
       CAST(COALESCE(SUM(m.total_count), 0) AS SIGNED)          AS total,
       CAST(COALESCE(SUM(m.success_count), 0) AS SIGNED)        AS success,
       CAST(COALESCE(SUM(m.failed_count), 0) AS SIGNED)         AS failed,
       CAST(COALESCE(SUM(m.blocked_count), 0) AS SIGNED)        AS blocked,
       CAST(COALESCE(SUM(m.billable_count), 0) AS SIGNED)       AS billable_count
FROM sms_messages m
WHERE m.user_id = ?
  AND m.created_at >= ?
  AND m.created_at <= ?
GROUP BY bucket_key
ORDER BY total DESC, bucket_key ASC;
