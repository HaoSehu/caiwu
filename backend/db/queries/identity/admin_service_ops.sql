-- 管理端「会员 × 服务」补全端点的查询。
--
-- # 为什么这些跨域表出现在 identity 目录
--
-- 这六个端点的 URL 挂在 `/admin/identity/users/{id}/...` 下，但数据分别属于
-- finance（账户与资金批次）、provisioning（履约证据链）、catalog（服务实例与
-- 跟踪备注）、billing（未结清账单）、platform（操作审计）与 identity（站内通知）。
--
-- identity 域**不 import** 这些域的包（`.golangci.yml` 的 depguard 硬规则），
-- 跨域能力由 `cmd/adapter.IdentityServiceOpsRepo` 用本文件的查询做投影。
-- 与 `db/queries/notification/notice.sql` 读 `identity_user_notifications` 同构：
-- **跨域读表**在装配层是既有做法，**跨域 import 包**才是被禁止的那条。
--
-- # 白名单列
--
-- 所有查询只取展示所需列，刻意不读：
--   · `catalog_services.provision_data`（内含加密凭据）
--   · `catalog_services.locked_pricing` / `renew_coupon_snapshot`（计费内部结构）
--   · `catalog_service_upstream_bindings.runtime_snapshot_json`（含上游凭据）
--   · `provisioning_service_provision_attempts.request_meta_json` /
--     `response_meta_json`（含上游实例标识等运营内部数据）
-- 多取一列就多一份泄露面，而列表页一列都用不上。

-- ─────────────────────────────────────────────────────────────
-- 服务归属（所有服务级端点的前置校验）
-- ─────────────────────────────────────────────────────────────

-- name: GetServiceOwnershipForAdmin :one
-- 路径是 `/users/{id}/services/{service_id}`，两段必须同时匹配。
-- 只返回主键：归属校验不需要任何业务列。
SELECT id
FROM catalog_services
WHERE id = ? AND user_id = ?;

-- name: GetServiceForUpdate :one
-- 转移前的行锁读。**必须在事务内执行**：事务外调用会让行锁在语句结束时
-- 立即释放，「锁内复核」的保护就是空的（见 cmd/adapter/txscope.go 的说明）。
--
-- 只取复核与写回所需的三列：归属（user_id）、auto_renew（写回时置 0）、
-- 以及 name（审计与通知文案）。
SELECT id, user_id, name, auto_renew
FROM catalog_services
WHERE id = ?
FOR UPDATE;

-- name: CountUnsettledInvoicesByService :one
-- 「未结清」= 未支付，或已付但履约未完成。
--
-- 为什么必须在转移的事务内、且对命中的账单行加锁后判定：续费建单同样会
-- 锁 services 行，只在锁外判一次会让「校验通过 → 并发建单」的窗口漏放行，
-- 结果是新持有人查不到旧账单、同一份服务被重复收款。
SELECT COUNT(*)
FROM billing_invoices
WHERE service_id = ?
  AND (status = 'unpaid' OR (status = 'paid' AND fulfillment_pending = 1));

-- name: TransferServiceOwner :execrows
-- 归属变更：`user_id` 改新主，`auto_renew` 一并清零。
--
-- 为什么必须清零 auto_renew：自动续费按「服务当前持有人的账户」预览并扣款，
-- 只换 user_id 会让新持有人在自己没有同意的情况下被扣费。
--
-- WHERE 里带原持有人（`sqlc.arg(owner_id)`）是第二道并发闸：即使行锁实现有
-- 缺陷，也不会把别人的服务改走。返回 0 行 = 归属已被并发变更。
UPDATE catalog_services
SET user_id = sqlc.arg(new_owner_id), auto_renew = 0
WHERE id = sqlc.arg(service_id) AND user_id = sqlc.arg(owner_id);

-- ─────────────────────────────────────────────────────────────
-- 履约证据链（服务级操作日志的数据源）
-- ─────────────────────────────────────────────────────────────

-- name: ListServiceOperationAttemptsForAdmin :many
-- 按服务分页列出履约尝试。主键倒序：最新的尝试在最前，id 唯一保证分页稳定。
--
-- `COUNT(*)` 与列表必须用**逐字相同**的 WHERE，否则会出现空尾页
-- （两处各写一遍条件时最常见的漂移）。
SELECT a.id,
       a.action,
       a.attempt_status,
       a.error_message,
       a.attempted_at,
       a.created_at
FROM provisioning_service_provision_attempts a
WHERE a.service_id = ?
ORDER BY a.id DESC
LIMIT ? OFFSET ?;

-- name: CountServiceOperationAttemptsForAdmin :one
SELECT COUNT(*)
FROM provisioning_service_provision_attempts a
WHERE a.service_id = ?;

-- ─────────────────────────────────────────────────────────────
-- 服务跟踪备注
-- ─────────────────────────────────────────────────────────────

-- name: ListServiceTrackingRecordsForAdmin :many
-- 排序 `tracked_at DESC, id DESC`：tracked_at 可能相同（批量补录），
-- 此时靠 id 兜底稳定分页。
SELECT t.id,
       t.content,
       t.images,
       t.operator_name,
       t.tracked_at,
       t.created_at
FROM catalog_service_tracking_records t
WHERE t.service_id = ?
ORDER BY t.tracked_at DESC, t.id DESC
LIMIT ? OFFSET ?;

-- name: CountServiceTrackingRecordsForAdmin :one
SELECT COUNT(*)
FROM catalog_service_tracking_records t
WHERE t.service_id = ?;

-- name: InsertServiceTrackingRecord :execresult
-- `operator_id` / `operator_name` 是**快照**：管理员改名或离职后，
-- 历史备注仍要显示当时的操作者。
INSERT INTO catalog_service_tracking_records
  (service_id, user_id, tracked_at, content, images, operator_id, operator_name)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- ─────────────────────────────────────────────────────────────
-- 会员现金账户（finance 域只读投影）
-- ─────────────────────────────────────────────────────────────

-- name: GetFinanceAccountByUser :one
-- 金额一律 BIGINT 分。不存在时调用方按「尚未开户」返回 404，
-- 而不是伪造一个零余额账户。
SELECT id, user_id, currency, available_cents, frozen_cents, version, updated_at
FROM finance_accounts
WHERE user_id = ? AND currency = ?;

-- name: SumFundingLotRemainingByAccount :one
-- Σ 批次剩余 = 账务恒等式的左侧（C-FIN-010）。
--
-- 两条口径必须同时成立：
--   1. **不加 `remaining_cents > 0` 过滤**：负数校准批次（迁移差额）必须计入，
--      用 FIFO 列表（带 > 0 条件）求和会让带校准的账户恒不相等（FIN-LOT-2）；
--   2. **`SUM(BIGINT)` 是 DECIMAL**：直接扫进 int64 会走驱动的小数转换路径，
--      大额时丢精度。先 `CAST(... AS CHAR)` 再在 Go 里解析
--      （`finance_admin_extra.go` 的既有防线）。
-- sqlc 对 `CAST(... AS CHAR)` 生成 `interface{}` 扫描目标，适配器按 string/[]byte
-- 两态解析并在溢出时返回错误（与服务流水 `aggregateCents` 同一防线；此处允许
-- 负值，因为校准批次的 `remaining_cents` 本身可为负）。
SELECT CAST(COALESCE(SUM(l.remaining_cents), 0) AS CHAR) AS total_cents
FROM finance_funding_lots l
WHERE l.account_id = ?;

-- ─────────────────────────────────────────────────────────────
-- 附件（content 域只读投影）
-- ─────────────────────────────────────────────────────────────

-- name: GetMediaFileForAttachment :one
-- 按 ID 逐个读取附件元数据（上限 10 个，逐个读的代价可忽略）。
--
-- 只在 content 域没有「按 ID 集合批量读」查询时逐个调用；查不到的 ID 由
-- 调用方转成 422 而不是静默丢弃。
SELECT id, filename, url, mime_type, size_bytes
FROM content_media_files
WHERE id = ?;

-- ─────────────────────────────────────────────────────────────
-- 审计与通知（写路径）
-- ─────────────────────────────────────────────────────────────

-- name: GetAdminNicknameByID :one
-- 审计与通知里的操作者名称快照来源。
SELECT nickname
FROM identity_admin_users
WHERE id = ?;

-- name: InsertPlatformActivityLog :execresult
-- 管理端操作审计（append-only）。
--
-- `description` 由调用方在写库前过 PII 脱敏（platform/audit.Redact 的口径）：
-- 审计表一旦落库就改不回来，明文手机号/邮箱会在那里长期留存。
INSERT INTO platform_activity_logs
  (actor_type, actor_id, actor_name, module, action, description,
   subject_type, subject_id, context, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: InsertUserNotification :execresult
-- 站内通知（服务转移要给双方各发一条）。
--
-- `data` 只放跳转所需的 ID 与动作，不放金额与账号：通知正文会展示在客户端，
-- 任何不必要的字段都是一次泄露机会。
INSERT INTO identity_user_notifications
  (user_id, type, title, content, link, data)
VALUES (?, ?, ?, ?, ?, ?);
